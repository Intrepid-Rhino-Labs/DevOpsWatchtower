package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/api"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/ecsimport"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/api/apitest"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

// pushHost stores n collections of a host one second apart ending now: 2 CPUs, a quarter busy, half its
// memory used, 1,000 bytes a second received.
func pushHost(t *testing.T, h *apitest.Harness, source string, now time.Time, n int) {
	t.Helper()
	for i := range n {
		at := now.Add(time.Duration(i-n+1) * time.Second)
		s := float64(i)
		series := []*pb.Series{}
		add := func(metric string, v float64, kv ...string) {
			x := &pb.Series{Metric: metric, TimestampsMs: []int64{at.UnixMilli()}, Values: []float64{v}}
			if metric == "host.cpu.seconds" || metric == "host.net.rx_bytes" {
				x.Kind = pb.Kind_KIND_COUNTER
			}
			for j := 0; j+1 < len(kv); j += 2 {
				x.Labels = append(x.Labels, &pb.Label{Name: kv[j], Value: kv[j+1]})
			}
			series = append(series, x)
		}
		add("host.cpu.seconds", s*0.5, "mode", "user")
		add("host.cpu.seconds", s*1.5, "mode", "idle")
		add("host.load.1", 0.5)
		add("host.uptime_seconds", 5000+s)
		add("host.mem.total_bytes", 1000)
		add("host.mem.used_bytes", 500)
		add("host.net.rx_bytes", s*1000, "iface", "eth0")
		add("host.fs.size_bytes", 100, "mount", "/")
		add("host.fs.used_bytes", 90, "mount", "/")
		add("host.fs.size_bytes", 100, "mount", "/data")
		add("host.fs.used_bytes", 20, "mount", "/data")
		if _, err := h.Store.Ingest(context.Background(), &pb.PushRequest{Source: source, Stream: "s", Batches: []*pb.Batch{{Seq: uint64(i + 1), Series: series}}}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFleetAndHostViews(t *testing.T) {
	now := time.Now()
	h := apitest.New(t, apitest.Options{})
	h.Token(t, "web-1") // puts web-1 in group "test"
	pushHost(t, h, "web-1", now, 120)
	viewer := h.SignIn(t, "v@example.com", auth.Viewer)

	code, body := do(t, viewer, "GET", h.URL+"/api/v1/fleet", "", nil)
	if code != 200 {
		t.Fatalf("fleet: %d %s", code, body)
	}
	var fleet struct {
		Sources []struct {
			Source string   `json:"source"`
			Group  string   `json:"group"`
			Status string   `json:"status"`
			CPU    *float64 `json:"cpu_pct"`
			Mem    *float64 `json:"mem_pct"`
			Disk   *float64 `json:"worst_disk_pct"`
			DiskAt string   `json:"worst_disk_mount"`
			Net    *float64 `json:"net_bytes_per_s"`
		} `json:"sources"`
	}
	json.Unmarshal([]byte(body), &fleet)
	if len(fleet.Sources) != 1 {
		t.Fatalf("fleet = %s", body)
	}
	r := fleet.Sources[0]
	if r.Group != "test" || r.Status != "up" || r.CPU == nil || *r.CPU != 25 || *r.Mem != 50 || *r.Disk != 90 || r.DiskAt != "/" || *r.Net != 1000 {
		t.Errorf("row = %+v (cpu %v mem %v disk %v net %v)", r, deref(r.CPU), deref(r.Mem), deref(r.Disk), deref(r.Net))
	}

	code, body = do(t, viewer, "GET", h.URL+"/api/v1/hosts/web-1?range=15m", "", nil)
	if code != 200 {
		t.Fatalf("host: %d", code)
	}
	var host struct {
		Step   int64   `json:"step_ms"`
		Times  []int64 `json:"times"`
		Charts []struct {
			Name   string                `json:"name"`
			Series map[string][]*float64 `json:"series"`
		} `json:"charts"`
	}
	json.Unmarshal([]byte(body), &host)
	if host.Step != 3750 || len(host.Times) != 240 {
		t.Fatalf("step %d, %d points", host.Step, len(host.Times))
	}
	last := func(chart, series string) float64 {
		for _, c := range host.Charts {
			if c.Name == chart {
				v := c.Series[series]
				for i := len(v) - 1; i >= 0; i-- {
					if v[i] != nil {
						return *v[i]
					}
				}
			}
		}
		t.Fatalf("no %s %s", chart, series)
		return 0
	}
	if last("CPU", "busy") != 25 || last("Memory", "used") != 50 || last("Network", "received") != 1000 || last("Disk space", "/data") != 20 {
		t.Errorf("host charts: cpu %v mem %v net %v /data %v", last("CPU", "busy"), last("Memory", "used"), last("Network", "received"), last("Disk space", "/data"))
	}
}

func deref(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestContainerTable(t *testing.T) {
	now := time.Now()
	h := apitest.New(t, apitest.Options{})
	for i := range 30 {
		at := now.Add(time.Duration(i-29) * time.Second).UnixMilli()
		s := func(metric string, v float64, kv ...string) *pb.Series {
			x := &pb.Series{Metric: metric, TimestampsMs: []int64{at}, Values: []float64{v}}
			for j := 0; j+1 < len(kv); j += 2 {
				x.Labels = append(x.Labels, &pb.Label{Name: kv[j], Value: kv[j+1]})
			}
			return x
		}
		series := []*pb.Series{
			s("container.info", 1, "container", "api", "image", "api:2", "state", "running"),
			s("container.up", 1, "container", "api"),
			s("container.restarts", float64(i/10), "container", "api"),
			s("container.cpu.seconds", float64(i)*0.5, "container", "api"),
			s("container.mem.current_bytes", 100<<20, "container", "api"),
			s("container.info", 1, "container", "job", "image", "alpine:3.20", "state", "exited"),
			s("container.up", 0, "container", "job"),
			s("container.oom_killed", 1, "container", "job"),
		}
		if _, err := h.Store.Ingest(context.Background(), &pb.PushRequest{Source: "web-1", Stream: "s", Batches: []*pb.Batch{{Seq: uint64(i + 1), Series: series}}}); err != nil {
			t.Fatal(err)
		}
	}
	code, body := do(t, h.SignIn(t, "v@example.com", auth.Viewer), "GET", h.URL+"/api/v1/hosts/web-1/containers", "", nil)
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	var out struct {
		Containers []struct {
			Name     string   `json:"name"`
			Image    string   `json:"image"`
			State    string   `json:"state"`
			Up       bool     `json:"up"`
			Restarts *float64 `json:"restarts"`
			OOM      bool     `json:"oom_killed"`
			CPU      *float64 `json:"cpu_pct"`
		} `json:"containers"`
	}
	json.Unmarshal([]byte(body), &out)
	if len(out.Containers) != 2 {
		t.Fatalf("containers = %s", body)
	}
	api, job := out.Containers[0], out.Containers[1]
	if api.Name != "api" || !api.Up || api.Image != "api:2" || *api.Restarts != 2 || api.CPU == nil || *api.CPU != 50 {
		t.Errorf("api = %+v (cpu %v)", api, deref(api.CPU))
	}
	if job.Up || !job.OOM || job.State != "exited" {
		t.Errorf("job = %+v", job)
	}
}

func TestHostChartsFromTheMinuteTier(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	h := apitest.New(t, apitest.Options{Now: func() time.Time { return now }})
	pushHost(t, h, "web-1", now.Add(-time.Second), 1200)
	if err := h.Roller.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	code, body := do(t, h.SignIn(t, "v@example.com", auth.Viewer), "GET", h.URL+"/api/v1/hosts/web-1?range=24h", "", nil)
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	var host struct {
		Tier   string `json:"tier"`
		Charts []struct {
			Name   string                `json:"name"`
			Series map[string][]*float64 `json:"series"`
		} `json:"charts"`
	}
	json.Unmarshal([]byte(body), &host)
	last := func(chart, series string) float64 {
		for _, c := range host.Charts {
			if c.Name == chart {
				v := c.Series[series]
				for i := len(v) - 1; i >= 0; i-- {
					if v[i] != nil {
						return *v[i]
					}
				}
			}
		}
		t.Fatalf("no %s %s", chart, series)
		return 0
	}
	if host.Tier != "minute" {
		t.Fatalf("tier = %q", host.Tier)
	}
	if last("Load", "1 min") != 0.5 {
		t.Errorf("load from the minute tier = %v, want the average 0.5", last("Load", "1 min"))
	}
	if last("CPU", "busy") != 25 || last("Memory", "used") != 50 || last("Network", "received") != 1000 || last("Disk space", "/") != 90 {
		t.Errorf("from the minute tier: cpu %v mem %v net %v / %v", last("CPU", "busy"), last("Memory", "used"), last("Network", "received"), last("Disk space", "/"))
	}
}

func TestHostWindowFromStartAndEnd(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	h := apitest.New(t, apitest.Options{Now: func() time.Time { return now }})
	pushHost(t, h, "web-1", now, 1200)
	viewer := h.SignIn(t, "v@example.com", auth.Viewer)
	get := func(query string) (int, string) {
		return do(t, viewer, "GET", h.URL+"/api/v1/hosts/web-1?"+query, "", nil)
	}
	type hostBody struct {
		Tier   string  `json:"tier"`
		Start  int64   `json:"start_ms"`
		End    int64   `json:"end_ms"`
		Times  []int64 `json:"times"`
		Charts []struct {
			Name   string                `json:"name"`
			Series map[string][]*float64 `json:"series"`
		} `json:"charts"`
	}

	// Forty to ten minutes ago: raw, the grid inside the window, data only where samples exist.
	from, to := now.Add(-40*time.Minute), now.Add(-10*time.Minute)
	code, body := get(fmt.Sprintf("start=%d&end=%d", from.Unix(), to.Unix()))
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	var host hostBody
	json.Unmarshal([]byte(body), &host)
	if host.Tier != "raw" || host.Start != from.UnixMilli() || host.End != to.UnixMilli() || len(host.Times) != 240 {
		t.Fatalf("tier %q window %d..%d (%d points), want raw %d..%d", host.Tier, host.Start, host.End, len(host.Times), from.UnixMilli(), to.UnixMilli())
	}
	if host.Times[len(host.Times)-1] > to.UnixMilli() {
		t.Errorf("last bucket %d is after the window's end %d", host.Times[len(host.Times)-1], to.UnixMilli())
	}
	var filled, empty int
	for _, c := range host.Charts {
		if c.Name == "Memory" {
			for _, v := range c.Series["used"] {
				if v == nil {
					empty++
				} else {
					filled++
				}
			}
		}
	}
	// Samples start twenty minutes ago, so about the last third of the window has data.
	if filled < 70 || filled > 90 || empty == 0 {
		t.Errorf("memory has %d filled and %d empty buckets, want about a third filled", filled, empty)
	}

	// Short but older than the raw retention: read from a rollup.
	code, body = get(fmt.Sprintf("start=%d&end=%d", now.Add(-100*time.Hour).Unix(), now.Add(-99*time.Hour).Unix()))
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	host = hostBody{}
	json.Unmarshal([]byte(body), &host)
	if host.Tier != "minute" {
		t.Errorf("a window 100 hours back reads tier %q, want minute", host.Tier)
	}

	for _, bad := range []string{"start=30s", "start=nonsense", fmt.Sprintf("start=%d&end=%d", to.Unix(), from.Unix())} {
		if code, _ := get(bad); code != 400 {
			t.Errorf("%s: %d, want 400", bad, code)
		}
	}
}

func TestFleetTellsHostsAppsAndProbes(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	h := apitest.New(t, apitest.Options{Now: func() time.Time { return now }})
	pushHost(t, h, "web-1", now, 120)
	admin := h.SignIn(t, "a@example.com", auth.Admin)
	tokenFor := func(name string) string {
		code, body := do(t, admin, "POST", h.URL+"/api/v1/admin/app-tokens", "", map[string]string{"name": name})
		if code != 200 {
			t.Fatalf("app token: %d %s", code, body)
		}
		tok := body[strings.Index(body, `"token":"`)+9:]
		return tok[:strings.Index(tok, `"`)]
	}
	app := tokenFor("agents-api")
	for i, v := range []float64{100, 160, 220} {
		at := float64(now.Add(time.Duration(i-2) * 30 * time.Second).Unix())
		push := map[string]any{"source": "agents-api", "samples": []map[string]any{
			{"metric": "agents.queue.depth", "labels": map[string]string{"queue": "runner"}, "type": "gauge", "value": 3 + i, "ts": at},
			{"metric": "agents.turns", "type": "counter", "value": v, "ts": at},
		}}
		if code, body := bearerDo(t, "POST", h.URL+"/api/v1/push", app, push); code != 200 {
			t.Fatalf("push: %d %s", code, body)
		}
	}
	// The collector's probes store under the source "watchtower"; a push as that source stands in.
	probe := tokenFor("watchtower")
	if code, body := bearerDo(t, "POST", h.URL+"/api/v1/push", probe, map[string]any{"source": "watchtower", "samples": []map[string]any{
		{"metric": "probe.up", "labels": map[string]string{"probe": "app"}, "type": "gauge", "value": 1},
	}}); code != 200 {
		t.Fatalf("probe push: %d %s", code, body)
	}

	code, body := do(t, admin, "GET", h.URL+"/api/v1/fleet", "", nil)
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	var fleet struct {
		Sources []struct {
			Source string   `json:"source"`
			Kind   string   `json:"kind"`
			CPU    *float64 `json:"cpu_pct"`
			Latest []struct {
				Metric  string            `json:"metric"`
				Labels  map[string]string `json:"labels"`
				Counter bool              `json:"counter"`
				Value   *float64          `json:"value"`
			} `json:"latest"`
		} `json:"sources"`
	}
	json.Unmarshal([]byte(body), &fleet)
	kinds := map[string]string{}
	for _, s := range fleet.Sources {
		kinds[s.Source] = s.Kind
		switch s.Source {
		case "web-1":
			if s.CPU == nil || len(s.Latest) != 0 {
				t.Errorf("host row: cpu %v, latest %v", s.CPU, s.Latest)
			}
		case "agents-api":
			if s.CPU != nil || len(s.Latest) != 2 {
				t.Fatalf("app row: cpu %v, latest %+v", s.CPU, s.Latest)
			}
			depth, turns := s.Latest[0], s.Latest[1]
			if depth.Metric != "agents.queue.depth" || depth.Labels["queue"] != "runner" || depth.Counter || depth.Value == nil || *depth.Value != 5 {
				t.Errorf("gauge = %+v (value %v), want the last value 5 with its queue label", depth, deref(depth.Value))
			}
			// 60 more over 30 s.
			if turns.Metric != "agents.turns" || !turns.Counter || turns.Value == nil || *turns.Value != 2 {
				t.Errorf("counter = %+v (value %v), want a rate of 2 a second", turns, deref(turns.Value))
			}
		}
	}
	if kinds["web-1"] != "host" || kinds["agents-api"] != "app" || kinds["watchtower"] != "probe" {
		t.Errorf("kinds = %v", kinds)
	}
}

func TestOnDemandGroups(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	admin := h.SignIn(t, "a@example.com", auth.Admin)
	viewer := h.SignIn(t, "v@example.com", auth.Viewer)
	if code, _ := do(t, viewer, "PUT", h.URL+"/api/v1/admin/groups/checks", "", map[string]bool{"on_demand": true}); code != http.StatusForbidden {
		t.Errorf("viewer: %d, want 403", code)
	}
	for _, bad := range []any{map[string]string{}, "nonsense"} {
		if code, _ := do(t, admin, "PUT", h.URL+"/api/v1/admin/groups/checks", "", bad); code != http.StatusBadRequest {
			t.Errorf("%v: %d, want 400", bad, code)
		}
	}
	if code, _ := do(t, admin, "PUT", h.URL+"/api/v1/admin/groups/Not%20A%20Name", "", map[string]bool{"on_demand": true}); code != http.StatusBadRequest {
		t.Errorf("a bad group name: %d, want 400", code)
	}
	groups := func() map[string]auth.GroupSetting {
		var fleet struct {
			Groups map[string]auth.GroupSetting `json:"groups"`
		}
		_, body := do(t, viewer, "GET", h.URL+"/api/v1/fleet", "", nil)
		json.Unmarshal([]byte(body), &fleet)
		return fleet.Groups
	}
	if g := groups(); len(g) != 0 {
		t.Errorf("groups before any setting = %v", g)
	}
	if code, body := do(t, admin, "PUT", h.URL+"/api/v1/admin/groups/checks", "", map[string]bool{"on_demand": true}); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	if g := groups(); !g["checks"].OnDemand {
		t.Errorf("after turning it on: %v", g)
	}
	do(t, admin, "PUT", h.URL+"/api/v1/admin/groups/checks", "", map[string]bool{"on_demand": false})
	if g := groups(); g["checks"].OnDemand {
		t.Errorf("after turning it off: %v", g)
	}
	_, audit := do(t, admin, "GET", h.URL+"/api/v1/admin/audit", "", nil)
	if !strings.Contains(audit, "group checks on demand") || !strings.Contains(audit, "group checks always on") {
		t.Errorf("audit = %s", audit)
	}
}

func TestHostSpecsInFleetAndHostViews(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	h := apitest.New(t, apitest.Options{Now: func() time.Time { return now }})
	pushHost(t, h, "web-1", now, 60)
	gauge := func(metric string, v float64, at time.Time, kv ...string) *pb.Series {
		x := &pb.Series{Metric: metric, TimestampsMs: []int64{at.UnixMilli()}, Values: []float64{v}}
		for i := 0; i+1 < len(kv); i += 2 {
			x.Labels = append(x.Labels, &pb.Label{Name: kv[i], Value: kv[i+1]})
		}
		return x
	}
	// An older agent's inventory, then a newer one that adds the CPU model and instance type: the newer
	// series has the latest sample and wins, though it sorts first by its labels.
	push := func(seq uint64, series ...*pb.Series) {
		if _, err := h.Store.Ingest(context.Background(), &pb.PushRequest{Source: "web-1", Stream: "inv", Batches: []*pb.Batch{{Seq: seq, Series: series}}}); err != nil {
			t.Fatal(err)
		}
	}
	push(1, gauge("host.info", 1, now.Add(-90*time.Minute), "kernel", "6.1", "os", "Amazon Linux 2023", "arch", "arm64"))
	push(2,
		gauge("host.info", 1, now.Add(-time.Minute), "kernel", "6.1", "os", "Amazon Linux 2023", "arch", "arm64", "cpu", "Arm Neoverse N1", "instance_type", "t4g.small"),
		gauge("host.cpu.count", 2, now.Add(-time.Minute)),
		gauge("host.mem.swap_total_bytes", 0, now.Add(-time.Minute)),
		// An EFS mount reports 8 EiB; it is listed but kept out of the host's disk total.
		gauge("host.fs.size_bytes", 1<<63, now.Add(-time.Minute), "mount", "/mnt/efs", "device", "fs-1.efs:/", "fstype", "nfs4"),
		gauge("host.fs.used_bytes", 5e9, now.Add(-time.Minute), "mount", "/mnt/efs", "device", "fs-1.efs:/", "fstype", "nfs4"))
	viewer := h.SignIn(t, "v@example.com", auth.Viewer)

	type specs struct {
		CPUs         *float64 `json:"cpus"`
		CPUModel     string   `json:"cpu_model"`
		InstanceType string   `json:"instance_type"`
		MemTotal     *float64 `json:"mem_total_bytes"`
		SwapTotal    *float64 `json:"swap_total_bytes"`
		DiskTotal    *float64 `json:"disk_total_bytes"`
		Disks        []struct {
			Mount   string   `json:"mount"`
			Size    float64  `json:"size_bytes"`
			Used    *float64 `json:"used_bytes"`
			Network bool     `json:"network"`
		} `json:"disks"`
	}
	check := func(where string, sp specs, disks bool) {
		t.Helper()
		if sp.CPUs == nil || *sp.CPUs != 2 || sp.CPUModel != "Arm Neoverse N1" || sp.InstanceType != "t4g.small" ||
			sp.MemTotal == nil || *sp.MemTotal != 1000 || sp.SwapTotal != nil || sp.DiskTotal == nil || *sp.DiskTotal != 200 {
			t.Errorf("%s specs = %+v (cpus %v mem %v disk %v)", where, sp, deref(sp.CPUs), deref(sp.MemTotal), deref(sp.DiskTotal))
		}
		if disks != (len(sp.Disks) == 3) {
			t.Errorf("%s disks = %+v", where, sp.Disks)
		}
	}

	_, body := do(t, viewer, "GET", h.URL+"/api/v1/fleet", "", nil)
	var fleet struct {
		Sources []struct {
			Source string `json:"source"`
			Specs  specs  `json:"specs"`
		} `json:"sources"`
	}
	json.Unmarshal([]byte(body), &fleet)
	if len(fleet.Sources) != 1 {
		t.Fatalf("fleet = %s", body)
	}
	check("fleet", fleet.Sources[0].Specs, false)

	_, body = do(t, viewer, "GET", h.URL+"/api/v1/hosts/web-1?range=15m", "", nil)
	var host struct {
		Info  map[string]string `json:"info"`
		Specs specs             `json:"specs"`
	}
	json.Unmarshal([]byte(body), &host)
	check("host", host.Specs, true)
	if host.Info["instance_type"] != "t4g.small" || host.Info["cpu"] != "Arm Neoverse N1" {
		t.Errorf("info = %v, want the newer inventory", host.Info)
	}
	if d := host.Specs.Disks; len(d) == 2 && (d[0].Mount != "/" || d[0].Size != 100 || d[0].Used == nil || *d[0].Used != 90) {
		t.Errorf("first disk = %+v", d[0])
	}
	if d := host.Specs.Disks; len(d) == 3 && (d[2].Mount != "/mnt/efs" || !d[2].Network || d[0].Network || d[1].Network) {
		t.Errorf("disks = %+v, want only /mnt/efs marked network", d)
	}
}

// Eight checks are 24 probe series; an app may push any number. The probe source must keep every
// check's probe.up, while an app stays capped at LatestShown.
func TestFleetKeepsEveryProbeButCapsApps(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	h := apitest.New(t, apitest.Options{Now: func() time.Time { return now }})
	admin := h.SignIn(t, "a@example.com", auth.Admin)
	tokenFor := func(name string) string {
		code, body := do(t, admin, "POST", h.URL+"/api/v1/admin/app-tokens", "", map[string]string{"name": name})
		if code != 200 {
			t.Fatalf("app token: %d %s", code, body)
		}
		tok := body[strings.Index(body, `"token":"`)+9:]
		return tok[:strings.Index(tok, `"`)]
	}
	var probes []map[string]any
	for _, name := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		probes = append(probes,
			map[string]any{"metric": "probe.up", "labels": map[string]string{"probe": name}, "type": "gauge", "value": 1},
			map[string]any{"metric": "probe.status", "labels": map[string]string{"probe": name}, "type": "gauge", "value": 200},
			map[string]any{"metric": "probe.duration_seconds", "labels": map[string]string{"probe": name}, "type": "gauge", "value": 0.01})
	}
	if code, body := bearerDo(t, "POST", h.URL+"/api/v1/push", tokenFor("watchtower"), map[string]any{"source": "watchtower", "samples": probes}); code != 200 {
		t.Fatalf("probe push: %d %s", code, body)
	}
	var many []map[string]any
	for i := range 20 {
		many = append(many, map[string]any{"metric": "app.queue.depth", "labels": map[string]string{"queue": fmt.Sprintf("q%02d", i)}, "type": "gauge", "value": i})
	}
	if code, body := bearerDo(t, "POST", h.URL+"/api/v1/push", tokenFor("busy-app"), map[string]any{"source": "busy-app", "samples": many}); code != 200 {
		t.Fatalf("app push: %d %s", code, body)
	}

	_, body := do(t, admin, "GET", h.URL+"/api/v1/fleet", "", nil)
	var fleet struct {
		Sources []struct {
			Source string `json:"source"`
			Latest []struct {
				Metric string            `json:"metric"`
				Labels map[string]string `json:"labels"`
			} `json:"latest"`
		} `json:"sources"`
	}
	json.Unmarshal([]byte(body), &fleet)
	for _, s := range fleet.Sources {
		switch s.Source {
		case "watchtower":
			up := map[string]bool{}
			for _, l := range s.Latest {
				if l.Metric == "probe.up" {
					up[l.Labels["probe"]] = true
				}
			}
			if len(s.Latest) != 24 || len(up) != 8 {
				t.Errorf("probe source has %d series and probe.up for %d checks, want 24 and 8", len(s.Latest), len(up))
			}
		case "busy-app":
			if len(s.Latest) != api.LatestShown {
				t.Errorf("app has %d series, want the cap of %d", len(s.Latest), api.LatestShown)
			}
		}
	}
}

func TestFleetShowsImportedECSServices(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	h := apitest.New(t, apitest.Options{Now: func() time.Time { return now }})
	at := func(ago time.Duration) int64 { return now.Add(-ago).UnixMilli() }
	cluster := []*pb.Label{{Name: "cluster", Value: "prod"}}
	series := []*pb.Series{
		{Metric: ecsimport.CPUUtilization, Labels: cluster, TimestampsMs: []int64{at(4 * time.Minute), at(3 * time.Minute)}, Values: []float64{20, 35}},
		{Metric: ecsimport.MemoryUtilization, Labels: cluster, TimestampsMs: []int64{at(3 * time.Minute)}, Values: []float64{61}},
		{Metric: ecsimport.TasksRunning, Labels: cluster, TimestampsMs: []int64{at(0)}, Values: []float64{1}},
		{Metric: ecsimport.TasksDesired, Labels: cluster, TimestampsMs: []int64{at(0)}, Values: []float64{2}},
		{Metric: ecsimport.TasksPending, Labels: cluster, TimestampsMs: []int64{at(0)}, Values: []float64{1}},
		{Metric: ecsimport.CPUUnits, Labels: cluster, TimestampsMs: []int64{at(0)}, Values: []float64{512}},
		{Metric: ecsimport.MemoryBytes, Labels: cluster, TimestampsMs: []int64{at(0)}, Values: []float64{1 << 30}},
		{Metric: ecsimport.Info, Labels: append(cluster, &pb.Label{Name: "launch_type", Value: "fargate"}, &pb.Label{Name: "task_definition", Value: "api:7"}),
			TimestampsMs: []int64{at(0)}, Values: []float64{1}},
	}
	if _, err := h.Store.Ingest(context.Background(), &pb.PushRequest{Source: ecsimport.ServiceSource("mesh-prod-api"), Stream: ecsimport.Stream, Batches: []*pb.Batch{{Seq: 1, Series: series}}}); err != nil {
		t.Fatal(err)
	}
	viewer := h.SignIn(t, "v@example.com", auth.Viewer)
	_, body := do(t, viewer, "GET", h.URL+"/api/v1/fleet", "", nil)
	var fleet struct {
		Sources []struct {
			Source  string   `json:"source"`
			Kind    string   `json:"kind"`
			Status  string   `json:"status"`
			CPU     *float64 `json:"cpu_pct"`
			Mem     *float64 `json:"mem_pct"`
			Spark   []*float64
			Service struct {
				Cluster        string `json:"cluster"`
				TasksRunning   int    `json:"tasks_running"`
				TasksDesired   int    `json:"tasks_desired"`
				TasksPending   int    `json:"tasks_pending"`
				LaunchType     string `json:"launch_type"`
				TaskDefinition string `json:"task_definition"`
			} `json:"service"`
			Specs struct {
				CPUs     *float64 `json:"cpus"`
				MemTotal *float64 `json:"mem_total_bytes"`
			} `json:"specs"`
		} `json:"sources"`
	}
	json.Unmarshal([]byte(body), &fleet)
	if len(fleet.Sources) != 1 {
		t.Fatalf("fleet = %s", body)
	}
	s := fleet.Sources[0]
	if s.Kind != "service" || s.Status != "up" || s.CPU == nil || *s.CPU != 35 || s.Mem == nil || *s.Mem != 61 {
		t.Errorf("row = %+v (cpu %v mem %v)", s, deref(s.CPU), deref(s.Mem))
	}
	if s.Service.Cluster != "prod" || s.Service.TasksRunning != 1 || s.Service.TasksDesired != 2 || s.Service.TasksPending != 1 ||
		s.Service.LaunchType != "fargate" || s.Service.TaskDefinition != "api:7" {
		t.Errorf("service = %+v", s.Service)
	}
	if s.Specs.CPUs == nil || *s.Specs.CPUs != 0.5 || s.Specs.MemTotal == nil || *s.Specs.MemTotal != 1<<30 {
		t.Errorf("specs = cpus %v mem %v, want 0.5 vCPU and 1 GiB", deref(s.Specs.CPUs), deref(s.Specs.MemTotal))
	}
}

func TestBootMounts(t *testing.T) {
	for m, want := range map[string]bool{"/boot": true, "/boot/efi": true, "/boot/firmware": true, "/efi": true,
		"/": false, "/bootstrap": false, "/data/boot": false, "/var": false} {
		if got := api.BootMount(m); got != want {
			t.Errorf("BootMount(%q) = %v, want %v", m, got, want)
		}
	}
}

func TestFleetFullestDiskLeavesOutTheBootloader(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	h := apitest.New(t, apitest.Options{Now: func() time.Time { return now }})
	pushHost(t, h, "web-1", now, 60) // "/" is 90% used, "/data" 20%
	efi := []*pb.Label{{Name: "mount", Value: "/boot/efi"}}
	if _, err := h.Store.Ingest(context.Background(), &pb.PushRequest{Source: "web-1", Stream: "efi", Batches: []*pb.Batch{{Seq: 1, Series: []*pb.Series{
		{Metric: "host.fs.size_bytes", Labels: efi, TimestampsMs: []int64{now.UnixMilli()}, Values: []float64{100}},
		{Metric: "host.fs.used_bytes", Labels: efi, TimestampsMs: []int64{now.UnixMilli()}, Values: []float64{99}},
	}}}}); err != nil {
		t.Fatal(err)
	}
	_, body := do(t, h.SignIn(t, "v@example.com", auth.Viewer), "GET", h.URL+"/api/v1/fleet", "", nil)
	var fleet struct {
		Sources []struct {
			Disk   *float64 `json:"worst_disk_pct"`
			DiskAt string   `json:"worst_disk_mount"`
		} `json:"sources"`
	}
	json.Unmarshal([]byte(body), &fleet)
	if len(fleet.Sources) != 1 || fleet.Sources[0].DiskAt != "/" || fleet.Sources[0].Disk == nil || *fleet.Sources[0].Disk != 90 {
		t.Errorf("fullest disk = %s at %v, want / at 90 with /boot/efi at 99 left out", fleet.Sources[0].DiskAt, deref(fleet.Sources[0].Disk))
	}
}

// A cluster's task counts live under ecs:<cluster> and a service's numbers under ecs-service:<service>,
// apart from a host of the same name; what the import stored under bare names before neither turns that
// host into a cluster or service nor shows as a source of its own.
func TestImportSourcesStayApartFromHosts(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	h := apitest.New(t, apitest.Options{Now: func() time.Time { return now }})
	counts := func(source, cluster string, seq uint64) {
		cl := []*pb.Label{{Name: "cluster", Value: cluster}}
		if _, err := h.Store.Ingest(context.Background(), &pb.PushRequest{Source: source, Stream: ecsimport.TasksStream, Batches: []*pb.Batch{{Seq: seq, Series: []*pb.Series{
			{Metric: ecsimport.ClusterTasksRunning, Labels: cl, TimestampsMs: []int64{now.Add(-time.Minute).UnixMilli()}, Values: []float64{2}},
		}}}}); err != nil {
			t.Fatal(err)
		}
	}
	// Before the upgrade: the import wrote both clusters under their bare names, one of them a host's name.
	counts("agents-conformance", "agents-conformance", 1)
	counts("agents-computers", "agents-computers", 1)
	// After it: the host pushes again, and the import writes under ecs:<cluster>.
	pushHost(t, h, "agents-conformance", now, 120)
	counts(ecsimport.ClusterSource("agents-conformance"), "agents-conformance", 2)
	counts(ecsimport.ClusterSource("agents-computers"), "agents-computers", 2)

	// Services the same way: a host and a service both named agents-api, and a service left under its
	// bare name from before v0.11.0.
	service := func(source string, seq uint64) {
		if _, err := h.Store.Ingest(context.Background(), &pb.PushRequest{Source: source, Stream: ecsimport.Stream, Batches: []*pb.Batch{{Seq: seq, Series: []*pb.Series{
			{Metric: ecsimport.TasksRunning, Labels: []*pb.Label{{Name: "cluster", Value: "prod"}}, TimestampsMs: []int64{now.Add(-time.Minute).UnixMilli()}, Values: []float64{1}},
		}}}}); err != nil {
			t.Fatal(err)
		}
	}
	service("agents-api", 1)
	service("mesh-api", 1)
	pushHost(t, h, "agents-api", now, 120)
	service(ecsimport.ServiceSource("agents-api"), 2)
	service(ecsimport.ServiceSource("mesh-api"), 2)

	viewer := h.SignIn(t, "v@example.com", auth.Viewer)
	_, body := do(t, viewer, "GET", h.URL+"/api/v1/fleet", "", nil)
	var fleet struct {
		Sources []struct {
			Source string `json:"source"`
			Kind   string `json:"kind"`
		} `json:"sources"`
	}
	json.Unmarshal([]byte(body), &fleet)
	got := map[string]string{}
	for _, s := range fleet.Sources {
		got[s.Source] = s.Kind
	}
	want := map[string]string{"agents-conformance": "host", "ecs:agents-conformance": "tasks", "ecs:agents-computers": "tasks",
		"agents-api": "host", "ecs-service:agents-api": "service", "ecs-service:mesh-api": "service"}
	if !maps.Equal(got, want) {
		t.Errorf("fleet kinds = %v, want %v", got, want)
	}
}
