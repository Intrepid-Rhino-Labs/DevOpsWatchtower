package alarm

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/mail"
)

const hotRule = "  - {name: hot, kind: threshold, metric: m, window: 1m, op: \">\", value: 1}\n"

func everyone(string) bool { return true }

// pass moves the clock d in the engine's own steps, whether or not its mail gets through.
func (r *rig) pass(d time.Duration) {
	for end := r.now.Add(d); r.now.Before(end); {
		r.now = r.now.Add(Interval)
		r.e.Evaluate(context.Background())
	}
}

// inbox is the subjects one address received.
func (r *rig) inbox(email string) []string {
	var out []string
	for _, m := range r.smtp.Messages() {
		if m.To != email {
			continue
		}
		for _, line := range strings.Split(m.Data, "\n") {
			if s, ok := strings.CutPrefix(line, "Subject: "); ok {
				out = append(out, strings.TrimSpace(strings.TrimPrefix(s, "[DevOpsWatchtower] ")))
			}
		}
	}
	return out
}

func (r *rig) wantInbox(t *testing.T, when, email string, want ...string) {
	t.Helper()
	if got := r.inbox(email); !slices.Equal(got, want) {
		t.Fatalf("%s, %s received %q, want %q", when, email, got, want)
	}
}

// hotRig is a rig with one alarm, firing on source a while *value is over 1.
func hotRig(t *testing.T, notify string) (*rig, *float64) {
	t.Helper()
	r := newRig(t, "notify: ["+notify+"]\nrules:\n"+hotRule)
	value := 5.0
	r.st.set("m", func(time.Time) (float64, bool) { return value, true }, "source", "a")
	return r, &value
}

func TestAFailedAlarmEmailIsSentWithinMinutes(t *testing.T) {
	r, _ := hotRig(t, "ops@example.com")
	r.smtp.Refuse(everyone)
	r.pass(Interval)
	if r.state("hot") != StateFiring {
		t.Fatalf("state = %s, want firing", r.state("hot"))
	}
	r.pass(3 * time.Minute)
	r.smtp.Refuse(nil)
	r.pass(2 * time.Minute)
	r.wantInbox(t, "2 minutes after the mail server came back", "ops@example.com", "a: 1 firing")
	r.pass(3 * time.Hour)
	r.wantInbox(t, "3 hours later", "ops@example.com", "a: 1 firing")
}

func TestOnlyTheAddressAnEmailDidNotReachIsSentItAgain(t *testing.T) {
	r, _ := hotRig(t, "lead@example.com, ops@example.com")
	r.smtp.Refuse(func(to string) bool { return to == "lead@example.com" })
	r.pass(5 * time.Minute)
	r.wantInbox(t, "while lead's mail is refused", "ops@example.com", "a: 1 firing")
	r.wantInbox(t, "while lead's mail is refused", "lead@example.com")
	r.smtp.Refuse(nil)
	r.pass(2 * time.Minute)
	r.wantInbox(t, "once lead's mail is taken", "lead@example.com", "a: 1 firing")
	r.wantInbox(t, "once lead's mail is taken", "ops@example.com", "a: 1 firing")
}

func TestAFailedAlarmEmailIsSentAfterARestart(t *testing.T) {
	r, _ := hotRig(t, "ops@example.com")
	r.smtp.Refuse(everyone)
	r.pass(Interval)
	r.e = r.engine(t, r.e.Rules)
	r.smtp.Refuse(nil)
	r.pass(2 * time.Minute)
	r.wantInbox(t, "after a restart", "ops@example.com", "a: 1 firing")
}

func TestAFailedResolveEmailIsSentWithinMinutes(t *testing.T) {
	r, value := hotRig(t, "ops@example.com")
	r.pass(Interval)
	r.smtp.Refuse(everyone)
	*value = 0
	r.pass(time.Minute)
	r.smtp.Refuse(nil)
	r.pass(2 * time.Minute)
	r.wantInbox(t, "once mail works", "ops@example.com", "a: 1 firing", "a: 1 resolved")
}

// An alarm that came and went while mail was down is told as it stands, not as firing.
func TestAnAlarmThatClearedWhileMailWasDownIsSentAsResolved(t *testing.T) {
	r, value := hotRig(t, "ops@example.com")
	r.smtp.Refuse(everyone)
	r.pass(time.Minute)
	*value = 0
	r.pass(time.Minute)
	r.smtp.Refuse(nil)
	r.pass(2 * time.Minute)
	r.wantInbox(t, "once mail works", "ops@example.com", "a: 1 resolved")
}

func TestAFailedOverrunNoticeIsSentWithinMinutes(t *testing.T) {
	r, value := hotRig(t, "ops@example.com")
	*value = 0
	r.smtp.Refuse(everyone)
	if err := r.e.Announce(OverrunRule, "target=app", ProbeSource, "app ran past its estimate."); err == nil {
		t.Fatal("a refused email was reported as sent")
	}
	r.smtp.Refuse(nil)
	r.pass(2 * time.Minute)
	r.wantInbox(t, "once mail works", "ops@example.com", "watchtower: 1 firing")
	if body := r.smtp.Messages()[0].Data; !strings.Contains(body, "app ran past its estimate.") {
		t.Errorf("the notice lost its text:\n%s", body)
	}
}

func TestAnUnsentAlarmEmailIsDroppedOnceItIsNotWanted(t *testing.T) {
	for name, unwant := range map[string]func(*rig){
		"silenced":     func(r *rig) { r.e.Silence("admin@example.com", "hot", "a", r.now.Add(time.Hour), "known") },
		"off the list": func(r *rig) { r.e.Rules.Notify = nil },
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := hotRig(t, "ops@example.com")
			r.smtp.Refuse(everyone)
			r.pass(Interval)
			unwant(r)
			r.smtp.Refuse(nil)
			r.pass(10 * time.Minute)
			r.wantInbox(t, "10 minutes later", "ops@example.com")
		})
	}
}

// An address that takes nothing is tried until the alarm would be emailed again anyway, not forever.
func TestAnUnsentAlarmEmailIsGivenUpAfterTheRepeatInterval(t *testing.T) {
	r, value := hotRig(t, "ops@example.com")
	r.smtp.Refuse(everyone)
	r.pass(time.Minute)
	*value = 0
	r.pass(Repeat + time.Minute)
	r.smtp.Refuse(nil)
	r.pass(10 * time.Minute)
	r.wantInbox(t, "after 4 hours of refusals", "ops@example.com")
}

// slowMail is a mail server that hangs: each send takes a minute of the rig's clock and fails while down.
type slowMail struct {
	r     *rig
	down  bool
	sends int
	taken map[string]int
}

func (m *slowMail) Send(msg mail.Message) error {
	m.sends++
	if m.down {
		m.r.now = m.r.now.Add(time.Minute)
		return context.DeadlineExceeded
	}
	m.taken[msg.To+" "+msg.Subject]++
	return nil
}

// The rules wait while email is sent, so a server that hangs must not hold them for every email it owes.
func TestAHangingMailServerDoesNotHoldUpTheRules(t *testing.T) {
	r, _ := hotRig(t, "ops@example.com")
	for _, src := range []string{"b", "c", "d"} {
		r.st.set("m", func(time.Time) (float64, bool) { return 5, true }, "source", src)
	}
	m := &slowMail{r: r, down: true, taken: map[string]int{}}
	r.e.Mail = m
	for pass := range 8 {
		before := m.sends
		r.e.Evaluate(context.Background())
		if n := m.sends - before; n > 1 {
			t.Fatalf("pass %d tried %d emails, each a minute's wait", pass, n)
		}
		r.now = r.now.Add(Interval)
	}
	m.down = false
	r.pass(2 * time.Minute)
	for _, src := range []string{"a", "b", "c", "d"} {
		if n := m.taken["ops@example.com [DevOpsWatchtower] "+src+": 1 firing"]; n != 1 {
			t.Errorf("%s's email was sent %d times once mail worked, want once", src, n)
		}
	}
}
