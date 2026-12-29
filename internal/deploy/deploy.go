// Package deploy keeps deployment windows: a deploy tool opens one with an estimate, may extend it, and
// closes it once the target has settled. While one runs, the alarm engine holds the email of alarms on its
// scope; when it ends, by done or by expiry, the alarms still firing are emailed together.
package deploy

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/alarm"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/ecsimport"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/events"
)

// States of a deployment.
const (
	Running = "running"
	Done    = "done"
	Failed  = "failed"
	Expired = "expired"
)

// Outcomes a deploy tool reports.
const (
	Succeeded  = "succeeded"
	OutFailed  = "failed"
	RolledBack = "rolled-back"
)

// Defaults until a target has MinHistory finished deployments, and the bounds learning keeps to.
const (
	DefaultEstimate     = 15 * time.Minute
	DefaultSettleWindow = 2 * time.Minute
	MinHistory          = 5
	MinEstimate         = 3 * time.Minute
	MaxEstimate         = 60 * time.Minute
	MinSettleWindow     = 2 * time.Minute
	MaxSettleWindow     = 15 * time.Minute
	// BaselineSpan is how far before the start the baseline reads.
	BaselineSpan = 60 * time.Minute
	// TickEvery is how often expiry and settling are checked.
	TickEvery = 15 * time.Second
)

var (
	ErrNotFound = errors.New("no such deployment")
	// ErrState is a request the deployment's state does not allow, such as extending one that ended.
	ErrState = errors.New("not allowed in this state")
)

// ErrInvalid is a request that does not meet the API's rules.
type ErrInvalid struct{ Reason string }

func (e ErrInvalid) Error() string { return e.Reason }

// ErrRunning is a start for a target that already has a running deployment.
type ErrRunning struct{ ID string }

func (e ErrRunning) Error() string { return "a deployment of this target is already running: " + e.ID }

// Scope is what a deployment covers: these sources, every source in these groups, and these probes.
type Scope struct {
	Sources []string `json:"sources"`
	Groups  []string `json:"groups"`
	Probes  []string `json:"probes"`
}

// Covers says whether an alarm's source is in scope. A probe alarm's source is "watchtower/<probe>".
func (sc Scope) Covers(source string, groups map[string]string) bool {
	if p, ok := strings.CutPrefix(source, alarm.ProbeSource+"/"); ok {
		return slices.Contains(sc.Probes, p)
	}
	return sc.hasSource(source) || (groups[source] != "" && slices.Contains(sc.Groups, groups[source]))
}

// hasSource says whether the scope names a source. An imported ECS service or cluster is also named by its
// bare name, which is what a deploy pipeline knows it by: "api" covers ecs-service:api.
func (sc Scope) hasSource(source string) bool {
	if slices.Contains(sc.Sources, source) {
		return true
	}
	for _, prefix := range []string{ecsimport.ServicePrefix, ecsimport.ClusterPrefix} {
		if name, ok := strings.CutPrefix(source, prefix); ok && slices.Contains(sc.Sources, name) {
			return true
		}
	}
	return false
}

type Deployment struct {
	ID                  string `json:"id"`
	Target              string `json:"target"`
	Scope               Scope  `json:"scope"`
	State               string `json:"state"`
	EstimateSeconds     int    `json:"estimate_seconds"`
	SettleWindowSeconds int    `json:"settle_window_seconds"`
	StartedMs           int64  `json:"started_ms"`
	DeadlineMs          int64  `json:"deadline_ms"`
	EndedMs             *int64 `json:"ended_ms"`
	// LiveMs is when the deploy tool said the new version is up and passed its checks; the window stays
	// open after it until the target settles.
	LiveMs        *int64  `json:"live_ms"`
	NormalSinceMs *int64  `json:"normal_since_ms"`
	SettledMs     *int64  `json:"settled_ms"`
	Outcome       *string `json:"outcome"`
	Note          string  `json:"note"`
	Caller        string  `json:"caller"`
	Description   string  `json:"description"`
	Version       string  `json:"version"`
	CreatedBy     string  `json:"created_by"`
	// DurationSeconds is from start to end; TimeToNormalSeconds from start to the beginning of the normal
	// run that settled it.
	DurationSeconds     *int64 `json:"duration_seconds"`
	TimeToNormalSeconds *int64 `json:"time_to_normal_seconds"`
	// ReadyMs is when the target's deploy hooks had all answered or timed out (at the start, for a target
	// with none); the deploy tool waits for it before it restarts anything.
	ReadyMs *int64 `json:"ready_ms"`
	// HooksFailed names the hooks set to hold that did not answer, for the deploy tool to decide on.
	HooksFailed []string `json:"hooks_failed"`
	// Hooks is how each hook answered the window's start.
	Hooks []HookCall `json:"hooks"`
	// Alarms are those that fired on its scope during the window, their email held or not.
	Alarms []Alarm `json:"alarms"`

	baseline []Band
}

// Learned is what a target's history says to expect.
type Learned struct {
	EstimateSeconds     int `json:"estimate_seconds"`
	SettleWindowSeconds int `json:"settle_window_seconds"`
	History             int `json:"history"`
}

type Service struct {
	DB    *sql.DB
	Store Store
	// Alarms holds and releases alarm email and sends the notices; nil sends nothing.
	Alarms *alarm.Engine
	// Events, when set, gets a chart marker on every source in scope at each start, extension and end.
	Events *events.Store
	Groups func() (map[string]string, error)
	// OnEvent, when set, hears each deployment's start, extend, live, done and expire, such as for a status page.
	OnEvent func(d Deployment, kind string)
	Now     func() time.Time
	Logger  *slog.Logger
	// HooksPrivate lets hooks be called at loopback and private addresses, and over plain HTTP, for a
	// collector beside the services it deploys. Off, they are called only over HTTPS at public addresses.
	HooksPrivate bool
	// HookClient calls hooks; nil is one that keeps to HooksPrivate.
	HookClient *http.Client

	hookOnce sync.Once
	hookWG   sync.WaitGroup

	// changed is closed, and forgotten, at each event, waking every Wait.
	mu      sync.Mutex
	changed chan struct{}
}

// changes is closed at the next event on any deployment.
func (s *Service) changes() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.changed == nil {
		s.changed = make(chan struct{})
	}
	return s.changed
}

func (s *Service) notify() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.changed != nil {
		close(s.changed)
		s.changed = nil
	}
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

func (s *Service) groups() map[string]string {
	if s.Groups == nil {
		return map[string]string{}
	}
	g, err := s.Groups()
	if err != nil {
		s.logger().Warn("deployment groups", "err", err)
		return map[string]string{}
	}
	return g
}

var (
	targetRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}$`)
	nameRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
	// sourceRE is a scope's source: a pushed source's name, or an imported cluster's or service's.
	sourceRE = regexp.MustCompile(`^(` + regexp.QuoteMeta(ecsimport.ClusterPrefix) + `|` + regexp.QuoteMeta(ecsimport.ServicePrefix) + `)?[a-z0-9][a-z0-9._-]{0,62}$`)
)

// StartRequest is the body of POST /api/v1/deployments.
type StartRequest struct {
	Target          string `json:"target"`
	Scope           Scope  `json:"scope"`
	EstimateSeconds *int   `json:"estimate_seconds"`
	Description     string `json:"description"`
	Version         string `json:"version"`
	Caller          string `json:"caller"`
}

func (r StartRequest) check() error {
	switch {
	case !targetRE.MatchString(r.Target):
		return ErrInvalid{"target must be 1 to 100 lower-case letters, digits, dots, dashes or underscores"}
	case len(r.Scope.Sources)+len(r.Scope.Groups)+len(r.Scope.Probes) == 0:
		return ErrInvalid{"scope needs at least one source, group or probe"}
	case len(r.Scope.Sources)+len(r.Scope.Groups)+len(r.Scope.Probes) > 200:
		return ErrInvalid{"scope may hold at most 200 entries"}
	case r.EstimateSeconds != nil && (*r.EstimateSeconds < 60 || *r.EstimateSeconds > 86400):
		return ErrInvalid{"estimate_seconds must be 60 to 86400"}
	case len(r.Description) > 500:
		return ErrInvalid{"description may be at most 500 bytes"}
	case len(r.Version) > 200:
		return ErrInvalid{"version may be at most 200 bytes"}
	case len(r.Caller) > 100:
		return ErrInvalid{"caller may be at most 100 bytes"}
	}
	for _, n := range r.Scope.Sources {
		if !sourceRE.MatchString(n) {
			return ErrInvalid{fmt.Sprintf("scope source %q must be 1 to 63 lower-case letters, digits, dots, dashes or underscores, after an optional ecs: or ecs-service:", n)}
		}
	}
	for _, names := range [][]string{r.Scope.Groups, r.Scope.Probes} {
		for _, n := range names {
			if !nameRE.MatchString(n) {
				return ErrInvalid{fmt.Sprintf("scope entry %q must be 1 to 63 lower-case letters, digits, dots, dashes or underscores", n)}
			}
		}
	}
	return nil
}

func newID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return "dep_" + hex.EncodeToString(b[:])
}

// Start opens a deployment window: it takes the baseline from the hour before, sets the deadline from the
// caller's estimate or the learned one, and mails the people who receive deployment starts.
func (s *Service) Start(ctx context.Context, actor string, req StartRequest) (Deployment, error) {
	if err := req.check(); err != nil {
		return Deployment{}, err
	}
	var running string
	err := s.DB.QueryRow(`SELECT id FROM deployments WHERE target = ? AND state = ?`, req.Target, Running).Scan(&running)
	if err == nil {
		return Deployment{}, ErrRunning{running}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return Deployment{}, err
	}
	learned, err := s.Learn(req.Target)
	if err != nil {
		return Deployment{}, err
	}
	hooks, err := s.Hooks(req.Target)
	if err != nil {
		return Deployment{}, err
	}
	now := s.now()
	estimate := learned.EstimateSeconds
	if req.EstimateSeconds != nil {
		estimate = *req.EstimateSeconds
	}
	d := Deployment{ID: newID(), Target: req.Target, Scope: req.Scope, State: Running, EstimateSeconds: estimate,
		SettleWindowSeconds: learned.SettleWindowSeconds, StartedMs: now.UnixMilli(),
		DeadlineMs: now.Add(time.Duration(estimate) * time.Second).UnixMilli(),
		Caller:     req.Caller, Description: req.Description, Version: req.Version, CreatedBy: actor, HooksFailed: []string{}, Hooks: []HookCall{}, Alarms: []Alarm{}}
	if len(hooks) == 0 {
		ready := d.StartedMs
		d.ReadyMs = &ready
	}
	for _, l := range []*[]string{&d.Scope.Sources, &d.Scope.Groups, &d.Scope.Probes} {
		if *l == nil {
			*l = []string{}
		}
	}
	d.baseline, err = s.baseline(ctx, d.Scope, now)
	if err != nil {
		return Deployment{}, err
	}
	scope, _ := json.Marshal(d.Scope)
	baseline, _ := json.Marshal(d.baseline)
	_, err = s.DB.Exec(`INSERT INTO deployments (id, target, scope, state, estimate_seconds, settle_window_seconds, started, deadline,
		caller, description, version, created_by, baseline, ready) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		d.ID, d.Target, string(scope), d.State, d.EstimateSeconds, d.SettleWindowSeconds, d.StartedMs, d.DeadlineMs,
		d.Caller, d.Description, d.Version, d.CreatedBy, string(baseline), d.ReadyMs)
	if err != nil {
		// Two starts raced past the check above; the unique index on running targets refused the second.
		if err := s.DB.QueryRow(`SELECT id FROM deployments WHERE target = ? AND state = ?`, req.Target, Running).Scan(&running); err == nil {
			return Deployment{}, ErrRunning{running}
		}
		return Deployment{}, err
	}
	detail := fmt.Sprintf("estimate %s", time.Duration(estimate)*time.Second)
	if d.Version != "" {
		detail = "version " + d.Version + ", " + detail
	}
	if len(hooks) > 0 {
		detail += fmt.Sprintf(", calling %d hooks", len(hooks))
	}
	s.record(d, "start", detail+" by "+actor)
	if len(hooks) > 0 {
		d.Hooks = s.startHooks(d, hooks)
	}
	s.mail(alarm.MailDeployStart, fmt.Sprintf("[DevOpsWatchtower] deployment started: %s", d.Target),
		fmt.Sprintf("Deployment %s of %s started.\n\nVersion: %s\nEstimate: %s\nDeadline: %s\nScope: %s\nBy: %s\n%s",
			d.ID, d.Target, orNone(d.Version), time.Duration(estimate)*time.Second, time.UnixMilli(d.DeadlineMs).UTC().Format(time.RFC1123),
			scopeText(d.Scope), callerText(d), descText(d)))
	return d, nil
}

func orNone(s string) string {
	if s == "" {
		return "not given"
	}
	return s
}

func callerText(d Deployment) string {
	if d.Caller != "" {
		return d.Caller + " (" + d.CreatedBy + ")"
	}
	return d.CreatedBy
}

func descText(d Deployment) string {
	if d.Description == "" {
		return ""
	}
	return "\n" + d.Description + "\n"
}

func scopeText(sc Scope) string {
	var parts []string
	if len(sc.Sources) > 0 {
		parts = append(parts, "sources "+strings.Join(sc.Sources, ", "))
	}
	if len(sc.Groups) > 0 {
		parts = append(parts, "groups "+strings.Join(sc.Groups, ", "))
	}
	if len(sc.Probes) > 0 {
		parts = append(parts, "probes "+strings.Join(sc.Probes, ", "))
	}
	return strings.Join(parts, "; ")
}

// Extend pushes a running deployment's deadline back by seconds.
func (s *Service) Extend(actor, id string, seconds int, reason string) (Deployment, error) {
	if seconds < 60 || seconds > 86400 {
		return Deployment{}, ErrInvalid{"seconds must be 60 to 86400"}
	}
	if len(reason) > 500 {
		return Deployment{}, ErrInvalid{"reason may be at most 500 bytes"}
	}
	res, err := s.DB.Exec(`UPDATE deployments SET deadline = deadline + ? WHERE id = ? AND state = ?`, int64(seconds)*1000, id, Running)
	if err != nil {
		return Deployment{}, err
	}
	d, err := s.Get(id)
	if err != nil {
		return Deployment{}, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return d, ErrState
	}
	detail := fmt.Sprintf("%s more, to %s, by %s", time.Duration(seconds)*time.Second, time.UnixMilli(d.DeadlineMs).UTC().Format(time.RFC3339), actor)
	if reason != "" {
		detail += ": " + reason
	}
	s.record(d, "extend", detail)
	return d, nil
}

// Live records a deploy tool's word that the new version is up and passed its checks, so readers waiting
// until live can carry on while the window stays open to settle. Saying it again changes nothing.
func (s *Service) Live(actor, id, note string) (Deployment, error) {
	if len(note) > 500 {
		return Deployment{}, ErrInvalid{"note may be at most 500 bytes"}
	}
	res, err := s.DB.Exec(`UPDATE deployments SET live = ? WHERE id = ? AND state = ? AND live IS NULL`, s.now().UnixMilli(), id, Running)
	if err != nil {
		return Deployment{}, err
	}
	d, err := s.Get(id)
	if err != nil {
		return d, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		if d.LiveMs != nil {
			return d, nil
		}
		return d, ErrState
	}
	detail := "by " + actor
	if note != "" {
		detail += ": " + note
	}
	s.record(d, "live", detail)
	return d, nil
}

// Finish records a deploy tool's done. A running deployment ends as done when it succeeded and failed
// otherwise; its held alarms are released. Saying done again with the same outcome changes nothing. An
// expired deployment keeps its state and records the outcome beside it.
func (s *Service) Finish(actor, id, outcome, note string) (Deployment, error) {
	if outcome != Succeeded && outcome != OutFailed && outcome != RolledBack {
		return Deployment{}, ErrInvalid{"outcome must be succeeded, failed or rolled-back"}
	}
	if len(note) > 500 {
		return Deployment{}, ErrInvalid{"note may be at most 500 bytes"}
	}
	d, err := s.Get(id)
	if err != nil {
		return Deployment{}, err
	}
	if d.Outcome != nil {
		if *d.Outcome == outcome {
			return d, nil
		}
		return d, ErrState
	}
	now := s.now()
	switch d.State {
	case Running:
		state := Done
		if outcome != Succeeded {
			state = Failed
		}
		res, err := s.DB.Exec(`UPDATE deployments SET state = ?, ended = ?, outcome = ?, note = ? WHERE id = ? AND state = ?`,
			state, now.UnixMilli(), outcome, note, id, Running)
		if err != nil {
			return d, err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return s.Finish(actor, id, outcome, note) // it expired in between
		}
	case Expired:
		if _, err := s.DB.Exec(`UPDATE deployments SET outcome = ?, note = ? WHERE id = ? AND outcome IS NULL`, outcome, note, id); err != nil {
			return d, err
		}
	default:
		return d, ErrState
	}
	if d, err = s.Get(id); err != nil {
		return d, err
	}
	detail := outcome + " by " + actor
	if note != "" {
		detail += ": " + note
	}
	s.record(d, "done", detail)
	if d.State != Expired {
		s.end(d)
	}
	return d, nil
}

// end releases a finished deployment's held alarms and mails its end.
func (s *Service) end(d Deployment) {
	if s.Alarms != nil {
		if err := s.Alarms.Release(d.ID, d.Target); err != nil {
			s.logger().Error("release held alarms", "deployment", d.ID, "err", err)
		}
	}
	took := "unknown"
	if d.DurationSeconds != nil {
		took = (time.Duration(*d.DurationSeconds) * time.Second).String()
	}
	live := "not reported"
	if d.LiveMs != nil {
		live = (time.Duration(max(0, *d.LiveMs-d.StartedMs)/1000) * time.Second).String()
	}
	normal := "not reached"
	if d.TimeToNormalSeconds != nil {
		normal = (time.Duration(*d.TimeToNormalSeconds) * time.Second).String()
	}
	outcome := "none reported"
	if d.Outcome != nil {
		outcome = *d.Outcome
	}
	s.mail(alarm.MailDeployEnd, fmt.Sprintf("[DevOpsWatchtower] deployment %s: %s", d.State, d.Target),
		fmt.Sprintf("Deployment %s of %s ended: %s.\n\nOutcome: %s\nVersion: %s\nTook: %s, against an estimate of %s\nTime to live: %s\nTime to normal: %s\n%s%s",
			d.ID, d.Target, d.State, outcome, orNone(d.Version), took, time.Duration(d.EstimateSeconds)*time.Second, live, normal, alarmsText(d), noteText(d)))
}

func noteText(d Deployment) string {
	if d.Note == "" {
		return ""
	}
	return "Note: " + d.Note + "\n"
}

func (s *Service) mail(kind, subject, body string) {
	if s.Alarms == nil {
		return
	}
	body += "\nSent " + s.now().UTC().Format(time.RFC1123) + "\n"
	if err := s.Alarms.MailTo(kind, subject, body); err != nil {
		s.logger().Error("deployment mail", "subject", subject, "err", err)
	}
}

// record writes a deployment event, and a chart marker on every source in scope.
func (s *Service) record(d Deployment, kind, detail string) {
	defer s.notify()
	if s.OnEvent != nil {
		s.OnEvent(d, kind)
	}
	now := s.now()
	if _, err := s.DB.Exec(`INSERT INTO deployment_events (deployment_id, at, kind, detail) VALUES (?, ?, ?, ?)`, d.ID, now.UnixMilli(), kind, detail); err != nil {
		s.logger().Error("deployment event", "deployment", d.ID, "err", err)
	}
	switch {
	case kind == "live":
		s.announce(d, EventLive)
	case kind == "expire", kind == "done" && d.State != Expired:
		s.announce(d, EventEnded)
	}
	if s.Events == nil || kind == "settled" || kind == "ready" {
		return
	}
	title := map[string]string{"start": "Deployment started", "extend": "Deployment extended", "live": "Deployment live", "done": "Deployment done", "expire": "Deployment expired"}[kind] + ": " + d.Target
	for _, src := range s.members(d.Scope) {
		if _, err := s.Events.Add(events.Event{At: now.UnixMilli(), Source: src, Title: title, Text: detail, CreatedBy: "deployment " + d.ID}); err != nil {
			s.logger().Warn("deployment marker", "source", src, "err", err)
		}
	}
}

// members lists the sources a scope covers now: its sources, the members of its groups, and the probe
// source when it names probes.
func (s *Service) members(sc Scope) []string {
	set := map[string]bool{}
	for _, src := range sc.Sources {
		set[src] = true
		if !strings.Contains(src, ":") {
			// A bare name also marks the ECS service of that name, as hasSource covers it.
			set[ecsimport.ServicePrefix+src] = true
		}
	}
	if len(sc.Groups) > 0 {
		for src, g := range s.groups() {
			if slices.Contains(sc.Groups, g) {
				set[src] = true
			}
		}
	}
	if len(sc.Probes) > 0 {
		set[alarm.ProbeSource] = true
	}
	out := make([]string, 0, len(set))
	for src := range set {
		out = append(out, src)
	}
	slices.Sort(out)
	return out
}

const columns = `id, target, scope, state, estimate_seconds, settle_window_seconds, started, deadline, ended, normal_since, settled,
	outcome, note, caller, description, version, created_by, baseline, live, ready, hooks_failed`

func scan(row interface{ Scan(...any) error }) (Deployment, error) {
	var d Deployment
	var scope, baseline string
	var ended, normal, settled, live, ready sql.NullInt64
	var outcome sql.NullString
	var failed string
	err := row.Scan(&d.ID, &d.Target, &scope, &d.State, &d.EstimateSeconds, &d.SettleWindowSeconds, &d.StartedMs, &d.DeadlineMs,
		&ended, &normal, &settled, &outcome, &d.Note, &d.Caller, &d.Description, &d.Version, &d.CreatedBy, &baseline, &live, &ready, &failed)
	if err != nil {
		return d, err
	}
	if ready.Valid {
		d.ReadyMs = &ready.Int64
	}
	d.HooksFailed = []string{}
	if failed != "" {
		d.HooksFailed = strings.Split(failed, ",")
	}
	d.Hooks, d.Alarms = []HookCall{}, []Alarm{}
	json.Unmarshal([]byte(scope), &d.Scope)
	json.Unmarshal([]byte(baseline), &d.baseline)
	if ended.Valid {
		d.EndedMs = &ended.Int64
		took := (ended.Int64 - d.StartedMs) / 1000
		d.DurationSeconds = &took
	}
	if live.Valid {
		d.LiveMs = &live.Int64
	}
	if normal.Valid {
		d.NormalSinceMs = &normal.Int64
	}
	if settled.Valid {
		d.SettledMs = &settled.Int64
		if normal.Valid {
			ttn := max(0, normal.Int64-d.StartedMs) / 1000
			d.TimeToNormalSeconds = &ttn
		}
	}
	if outcome.Valid {
		d.Outcome = &outcome.String
	}
	return d, nil
}

func (s *Service) Get(id string) (Deployment, error) {
	ds, err := s.query(`SELECT `+columns+` FROM deployments WHERE id = ?`, id)
	if err != nil {
		return Deployment{}, err
	}
	if len(ds) == 0 {
		return Deployment{}, ErrNotFound
	}
	return ds[0], nil
}

// List returns deployments newest first, of one target or of all when target is empty.
func (s *Service) List(target string, limit int) ([]Deployment, error) {
	f := Filter{Limit: limit}
	if target != "" {
		f.Targets = []string{target}
	}
	return s.Find(f)
}

// Filter picks deployments: of these targets (every one when empty), in this state (any when empty).
type Filter struct {
	Targets []string
	State   string
	Limit   int
}

// Find returns the deployments f picks, newest first.
func (s *Service) Find(f Filter) ([]Deployment, error) {
	var where []string
	var args []any
	if len(f.Targets) > 0 {
		where = append(where, `target IN (?`+strings.Repeat(`, ?`, len(f.Targets)-1)+`)`)
		for _, t := range f.Targets {
			args = append(args, t)
		}
	}
	if f.State != "" {
		where = append(where, `state = ?`)
		args = append(args, f.State)
	}
	q := `SELECT ` + columns + ` FROM deployments`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, ` AND `)
	}
	q += ` ORDER BY started DESC LIMIT ?`
	args = append(args, f.Limit)
	return s.query(q, args...)
}

// What Wait waits for, besides the window's end.
const (
	WaitEnd   = "end"
	WaitLive  = "live"
	WaitReady = "ready"
)

// Wait returns deployment id as soon as it is no longer running, or, with WaitLive, as soon as it is live,
// or, with WaitReady, as soon as its hooks have answered; or as it is when timeout passes or ctx ends first.
func (s *Service) Wait(ctx context.Context, id string, timeout time.Duration, until string) (Deployment, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		// Take the channel before reading, so an end between the read and the select still wakes it.
		changed := s.changes()
		d, err := s.Get(id)
		if err != nil || d.State != Running || (until == WaitLive && d.LiveMs != nil) || (until == WaitReady && d.ReadyMs != nil) {
			return d, err
		}
		select {
		case <-ctx.Done():
			return d, ctx.Err()
		case <-timer.C:
			return d, nil
		case <-changed:
		}
	}
}

func (s *Service) query(q string, args ...any) ([]Deployment, error) {
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Deployment{}
	for rows.Next() {
		d, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	ids := make([]string, len(out))
	for i, d := range out {
		ids[i] = d.ID
	}
	calls, err := s.calls(ids)
	if err != nil {
		return nil, err
	}
	for i := range out {
		if c := calls[out[i].ID]; c != nil {
			out[i].Hooks = c
		}
	}
	return out, s.fired(out)
}

// Holding is the alarm engine's Hold: the running deployment, if any, whose scope covers source.
func (s *Service) Holding(source string) (string, bool) {
	running, err := s.query(`SELECT `+columns+` FROM deployments WHERE state = ? ORDER BY started`, Running)
	if err != nil {
		s.logger().Error("deployments", "err", err)
		return "", false
	}
	groups := s.groups()
	for _, d := range running {
		if d.Scope.Covers(source, groups) {
			return d.ID, true
		}
	}
	return "", false
}

// Window is one deployment's time on a source's charts.
type Window struct {
	ID        string `json:"id"`
	Target    string `json:"target"`
	State     string `json:"state"`
	StartedMs int64  `json:"started_ms"`
	// EndedMs is null while it runs.
	EndedMs *int64 `json:"ended_ms"`
}

// Windows lists the deployments that covered source and overlap [from, to], for shading charts.
func (s *Service) Windows(source string, from, to int64) ([]Window, error) {
	ds, err := s.query(`SELECT `+columns+` FROM deployments WHERE started <= ? AND (ended IS NULL OR ended >= ?) ORDER BY started`, to, from)
	if err != nil {
		return nil, err
	}
	groups := s.groups()
	out := []Window{}
	for _, d := range ds {
		if slices.Contains(s.members(d.Scope), source) || d.Scope.Covers(source, groups) {
			out = append(out, Window{ID: d.ID, Target: d.Target, State: d.State, StartedMs: d.StartedMs, EndedMs: d.EndedMs})
		}
	}
	return out, nil
}

// Tick expires running deployments past their deadline and records when running or recently ended ones
// settle. Run calls it every TickEvery.
func (s *Service) Tick(ctx context.Context) error {
	now := s.now()
	overdue, err := s.query(`SELECT `+columns+` FROM deployments WHERE state = ? AND deadline <= ?`, Running, now.UnixMilli())
	if err != nil {
		return err
	}
	var errs []error
	for _, d := range overdue {
		res, err := s.DB.Exec(`UPDATE deployments SET state = ?, ended = ? WHERE id = ? AND state = ?`, Expired, now.UnixMilli(), d.ID, Running)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if n, _ := res.RowsAffected(); n != 1 {
			continue
		}
		d, err = s.Get(d.ID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		minutes := (d.EstimateSeconds + 59) / 60
		s.record(d, "expire", fmt.Sprintf("deadline %s passed", time.UnixMilli(d.DeadlineMs).UTC().Format(time.RFC3339)))
		if s.Alarms != nil {
			text := fmt.Sprintf("Unusual deployment: %s ran past its estimate of %d minutes and was not extended. Alarms on its scope (%s) are no longer held.",
				d.Target, minutes, scopeText(d.Scope))
			if err := s.Alarms.Announce(alarm.OverrunRule, "target="+d.Target, alarm.ProbeSource, text); err != nil {
				errs = append(errs, err)
			}
		}
		s.end(d)
	}
	unsettled, err := s.query(`SELECT `+columns+` FROM deployments WHERE settled IS NULL AND (state = ? OR ended >= ?)`,
		Running, now.Add(-time.Hour).UnixMilli())
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, d := range unsettled {
		if _, err := s.settle(ctx, d); err != nil {
			errs = append(errs, err)
		}
	}
	if err := s.tickHooks(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Run ticks until ctx ends.
func (s *Service) Run(ctx context.Context, every time.Duration) {
	for {
		if err := s.Tick(ctx); err != nil && ctx.Err() == nil {
			s.logger().Error("deployments", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// Running lists the deployments in progress.
func (s *Service) Running() ([]Deployment, error) {
	return s.query(`SELECT `+columns+` FROM deployments WHERE state = ? ORDER BY started`, Running)
}
