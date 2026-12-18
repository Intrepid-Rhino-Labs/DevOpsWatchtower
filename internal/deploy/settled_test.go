package deploy

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
)

func TestSettledFollowsTheBaselineBands(t *testing.T) {
	r := newRig(t)
	r.history(t)
	d := r.start(t, "app", []string{"web-1"}, 900)
	if got, _ := r.svc.Get(d.ID); len(got.baseline) != 2 {
		t.Fatalf("baseline = %+v, want CPU and memory bands for web-1", got.baseline)
	}
	settled := func() SettledAnswer {
		t.Helper()
		a, err := r.svc.Settled(context.Background(), d.ID)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	// The deploy drives CPU out of its band and the load alarm fires.
	r.run(t, time.Minute, map[string]float64{"web-1/cpu": 0.9, "web-1": 10})
	a := settled()
	if a.Settled || a.NormalForSeconds != 0 || a.State != Running || a.SettleWindowSeconds != 120 || a.DeadlineMs != d.DeadlineMs {
		t.Fatalf("while busy: %+v", a)
	}
	joined := strings.Join(a.Reasons, "\n")
	if !strings.Contains(joined, "CPU busy % on web-1 is 9") || !strings.Contains(joined, "outside its normal") || !strings.Contains(joined, "alarm load-high is firing on web-1") {
		t.Fatalf("reasons = %q", a.Reasons)
	}
	// Back inside the band, but not yet for the whole settle window.
	r.run(t, time.Minute, nil)
	if a := settled(); a.Settled || a.NormalForSeconds < 45 || a.NormalForSeconds > 60 || len(a.Reasons) != 1 || !strings.Contains(a.Reasons[0], "settle window") {
		t.Fatalf("a minute normal: %+v", a)
	}
	r.run(t, 80*time.Second, nil)
	a = settled()
	if !a.Settled || a.NormalForSeconds < 120 || len(a.Reasons) != 0 {
		t.Fatalf("past the settle window: %+v", a)
	}
	got, _ := r.svc.Get(d.ID)
	if got.SettledMs == nil || got.TimeToNormalSeconds == nil || *got.TimeToNormalSeconds < 60 || *got.TimeToNormalSeconds > 71 {
		t.Errorf("recorded: settled %v, time to normal %v", got.SettledMs, got.TimeToNormalSeconds)
	}
}

func TestSettledWaitsForMissingHostData(t *testing.T) {
	r := newRig(t)
	r.history(t)
	d := r.start(t, "app", []string{"web-1"}, 900)
	// The host restarts and sends nothing for three minutes.
	r.now = r.now.Add(3 * time.Minute)
	a, err := r.svc.Settled(context.Background(), d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if a.Settled || !strings.Contains(strings.Join(a.Reasons, "\n"), "no recent data for CPU busy % on web-1") {
		t.Errorf("with no data: %+v", a)
	}
}

// finished adds a finished deployment of target that took took and reached normal after normal.
func (r *rig) finished(t *testing.T, target string, took, normal time.Duration) {
	t.Helper()
	started := r.now.Add(-time.Hour)
	_, err := r.svc.DB.Exec(`INSERT INTO deployments (id, target, scope, state, estimate_seconds, settle_window_seconds, started, deadline,
		ended, normal_since, settled, outcome, created_by) VALUES (?, ?, '{}', 'done', 900, 120, ?, ?, ?, ?, ?, 'succeeded', 'test')`,
		newID(), target, started.UnixMilli(), started.Add(15*time.Minute).UnixMilli(), started.Add(took).UnixMilli(),
		started.Add(normal).UnixMilli(), started.Add(normal+2*time.Minute).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
}

func TestLearnedEstimateAndSettleWindow(t *testing.T) {
	r := newRig(t)
	for i, took := range []int{200, 300, 400, 500} {
		r.finished(t, "app", time.Duration(took)*time.Second, time.Duration(30+10*i)*time.Second)
	}
	if l, err := r.svc.Learn("app"); err != nil || l != (Learned{EstimateSeconds: 900, SettleWindowSeconds: 120, History: 4}) {
		t.Fatalf("with 4 finished: %+v, %v", l, err)
	}
	r.finished(t, "app", 1000*time.Second, 400*time.Second)
	// p90 of 200, 300, 400, 500, 1000 s is 1000 s, times 1.2; p90 of the times to normal is 400 s, times 2.
	if l, err := r.svc.Learn("app"); err != nil || l != (Learned{EstimateSeconds: 1200, SettleWindowSeconds: 800, History: 5}) {
		t.Fatalf("with 5 finished: %+v, %v", l, err)
	}
	d, err := r.svc.Start(context.Background(), "test", StartRequest{Target: "app", Scope: Scope{Sources: []string{"web-1"}}})
	if err != nil {
		t.Fatal(err)
	}
	if d.EstimateSeconds != 1200 || d.SettleWindowSeconds != 800 || d.DeadlineMs != r.now.Add(1200*time.Second).UnixMilli() {
		t.Errorf("start without an estimate: %+v", d)
	}
	// Learning keeps to its bounds: 3 to 60 minutes, and 2 to 15 minutes.
	for i := range 5 {
		r.finished(t, "quick", 10*time.Second, time.Duration(i)*time.Second)
		r.finished(t, "slow", 5*time.Hour, 2*time.Hour)
	}
	for target, want := range map[string]Learned{"quick": {180, 120, 5}, "slow": {3600, 900, 5}} {
		if l, _ := r.svc.Learn(target); l != want {
			t.Errorf("%s: %+v, want %+v", target, l, want)
		}
	}
}

func TestBandWidensP5ToP95(t *testing.T) {
	var pts []struct{ v float64 }
	for i := range 101 {
		pts = append(pts, struct{ v float64 }{float64(i)})
	}
	b, ok := newBand(SignalCPU, toPoints(pts))
	// p5 5, p95 95, width 90: a quarter is 22.5, plus the CPU floor of 5.
	if !ok || b.P5 != 5 || b.P95 != 95 || b.Lo != 5-27.5 || b.Hi != 95+27.5 {
		t.Errorf("band = %+v", b)
	}
	if _, ok := newBand(SignalCPU, toPoints(pts[:5])); ok {
		t.Error("a band from 5 samples")
	}
	if b, _ := newBand(SignalGauge, toPoints([]struct{ v float64 }{{1000}, {1000}, {1000}, {1000}, {1000}, {1000}})); b.Lo != 950 || b.Hi != 1050 {
		t.Errorf("a flat gauge of 1000: %+v, want 5%% either side", b)
	}
}

func toPoints(vs []struct{ v float64 }) []storePoint {
	out := make([]storePoint, len(vs))
	for i, v := range vs {
		out[i] = storePoint{T: int64(i) * 1000, V: v.v}
	}
	return out
}

type storePoint = store.Point
