package alarm

import (
	"strings"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
)

func TestGoodbyeRetiresTheSourceAndClearsItsAbsenceAlarmSilently(t *testing.T) {
	r := newRig(t, header+"  - {name: server-silent, kind: absence, after: 5m}\n")
	retired := map[string]store.Retirement{}
	r.e.Retired = func() map[string]store.Retirement { return retired }
	r.st.sources["web-1"] = t0
	r.st.sources["web-2"] = t0
	// web-1 stops on purpose and says goodbye; web-2 vanishes without one.
	retired["web-1"] = store.Retirement{Source: "web-1", At: t0.UnixMilli(), Reason: "shutdown"}
	r.step(t, 6*time.Minute)
	alarms, _ := r.e.Current()
	if len(alarms) != 1 || alarms[0].Source != "web-2" || alarms[0].State != StateFiring {
		t.Fatalf("alarms = %+v, want web-2 firing only", alarms)
	}
	if got := r.subjects(); len(got) != 1 || got[0] != "[DevOpsWatchtower] web-2: 1 firing" {
		t.Fatalf("emails = %q", got)
	}
	// web-2's goodbye arrives late, as from a host that was already gone: its alarm ends with no email.
	retired["web-2"] = store.Retirement{Source: "web-2", At: r.now.UnixMilli(), Reason: "spot-interruption"}
	r.step(t, 15*time.Second)
	if alarms, _ := r.e.Current(); len(alarms) != 0 {
		t.Errorf("alarms after goodbye = %+v", alarms)
	}
	if got := r.subjects(); len(got) != 1 {
		t.Errorf("emails after goodbye = %q, want no resolve", got)
	}
	history, _ := r.e.History(1)
	if len(history) != 1 || history[0].State != "retired" || !strings.Contains(history[0].Key, "web-2") {
		t.Errorf("history = %+v", history)
	}
	// Back from retirement, a silence alarms again.
	delete(retired, "web-1")
	r.step(t, 15*time.Second)
	if s := r.state("server-silent"); s != StateFiring {
		t.Errorf("returned and silent source: %s", s)
	}
}

func TestAbsenceRulesPassByIgnoredSources(t *testing.T) {
	r := newRig(t, header+"  - {name: server-silent, kind: absence, after: 5m}\n")
	r.e.Ignore = func(src store.Source) bool { return src.Name == "old-name" }
	r.st.sources["web-1"] = t0
	r.st.sources["old-name"] = t0
	r.step(t, 6*time.Minute)
	alarms, _ := r.e.Current()
	if len(alarms) != 1 || alarms[0].Source != "web-1" {
		t.Fatalf("alarms = %+v, want web-1 only", alarms)
	}
}
