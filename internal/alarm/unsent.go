package alarm

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/mail"
)

// RetryAfter is how long an alarm email that failed waits before it is tried again, and SendFor how long
// one pass may spend sending: the rules wait for it, and a mail server that hangs costs a timeout an email.
const (
	RetryAfter = time.Minute
	SendFor    = 30 * time.Second
)

// owe writes down what an address is to be told, until a mail server takes it. It holds one row per alarm,
// so a newer word on an alarm replaces an older one that never arrived. tried is when its email last
// failed, or the zero time for one not tried yet.
func (e *Engine) owe(email string, ns []notice, now, tried time.Time) error {
	var last int64
	if !tried.IsZero() {
		last = tried.Unix()
	}
	var errs []error
	for _, n := range ns {
		_, err := e.DB.Exec(`INSERT INTO unsent_alarm_mail (email, rule, key, source, what, value, text, queued, tried) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(email, rule, key) DO UPDATE SET source = excluded.source, what = excluded.what, value = excluded.value,
				text = excluded.text, queued = excluded.queued, tried = excluded.tried`,
			email, n.rule, n.key, n.source, n.what, nullFloat(n.value), n.text, now.Unix(), last)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (e *Engine) forget(email string, ns []notice) error {
	var errs []error
	for _, n := range ns {
		_, err := e.DB.Exec(`DELETE FROM unsent_alarm_mail WHERE email = ? AND rule = ? AND key = ?`, email, n.rule, n.key)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// letter is one email: what one address is to be told about one source.
type letter struct {
	email, source string
	notices       []notice
	// tried is the oldest try of its notices, 0 when one is new.
	tried int64
}

func (e *Engine) letters() ([]*letter, error) {
	rows, err := e.DB.Query(`SELECT email, source, rule, key, what, value, text, tried FROM unsent_alarm_mail ORDER BY source, email, rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*letter
	for rows.Next() {
		var email string
		var n notice
		var v sql.NullFloat64
		var tried int64
		if err := rows.Scan(&email, &n.source, &n.rule, &n.key, &n.what, &v, &n.text, &tried); err != nil {
			return nil, err
		}
		n.value = math.NaN()
		if v.Valid {
			n.value = v.Float64
		}
		if len(out) == 0 || out[len(out)-1].email != email || out[len(out)-1].source != n.source {
			out = append(out, &letter{email: email, source: n.source, tried: tried})
		}
		l := out[len(out)-1]
		l.notices, l.tried = append(l.notices, n), min(l.tried, tried)
	}
	return out, rows.Err()
}

// deliver sends the alarm email that is due: what is new, then what failed longest ago. What SendFor leaves
// over goes first on the next pass. Only Evaluate calls it, so nothing is sent twice at once.
func (e *Engine) deliver(now time.Time) error {
	// By Repeat a firing alarm is emailed anew, so an address that takes nothing is not tried forever.
	res, err := e.DB.Exec(`DELETE FROM unsent_alarm_mail WHERE queued <= ?`, now.Add(-Repeat).Unix())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		e.Logger.Warn("gave up on alarm email", "alarms", n, "after", Repeat)
	}
	letters, err := e.letters()
	if err != nil || len(letters) == 0 {
		return err
	}
	to, err := e.Recipients(MailAlarms)
	if err != nil {
		return err
	}
	slices.SortStableFunc(letters, func(a, b *letter) int { return cmp.Compare(a.tried, b.tried) })
	var errs []error
	began := e.Now()
	for _, l := range letters {
		if now.Sub(time.Unix(l.tried, 0)) < RetryAfter || e.Now().Sub(began) >= SendFor {
			break
		}
		var send, drop []notice
		wanted := slices.ContainsFunc(to, func(r Recipient) bool { return r.Email == l.email })
		for _, n := range l.notices {
			if wanted && !e.silenced(n.rule, n.source, now) {
				send = append(send, n)
			} else {
				drop = append(drop, n)
			}
		}
		errs = append(errs, e.forget(l.email, drop))
		if len(send) == 0 {
			continue
		}
		subject, body := e.compose(l.source, send, now)
		if err := e.Mail.Send(mail.Message{To: l.email, Subject: e.subject(subject), Body: body}); err != nil {
			errs = append(errs, err)
			_, err := e.DB.Exec(`UPDATE unsent_alarm_mail SET tried = ? WHERE email = ? AND source = ?`, now.Unix(), l.email, l.source)
			errs = append(errs, err)
			continue
		}
		errs = append(errs, e.forget(l.email, send))
	}
	return errors.Join(errs...)
}

// compose writes the email that tells of one source's alarms.
func (e *Engine) compose(source string, ns []notice, now time.Time) (subject, body string) {
	var b strings.Builder
	counts := map[string]int{}
	for _, n := range ns {
		counts[n.what]++
		fmt.Fprintf(&b, "%s  %s  %s", strings.ToUpper(n.what), n.rule, n.key)
		if !math.IsNaN(n.value) {
			fmt.Fprintf(&b, "  value %.4g", n.value)
		}
		b.WriteString("\n")
		if n.text != "" {
			b.WriteString(n.text + "\n")
		}
		if n.rule == MustStayRule && n.what != StateResolved {
			b.WriteString("  " + e.missingWhy(n.source) + "\n")
		}
	}
	var parts []string
	for _, w := range []string{StateFiring, "still firing", StateResolved} {
		if counts[w] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", counts[w], w))
		}
	}
	b.WriteString(e.reportedNames(source))
	b.WriteString("\nSent " + now.UTC().Format(time.RFC1123) + "\n")
	return fmt.Sprintf("[DevOpsWatchtower] %s: %s", source, strings.Join(parts, ", ")), b.String()
}
