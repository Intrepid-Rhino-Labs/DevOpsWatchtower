package deploy

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/alarm"
)

// recorded reads deployment id as the API answers it, and says each alarm in it, with its times counted
// from the start.
func (r *rig) recorded(t *testing.T, id string) []string {
	t.Helper()
	d, err := r.svc.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		StartedMs int64 `json:"started_ms"`
		Alarms    []struct {
			Rule, Source string
			Times        int
			FiredMs      int64  `json:"fired_ms"`
			ClearedMs    *int64 `json:"cleared_ms"`
		}
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, a := range got.Alarms {
		cleared := "still firing"
		if a.ClearedMs != nil {
			cleared = fmt.Sprintf("cleared %ds", (*a.ClearedMs-got.StartedMs)/1000)
		}
		out = append(out, fmt.Sprintf("%s on %s: %d times, fired %ds, %s", a.Rule, a.Source, a.Times, (a.FiredMs-got.StartedMs)/1000, cleared))
	}
	return out
}

func (r *rig) wantRecorded(t *testing.T, when, id string, want ...string) {
	t.Helper()
	if got := r.recorded(t, id); !slices.Equal(got, want) {
		t.Errorf("%s, the deployment's alarms are %q, want %q", when, got, want)
	}
}

func (r *rig) finish(t *testing.T, id string) {
	t.Helper()
	if _, err := r.svc.Finish("test", id, Succeeded, ""); err != nil {
		t.Fatal(err)
	}
}

func TestADeploymentRecordsTheAlarmsThatFiredDuringIt(t *testing.T) {
	r := newRig(t)
	r.history(t)
	// web-2 is firing before the window opens, so it is not the deployment's.
	r.run(t, 20*time.Second, map[string]float64{"web-2": 10})
	d := r.start(t, "app", []string{"web-1", "web-2"}, 900)
	r.wantRecorded(t, "at its start", d.ID)
	r.run(t, time.Minute, map[string]float64{"web-1": 10})
	r.wantRecorded(t, "while one fires", d.ID, "load-high on web-1: 1 times, fired 10s, still firing")
	r.run(t, time.Minute, nil)
	r.wantRecorded(t, "once it cleared", d.ID, "load-high on web-1: 1 times, fired 10s, cleared 70s")
	r.run(t, time.Minute, map[string]float64{"web-1": 10})
	r.run(t, time.Minute, nil)
	r.wantRecorded(t, "once it fired and cleared again", d.ID, "load-high on web-1: 2 times, fired 10s, cleared 190s")
	r.finish(t, d.ID)
	r.run(t, time.Minute, map[string]float64{"web-1": 10})
	r.wantRecorded(t, "after it ended", d.ID, "load-high on web-1: 2 times, fired 10s, cleared 190s")
}

func TestADeploymentRecordsOnlyItsOwnScopeAndWindow(t *testing.T) {
	r := newRig(t)
	r.history(t)
	other := r.start(t, "other", []string{"web-2"}, 900)
	d := r.start(t, "app", []string{"web-1"}, 900)
	r.run(t, time.Minute, map[string]float64{"web-1": 10})
	r.finish(t, d.ID)
	// It clears after the window: as the window ended, it was firing.
	r.run(t, 5*time.Minute, nil)
	r.wantRecorded(t, "after it ended", d.ID, "load-high on web-1: 1 times, fired 10s, still firing")
	r.wantRecorded(t, "with nothing fired in its scope", other.ID)
	next := r.start(t, "app", []string{"web-1"}, 900)
	r.wantRecorded(t, "after an earlier window's alarm", next.ID)
}

// The people who get a deployment's end hear of alarms that came and went during it. Those who get alarms
// only still get nothing for them.
func TestTheEndNoticeSaysWhichAlarmsFired(t *testing.T) {
	r := newRig(t)
	r.engine.Rules.Notify = append(r.engine.Rules.Notify, alarm.NotifyEntry{Email: "release@example.com", DeployEnd: true})
	r.history(t)
	d := r.start(t, "app", []string{"web-1", "web-2"}, 900)
	r.run(t, time.Minute, map[string]float64{"web-1": 10})
	r.run(t, time.Minute, map[string]float64{"web-2": 10})
	r.finish(t, d.ID)
	var end string
	for _, m := range r.smtp.Messages() {
		if m.To == "release@example.com" {
			end += m.Data
		}
	}
	for _, want := range []string{
		"Alarms that fired: 2",
		`load-high  {source="web-1"}  fired 10:00:10 UTC, cleared 10:01:10 UTC`,
		`load-high  {source="web-2"}  fired 10:01:10 UTC, still firing at the end`,
	} {
		if !strings.Contains(end, want) {
			t.Errorf("the end notice does not say %q:\n%s", want, end)
		}
	}
	if got, want := r.subjects(), []string{
		"ops@example.com: [DevOpsWatchtower] firing after deployment app: 1 firing",
		"release@example.com: [DevOpsWatchtower] deployment done: app",
	}; !slices.Equal(got, want) {
		t.Errorf("emails = %q, want %q", got, want)
	}
}
