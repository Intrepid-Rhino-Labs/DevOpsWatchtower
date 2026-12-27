package alarm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/mail"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
)

// States an alarm moves through. An alarm that resolves is removed after its resolve email.
const (
	StateOK       = "ok"
	StatePending  = "pending"
	StateFiring   = "firing"
	StateResolved = "resolved"
)

// Repeat is how often a firing alarm is emailed again, and Interval how often rules are evaluated.
const (
	Repeat   = 4 * time.Hour
	Interval = 15 * time.Second
)

// ProbeSource is the source the collector's own probe results are stored under.
const ProbeSource = "watchtower"

const schema = `
CREATE TABLE IF NOT EXISTS alarm_states (
	rule TEXT NOT NULL,
	key TEXT NOT NULL,
	source TEXT NOT NULL,
	state TEXT NOT NULL,
	since INTEGER NOT NULL,
	value REAL,
	last_sent INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (rule, key)
);
CREATE TABLE IF NOT EXISTS alarm_history (
	id INTEGER PRIMARY KEY,
	at INTEGER NOT NULL,
	rule TEXT NOT NULL,
	key TEXT NOT NULL,
	source TEXT NOT NULL,
	state TEXT NOT NULL,
	value REAL
);
CREATE INDEX IF NOT EXISTS alarm_history_at ON alarm_history (at);
CREATE TABLE IF NOT EXISTS silences (
	id INTEGER PRIMARY KEY,
	rule TEXT NOT NULL,
	source TEXT NOT NULL,
	until INTEGER NOT NULL,
	reason TEXT NOT NULL,
	created_by TEXT NOT NULL,
	created INTEGER NOT NULL
);
`

// Store is what the engine reads series from.
type Store interface {
	Query(ctx context.Context, mint, maxt int64, matchers ...*labels.Matcher) ([]store.Series, error)
	Sources() []store.Source
}

type Engine struct {
	// OrgName, when set, goes in every subject ("[DevOpsWatchtower · Acme] ..."), for people in more than one
	// organization; the home organization's mail leaves it out.
	OrgName string
	DB      *sql.DB
	Store   Store
	Rules   *Rules
	Mail    mail.Sender
	// Groups maps a source to its group, for rules with groups or exclude_groups.
	Groups func() (map[string]string, error)
	// ReportedName, when set, is the name a source reports for itself, or "". An email's body shows it;
	// its subject keeps the source alone, since whoever can push as the server chooses the name.
	ReportedName func(source string) string
	// Audit records silences in the auth audit log.
	Audit func(actor, action, detail string)
	// People maps each person's address to the email they chose; nil means no one has an account.
	People func() (map[string]auth.Mail, error)
	// Retired lists the sources that said goodbye, which absence rules skip; nil means none.
	Retired func() map[string]store.Retirement
	// MustStay lists the sources an admin marked as must stay up; nil means none. Such a source is never
	// treated as retired: MustStayRule watches it, and the rules file's absence rules leave it to that rule.
	MustStay func() (map[string]bool, error)
	// Ignore, when set, names sources absence rules pass by, such as series an import left under an old name.
	Ignore func(store.Source) bool
	// Hold says whether a running deployment covers a source, and which one. The email of an alarm on a
	// covered source is held, not dropped, until the deployment ends (see Release).
	Hold   func(source string) (deployment string, held bool)
	Now    func() time.Time
	Logger *slog.Logger
}

func (e *Engine) Init() error {
	_, err := e.DB.Exec(schema)
	return err
}

// MustStayRule is the engine's own rule, in no rules file: a source marked as must stay up is missing. It
// fires at once when the source says goodbye or EC2 says its instance is terminated, and after
// MustStayAfter of silence otherwise.
const MustStayRule = "must-stay-missing"

// MustStayAfter is how long a must-stay source may be silent before MustStayRule fires.
const MustStayAfter = 2 * time.Minute

func (e *Engine) mustStay() map[string]bool {
	if e.MustStay == nil {
		return nil
	}
	m, err := e.MustStay()
	if err != nil {
		e.Logger.Error("must-stay sources", "err", err)
	}
	return m
}

// observation is one rule's condition for one key at one evaluation.
type observation struct {
	key, source string
	breach      bool
	value       float64
	// retired is set for a source that said goodbye: its alarm on this rule ends with no email.
	retired bool
}

func seriesKey(l labels.Labels) string {
	b := labels.NewBuilder(l).Del(store.NameLabel, store.KindLabel)
	return b.Labels().String()
}

func compare(op string, v, limit float64) bool {
	switch op {
	case ">":
		return v > limit
	case "<":
		return v < limit
	case ">=":
		return v >= limit
	case "<=":
		return v <= limit
	}
	return false
}

func (e *Engine) query(ctx context.Context, metric string, match map[string]string, from, to time.Time) ([]store.Series, error) {
	ms := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, store.NameLabel, metric)}
	for k, v := range match {
		ms = append(ms, labels.MustNewMatcher(labels.MatchEqual, k, v))
	}
	return e.Store.Query(ctx, from.UnixMilli(), to.UnixMilli(), ms...)
}

func aggregate(how string, pts []store.Point) float64 {
	if len(pts) == 0 {
		return math.NaN()
	}
	switch how {
	case "max":
		m := math.Inf(-1)
		for _, p := range pts {
			m = math.Max(m, p.V)
		}
		return m
	case "min":
		m := math.Inf(1)
		for _, p := range pts {
			m = math.Min(m, p.V)
		}
		return m
	case "last":
		return pts[len(pts)-1].V
	}
	var sum float64
	for _, p := range pts {
		sum += p.V
	}
	return sum / float64(len(pts))
}

// rise is how much a series went up over its points, a fall counted as a restart from zero.
func rise(pts []store.Point) float64 {
	var total float64
	for i := 1; i < len(pts); i++ {
		if d := pts[i].V - pts[i-1].V; d >= 0 {
			total += d
		} else {
			total += pts[i].V
		}
	}
	return total
}

func (e *Engine) observe(ctx context.Context, r Rule, now time.Time) ([]observation, error) {
	var out []observation
	// A rule with groups watches only the sources in them, and one with exclude_groups every other source.
	inGroups := func(string) bool { return true }
	if len(r.Groups) > 0 || len(r.ExcludeGroups) > 0 {
		groups := map[string]string{}
		if e.Groups != nil {
			g, err := e.Groups()
			if err != nil {
				return nil, err
			}
			groups = g
		}
		inGroups = func(source string) bool {
			if len(r.ExcludeGroups) > 0 {
				return !slices.Contains(r.ExcludeGroups, groups[source])
			}
			return slices.Contains(r.Groups, groups[source])
		}
	}
	switch r.Kind {
	case Threshold, Increase:
		from := now.Add(-time.Duration(r.Window))
		series, err := e.query(ctx, r.Metric, r.Match, from, now)
		if err != nil {
			return nil, err
		}
		var divisors map[string][]store.Point
		if r.DivideBy != "" {
			ds, err := e.query(ctx, r.DivideBy, r.Match, from, now)
			if err != nil {
				return nil, err
			}
			divisors = map[string][]store.Point{}
			for _, d := range ds {
				divisors[seriesKey(d.Labels)] = d.Points
			}
		}
		for _, s := range series {
			if len(s.Points) == 0 || !inGroups(s.Labels.Get("source")) {
				continue
			}
			key := seriesKey(s.Labels)
			var v float64
			if r.Kind == Increase {
				v = rise(s.Points)
			} else {
				v = aggregate(r.Aggregate, s.Points)
				if divisors != nil {
					d := aggregate(r.Aggregate, divisors[key])
					if math.IsNaN(d) || d == 0 {
						continue
					}
					v /= d
				}
			}
			out = append(out, observation{key: key, source: s.Labels.Get("source"), breach: compare(r.Op, v, r.Value), value: v})
		}
	case Absence:
		var retired map[string]store.Retirement
		if e.Retired != nil {
			retired = e.Retired()
		}
		must := e.mustStay()
		for _, src := range e.Store.Sources() {
			if src.Name == ProbeSource || !inGroups(src.Name) || (e.Ignore != nil && e.Ignore(src)) {
				continue
			}
			silent := now.Sub(time.UnixMilli(src.LastPush))
			if r.Name == MustStayRule {
				// A goodbye or a terminated instance is missing at once: there is nothing to wait for.
				if _, gone := retired[src.Name]; must[src.Name] {
					out = append(out, observation{key: "source=" + src.Name, source: src.Name,
						breach: gone || silent > time.Duration(r.After), value: silent.Seconds()})
				}
				continue
			}
			if must[src.Name] {
				continue
			}
			if _, ok := retired[src.Name]; ok {
				out = append(out, observation{key: "source=" + src.Name, source: src.Name, retired: true, value: math.NaN()})
				continue
			}
			out = append(out, observation{key: "source=" + src.Name, source: src.Name,
				breach: silent > time.Duration(r.After), value: silent.Seconds()})
		}
	case Age:
		series, err := e.query(ctx, r.Metric, r.Match, now.Add(-72*time.Hour), now)
		if err != nil {
			return nil, err
		}
		for _, s := range series {
			if len(s.Points) == 0 || !inGroups(s.Labels.Get("source")) {
				continue
			}
			age := now.Sub(time.Unix(int64(s.Points[len(s.Points)-1].V), 0))
			out = append(out, observation{key: seriesKey(s.Labels), source: s.Labels.Get("source"),
				breach: age > time.Duration(r.OlderThan), value: age.Seconds()})
		}
	case Probe:
		series, err := e.query(ctx, "probe.up", map[string]string{"probe": r.ProbeName, "source": ProbeSource}, now.Add(-24*time.Hour), now)
		if err != nil {
			return nil, err
		}
		for _, s := range series {
			pts := s.Points
			if len(pts) < r.Failures {
				continue
			}
			failed := 0
			for _, p := range pts[len(pts)-r.Failures:] {
				if p.V == 0 {
					failed++
				}
			}
			out = append(out, observation{key: "probe=" + r.ProbeName, source: ProbeSource + "/" + r.ProbeName,
				breach: failed == r.Failures, value: float64(failed)})
		}
	}
	return out, nil
}

type stateRow struct {
	state    string
	since    int64
	lastSent int64
	source   string
}

// notice is one change worth an email.
type notice struct {
	rule, key, source, what string
	value                   float64
	absence                 bool
}

// Evaluate runs every rule once, moves alarm states, and emails what changed, one email per source.
func (e *Engine) Evaluate(ctx context.Context) error {
	now := e.Now()
	var notices []notice
	var errs []error
	rules := e.Rules.Rules
	if e.MustStay != nil {
		// Always, even with no source marked: unmarking one ends its alarm on the next pass.
		rules = append(slices.Clone(rules), Rule{Name: MustStayRule, Kind: Absence, After: Duration(MustStayAfter)})
	}
	for _, r := range rules {
		obs, err := e.observe(ctx, r, now)
		if err != nil {
			errs = append(errs, fmt.Errorf("rule %s: %w", r.Name, err))
			continue
		}
		ns, err := e.advance(r, obs, now)
		if err != nil {
			errs = append(errs, err)
		}
		notices = append(notices, ns...)
	}
	if err := e.send(notices, now); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (e *Engine) advance(r Rule, obs []observation, now time.Time) ([]notice, error) {
	rows, err := e.DB.Query(`SELECT key, source, state, since, last_sent FROM alarm_states WHERE rule = ?`, r.Name)
	if err != nil {
		return nil, err
	}
	current := map[string]stateRow{}
	for rows.Next() {
		var key string
		var s stateRow
		if err := rows.Scan(&key, &s.source, &s.state, &s.since, &s.lastSent); err != nil {
			rows.Close()
			return nil, err
		}
		current[key] = s
	}
	rows.Close()

	seen := map[string]bool{}
	var out []notice
	set := func(key, source, state string, since, sent int64, value float64) error {
		_, err := e.DB.Exec(`INSERT INTO alarm_states (rule, key, source, state, since, value, last_sent) VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(rule, key) DO UPDATE SET source = excluded.source, state = excluded.state, since = excluded.since, value = excluded.value, last_sent = excluded.last_sent`,
			r.Name, key, source, state, since, value, sent)
		return err
	}
	history := func(key, source, state string, value float64) {
		e.DB.Exec(`INSERT INTO alarm_history (at, rule, key, source, state, value) VALUES (?, ?, ?, ?, ?, ?)`, now.Unix(), r.Name, key, source, state, nullFloat(value))
	}
	for _, o := range obs {
		seen[o.key] = true
		cur, known := current[o.key]
		switch {
		case o.retired:
			if known {
				if _, err := e.DB.Exec(`DELETE FROM alarm_states WHERE rule = ? AND key = ?`, r.Name, o.key); err != nil {
					return out, err
				}
				history(o.key, o.source, "retired", math.NaN())
			}
		case o.breach && (!known || cur.state == StateResolved || cur.state == StateOK):
			if time.Duration(r.For) <= 0 {
				if err := set(o.key, o.source, StateFiring, now.Unix(), now.Unix(), o.value); err != nil {
					return out, err
				}
				history(o.key, o.source, StateFiring, o.value)
				out = append(out, notice{r.Name, o.key, o.source, StateFiring, o.value, r.Kind == Absence})
			} else {
				if err := set(o.key, o.source, StatePending, now.Unix(), 0, o.value); err != nil {
					return out, err
				}
				history(o.key, o.source, StatePending, o.value)
			}
		case o.breach && cur.state == StatePending:
			if now.Sub(time.Unix(cur.since, 0)) >= time.Duration(r.For) {
				if err := set(o.key, o.source, StateFiring, now.Unix(), now.Unix(), o.value); err != nil {
					return out, err
				}
				history(o.key, o.source, StateFiring, o.value)
				out = append(out, notice{r.Name, o.key, o.source, StateFiring, o.value, r.Kind == Absence})
			} else if err := set(o.key, o.source, StatePending, cur.since, 0, o.value); err != nil {
				return out, err
			}
		case o.breach && cur.state == StateFiring:
			sent := cur.lastSent
			if now.Sub(time.Unix(cur.lastSent, 0)) >= Repeat {
				sent = now.Unix()
				out = append(out, notice{r.Name, o.key, o.source, "still firing", o.value, r.Kind == Absence})
			}
			if err := set(o.key, o.source, StateFiring, cur.since, sent, o.value); err != nil {
				return out, err
			}
		case !o.breach && known:
			if n, err := e.clear(r, o.key, cur, now, o.value); err != nil {
				return out, err
			} else if n != nil {
				out = append(out, *n)
			}
		}
	}
	// A key with no observation now (a series that stopped) counts as no longer breaching.
	for key, cur := range current {
		if !seen[key] {
			if n, err := e.clear(r, key, cur, now, math.NaN()); err != nil {
				return out, err
			} else if n != nil {
				out = append(out, *n)
			}
		}
	}
	return out, nil
}

// clear ends an alarm: a pending one quietly, a firing one with a resolve notice.
func (e *Engine) clear(r Rule, key string, cur stateRow, now time.Time, value float64) (*notice, error) {
	if _, err := e.DB.Exec(`DELETE FROM alarm_states WHERE rule = ? AND key = ?`, r.Name, key); err != nil {
		return nil, err
	}
	if cur.state != StateFiring {
		return nil, nil
	}
	e.DB.Exec(`INSERT INTO alarm_history (at, rule, key, source, state, value) VALUES (?, ?, ?, ?, ?, ?)`, now.Unix(), r.Name, key, cur.source, StateResolved, nullFloat(value))
	return &notice{r.Name, key, cur.source, StateResolved, value, r.Kind == Absence}, nil
}

func nullFloat(v float64) any {
	if math.IsNaN(v) {
		return nil
	}
	return v
}

func (e *Engine) silenced(rule, source string, now time.Time) bool {
	var n int
	e.DB.QueryRow(`SELECT count(*) FROM silences WHERE until > ? AND (rule = ? OR rule = '*') AND (source = ? OR source = '*')`,
		now.Unix(), rule, source).Scan(&n)
	return n > 0
}

// send groups notices by source into one email each. A source whose absence alarm is firing gets that
// email only: a dead host's other alarms are its consequences.
func (e *Engine) send(notices []notice, now time.Time) error {
	bySource := map[string][]notice{}
	var errs []error
	for _, n := range notices {
		if e.silenced(n.rule, n.source, now) {
			continue
		}
		if held, err := e.hold(n); err != nil {
			errs = append(errs, err)
		} else if held {
			continue
		}
		bySource[n.source] = append(bySource[n.source], n)
	}
	sources := make([]string, 0, len(bySource))
	for s := range bySource {
		sources = append(sources, s)
	}
	sort.Strings(sources)
	for _, src := range sources {
		ns := bySource[src]
		if e.sourceDead(src) {
			kept := ns[:0]
			for _, n := range ns {
				if n.absence || n.what == StateResolved {
					kept = append(kept, n)
				}
			}
			ns = kept
		}
		if len(ns) == 0 {
			continue
		}
		var body strings.Builder
		counts := map[string]int{}
		for _, n := range ns {
			counts[n.what]++
			fmt.Fprintf(&body, "%s  %s  %s", strings.ToUpper(n.what), n.rule, n.key)
			if !math.IsNaN(n.value) {
				fmt.Fprintf(&body, "  value %.4g", n.value)
			}
			body.WriteString("\n")
			if n.rule == MustStayRule && n.what != StateResolved {
				body.WriteString("  " + e.missingWhy(n.source) + "\n")
			}
		}
		var parts []string
		for _, w := range []string{StateFiring, "still firing", StateResolved} {
			if counts[w] > 0 {
				parts = append(parts, fmt.Sprintf("%d %s", counts[w], w))
			}
		}
		subject := fmt.Sprintf("[DevOpsWatchtower] %s: %s", src, strings.Join(parts, ", "))
		body.WriteString(e.reportedNames(src))
		body.WriteString("\nSent " + now.UTC().Format(time.RFC1123) + "\n")
		errs = append(errs, e.mailTo(MailAlarms, subject, body.String()))
	}
	return errors.Join(errs...)
}

// Kinds of email, which notify-list entries and people each choose.
const (
	MailAlarms      = "alarms"
	MailDeployStart = "deploy_start"
	MailDeployEnd   = "deploy_end"
)

// Where a recipient's address comes from.
const (
	FromRules  = "rules file"
	FromPerson = "own choice"
)

type Recipient struct {
	Email string `json:"email"`
	From  string `json:"from"`
}

func wants(m auth.Mail, kind string) bool {
	switch kind {
	case MailAlarms:
		return m.Alarms
	case MailDeployStart:
		return m.DeployStart
	case MailDeployEnd:
		return m.DeployEnd
	}
	return false
}

// Recipients is who receives one kind of email: the notify-list entries that want it and the people who
// switched it on, each address once. An address on the list that belongs to a person follows the person's
// own choices, so a person can turn off mail an admin listed them for.
func (e *Engine) Recipients(kind string) ([]Recipient, error) {
	people := map[string]auth.Mail{}
	if e.People != nil {
		p, err := e.People()
		if err != nil {
			return nil, err
		}
		people = p
	}
	seen := map[string]bool{}
	var out []Recipient
	add := func(email, from string) {
		if !seen[email] {
			seen[email] = true
			out = append(out, Recipient{Email: email, From: from})
		}
	}
	for _, n := range e.Rules.Notify {
		email := strings.ToLower(strings.TrimSpace(n.Email))
		if _, isPerson := people[email]; isPerson {
			continue
		}
		if wants(auth.Mail{Alarms: n.Alarms, DeployStart: n.DeployStart, DeployEnd: n.DeployEnd}, kind) {
			add(email, FromRules)
		}
	}
	for email, m := range people {
		if wants(m, kind) {
			add(email, FromPerson)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Email < out[j].Email })
	return out, nil
}

// mailTo sends one message to everyone who receives kind.
func (e *Engine) mailTo(kind, subject, body string) error {
	to, err := e.Recipients(kind)
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range to {
		if err := e.Mail.Send(mail.Message{To: r.Email, Subject: e.subject(subject), Body: body}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// MailTo is mailTo for other packages, such as deployment notices.
func (e *Engine) MailTo(kind, subject, body string) error { return e.mailTo(kind, subject, body) }

// hold keeps a notice's email back while a deployment covers its source: a firing alarm is remembered for
// Release, and the resolve of a held alarm sends nothing. It reports whether the notice was held. The
// resolve of an alarm that fired before the window, and was emailed then, still goes out.
func (e *Engine) hold(n notice) (bool, error) {
	if n.what == StateResolved {
		res, err := e.DB.Exec(`DELETE FROM held_alarms WHERE rule = ? AND key = ?`, n.rule, n.key)
		if err != nil {
			return false, err
		}
		gone, _ := res.RowsAffected()
		return gone > 0, nil
	}
	if e.Hold == nil {
		return false, nil
	}
	id, ok := e.Hold(n.source)
	if !ok {
		return false, nil
	}
	_, err := e.DB.Exec(`INSERT OR IGNORE INTO held_alarms (deployment_id, rule, key, source) VALUES (?, ?, ?, ?)`, id, n.rule, n.key, n.source)
	return err == nil, err
}

// reportedNames is a line for each of the sources that reports a name, with the source beside it.
func (e *Engine) reportedNames(sources ...string) string {
	if e.ReportedName == nil {
		return ""
	}
	sources = slices.Clone(sources)
	slices.Sort(sources)
	var out strings.Builder
	for _, src := range slices.Compact(sources) {
		if name := e.ReportedName(src); name != "" {
			fmt.Fprintf(&out, "\nName reported by the server: %s (%s)", name, src)
		}
	}
	if out.Len() > 0 {
		out.WriteString("\n")
	}
	return out.String()
}

// Release ends a deployment's hold: every held alarm still firing is emailed in one message, and the
// rest are forgotten.
func (e *Engine) Release(deployment, target string) error {
	now := e.Now()
	rows, err := e.DB.Query(`SELECT h.rule, h.key, h.source, s.value FROM held_alarms h
		JOIN alarm_states s ON s.rule = h.rule AND s.key = h.key AND s.state = ?
		WHERE h.deployment_id = ? ORDER BY h.source, h.rule, h.key`, StateFiring, deployment)
	if err != nil {
		return err
	}
	var body strings.Builder
	type held struct{ rule, key string }
	var firing []held
	var sources []string
	for rows.Next() {
		var rule, key, source string
		var v sql.NullFloat64
		if err := rows.Scan(&rule, &key, &source, &v); err != nil {
			rows.Close()
			return err
		}
		if e.silenced(rule, source, now) {
			continue
		}
		firing = append(firing, held{rule, key})
		sources = append(sources, source)
		fmt.Fprintf(&body, "FIRING  %s  %s", rule, key)
		if v.Valid {
			fmt.Fprintf(&body, "  value %.4g", v.Float64)
		}
		body.WriteString("\n")
	}
	rows.Close()
	if _, err := e.DB.Exec(`DELETE FROM held_alarms WHERE deployment_id = ?`, deployment); err != nil {
		return err
	}
	if len(firing) == 0 {
		return nil
	}
	for _, h := range firing {
		e.DB.Exec(`UPDATE alarm_states SET last_sent = ? WHERE rule = ? AND key = ?`, now.Unix(), h.rule, h.key)
	}
	body.WriteString(e.reportedNames(sources...))
	body.WriteString("\nThese alarms fired while deployment " + target + " held their email, and are still firing.\n")
	body.WriteString("Sent " + now.UTC().Format(time.RFC1123) + "\n")
	return e.mailTo(MailAlarms, fmt.Sprintf("[DevOpsWatchtower] firing after deployment %s: %d firing", target, len(firing)), body.String())
}

// OverrunRule is the rule name of the notice for a deployment that ran past its deadline.
const OverrunRule = "deployment-overrun"

// Announce sends a one-off firing notice that no rule evaluates, such as a deployment overrun: it goes into
// the history and to everyone who receives alarms, unless a silence covers it.
func (e *Engine) Announce(rule, key, source, text string) error {
	now := e.Now()
	e.DB.Exec(`INSERT INTO alarm_history (at, rule, key, source, state, value) VALUES (?, ?, ?, ?, ?, NULL)`, now.Unix(), rule, key, source, StateFiring)
	if e.silenced(rule, source, now) {
		return nil
	}
	body := fmt.Sprintf("FIRING  %s  %s\n%s\n\nSent %s\n", rule, key, text, now.UTC().Format(time.RFC1123))
	return e.mailTo(MailAlarms, fmt.Sprintf("[DevOpsWatchtower] %s: 1 firing", source), body)
}

// missingWhy says, for a must-stay source that is missing, what is known of why.
func (e *Engine) missingWhy(source string) string {
	if e.Retired != nil {
		if x, ok := e.Retired()[source]; ok {
			switch x.Reason {
			case store.RetiredTerminated:
				return "This host is marked as must stay up, and EC2 says its instance is terminated."
			case store.RetiredRemoved:
				return "This host is marked as must stay up, and was taken off the fleet while it was down."
			}
			return "This host is marked as must stay up, and said it is stopping (" + x.Reason + ")."
		}
	}
	return "This host is marked as must stay up, and has gone silent."
}

func (e *Engine) sourceDead(source string) bool {
	var n int
	e.DB.QueryRow(`SELECT count(*) FROM alarm_states s WHERE s.source = ? AND s.state = ? AND s.key = 'source=' || s.source`, source, StateFiring).Scan(&n)
	return n > 0
}

// Run evaluates every interval until ctx ends.
func (e *Engine) Run(ctx context.Context, interval time.Duration) {
	for {
		if err := e.Evaluate(ctx); err != nil && ctx.Err() == nil {
			e.Logger.Error("alarms", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// Alarm is one current alarm, for the dashboard.
type Alarm struct {
	Rule   string   `json:"rule"`
	Key    string   `json:"key"`
	Source string   `json:"source"`
	State  string   `json:"state"`
	Since  int64    `json:"since"`
	Value  *float64 `json:"value"`
	// Silenced is true while a silence covers the alarm: it sends no email, and the dashboard shows it
	// apart from what is firing.
	Silenced bool `json:"silenced,omitempty"`
}

type HistoryEntry struct {
	At     int64    `json:"at"`
	Rule   string   `json:"rule"`
	Key    string   `json:"key"`
	Source string   `json:"source"`
	State  string   `json:"state"`
	Value  *float64 `json:"value"`
}

type Silence struct {
	ID        int64  `json:"id"`
	Rule      string `json:"rule"`
	Source    string `json:"source"`
	Until     int64  `json:"until"`
	Reason    string `json:"reason"`
	CreatedBy string `json:"created_by"`
}

func (e *Engine) Current() ([]Alarm, error) {
	rows, err := e.DB.Query(`SELECT rule, key, source, state, since, value FROM alarm_states ORDER BY state, rule, key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Alarm
	for rows.Next() {
		var a Alarm
		var v sql.NullFloat64
		if err := rows.Scan(&a.Rule, &a.Key, &a.Source, &a.State, &a.Since, &v); err != nil {
			return nil, err
		}
		if v.Valid {
			a.Value = &v.Float64
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	now := e.Now()
	for i := range out {
		out[i].Silenced = e.silenced(out[i].Rule, out[i].Source, now)
	}
	return out, nil
}

func (e *Engine) History(limit int) ([]HistoryEntry, error) {
	rows, err := e.DB.Query(`SELECT at, rule, key, source, state, value FROM alarm_history ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HistoryEntry
	for rows.Next() {
		var h HistoryEntry
		var v sql.NullFloat64
		if err := rows.Scan(&h.At, &h.Rule, &h.Key, &h.Source, &h.State, &v); err != nil {
			return nil, err
		}
		if v.Valid {
			h.Value = &v.Float64
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

func (e *Engine) Silences() ([]Silence, error) {
	rows, err := e.DB.Query(`SELECT id, rule, source, until, reason, created_by FROM silences WHERE until > ? ORDER BY until`, e.Now().Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Silence
	for rows.Next() {
		var s Silence
		if err := rows.Scan(&s.ID, &s.Rule, &s.Source, &s.Until, &s.Reason, &s.CreatedBy); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Silence stops email for a rule (or "*") on a source (or "*") until a time, and is audited.
func (e *Engine) Silence(actor, rule, source string, until time.Time, reason string) (int64, error) {
	if rule == "" || source == "" || reason == "" || !until.After(e.Now()) {
		return 0, errors.New("a silence needs a rule, a source, a reason and an end in the future")
	}
	res, err := e.DB.Exec(`INSERT INTO silences (rule, source, until, reason, created_by, created) VALUES (?, ?, ?, ?, ?, ?)`,
		rule, source, until.Unix(), reason, actor, e.Now().Unix())
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	if e.Audit != nil {
		e.Audit(actor, "silence", fmt.Sprintf("%d: rule %s on %s until %s: %s", id, rule, source, until.UTC().Format(time.RFC3339), reason))
	}
	return id, nil
}

// EndSilence ends a silence now.
func (e *Engine) EndSilence(actor string, id int64) error {
	res, err := e.DB.Exec(`UPDATE silences SET until = ? WHERE id = ? AND until > ?`, e.Now().Unix(), id, e.Now().Unix())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("no such silence")
	}
	if e.Audit != nil {
		e.Audit(actor, "end silence", fmt.Sprint(id))
	}
	return nil
}

// subject puts the organization's name in the "[DevOpsWatchtower]" tag of a subject.
func (e *Engine) subject(s string) string {
	if e.OrgName == "" {
		return s
	}
	if rest, ok := strings.CutPrefix(s, "[DevOpsWatchtower]"); ok {
		return "[DevOpsWatchtower · " + e.OrgName + "]" + rest
	}
	return s
}
