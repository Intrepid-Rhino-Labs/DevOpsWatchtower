package alarm

import (
	"strings"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
)

func TestAMustStayHostThatGoesMissingAlarmsAndIsNeverRetired(t *testing.T) {
	r := newRig(t, header+`
  - {name: server-silent, kind: absence, after: 5m}
`)
	retired := map[string]store.Retirement{}
	r.e.Retired = func() map[string]store.Retirement { return retired }
	r.e.MustStay = r.auth.MustStay
	if err := r.auth.SetMustStay("admin@example.com", "db-1", true); err != nil {
		t.Fatal(err)
	}
	r.st.sources["db-1"], r.st.sources["web-1"] = t0, t0
	// Both say goodbye. web-1 is retired, as before; db-1 must stay, so its goodbye is an alarm at once.
	retired["db-1"] = store.Retirement{Source: "db-1", At: t0.UnixMilli(), Reason: "shutdown"}
	retired["web-1"] = store.Retirement{Source: "web-1", At: t0.UnixMilli(), Reason: "shutdown"}
	r.step(t, 10*time.Second)
	if got := r.subjects(); len(got) != 1 || got[0] != "[DevOpsWatchtower] db-1: 1 firing" {
		t.Fatalf("emails after the goodbyes = %q, want one for db-1", got)
	}
	if body := r.smtp.Messages()[0].Data; !strings.Contains(body, MustStayRule) || !strings.Contains(body, "said it is stopping (shutdown)") {
		t.Errorf("email body:\n%s", body)
	}
	// Long after, the rules file's absence rule has still said nothing of either: one is retired, and the
	// other is the built-in rule's.
	r.step(t, 10*time.Minute)
	if got := r.subjects(); len(got) != 1 {
		t.Fatalf("emails 10 minutes on = %q, want no more", got)
	}
	if r.state("server-silent") != StateOK {
		t.Error("server-silent should not fire for a must-stay host or a retired one")
	}
	// It comes back: its push takes back the goodbye, and the alarm resolves.
	delete(retired, "db-1")
	r.st.sources["db-1"] = r.now
	r.step(t, 10*time.Second)
	if got := r.subjects(); len(got) != 2 || got[1] != "[DevOpsWatchtower] db-1: 1 resolved" {
		t.Fatalf("emails after it came back = %q", got)
	}

	// With no goodbye at all, silence alone fires it after MustStayAfter, and EC2's word says why.
	r.step(t, MustStayAfter+10*time.Second)
	if got := r.subjects(); len(got) != 3 || got[2] != "[DevOpsWatchtower] db-1: 1 firing" {
		t.Fatalf("emails after silence = %q", got)
	}
	if body := r.smtp.Messages()[2].Data; !strings.Contains(body, "has gone silent") {
		t.Errorf("email body:\n%s", body)
	}
	if got := r.e.missingWhy("web-1"); !strings.Contains(got, "shutdown") {
		t.Errorf("missingWhy = %q", got)
	}
	retired["db-1"] = store.Retirement{Source: "db-1", Reason: store.RetiredTerminated}
	if got := r.e.missingWhy("db-1"); !strings.Contains(got, "EC2 says its instance is terminated") {
		t.Errorf("missingWhy = %q", got)
	}

	// Unmarked, it is a host like any other: retired, so its alarm ends with no email.
	if err := r.auth.SetMustStay("admin@example.com", "db-1", false); err != nil {
		t.Fatal(err)
	}
	r.step(t, 10*time.Second)
	if r.state(MustStayRule) != StateOK {
		t.Error("the built-in alarm should end when the host is unmarked")
	}
}

func TestARulesFileMayNotTakeTheBuiltInRulesName(t *testing.T) {
	if _, err := ParseRules([]byte("rules:\n  - {name: " + MustStayRule + ", kind: absence, after: 5m}\n")); err == nil || !strings.Contains(err.Error(), "must stay up") {
		t.Errorf("err = %v", err)
	}
	if _, err := ParseRules([]byte("imports:\n  ec2: {every: 5s}\n")); err == nil || !strings.Contains(err.Error(), "at least 15s") {
		t.Errorf("err = %v", err)
	}
	r, err := ParseRules([]byte("imports:\n  ec2: {}\n"))
	if err != nil || r.Imports.EC2 == nil || time.Duration(r.Imports.EC2.Every) != DefaultEC2Every {
		t.Errorf("rules = %+v, err = %v", r, err)
	}
}
