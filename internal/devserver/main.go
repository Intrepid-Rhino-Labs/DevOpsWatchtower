// Command devserver runs the collector API and dashboard with made-up hosts and a local SMTP stand-in, for
// the browser tests and for working on the dashboard. It is not shipped.
//
// Test-only routes, outside /api: GET /__test/invite?email=&role= returns a fresh invite link, and
// GET /__test/mail?to= returns the newest message sent to that address. GET /__test/sso returns the address
// of the stand-in OpenID Connect provider the collector offers as "Stand-in"; its /login?sub=&amr= signs a
// browser in there.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/alarm"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/api"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/brand"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/ecsimport"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/mail"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/mail/mailtest"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/rollup"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/sso"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/sso/ssotest"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/status"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/tenant"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/web"
)

// devRules fire on the made-up hosts: check-1 runs a load near 33 on 48 cores, so load-high fires there.
const devRules = `
notify: [ops@example.com]
probes:
  http:
    - {name: healthz, url: "http://%s/healthz", every: 10s, timeout: 5s, expect_status: 200}
rules:
  - {name: load-high, kind: threshold, metric: host.load.1, aggregate: avg, window: 1m, op: ">", value: 10}
  - {name: mem-high, kind: threshold, metric: host.mem.used_bytes, divide_by: host.mem.total_bytes, window: 5m, op: ">", value: 0.95, for: 10m}
  - {name: server-silent, kind: absence, groups: [servers], after: 5m}
  - {name: healthz-down, kind: probe, probe: healthz, failures: 3}
`

type host struct {
	name, group string
	cpus        int
	busy        float64 // base fraction of CPU in use
	memGB       float64
	stream      string
	seq         uint64
	cpu         map[string]float64
	rx, tx      float64
	rd, wr      float64
	// up is how long the host has been up when the dev server starts; boot follows from it.
	up   time.Duration
	boot time.Time
	// reports is the name the host reports for itself.
	reports string
}

func main() {
	listen := flag.String("listen", "127.0.0.1:7799", "address")
	origin := flag.String("origin", "http://localhost:7799", "origin the browser uses")
	orgDomain := flag.String("org-domain", "", "give each organization but the home one its own address under this domain, such as localhost (acme.localhost)")
	history := flag.Duration("history", 8*24*time.Hour, "made-up history to load at start, at one sample a minute")
	brandDir := flag.String("brand", "", "a brand directory, to see the dashboard as a self-hosted collector carrying its own name and art")
	recent := flag.Duration("recent", 3*time.Hour, "the last part of the history, at one sample every 10 s")
	flag.Parse()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	removeStaleDirs()
	dir, err := os.MkdirTemp("", "watchtower-dev-")
	if err != nil {
		log.Fatal(err)
	}
	defer removeDir(dir)
	lock, err := lockDir(dir)
	if err != nil {
		log.Fatal(err)
	}
	defer lock.Close()
	// Stop on Ctrl-C or SIGTERM with the data folder removed. Once serving, main returns and its deferred
	// closes run; while history still loads (half a minute or more), there is nothing to close cleanly, so
	// the folder goes at once. A SIGKILL or a failed start still leaves it; the next start removes it.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var serving atomic.Bool
	go func() {
		<-ctx.Done()
		if !serving.Load() {
			removeDir(dir)
			os.Exit(1)
		}
	}()
	b, err := brand.Load(*brandDir)
	if err != nil {
		log.Fatal(err)
	}
	idp := ssotest.Start("watchtower-dev", "dev-secret")
	defer idp.Close()
	ssoClient, err := sso.New(sso.Config{Issuer: idp.URL, ClientID: "watchtower-dev", ClientSecret: "dev-secret", Name: "Stand-in",
		RedirectURL: *origin + "/auth/sso/callback", SecondFactor: true})
	if err != nil {
		log.Fatal(err)
	}
	reg := &tenant.Registry{SSO: ssoClient, Brand: b, Domain: *orgDomain, Dir: dir, AgentReleases: fakeAgentReleases(dir), Version: "v0.99.0", Commit: "3a656e0d1f2b4c5a6e7f8091a2b3c4d5e6f70812", Multi: true, SignUp: true, Limits: &api.Limits{Sources: 50, Series: 20000}, Logger: logger,
		AlarmEvery: 2 * time.Second, Configure: func(s *api.Server) { s.SignInLimit = 100000 }}
	// While history loads, the store's clock follows the made-up samples: the collector stores samples at
	// most its out-of-order window behind the newest, and its own seq records carry its clock.
	var simulated atomic.Int64
	so := store.DefaultOptions()
	so.Logger = logger
	so.Retention = 10 * 24 * time.Hour
	so.Now = func() time.Time {
		if t := simulated.Load(); t != 0 {
			return time.UnixMilli(t)
		}
		return time.Now()
	}
	so.OnStored = func(source string, batches []*pb.Batch) {
		if t := reg.Home(); t != nil {
			t.Hub.Stored(source, batches)
		}
	}
	so.OnStoredOrg = reg.Stored
	so.OnName = reg.Named
	st, err := store.Open(filepath.Join(dir, "tsdb"), so)
	if err != nil {
		log.Fatal(err)
	}
	defer st.Close()
	db, err := auth.OpenDB(filepath.Join(dir, "auth.db"))
	if err != nil {
		log.Fatal(err)
	}
	smtp, err := mailtest.Start("127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	svc := &auth.Service{DB: db, BaseURL: *origin, Mail: mail.SMTP{Addr: smtp.Addr(), From: "watchtower@localhost"}}
	wa, err := api.NewWebAuthn(*origin)
	if err != nil {
		log.Fatal(err)
	}
	minute, err := rollup.OpenTier(filepath.Join(dir, "minute"), "minute", time.Minute, rollup.MinuteRetention, 2*time.Hour, 24*time.Hour, logger)
	if err != nil {
		log.Fatal(err)
	}
	hour, err := rollup.OpenTier(filepath.Join(dir, "hour"), "hour", time.Hour, rollup.HourRetention, rollup.HourBlock, 31*24*time.Hour, logger)
	if err != nil {
		log.Fatal(err)
	}
	rules, err := alarm.ParseRules([]byte(fmt.Sprintf(devRules, *listen)))
	if err != nil {
		log.Fatal(err)
	}
	retired, err := store.OpenRetired(db)
	if err != nil {
		log.Fatal(err)
	}
	reg.People, reg.Store, reg.Minute, reg.Hour, reg.HomeRules, reg.HomeECSTasks = db, st, minute, hour, rules, db
	reg.BaseURL, reg.Mail, reg.WebAuthn, reg.Origin, reg.RawRetention, reg.UI = *origin, svc.Mail, wa, *origin, so.Retention, web.Handler()

	hosts := []*host{
		// web-1 rebooted lately, which the fleet's uptime marks.
		{name: "web-1", group: "servers", cpus: 4, busy: 0.35, memGB: 8, up: 10 * time.Minute},
		{name: "web-2", group: "servers", cpus: 4, busy: 0.12, memGB: 8, up: 9*24*time.Hour + 6*time.Hour},
		{name: "check-1", group: "checks", cpus: 48, busy: 0.7, memGB: 92, up: 412 * 24 * time.Hour, reports: "Check Bertha"},
		// runners is a pool that starts and stops on demand; the browser tests mark it so.
		// runner-1 reports another host's source as its name, which isn't shown.
		{name: "runner-1", group: "runners", cpus: 8, busy: 0.5, memGB: 16, up: 3*time.Hour + 20*time.Minute, reports: "WEB-1"},
	}
	for _, h := range hosts {
		h.boot = time.Now().Add(-h.up)
		key, _, err := svc.CreateGroupKey("devserver", h.group, time.Hour)
		if err != nil {
			log.Fatal(err)
		}
		if _, err := svc.Enroll(key, h.name); err != nil {
			log.Fatal(err)
		}
		h.stream = "dev-" + h.name
		h.cpu = map[string]float64{}
	}
	now := time.Now()
	start := now.Add(-*history).Truncate(time.Minute)
	for t := start; t.Before(now); {
		step := time.Minute
		if now.Sub(t) <= *recent {
			step = 10 * time.Second
		}
		simulated.Store(t.UnixMilli())
		for _, h := range hosts {
			h.push(st, t, step.Seconds())
		}
		t = t.Add(step)
	}
	simulated.Store(0)
	// check-2 was a spot host that AWS took back: it pushed once, then said goodbye.
	gone := &host{name: "check-2", group: "checks", cpus: 2, busy: 0.3, memGB: 4, stream: "dev-check-2", cpu: map[string]float64{}}
	gkey, _, err := svc.CreateGroupKey("devserver", gone.group, time.Hour)
	if err != nil {
		log.Fatal(err)
	}
	if _, err := svc.Enroll(gkey, gone.name); err != nil {
		log.Fatal(err)
	}
	gone.push(st, now.Add(-10*time.Minute), 10)
	if err := retired.Retire(gone.name, "spot-interruption", now.Add(-10*time.Minute)); err != nil {
		log.Fatal(err)
	}
	// runner-2 finished its work and stopped cleanly.
	idle := &host{name: "runner-2", group: "runners", cpus: 8, busy: 0.2, memGB: 16, stream: "dev-runner-2", cpu: map[string]float64{}}
	rkey, _, err := svc.CreateGroupKey("devserver", idle.group, time.Hour)
	if err != nil {
		log.Fatal(err)
	}
	if _, err := svc.Enroll(rkey, idle.name); err != nil {
		log.Fatal(err)
	}
	idle.push(st, now.Add(-20*time.Minute), 10)
	if err := retired.Retire(idle.name, "stopped", now.Add(-20*time.Minute)); err != nil {
		log.Fatal(err)
	}
	roller := &rollup.Roller{Raw: st, Minute: minute, Hour: hour, Delay: rollup.DefaultDelay, Since: start, Now: time.Now, Logger: logger}
	if err := roller.Run(context.Background()); err != nil {
		log.Fatal(err)
	}
	go roller.Loop(context.Background(), time.Minute)
	// The organizations' alarms, deployments and checks start once the history is in.
	if err := reg.Start(context.Background()); err != nil {
		log.Fatal(err)
	}
	// check-2 reported its name before it went.
	reg.Home().Names.Report(gone.name, "Check Diana")
	seedStatus(reg.Home().Status)
	// Two ECS services as the ECS import writes them: demo-web runs all its tasks, demo-worker is one short.
	ecsSeq := uint64(0)
	ecsWrite := func(t time.Time) {
		for _, svc := range []struct {
			name             string
			running, desired float64
			cpu, mem         float64
		}{{"demo-web", 2, 2, 512, 1024}, {"demo-worker", 1, 2, 256, 512}} {
			ecsSeq++
			phase := float64(t.Unix()) / 400
			cl := []*pb.Label{{Name: "cluster", Value: "demo"}}
			ms := t.UnixMilli()
			g := func(metric string, v float64, extra ...*pb.Label) *pb.Series {
				return &pb.Series{Metric: metric, Labels: append(append([]*pb.Label{}, cl...), extra...), TimestampsMs: []int64{ms}, Values: []float64{v}}
			}
			series := []*pb.Series{
				g(ecsimport.CPUUtilization, math.Round((25+15*math.Sin(phase))*10)/10),
				g(ecsimport.MemoryUtilization, math.Round((55+5*math.Sin(phase/3))*10)/10),
				g(ecsimport.TasksRunning, svc.running), g(ecsimport.TasksDesired, svc.desired), g(ecsimport.TasksPending, svc.desired-svc.running),
				g(ecsimport.CPUUnits, svc.cpu), g(ecsimport.MemoryBytes, svc.mem*1024*1024),
				g(ecsimport.Info, 1, &pb.Label{Name: "launch_type", Value: "fargate"}, &pb.Label{Name: "task_definition", Value: svc.name + ":3"}),
			}
			if _, err := st.Ingest(context.Background(), &pb.PushRequest{Source: ecsimport.ServiceSource(svc.name), Stream: ecsimport.Stream, Batches: []*pb.Batch{{Seq: ecsSeq, Series: series}}}); err != nil {
				logger.Error("ecs demo", "err", err)
			}
		}
	}
	for t := time.Now().Add(-30 * time.Minute).Truncate(time.Minute); t.Before(time.Now()); t = t.Add(time.Minute) {
		ecsWrite(t)
	}
	go func() {
		for t := range time.Tick(time.Minute) {
			ecsWrite(t)
		}
	}()
	// demo-computers: standalone tasks as the ECS import records them, three computers running, one still
	// provisioning, one that failed and one stopped on request.
	for i, task := range []struct {
		id, status, stopCode, reason string
		exit                         any
		age, ran                     time.Duration
	}{
		{"3f2a9c01d4e5", "RUNNING", "", "", nil, 40 * time.Minute, 0},
		{"8b1e7d22a6f0", "RUNNING", "", "", nil, 25 * time.Minute, 0},
		{"c90d4e5f1a2b", "RUNNING", "", "", nil, 6 * time.Minute, 0},
		{"e1f2a3b4c5d6", "PROVISIONING", "", "", nil, 2 * time.Minute, 0},
		{"a7b8c9d0e1f2", "STOPPED", "EssentialContainerExited", "Essential container in task exited", 1, 50 * time.Minute, 12 * time.Minute},
		{"0f1e2d3c4b5a", "STOPPED", "UserInitiated", "Task stopped by user", 137, 90 * time.Minute, 70 * time.Minute},
	} {
		created := time.Now().Add(-task.age).UnixMilli()
		var started, stopped any
		if task.status != "PROVISIONING" {
			started = created + 20_000
		}
		if task.status == "STOPPED" {
			stopped = created + 20_000 + task.ran.Milliseconds()
		}
		tags := fmt.Sprintf(`{"computer":"c-%d"}`, 101+i)
		if _, err := db.Exec(`INSERT INTO ecs_tasks (arn, cluster, task_id, family, launch_type, cpu_units, memory_mib, created, started, stopped,
			last_status, desired_status, stop_code, stopped_reason, exit_code, tags, updated) VALUES (?, 'demo-computers', ?, 'computer:12', 'fargate', 1024, 2048,
			?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, "arn:aws:ecs:us-east-1:1:task/demo-computers/"+task.id, task.id, created, started, stopped,
			task.status, map[bool]string{true: "STOPPED", false: "RUNNING"}[task.status == "STOPPED"], task.stopCode, task.reason, task.exit, tags,
			time.Now().UnixMilli()); err != nil {
			log.Fatal(err)
		}
	}
	// What the computers' task-mode agents report, as the import joins it: now for running tasks, peaks for
	// stopped ones; computer-c-101 pushes its series for real, below.
	for _, u := range []struct {
		id         string
		cpu, mem   any
		pcpu, pmem float64
	}{
		{"3f2a9c01d4e5", 42.0, 900e6, 88, 1.4e9}, {"8b1e7d22a6f0", 12.0, 600e6, 35, 700e6}, {"c90d4e5f1a2b", 3.0, 350e6, 20, 400e6},
		{"a7b8c9d0e1f2", nil, nil, 97, 2.0e9}, {"0f1e2d3c4b5a", nil, nil, 61, 1.1e9},
	} {
		src := ""
		if u.id == "3f2a9c01d4e5" {
			src = "computer-c-101"
		}
		if _, err := db.Exec(`UPDATE ecs_tasks SET source = ?, cpu_pct = ?, mem_bytes = ?, peak_cpu_pct = ?, peak_mem_bytes = ? WHERE task_id = ?`,
			src, u.cpu, u.mem, u.pcpu, u.pmem, u.id); err != nil {
			log.Fatal(err)
		}
	}
	if _, _, err := svc.Mint(minterFor(svc), "computer-c-101", 24*time.Hour); err != nil {
		log.Fatal(err)
	}
	// The computer's last ten minutes go in at start, so its charts have a line before the first tick.
	var seq uint64
	pushComputer := func(t time.Time) {
		{
			seq++
			phase := float64(t.Unix()) / 120
			id := &pb.Label{Name: "task_id", Value: "3f2a9c01d4e5"}
			ms := t.UnixMilli()
			g := func(m string, v float64, extra ...*pb.Label) *pb.Series {
				return &pb.Series{Metric: m, Labels: append([]*pb.Label{id}, extra...), TimestampsMs: []int64{ms}, Values: []float64{v}}
			}
			series := []*pb.Series{
				g("task.cpu.utilization", math.Round((45+30*math.Sin(phase))*10)/10), g("task.memory.used_bytes", 900e6+100e6*math.Sin(phase/2)),
				g("task.memory.limit_bytes", 2<<30), g("task.cpu.limit_vcpus", 1),
				g("task.info", 1, &pb.Label{Name: "cluster", Value: "demo-computers"}, &pb.Label{Name: "family", Value: "computer:12"},
					&pb.Label{Name: "launch_type", Value: "fargate"}, &pb.Label{Name: "computer", Value: "c-101"}),
			}
			if _, err := st.Ingest(context.Background(), &pb.PushRequest{Source: "computer-c-101", Stream: "dev-computer-c-101", Batches: []*pb.Batch{{Seq: seq, Series: series}}}); err != nil {
				logger.Error("demo computer", "err", err)
			}
		}
	}
	for t := time.Now().Add(-10 * time.Minute); time.Since(t) > 0; t = t.Add(10 * time.Second) {
		pushComputer(t)
	}
	go func() {
		for t := range time.Tick(10 * time.Second) {
			pushComputer(t)
		}
	}()
	tasksSeq := uint64(0)
	clusterCounts := func(t time.Time) {
		tasksSeq++
		cl := []*pb.Label{{Name: "cluster", Value: "demo-computers"}}
		g := func(m string, v float64) *pb.Series {
			return &pb.Series{Metric: m, Labels: cl, TimestampsMs: []int64{t.UnixMilli()}, Values: []float64{v}}
		}
		if _, err := st.Ingest(context.Background(), &pb.PushRequest{Source: ecsimport.ClusterSource("demo-computers"), Stream: ecsimport.TasksStream, Batches: []*pb.Batch{{Seq: tasksSeq, Series: []*pb.Series{
			g(ecsimport.ClusterTasksRunning, 3), g(ecsimport.ClusterTasksPending, 1), g(ecsimport.ClusterOldestPending, 120),
			g(ecsimport.ClusterTasksFailedHour, 1), g(ecsimport.ClusterTasksStoppedHour, 1), g(ecsimport.ClusterTasksStartedHour, 3),
		}}}}); err != nil {
			logger.Error("demo tasks", "err", err)
		}
	}
	clusterCounts(time.Now())
	go func() {
		for t := range time.Tick(time.Minute) {
			clusterCounts(t)
		}
	}()

	// demo-api is an app that pushes its own numbers, as the Agents API does: a queue depth per queue and
	// a counter of requests handled.
	if _, err := svc.CreateAppToken("devserver", "demo-api"); err != nil {
		log.Fatal(err)
	}
	go func() {
		var seq uint64
		requests := 0.0
		for t := range time.Tick(10 * time.Second) {
			seq++
			phase := float64(t.Unix()) / 300
			requests += 10 * (40 + 25*math.Sin(phase))
			series := []*pb.Series{
				{Metric: "demo.queue.depth", Labels: []*pb.Label{{Name: "queue", Value: "runner"}}, TimestampsMs: []int64{t.UnixMilli()}, Values: []float64{math.Round(6 + 5*math.Sin(phase*3))}},
				{Metric: "demo.queue.depth", Labels: []*pb.Label{{Name: "queue", Value: "mail"}}, TimestampsMs: []int64{t.UnixMilli()}, Values: []float64{math.Round(1 + math.Sin(phase))}},
				{Metric: "demo.requests", Kind: pb.Kind_KIND_COUNTER, TimestampsMs: []int64{t.UnixMilli()}, Values: []float64{requests}},
				// When its last job ran, in Unix seconds, as a deploy follower reports: the page shows it as how long ago.
				{Metric: "demo.job_ran", TimestampsMs: []int64{t.UnixMilli()}, Values: []float64{float64(t.Unix() - 120)}},
			}
			if _, err := st.Ingest(context.Background(), &pb.PushRequest{Source: "demo-api", Stream: "dev-demo-api", Batches: []*pb.Batch{{Seq: seq, Series: series}}}); err != nil {
				logger.Error("demo-api push", "err", err)
			}
		}
	}()
	go func() {
		for t := range time.Tick(time.Second) {
			for _, h := range hosts {
				h.push(st, t, 1)
			}
		}
	}()

	mux := http.NewServeMux()
	mux.Handle("/", reg.Handler())
	mux.HandleFunc("GET /__test/invite", func(w http.ResponseWriter, r *http.Request) {
		role := auth.Role(r.URL.Query().Get("role"))
		if role == "" {
			role = auth.Admin
		}
		link, err := svc.Invite("devserver", r.URL.Query().Get("email"), role, false)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, link)
	})
	mux.HandleFunc("GET /__test/sso", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, idp.URL) })
	mux.HandleFunc("GET /__test/mail", func(w http.ResponseWriter, r *http.Request) {
		msgs := smtp.Messages()
		for i := len(msgs) - 1; i >= 0; i-- {
			// contains picks the newest message to the address with that text, so a test is not thrown by
			// another test's mail to the same subscriber list arriving after its own.
			if msgs[i].To == r.URL.Query().Get("to") && strings.Contains(msgs[i].Data, r.URL.Query().Get("contains")) {
				json.NewEncoder(w).Encode(msgs[i])
				return
			}
		}
		http.NotFound(w, r)
	})
	srv := &http.Server{Addr: *listen, Handler: mux}
	serving.Store(true)
	served := make(chan error, 1)
	go func() { served <- srv.ListenAndServe() }()
	fmt.Println("devserver listening on", *listen, "origin", *origin)
	select {
	case err := <-served:
		log.Print(err)
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shutdown)
	}
}

// lockDir holds an exclusive lock on a file in the data folder for as long as this process lives. The kernel
// drops it when the process ends, however it ends, which tells removeStaleDirs the folder is abandoned.
func lockDir(dir string) (*os.File, error) {
	f, err := os.Create(filepath.Join(dir, ".lock"))
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// removeDir removes the data folder, trying again while the store's background work (compaction, rollups)
// still writes into it: one pass can miss a file made after it read a directory, and then the folder stays.
func removeDir(dir string) {
	for i := 0; i < 50; i++ {
		if os.RemoveAll(dir) == nil {
			if _, err := os.Stat(dir); os.IsNotExist(err) {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// removeStaleDirs removes the data folders of dev servers that are no longer running, found by their free
// lock. A folder with no lock file was made before the lock existed or was half removed; it goes once it
// has not changed for an hour, since an older dev server that is still running keeps writing to it.
func removeStaleDirs() {
	dirs, _ := filepath.Glob(filepath.Join(os.TempDir(), "watchtower-dev-*"))
	for _, dir := range dirs {
		f, err := os.Open(filepath.Join(dir, ".lock"))
		if err != nil {
			if fi, err := os.Stat(dir); err == nil && fi.IsDir() && time.Since(newest(dir)) > time.Hour {
				removeDir(dir)
			}
			continue
		}
		if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
			removeDir(dir)
		}
		f.Close()
	}
}

// newest is the latest change anywhere in a folder.
func newest(dir string) time.Time {
	var t time.Time
	filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil {
			if fi, err := d.Info(); err == nil && fi.ModTime().After(t) {
				t = fi.ModTime()
			}
		}
		return nil
	})
	return t
}

// push stores one made-up host collection at t, dt seconds after the previous one.
func (h *host) push(st *store.Store, t time.Time, dt float64) {
	phase := float64(t.Unix()) / 600
	busy := math.Min(0.98, math.Max(0.01, h.busy+0.15*math.Sin(phase)+0.05*math.Sin(phase*7.3)))
	cores := float64(h.cpus) * dt
	h.cpu["user"] += cores * busy * 0.7
	h.cpu["system"] += cores * busy * 0.25
	h.cpu["iowait"] += cores * busy * 0.03
	h.cpu["steal"] += cores * busy * 0.02
	h.cpu["idle"] += cores * (1 - busy)
	h.rx += dt * (2e5 + 1e5*math.Sin(phase))
	h.tx += dt * (8e4 + 4e4*math.Cos(phase))
	h.rd += dt * 5e4
	h.wr += dt * (3e5 + 2e5*math.Sin(phase*2))
	total := h.memGB * (1 << 30)
	used := total * (0.4 + 0.1*math.Sin(phase/3))
	ts := t.UnixMilli()
	var series []*pb.Series
	add := func(metric string, v float64, labels ...string) {
		s := &pb.Series{Metric: metric, TimestampsMs: []int64{ts}, Values: []float64{v}}
		switch metric {
		case "host.cpu.seconds", "host.net.rx_bytes", "host.net.tx_bytes", "host.disk.read_bytes", "host.disk.written_bytes", "container.cpu.seconds":
			s.Kind = pb.Kind_KIND_COUNTER
		}
		for i := 0; i+1 < len(labels); i += 2 {
			s.Labels = append(s.Labels, &pb.Label{Name: labels[i], Value: labels[i+1]})
		}
		series = append(series, s)
	}
	for _, mode := range []string{"user", "nice", "system", "idle", "iowait", "irq", "softirq", "steal"} {
		add("host.cpu.seconds", h.cpu[mode], "mode", mode)
	}
	add("host.load.1", busy*float64(h.cpus))
	if !h.boot.IsZero() {
		up := t.Sub(h.boot)
		if up < 0 {
			up += 30 * 24 * time.Hour // history from before the last boot: the boot before it
		}
		add("host.uptime_seconds", up.Seconds())
	}
	add("host.load.5", h.busy*float64(h.cpus))
	add("host.load.15", h.busy*float64(h.cpus))
	add("host.mem.total_bytes", total)
	add("host.cpu.count", float64(h.cpus))
	add("host.mem.swap_total_bytes", 0)
	add("host.mem.used_bytes", used)
	add("host.mem.swap_used_bytes", 0)
	add("host.net.rx_bytes", h.rx, "iface", "ens5")
	add("host.net.tx_bytes", h.tx, "iface", "ens5")
	add("host.disk.read_bytes", h.rd, "device", "nvme0n1")
	add("host.disk.written_bytes", h.wr, "device", "nvme0n1")
	size := 100.0 * (1 << 30)
	add("host.fs.size_bytes", size, "mount", "/", "device", "/dev/nvme0n1p1", "fstype", "ext4")
	add("host.fs.used_bytes", size*(0.5+0.0001*float64(h.seq%1000)), "mount", "/", "device", "/dev/nvme0n1p1", "fstype", "ext4")
	// The EFI partition: small and nearly full, which the fleet's fullest disk must not report.
	add("host.fs.size_bytes", 100<<20, "mount", "/boot/efi", "device", "/dev/nvme0n1p15", "fstype", "vfat")
	add("host.fs.used_bytes", 95<<20, "mount", "/boot/efi", "device", "/dev/nvme0n1p15", "fstype", "vfat")
	if h.name == "web-1" {
		for i, c := range []string{"api", "worker", "postgres"} {
			l := []string{"container", c}
			add("container.up", 1, l...)
			add("container.info", 1, "container", c, "image", c+":1", "state", "running")
			add("container.restarts", float64(i), l...)
			add("container.oom_killed", 0, l...)
			add("container.cpu.seconds", h.cpu["user"]/float64(3+i), l...)
			add("container.mem.current_bytes", float64(100+50*i)*(1<<20), l...)
			add("container.mem.limit_bytes", 1<<30, l...)
		}
	}
	if h.reports != "" && h.seq%10 == 0 {
		add(wire.DisplayNameMetric, 1, "name", h.reports)
	}
	if h.seq%360 == 0 {
		add("host.info", 1, "kernel", "6.8.0-1021-aws", "os", "Ubuntu 24.04.1 LTS", "arch", "arm64", "cpu", "Arm Neoverse N1", "instance_type", h.instanceType(), "agent_version", h.agentVersion())
	}
	h.seq++
	if _, err := st.Ingest(context.Background(), &pb.PushRequest{Source: h.name, Stream: h.stream, Batches: []*pb.Batch{{Seq: h.seq, Series: series}}}); err != nil {
		log.Print(err)
	}
}

// instanceType names a made-up host's EC2 instance type from its size.
func (h *host) instanceType() string {
	switch {
	case h.cpus >= 48:
		return "c7g.12xlarge"
	case h.cpus >= 8:
		return "t4g.2xlarge"
	default:
		return "t4g.xlarge"
	}
}

// minterFor makes the dev server's minter, for the made-up computers' push tokens.
func minterFor(svc *auth.Service) string {
	token, _, err := svc.CreateMinterToken("devserver", "demo-computers")
	if err != nil {
		log.Fatal(err)
	}
	return token
}

// seedStatus publishes the home organization's status page at /status/demo: the dev server's check, a
// host, the servers group and one set by hand; an incident resolved yesterday and maintenance tomorrow.
func seedStatus(st *status.Service) {
	if err := st.SetPage(status.Page{Enabled: true, Slug: "demo", Title: "Demo", Description: "The dev server's own page.", ShowDeployments: true}); err != nil {
		log.Fatal(err)
	}
	var ids []int64
	for _, c := range []status.Component{{Name: "Website", Kind: "probe", Ref: "healthz"}, {Name: "Web server", Kind: "source", Ref: "web-1"},
		{Name: "Servers", Kind: "group", Ref: "servers"}, {Name: "Billing", Kind: "manual", Description: "Payments and invoices"}} {
		c, err := st.AddComponent(c)
		if err != nil {
			log.Fatal(err)
		}
		ids = append(ids, c.ID)
	}
	day := time.Now().Add(-26 * time.Hour).UnixMilli()
	in, err := st.Create("devserver", status.NewIncident{Title: "Slow invoices", Impact: "minor", Body: "Invoices take a minute to appear.", Starts: day, Components: []int64{ids[3]}})
	if err != nil {
		log.Fatal(err)
	}
	if _, err := st.Post("devserver", in.ID, status.PostUpdate{Status: "resolved", Body: "Invoices are quick again."}); err != nil {
		log.Fatal(err)
	}
	start, end := time.Now().Add(24*time.Hour).UnixMilli(), time.Now().Add(26*time.Hour).UnixMilli()
	if _, err := st.Create("devserver", status.NewIncident{Kind: "maintenance", Title: "Database upgrade", Body: "Writes pause for a few minutes.",
		Starts: start, Ends: &end, Components: []int64{ids[1], ids[2]}}); err != nil {
		log.Fatal(err)
	}
}

// agentVersion is the version the made-up agent reports: web-2 is one release behind the one the dev
// server offers (v0.99.0), so the fleet shows an update to make.
func (h *host) agentVersion() string {
	if h.name == "web-2" {
		return "v0.98.0"
	}
	return "v0.99.0"
}

// fakeAgentReleases makes the directory of agent tarballs the dev server offers: v0.99.0, for the fleet's
// update notice. The tarballs are not real agents.
func fakeAgentReleases(dir string) string {
	out := filepath.Join(dir, "agents")
	os.MkdirAll(out, 0o755)
	var sums strings.Builder
	for _, platform := range []string{"linux_arm64", "linux_amd64", "darwin_arm64", "darwin_amd64"} {
		name := "watchtower-agent_v0.99.0_" + platform + ".tar.gz"
		data := []byte("not a real agent")
		os.WriteFile(filepath.Join(out, name), data, 0o644)
		sum := sha256.Sum256(data)
		fmt.Fprintf(&sums, "%x  %s\n", sum, name)
	}
	os.WriteFile(filepath.Join(out, "SHA256SUMS"), []byte(sums.String()), 0o644)
	return out
}
