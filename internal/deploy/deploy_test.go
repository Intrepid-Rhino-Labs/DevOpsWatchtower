package deploy

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/alarm"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/events"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/mail"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/mail/mailtest"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

var t0 = time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)

// rig is a real store, auth database, alarm engine and deployment service on a fake clock, with a local
// SMTP stand-in.
type rig struct {
	now    time.Time
	st     *store.Store
	auth   *auth.Service
	engine *alarm.Engine
	svc    *Service
	smtp   *mailtest.Server
	hosts  map[string]*host
}

// host is one made-up host's counters, pushed every 10 s.
type host struct {
	seq        uint64
	busy, idle float64
}

const rigRules = `notify: [ops@example.com]
rules:
  - {name: load-high, kind: threshold, metric: host.load.1, aggregate: last, window: 1m, op: ">", value: 5}
`

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{now: t0, hosts: map[string]*host{}}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	opts := store.DefaultOptions()
	opts.Logger, opts.Now = logger, func() time.Time { return r.now }
	st, err := store.Open(t.TempDir(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	db, err := auth.OpenDB(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	smtp, err := mailtest.Start("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { smtp.Close() })
	m := mail.SMTP{Addr: smtp.Addr(), From: "wt@localhost"}
	now := func() time.Time { return r.now }
	r.st, r.smtp = st, smtp
	r.auth = &auth.Service{DB: db, BaseURL: "https://wt.example", Mail: m, Now: now}
	rules, err := alarm.ParseRules([]byte(rigRules))
	if err != nil {
		t.Fatal(err)
	}
	r.engine = &alarm.Engine{DB: db, Store: st, Rules: rules, Mail: m, Groups: r.auth.SourceGroups, People: r.auth.EveryonesMail, Now: now, Logger: logger}
	if err := r.engine.Init(); err != nil {
		t.Fatal(err)
	}
	evs := &events.Store{DB: db}
	if err := evs.Init(); err != nil {
		t.Fatal(err)
	}
	r.svc = &Service{DB: db, Store: st, Alarms: r.engine, Events: evs, Groups: r.auth.SourceGroups, Now: now, Logger: logger}
	r.engine.Hold = r.svc.Holding
	return r
}

// push stores one collection from source at the rig's clock: CPU busy as a fraction, memory used as a
// percent, and the 1-minute load.
func (r *rig) push(t *testing.T, source string, busy, memPct, load float64) {
	t.Helper()
	h := r.hosts[source]
	if h == nil {
		h = &host{}
		r.hosts[source] = h
	}
	h.seq++
	h.busy += 10 * 2 * busy
	h.idle += 10 * 2 * (1 - busy)
	ts := []int64{r.now.UnixMilli()}
	series := []*pb.Series{
		{Metric: "host.cpu.seconds", Kind: pb.Kind_KIND_COUNTER, Labels: []*pb.Label{{Name: "mode", Value: "user"}}, TimestampsMs: ts, Values: []float64{h.busy}},
		{Metric: "host.cpu.seconds", Kind: pb.Kind_KIND_COUNTER, Labels: []*pb.Label{{Name: "mode", Value: "idle"}}, TimestampsMs: ts, Values: []float64{h.idle}},
		{Metric: "host.mem.used_bytes", TimestampsMs: ts, Values: []float64{memPct * 10}},
		{Metric: "host.mem.total_bytes", TimestampsMs: ts, Values: []float64{1000}},
		{Metric: "host.load.1", TimestampsMs: ts, Values: []float64{load}},
	}
	if _, err := r.st.Ingest(context.Background(), &pb.PushRequest{Source: source, Stream: "s", Batches: []*pb.Batch{{Seq: h.seq, Series: series}}}); err != nil {
		t.Fatal(err)
	}
}

// run moves the clock d in 10 s steps; at each, every host in normal pushes its usual numbers, and the
// engine and the deployment service run.
func (r *rig) run(t *testing.T, d time.Duration, load map[string]float64) {
	t.Helper()
	for end := r.now.Add(d); r.now.Before(end); {
		r.now = r.now.Add(10 * time.Second)
		for _, src := range []string{"web-1", "web-2"} {
			busy := 0.2
			if load[src+"/cpu"] > 0 {
				busy = load[src+"/cpu"]
			}
			r.push(t, src, busy+0.01*float64(r.hosts[src].seq%3), 40, load[src])
		}
		if err := r.engine.Evaluate(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := r.svc.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

// history pushes the hour before the clock, so a deployment starting now has a baseline.
func (r *rig) history(t *testing.T) {
	t.Helper()
	r.now = r.now.Add(-BaselineSpan)
	r.hosts["web-1"], r.hosts["web-2"] = &host{}, &host{}
	r.run(t, BaselineSpan, nil)
}

func (r *rig) subjects() []string {
	var out []string
	for _, m := range r.smtp.Messages() {
		for _, line := range strings.Split(m.Data, "\n") {
			if s, ok := strings.CutPrefix(line, "Subject: "); ok {
				out = append(out, m.To+": "+strings.TrimSpace(s))
			}
		}
	}
	return out
}

func (r *rig) start(t *testing.T, target string, sources []string, estimate int) Deployment {
	t.Helper()
	d, err := r.svc.Start(context.Background(), "test", StartRequest{Target: target, Scope: Scope{Sources: sources}, EstimateSeconds: &estimate})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestAlarmInScopeIsHeldThenMailedWhenTheWindowEnds(t *testing.T) {
	r := newRig(t)
	r.history(t)
	d := r.start(t, "app", []string{"web-1"}, 900)
	r.run(t, time.Minute, map[string]float64{"web-1": 10})
	if alarms, _ := r.engine.Current(); len(alarms) != 1 || alarms[0].State != alarm.StateFiring {
		t.Fatalf("alarms = %+v, want load-high firing", alarms)
	}
	if got := r.subjects(); len(got) != 0 {
		t.Fatalf("emails during the window: %q", got)
	}
	if _, err := r.svc.Finish("test", d.ID, Succeeded, ""); err != nil {
		t.Fatal(err)
	}
	if got := r.subjects(); !slices.Equal(got, []string{"ops@example.com: [DevOpsWatchtower] firing after deployment app: 1 firing"}) {
		t.Fatalf("emails after done = %q", got)
	}
	if !strings.Contains(r.smtp.Messages()[0].Data, "load-high") {
		t.Errorf("body:\n%s", r.smtp.Messages()[0].Data)
	}
	// Released, it is an ordinary firing alarm again: no second email on the next evaluation.
	r.run(t, time.Minute, map[string]float64{"web-1": 10})
	if got := r.subjects(); len(got) != 1 {
		t.Errorf("emails after release = %q", got)
	}
}

// A mail server that is down as the window ends must not cost anyone the alarms it held.
func TestHeldAlarmsAreMailedLaterWhenMailIsDownAsTheWindowEnds(t *testing.T) {
	r := newRig(t)
	r.history(t)
	d := r.start(t, "app", []string{"web-1"}, 900)
	load := map[string]float64{"web-1": 10}
	r.run(t, time.Minute, load)
	r.smtp.Refuse(func(string) bool { return true })
	if _, err := r.svc.Finish("test", d.ID, Succeeded, ""); err != nil {
		t.Fatal(err)
	}
	r.smtp.Refuse(nil)
	r.run(t, 2*time.Minute, load)
	if got := r.subjects(); !slices.Equal(got, []string{"ops@example.com: [DevOpsWatchtower] web-1: 1 firing"}) {
		t.Errorf("emails 2 minutes after the window ended = %q", got)
	}
}

func TestAlarmResolvedDuringTheWindowSendsNothing(t *testing.T) {
	r := newRig(t)
	r.history(t)
	d := r.start(t, "app", []string{"web-1"}, 900)
	r.run(t, time.Minute, map[string]float64{"web-1": 10})
	r.run(t, time.Minute, nil)
	if alarms, _ := r.engine.Current(); len(alarms) != 0 {
		t.Fatalf("alarms = %+v, want none", alarms)
	}
	if _, err := r.svc.Finish("test", d.ID, Succeeded, ""); err != nil {
		t.Fatal(err)
	}
	if got := r.subjects(); len(got) != 0 {
		t.Errorf("emails = %q, want none", got)
	}
}

func TestAlarmOutOfScopeMailsDuringTheWindow(t *testing.T) {
	r := newRig(t)
	r.history(t)
	r.start(t, "app", []string{"web-1"}, 900)
	r.run(t, 30*time.Second, map[string]float64{"web-2": 10})
	if got := r.subjects(); !slices.Equal(got, []string{"ops@example.com: [DevOpsWatchtower] web-2: 1 firing"}) {
		t.Errorf("emails = %q", got)
	}
}

func TestExpirySendsTheOverrunNoticeAndReleasesHeldAlarms(t *testing.T) {
	r := newRig(t)
	r.history(t)
	d := r.start(t, "app", []string{"web-1"}, 120)
	r.run(t, time.Minute, map[string]float64{"web-1": 10})
	if got := r.subjects(); len(got) != 0 {
		t.Fatalf("emails during the window: %q", got)
	}
	r.run(t, time.Minute+10*time.Second, map[string]float64{"web-1": 10})
	got, err := r.svc.Get(d.ID)
	if err != nil || got.State != Expired {
		t.Fatalf("after the deadline: %+v, %v", got, err)
	}
	subjects := r.subjects()
	slices.Sort(subjects)
	want := []string{"ops@example.com: [DevOpsWatchtower] firing after deployment app: 1 firing", "ops@example.com: [DevOpsWatchtower] watchtower: 1 firing"}
	if !slices.Equal(subjects, want) {
		t.Fatalf("emails = %q", subjects)
	}
	var overrun string
	for _, m := range r.smtp.Messages() {
		if strings.Contains(m.Data, alarm.OverrunRule) {
			overrun = m.Data
		}
	}
	if !strings.Contains(overrun, "Unusual deployment: app ran past its estimate of 2 minutes and was not extended") {
		t.Errorf("overrun notice:\n%s", overrun)
	}
	// A done after expiry records the outcome; the deployment stays expired, and extending it is refused.
	if got, err := r.svc.Finish("test", d.ID, Succeeded, "late"); err != nil || got.State != Expired || got.Outcome == nil || *got.Outcome != Succeeded {
		t.Errorf("done after expiry: %+v, %v", got, err)
	}
	if _, err := r.svc.Finish("test", d.ID, Succeeded, ""); err != nil {
		t.Errorf("the same done again: %v", err)
	}
	if _, err := r.svc.Finish("test", d.ID, RolledBack, ""); !errors.Is(err, ErrState) {
		t.Errorf("another outcome: %v", err)
	}
	if _, err := r.svc.Extend("test", d.ID, 600, ""); !errors.Is(err, ErrState) {
		t.Errorf("extend after expiry: %v", err)
	}
	if n := len(r.subjects()); n != 2 {
		t.Errorf("%d emails after the late done, want still 2", n)
	}
}

func TestExtendPushesBackTheDeadline(t *testing.T) {
	r := newRig(t)
	r.history(t)
	d := r.start(t, "app", []string{"web-1"}, 120)
	e, err := r.svc.Extend("test", d.ID, 600, "migrations are slow")
	if err != nil || e.DeadlineMs != d.DeadlineMs+600_000 {
		t.Fatalf("extend: %+v, %v", e, err)
	}
	r.run(t, 5*time.Minute, nil)
	if got, _ := r.svc.Get(d.ID); got.State != Running {
		t.Fatalf("past the first deadline: %s, want running", got.State)
	}
	r.run(t, 8*time.Minute, nil)
	if got, _ := r.svc.Get(d.ID); got.State != Expired {
		t.Errorf("past the extended deadline: %s", got.State)
	}
	for _, s := range []int{59, 86401} {
		if _, err := r.svc.Extend("test", d.ID, s, ""); !errors.As(err, new(ErrInvalid)) {
			t.Errorf("extend by %d: %v", s, err)
		}
	}
}

func TestOneRunningDeploymentPerTarget(t *testing.T) {
	r := newRig(t)
	d := r.start(t, "app", []string{"web-1"}, 900)
	_, err := r.svc.Start(context.Background(), "test", StartRequest{Target: "app", Scope: Scope{Groups: []string{"servers"}}})
	var running ErrRunning
	if !errors.As(err, &running) || running.ID != d.ID {
		t.Fatalf("second start: %v", err)
	}
	if _, err := r.svc.Start(context.Background(), "test", StartRequest{Target: "other", Scope: Scope{Probes: []string{"api"}}}); err != nil {
		t.Errorf("another target: %v", err)
	}
	if done, err := r.svc.Finish("test", d.ID, RolledBack, ""); err != nil || done.State != Failed {
		t.Fatalf("rolled back: %+v, %v", done, err)
	}
	if again, err := r.svc.Finish("test", d.ID, RolledBack, ""); err != nil || again.State != Failed {
		t.Errorf("the same done twice: %+v, %v", again, err)
	}
	if _, err := r.svc.Start(context.Background(), "test", StartRequest{Target: "app", Scope: Scope{Sources: []string{"web-1"}}}); err != nil {
		t.Errorf("after the first ended: %v", err)
	}
}

func TestStartAndEndMailReachOnlyThoseWhoChoseThem(t *testing.T) {
	r := newRig(t)
	r.engine.Rules.Notify = append(r.engine.Rules.Notify, alarm.NotifyEntry{Email: "release@example.com", DeployStart: true})
	join := func(email string, role auth.Role, m *auth.Mail) {
		link, err := r.auth.Invite("test", email, role, false)
		if err != nil {
			t.Fatal(err)
		}
		p, err := r.auth.ConsumeLink(strings.SplitN(link, "token=", 2)[1])
		if err != nil {
			t.Fatal(err)
		}
		if m != nil {
			r.auth.SetMailChoices(p, *m)
		}
	}
	join("admin@example.com", auth.Admin, nil)
	join("starts@example.com", auth.Viewer, &auth.Mail{DeployStart: true})
	join("ends@example.com", auth.Viewer, &auth.Mail{DeployEnd: true})
	d, err := r.svc.Start(context.Background(), "test", StartRequest{Target: "app", Version: "v1.2.3", Scope: Scope{Sources: []string{"web-1"}}})
	if err != nil {
		t.Fatal(err)
	}
	got := r.subjects()
	slices.Sort(got)
	if !slices.Equal(got, []string{"release@example.com: [DevOpsWatchtower] deployment started: app", "starts@example.com: [DevOpsWatchtower] deployment started: app"}) {
		t.Fatalf("start emails = %q", got)
	}
	if !strings.Contains(r.smtp.Messages()[0].Data, "v1.2.3") || !strings.Contains(r.smtp.Messages()[0].Data, "15m0s") {
		t.Errorf("start body:\n%s", r.smtp.Messages()[0].Data)
	}
	r.now = r.now.Add(4 * time.Minute)
	if _, err := r.svc.Finish("test", d.ID, Succeeded, ""); err != nil {
		t.Fatal(err)
	}
	got = r.subjects()[2:]
	if !slices.Equal(got, []string{"ends@example.com: [DevOpsWatchtower] deployment done: app"}) {
		t.Fatalf("end emails = %q", got)
	}
	if body := r.smtp.Messages()[2].Data; !strings.Contains(body, "Took: 4m0s, against an estimate of 15m0s") || !strings.Contains(body, "Outcome: succeeded") {
		t.Errorf("end body:\n%s", body)
	}
}

func TestScopeCoversSourcesGroupsAndProbes(t *testing.T) {
	sc := Scope{Sources: []string{"web-1"}, Groups: []string{"servers"}, Probes: []string{"api"}}
	groups := map[string]string{"web-2": "servers", "db-1": "databases"}
	for source, want := range map[string]bool{"web-1": true, "web-2": true, "db-1": false, "watchtower/api": true, "watchtower/www": false, "watchtower": false} {
		if got := sc.Covers(source, groups); got != want {
			t.Errorf("%s: %v", source, got)
		}
	}
	// A deploy pipeline names an ECS service or cluster by its bare name; that covers its import source.
	sc = Scope{Sources: []string{"api", "ecs-service:worker"}}
	for source, want := range map[string]bool{"api": true, "ecs-service:api": true, "ecs:api": true, "ecs-service:worker": true,
		"worker": false, "ecs-service:web": false} {
		if got := sc.Covers(source, nil); got != want {
			t.Errorf("%s: %v", source, got)
		}
	}
}

func TestStartChecksItsRequest(t *testing.T) {
	r := newRig(t)
	n := func(v int) *int { return &v }
	for name, req := range map[string]StartRequest{
		"no target":        {Scope: Scope{Sources: []string{"a"}}},
		"long target":      {Target: strings.Repeat("a", 101), Scope: Scope{Sources: []string{"a"}}},
		"upper case":       {Target: "App", Scope: Scope{Sources: []string{"a"}}},
		"empty scope":      {Target: "app"},
		"short estimate":   {Target: "app", Scope: Scope{Sources: []string{"a"}}, EstimateSeconds: n(59)},
		"long estimate":    {Target: "app", Scope: Scope{Sources: []string{"a"}}, EstimateSeconds: n(86401)},
		"long description": {Target: "app", Scope: Scope{Sources: []string{"a"}}, Description: strings.Repeat("d", 501)},
		"long version":     {Target: "app", Scope: Scope{Sources: []string{"a"}}, Version: strings.Repeat("v", 201)},
		"long caller":      {Target: "app", Scope: Scope{Sources: []string{"a"}}, Caller: strings.Repeat("c", 101)},
		"bad scope entry":  {Target: "app", Scope: Scope{Groups: []string{"Not OK"}}},
		"unknown prefix":   {Target: "app", Scope: Scope{Sources: []string{"k8s:api"}}},
		"prefixed group":   {Target: "app", Scope: Scope{Groups: []string{"ecs:servers"}}},
	} {
		if _, err := r.svc.Start(context.Background(), "test", req); !errors.As(err, new(ErrInvalid)) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := r.svc.Start(context.Background(), "test", StartRequest{Target: strings.Repeat("a", 100), Scope: Scope{Sources: []string{"a", "ecs-service:api", "ecs:computers"}}, EstimateSeconds: n(60)}); err != nil {
		t.Errorf("at the limits: %v", err)
	}
}
