package alarm

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
)

// person gives the rig an account for email with role, and sets its mail choices when m is not nil.
func (r *rig) person(t *testing.T, email string, role auth.Role, m *auth.Mail) {
	t.Helper()
	link, err := r.auth.Invite("test", email, role, false)
	if err != nil {
		t.Fatal(err)
	}
	p, err := r.auth.ConsumeLink(strings.SplitN(link, "token=", 2)[1])
	if err != nil {
		t.Fatal(err)
	}
	if m != nil {
		if err := r.auth.SetMailChoices(p, *m); err != nil {
			t.Fatal(err)
		}
	}
}

func (r *rig) recipients(t *testing.T, kind string) []Recipient {
	t.Helper()
	got, err := r.e.Recipients(kind)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestPlainNotifyAddressesGetAlarmsOnly(t *testing.T) {
	r := newRig(t, "notify: [ops@example.com, oncall@example.com]\n")
	want := []Recipient{{"oncall@example.com", FromRules}, {"ops@example.com", FromRules}}
	if got := r.recipients(t, MailAlarms); !reflect.DeepEqual(got, want) {
		t.Errorf("alarms: %v", got)
	}
	for _, kind := range []string{MailDeployStart, MailDeployEnd} {
		if got := r.recipients(t, kind); len(got) != 0 {
			t.Errorf("%s: %v, want nobody", kind, got)
		}
	}
}

func TestNotifyObjectGetsExactlyItsKinds(t *testing.T) {
	r := newRig(t, `notify:
  - ops@example.com
  - {email: release@example.com, deploy_start: true, deploy_end: true}
  - {email: lead@example.com, alarms: true, deploy_end: true}
`)
	for kind, want := range map[string][]Recipient{
		MailAlarms:      {{"lead@example.com", FromRules}, {"ops@example.com", FromRules}},
		MailDeployStart: {{"release@example.com", FromRules}},
		MailDeployEnd:   {{"lead@example.com", FromRules}, {"release@example.com", FromRules}},
	} {
		if got := r.recipients(t, kind); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v, want %v", kind, got, want)
		}
	}
	for name, y := range map[string]string{
		"unknown field": "notify:\n  - {email: a@example.com, alarm: true}\n",
		"no kind":       "notify:\n  - {email: a@example.com}\n",
		"not an email":  "notify: [ops]\n",
	} {
		if _, err := ParseRules([]byte(y)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPeopleWhoSwitchedAKindOnGetIt(t *testing.T) {
	r := newRig(t, header+"  - {name: hot, kind: threshold, metric: m, window: 1m, op: \">\", value: 1}\n")
	r.person(t, "admin@example.com", auth.Admin, nil)
	r.person(t, "viewer@example.com", auth.Viewer, nil)
	r.person(t, "release@example.com", auth.Viewer, &auth.Mail{DeployEnd: true})
	if got, want := r.recipients(t, MailAlarms), []Recipient{{"admin@example.com", FromPerson}, {"ops@example.com", FromRules}}; !reflect.DeepEqual(got, want) {
		t.Errorf("alarms: %v", got)
	}
	if got, want := r.recipients(t, MailDeployEnd), []Recipient{{"release@example.com", FromPerson}}; !reflect.DeepEqual(got, want) {
		t.Errorf("deploy_end: %v", got)
	}
	r.st.set("m", func(time.Time) (float64, bool) { return 5, true }, "source", "a")
	r.step(t, 0)
	var to []string
	for _, m := range r.smtp.Messages() {
		to = append(to, m.To)
	}
	if !reflect.DeepEqual(to, []string{"admin@example.com", "ops@example.com"}) && !reflect.DeepEqual(to, []string{"ops@example.com", "admin@example.com"}) {
		t.Errorf("alarm mailed to %v", to)
	}
}

func TestListedAddressWithAnAccountFollowsThePerson(t *testing.T) {
	r := newRig(t, `notify:
  - ops@example.com
  - {email: Lead@example.com, alarms: true, deploy_start: true}
`)
	r.person(t, "lead@example.com", auth.Admin, &auth.Mail{DeployEnd: true})
	if got, want := r.recipients(t, MailAlarms), []Recipient{{"ops@example.com", FromRules}}; !reflect.DeepEqual(got, want) {
		t.Errorf("alarms: %v, want lead's own choice (off) to win", got)
	}
	if got := r.recipients(t, MailDeployStart); len(got) != 0 {
		t.Errorf("deploy_start: %v, want nobody", got)
	}
	if got, want := r.recipients(t, MailDeployEnd), []Recipient{{"lead@example.com", FromPerson}}; !reflect.DeepEqual(got, want) {
		t.Errorf("deploy_end: %v", got)
	}
}

func TestEachAddressIsMailedOnce(t *testing.T) {
	r := newRig(t, "notify: [ops@example.com, OPS@example.com, dev@example.com, {email: dev@example.com, alarms: true}]\nrules:\n  - {name: hot, kind: threshold, metric: m, window: 1m, op: \">\", value: 1}\n")
	r.person(t, "ops@example.com", auth.Admin, nil)
	r.st.set("m", func(time.Time) (float64, bool) { return 5, true }, "source", "a")
	r.step(t, 0)
	count := map[string]int{}
	for _, m := range r.smtp.Messages() {
		count[m.To]++
	}
	if !reflect.DeepEqual(count, map[string]int{"ops@example.com": 1, "dev@example.com": 1}) {
		t.Errorf("messages per address: %v", count)
	}
}
