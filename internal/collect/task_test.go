package collect

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// A Fargate task as metadata v4 describes it: 0.5 vCPU and 1 GiB, an app container and a sidecar that
// share the task's network interface.
const taskJSON = `{"Cluster":"arn:aws:ecs:us-east-1:1:cluster/agents-computers","TaskARN":"arn:aws:ecs:us-east-1:1:task/agents-computers/9f8e7d6c5b4a",
"Family":"computer","Revision":"12","LaunchType":"FARGATE","AvailabilityZone":"us-east-1a","Limits":{"CPU":0.5,"Memory":1024},
"Containers":[{"DockerId":"app1","Name":"computer"},{"DockerId":"side1","Name":"watchtower-agent"},{"DockerId":"gone1","Name":"init"}]}`

func statsJSON(appNs, sideNs int64) string {
	return `{"app1":{"cpu_stats":{"cpu_usage":{"total_usage":` + itoa(appNs) + `},"online_cpus":2},
"memory_stats":{"usage":400000000,"limit":1073741824,"stats":{"inactive_file":100000000}},
"networks":{"eth1":{"rx_bytes":5000,"tx_bytes":3000}}},
"side1":{"cpu_stats":{"cpu_usage":{"total_usage":` + itoa(sideNs) + `},"online_cpus":2},
"memory_stats":{"usage":20000000,"limit":1073741824,"stats":{"cache":5000000}},
"networks":{"eth1":{"rx_bytes":5000,"tx_bytes":3000}}},
"gone1":null}`
}

func itoa(v int64) string { return strconv.FormatInt(v, 10) }

func TestTaskStatsFromMetadata(t *testing.T) {
	var app, side atomic.Int64
	app.Store(10e9)
	side.Store(1e9)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v4/abc/task":
			w.Write([]byte(taskJSON))
		case "/v4/abc/task/stats":
			w.Write([]byte(statsJSON(app.Load(), side.Load())))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	ts := &TaskStats{URI: srv.URL + "/v4/abc", Labels: []Label{label("computer", "c-42")}, Now: func() time.Time { return now }}
	first, err := ts.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ts.TaskID() != "9f8e7d6c5b4a" {
		t.Errorf("task id = %q", ts.TaskID())
	}
	find := func(samples []Sample, metric string, kv ...string) (Sample, bool) {
		for _, s := range samples {
			if s.Metric != metric {
				continue
			}
			ok := true
			for i := 0; i+1 < len(kv); i += 2 {
				if labelValue(s, kv[i]) != kv[i+1] {
					ok = false
				}
			}
			if ok {
				return s, true
			}
		}
		return Sample{}, false
	}
	if _, ok := find(first, "task.cpu.utilization"); ok {
		t.Error("utilization on the first read, with nothing to compare to")
	}
	if s, ok := find(first, "container.mem.bytes", "container", "computer"); !ok || s.Value != 300e6 {
		t.Errorf("computer memory = %+v, want usage less inactive_file", s)
	}
	if s, ok := find(first, "container.mem.bytes", "container", "watchtower-agent"); !ok || s.Value != 15e6 {
		t.Errorf("sidecar memory = %+v, want usage less cache", s)
	}
	if s, _ := find(first, "task.memory.used_bytes"); s.Value != 315e6 {
		t.Errorf("task memory = %v", s.Value)
	}
	if s, _ := find(first, "task.memory.limit_bytes"); s.Value != 1<<30 {
		t.Errorf("memory limit = %v, want the task's 1024 MiB", s.Value)
	}
	if s, _ := find(first, "task.net.rx_bytes"); s.Value != 5000 || s.Kind != Counter {
		t.Errorf("rx = %+v, want 5000 once, not added up across containers that share the interface", s)
	}
	info, ok := find(first, "task.info", "task_id", "9f8e7d6c5b4a", "cluster", "agents-computers", "family", "computer:12", "launch_type", "fargate", "computer", "c-42")
	if !ok {
		t.Errorf("task.info = %+v", info)
	}
	for _, s := range first {
		if labelValue(s, "task_id") != "9f8e7d6c5b4a" {
			t.Errorf("%s has no task_id", s.Metric)
		}
	}

	// Ten seconds on: 2.5 more CPU seconds across the containers on a 0.5 vCPU task is 50%.
	now = now.Add(10 * time.Second)
	app.Store(12e9)
	side.Store(1.5e9)
	second, err := ts.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s, ok := find(second, "task.cpu.utilization"); !ok || s.Value != 50 {
		t.Errorf("utilization = %+v, want 50", s)
	}
}

func TestTaskStatsFailsWithoutMetadata(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	if _, err := (&TaskStats{URI: srv.URL}).Collect(context.Background()); err == nil {
		t.Error("no error without a metadata endpoint")
	}
}
