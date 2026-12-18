package alarm

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/mail"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/mail/mailtest"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
)

// fakeStore holds hand-made series: each has labels and a function giving its value at a time, sampled
// every 10 s over the queried range. Sources' last push times are set directly.
type fakeStore struct {
	mu      sync.Mutex
	series  map[string]fakeSeries
	sources map[string]time.Time
}

type fakeSeries struct {
	labels labels.Labels
	value  func(time.Time) (float64, bool)
}

func (f *fakeStore) set(metric string, value func(time.Time) (float64, bool), kv ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := labels.FromStrings(append([]string{store.NameLabel, metric}, kv...)...)
	f.series[l.String()] = fakeSeries{l, value}
}

func (f *fakeStore) Query(_ context.Context, mint, maxt int64, ms ...*labels.Matcher) ([]store.Series, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.Series
	for _, s := range f.series {
		ok := true
		for _, m := range ms {
			if !m.Matches(s.labels.Get(m.Name)) {
				ok = false
			}
		}
		if !ok {
			continue
		}
		var pts []store.Point
		for t := mint - mint%10000; t <= maxt; t += 10000 {
			if t < mint {
				continue
			}
			if v, ok := s.value(time.UnixMilli(t)); ok {
				pts = append(pts, store.Point{T: t, V: v})
			}
		}
		out = append(out, store.Series{Labels: s.labels, Points: pts})
	}
	return out, nil
}

func (f *fakeStore) Sources() []store.Source {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.Source
	for name, t := range f.sources {
		out = append(out, store.Source{Name: name, LastPush: t.UnixMilli()})
	}
	return out
}

type rig struct {
	e     *Engine
	st    *fakeStore
	smtp  *mailtest.Server
	now   time.Time
	db    string
	audit []string
	auth  *auth.Service
}

var t0 = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

func newRig(t *testing.T, rulesYAML string) *rig {
	t.Helper()
	rules, err := ParseRules([]byte(rulesYAML))
	if err != nil {
		t.Fatal(err)
	}
	smtp, err := mailtest.Start("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { smtp.Close() })
	r := &rig{st: &fakeStore{series: map[string]fakeSeries{}, sources: map[string]time.Time{}}, smtp: smtp, now: t0,
		db: filepath.Join(t.TempDir(), "auth.db")}
	r.e = r.engine(t, rules)
	return r
}

func (r *rig) engine(t *testing.T, rules *Rules) *Engine {
	t.Helper()
	db, err := auth.OpenDB(r.db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	r.auth = &auth.Service{DB: db, BaseURL: "https://wt.example", Mail: mail.SMTP{Addr: r.smtp.Addr(), From: "wt@localhost"}}
	e := &Engine{DB: db, Store: r.st, Rules: rules, Mail: mail.SMTP{Addr: r.smtp.Addr(), From: "wt@localhost"}, People: r.auth.EveryonesMail,
		Groups: func() (map[string]string, error) {
			return map[string]string{"web-1": "servers", "check-1": "checks"}, nil
		},
		Audit: func(actor, action, detail string) { r.audit = append(r.audit, action+" "+detail) },
		Now:   func() time.Time { return r.now }, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if err := e.Init(); err != nil {
		t.Fatal(err)
	}
	return e
}

// step moves the clock and evaluates once.
func (r *rig) step(t *testing.T, d time.Duration) {
	t.Helper()
	r.now = r.now.Add(d)
	if err := r.e.Evaluate(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) state(rule string) string {
	alarms, _ := r.e.Current()
	for _, a := range alarms {
		if a.Rule == rule {
			return a.State
		}
	}
	return StateOK
}

func (r *rig) subjects() []string {
	var out []string
	for _, m := range r.smtp.Messages() {
		for _, line := range strings.Split(m.Data, "\n") {
			if s, ok := strings.CutPrefix(line, "Subject: "); ok {
				out = append(out, strings.TrimSpace(s))
			}
		}
	}
	return out
}

const header = "notify: [ops@example.com]\nrules:\n"

func TestThresholdGoesPendingThenFiringThenResolves(t *testing.T) {
	r := newRig(t, header+`
  - {name: mem-low, kind: threshold, metric: host.mem.available_bytes, divide_by: host.mem.total_bytes, aggregate: avg, window: 5m, op: "<", value: 0.15, for: 15m}
`)
	available := 500.0
	r.st.set("host.mem.available_bytes", func(time.Time) (float64, bool) { return available, true }, "source", "web-1")
	r.st.set("host.mem.total_bytes", func(time.Time) (float64, bool) { return 1000, true }, "source", "web-1")
	r.step(t, 0)
	if s := r.state("mem-low"); s != StateOK {
		t.Fatalf("half free: %s", s)
	}
	available = 100
	r.step(t, 15*time.Second)
	if s := r.state("mem-low"); s != StatePending {
		t.Fatalf("10%% free: %s, want pending", s)
	}
	r.step(t, 10*time.Minute)
	if s := r.state("mem-low"); s != StatePending || len(r.subjects()) != 0 {
		t.Fatalf("after 10 minutes: %s, %d emails", s, len(r.subjects()))
	}
	r.step(t, 6*time.Minute)
	if s := r.state("mem-low"); s != StateFiring {
		t.Fatalf("after 16 minutes: %s, want firing", s)
	}
	if got := r.subjects(); len(got) != 1 || got[0] != "[DevOpsWatchtower] web-1: 1 firing" {
		t.Fatalf("emails = %q", got)
	}
	r.step(t, 15*time.Second)
	if len(r.subjects()) != 1 {
		t.Fatal("emailed again on the next evaluation")
	}
	available = 600
	r.step(t, 15*time.Second)
	if s := r.state("mem-low"); s != StateOK {
		t.Fatalf("after recovery: %s", s)
	}
	if got := r.subjects(); len(got) != 2 || got[1] != "[DevOpsWatchtower] web-1: 1 resolved" {
		t.Fatalf("emails = %q", got)
	}
	history, _ := r.e.History(10)
	if len(history) != 3 || history[0].State != StateResolved || history[1].State != StateFiring || history[2].State != StatePending {
		t.Errorf("history = %+v", history)
	}
}

func TestEachKindFiresAndResolves(t *testing.T) {
	r := newRig(t, header+`
  - {name: restarts, kind: increase, metric: container.restarts, window: 10m, op: ">", value: 0}
  - {name: server-silent, kind: absence, groups: [servers], after: 5m}
  - {name: backup-old, kind: age, metric: agents.backup.last_success_seconds, older_than: 30h}
  - {name: api-down, kind: probe, probe: api, failures: 3}
`)
	restartAt := t0.Add(24 * time.Hour)
	r.st.set("container.restarts", func(at time.Time) (float64, bool) {
		if at.Before(restartAt) {
			return 2, true
		}
		return 3, true
	}, "source", "web-1", "container", "api")
	backup := t0.Add(-time.Hour)
	r.st.set("agents.backup.last_success_seconds", func(time.Time) (float64, bool) { return float64(backup.Unix()), true }, "source", "agents-api")
	probeUp := map[int64]float64{}
	r.st.set("probe.up", func(at time.Time) (float64, bool) {
		v, ok := probeUp[at.Unix()/30*30]
		return v, ok
	}, "source", ProbeSource, "probe", "api")
	r.st.sources["web-1"] = t0
	r.st.sources["check-1"] = t0.Add(-time.Hour) // a check host: not watched by a rule for servers
	for i := range 10 {
		probeUp[t0.Add(time.Duration(i-10)*30*time.Second).Unix()] = 1
	}
	r.step(t, 0)
	for _, rule := range []string{"restarts", "server-silent", "backup-old", "api-down"} {
		if s := r.state(rule); s != StateOK {
			t.Fatalf("%s before anything happened: %s", rule, s)
		}
	}

	// Each condition goes bad.
	r.now = r.now.Add(6 * time.Minute)
	restartAt = r.now.Add(-time.Minute)
	backup = r.now.Add(-31 * time.Hour)
	for i := range 3 {
		probeUp[r.now.Add(time.Duration(i-2)*30*time.Second).Unix()/30*30] = 0
	}
	r.step(t, 0)
	for _, rule := range []string{"restarts", "server-silent", "backup-old", "api-down"} {
		if s := r.state(rule); s != StateFiring {
			t.Errorf("%s: %s, want firing", rule, s)
		}
	}

	// And recovers.
	r.st.sources["web-1"] = r.now.Add(11 * time.Minute)
	backup = r.now
	for i := range 3 {
		probeUp[r.now.Add(time.Duration(10+i)*30*time.Second).Unix()/30*30] = 1
	}
	r.step(t, 11*time.Minute) // the restart is now outside the 10 minute window
	for _, rule := range []string{"restarts", "server-silent", "backup-old", "api-down"} {
		if s := r.state(rule); s != StateOK {
			t.Errorf("%s after recovery: %s", rule, s)
		}
	}
	resolved := 0
	for _, s := range r.subjects() {
		resolved += strings.Count(s, "resolved")
	}
	if resolved < 3 {
		t.Errorf("emails = %q", r.subjects())
	}
}

func TestFiringRepeatsEveryFourHours(t *testing.T) {
	r := newRig(t, header+"  - {name: hot, kind: threshold, metric: m, window: 1m, op: \">\", value: 1}\n")
	r.st.set("m", func(time.Time) (float64, bool) { return 5, true }, "source", "a")
	r.step(t, 0)
	r.step(t, 3*time.Hour)
	if len(r.subjects()) != 1 {
		t.Fatalf("after 3 hours: %q", r.subjects())
	}
	r.step(t, time.Hour+time.Second)
	if got := r.subjects(); len(got) != 2 || got[1] != "[DevOpsWatchtower] a: 1 still firing" {
		t.Fatalf("after 4 hours: %q", got)
	}
}

func TestADeadHostSendsOneEmail(t *testing.T) {
	r := newRig(t, header+`
  - {name: server-silent, kind: absence, after: 5m}
  - {name: cpu-high, kind: threshold, metric: cpu, window: 10m, op: ">", value: 90}
  - {name: disk-full, kind: threshold, metric: disk, window: 10m, op: ">", value: 0.9}
`)
	// The host's last numbers were bad, then it went silent; its old samples are still in the window.
	r.st.set("cpu", func(at time.Time) (float64, bool) { return 99, at.Before(t0) }, "source", "web-1")
	r.st.set("disk", func(at time.Time) (float64, bool) { return 0.95, at.Before(t0) }, "source", "web-1")
	r.st.sources["web-1"] = t0
	r.step(t, 6*time.Minute)
	got := r.subjects()
	if len(got) != 1 || got[0] != "[DevOpsWatchtower] web-1: 1 firing" {
		t.Fatalf("emails = %q, want one for the silent host", got)
	}
	if !strings.Contains(r.smtp.Messages()[0].Data, "server-silent") || strings.Contains(r.smtp.Messages()[0].Data, "cpu-high") {
		t.Errorf("email body:\n%s", r.smtp.Messages()[0].Data)
	}
	if r.state("cpu-high") != StateFiring {
		t.Error("the other alarms should still be recorded as firing")
	}
}

func TestSilenceStopsEmailAndIsAudited(t *testing.T) {
	r := newRig(t, header+"  - {name: hot, kind: threshold, metric: m, window: 1m, op: \">\", value: 1}\n")
	hot := true
	r.st.set("m", func(time.Time) (float64, bool) {
		if hot {
			return 5, true
		}
		return 0, true
	}, "source", "a")
	if _, err := r.e.Silence("admin@example.com", "hot", "a", t0.Add(time.Hour), "planned work"); err != nil {
		t.Fatal(err)
	}
	r.step(t, 0)
	if r.state("hot") != StateFiring || len(r.subjects()) != 0 {
		t.Fatalf("silenced: %s, %q", r.state("hot"), r.subjects())
	}
	if alarms, _ := r.e.Current(); len(alarms) != 1 || !alarms[0].Silenced {
		t.Errorf("current alarms under a silence = %+v, want one marked silenced", alarms)
	}
	if len(r.audit) != 1 || !strings.Contains(r.audit[0], "planned work") {
		t.Errorf("audit = %q", r.audit)
	}
	silences, _ := r.e.Silences()
	if len(silences) != 1 {
		t.Fatalf("silences = %+v", silences)
	}
	if err := r.e.EndSilence("admin@example.com", silences[0].ID); err != nil {
		t.Fatal(err)
	}
	if alarms, _ := r.e.Current(); len(alarms) != 1 || alarms[0].Silenced {
		t.Errorf("current alarms after the silence ended = %+v, want one not silenced", alarms)
	}
	hot = false
	r.step(t, time.Minute)
	if got := r.subjects(); len(got) != 1 || !strings.Contains(got[0], "resolved") {
		t.Errorf("after the silence ended: %q", got)
	}
}

// Groups scope every kind that watches sources: check hosts whose containers are killed on purpose stay
// out of a restart rule for servers, and out of a threshold and an age rule the same way.
func TestGroupsScopeMetricRules(t *testing.T) {
	r := newRig(t, header+`
  - {name: restarts, kind: increase, groups: [servers], metric: container.restarts, window: 10m, op: ">", value: 2}
  - {name: hot, kind: threshold, groups: [servers], metric: m, window: 1m, op: ">", value: 1}
  - {name: old, kind: age, groups: [servers], metric: last_success, older_than: 1h}
`)
	restarts := map[string]float64{}
	for _, src := range []string{"web-1", "check-1"} {
		r.st.set("container.restarts", func(time.Time) (float64, bool) { restarts[src]++; return restarts[src], true }, "source", src, "container", "box")
		r.st.set("m", func(time.Time) (float64, bool) { return 5, true }, "source", src)
		r.st.set("last_success", func(time.Time) (float64, bool) { return float64(t0.Add(-2 * time.Hour).Unix()), true }, "source", src)
	}
	r.step(t, 0)
	alarms, _ := r.e.Current()
	firing := map[string]bool{}
	for _, a := range alarms {
		if a.State == StateFiring {
			firing[a.Rule+"/"+a.Source] = true
		}
	}
	for _, rule := range []string{"restarts", "hot", "old"} {
		if !firing[rule+"/web-1"] {
			t.Errorf("%s on web-1 (servers) is not firing: %+v", rule, alarms)
		}
		if firing[rule+"/check-1"] {
			t.Errorf("%s fired on check-1, outside its groups", rule)
		}
	}
	if _, err := ParseRules([]byte("rules:\n  - {name: a, kind: probe, probe: p, groups: [servers]}\n")); err == nil {
		t.Error("a probe rule with groups was accepted")
	}
}

// exclude_groups watches every source but those in the groups, so a source in a new group, or in none, is
// covered without a change to the rule.
func TestExcludeGroupsWatchesEverythingElse(t *testing.T) {
	r := newRig(t, header+`
  - {name: restarts, kind: increase, exclude_groups: [checks], metric: container.restarts, window: 10m, op: ">", value: 2}
  - {name: hot, kind: threshold, exclude_groups: [checks], metric: m, window: 1m, op: ">", value: 1}
  - {name: old, kind: age, exclude_groups: [checks], metric: last_success, older_than: 1h}
  - {name: silent, kind: absence, exclude_groups: [checks], after: 5m}
`)
	// web-1 is in servers, check-1 in checks, and new-1 in no group.
	for _, src := range []string{"web-1", "check-1", "new-1"} {
		r.st.set("container.restarts", func(at time.Time) (float64, bool) { return float64(at.Unix() / 10), true }, "source", src)
		r.st.set("m", func(time.Time) (float64, bool) { return 5, true }, "source", src)
		r.st.set("last_success", func(time.Time) (float64, bool) { return float64(t0.Add(-2 * time.Hour).Unix()), true }, "source", src)
		r.st.sources[src] = t0.Add(-time.Hour)
	}
	r.step(t, 0)
	alarms, err := r.e.Current()
	if err != nil {
		t.Fatal(err)
	}
	firing := map[string]bool{}
	for _, a := range alarms {
		if a.State == StateFiring {
			firing[a.Rule+"/"+a.Source] = true
		}
	}
	for _, rule := range []string{"restarts", "hot", "old", "silent"} {
		for src, want := range map[string]bool{"web-1": true, "new-1": true, "check-1": false} {
			if firing[rule+"/"+src] != want {
				t.Errorf("%s on %s firing = %v, want %v", rule, src, !want, want)
			}
		}
	}
}

// Whoever can push as a server chooses its name, so an email's subject keeps the source alone and its body
// shows the name with the source beside it, under what is firing.
func TestEmailShowsAReportedNameInTheBodyOnly(t *testing.T) {
	r := newRig(t, header+"  - {name: hot, kind: threshold, metric: m, window: 1m, op: \">\", value: 1}\n")
	r.e.ReportedName = func(source string) string { return map[string]string{"check-1": "Check Bertha"}[source] }
	r.st.set("m", func(time.Time) (float64, bool) { return 5, true }, "source", "check-1")
	r.st.set("m", func(time.Time) (float64, bool) { return 5, true }, "source", "web-1")
	r.step(t, 0)
	if got := strings.Join(r.subjects(), "|"); got != "[DevOpsWatchtower] check-1: 1 firing|[DevOpsWatchtower] web-1: 1 firing" {
		t.Fatalf("subjects = %s", got)
	}
	msgs := r.smtp.Messages()
	if d := msgs[0].Data; strings.Count(d, "Name reported by the server: Check Bertha (check-1)") != 1 || strings.Index(d, "FIRING") > strings.Index(d, "Name reported") {
		t.Errorf("check-1's email:\n%s", d)
	}
	if strings.Contains(msgs[1].Data, "Name reported") {
		t.Errorf("web-1 reports no name:\n%s", msgs[1].Data)
	}
	if got := r.e.reportedNames("web-1", "check-1", "check-1"); got != "\nName reported by the server: Check Bertha (check-1)\n" {
		t.Errorf("a deployment's held alarms would say %q", got)
	}
}

func TestStateSurvivesARestart(t *testing.T) {
	r := newRig(t, header+"  - {name: hot, kind: threshold, metric: m, window: 1m, op: \">\", value: 1}\n")
	r.st.set("m", func(time.Time) (float64, bool) { return 5, true }, "source", "a")
	r.step(t, 0)
	rules := r.e.Rules
	r.e = r.engine(t, rules)
	r.step(t, time.Minute)
	if len(r.subjects()) != 1 {
		t.Errorf("a restarted collector emailed again: %q", r.subjects())
	}
}

func TestRulesAreChecked(t *testing.T) {
	for name, y := range map[string]string{
		"unknown kind":             "rules:\n  - {name: a, kind: maybe}\n",
		"no window":                "rules:\n  - {name: a, kind: threshold, metric: m, op: \">\", value: 1}\n",
		"bad op":                   "rules:\n  - {name: a, kind: threshold, metric: m, window: 1m, op: \"=\", value: 1}\n",
		"duplicate name":           "rules:\n  - {name: a, kind: absence, after: 1m}\n  - {name: a, kind: absence, after: 1m}\n",
		"unknown field":            "rules:\n  - {name: a, kind: absence, after: 1m, afterr: 2m}\n",
		"groups both ways":         "rules:\n  - {name: a, kind: absence, after: 1m, groups: [x], exclude_groups: [y]}\n",
		"excluded groups on probe": "rules:\n  - {name: a, kind: probe, probe: p, exclude_groups: [x]}\n",
		"bad duration":             "rules:\n  - {name: a, kind: absence, after: soon}\n",
	} {
		if _, err := ParseRules([]byte(y)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRiseCountsAFallAsARestart(t *testing.T) {
	pts := []store.Point{{T: 1, V: 5}, {T: 2, V: 6}, {T: 3, V: 0}, {T: 4, V: 2}}
	if got := rise(pts); got != 3 {
		t.Errorf("rise = %v, want 3 (1, then a restart to 0, then 2)", got)
	}
}

func TestProbeNeedsEveryRecentRunToFail(t *testing.T) {
	r := newRig(t, header+"  - {name: api-down, kind: probe, probe: api, failures: 3}\n")
	results := map[int64]float64{}
	// A probe runs every 30 s, so the series has a sample every 30 s.
	r.st.set("probe.up", func(at time.Time) (float64, bool) {
		v, ok := results[at.Unix()]
		return v, ok && at.Unix()%30 == 0
	}, "source", ProbeSource, "probe", "api")
	at := func(i int) int64 { return t0.Add(time.Duration(i)*30*time.Second).Unix() / 30 * 30 }
	for i := range 8 {
		results[at(i)] = 1
	}
	results[at(7)] = 0
	r.now = t0.Add(4 * time.Minute)
	r.step(t, 0)
	if s := r.state("api-down"); s != StateOK {
		t.Fatalf("one failure: %s", s)
	}
	results[at(8)], results[at(9)] = 0, 0
	r.step(t, time.Minute)
	if s := r.state("api-down"); s != StateFiring {
		t.Fatalf("three failures: %s", s)
	}
}
