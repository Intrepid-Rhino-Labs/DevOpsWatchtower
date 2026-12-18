// Package status keeps an organization's public status page: the components people outside see, worked out
// from the organization's checks, sources, alarms and deployments; incidents and planned maintenance with
// their updates; and the people subscribed to them by email.
package status

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/mail"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/alarm"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/deploy"
	wtmail "github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/mail"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/rollup"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
)

// States of a component, least to most severe.
const (
	Operational   = "operational"
	Maintenance   = "maintenance"
	Degraded      = "degraded"
	PartialOutage = "partial_outage"
	MajorOutage   = "major_outage"
	Unknown       = "unknown"
)

var severity = map[string]int{Unknown: 0, Operational: 1, Maintenance: 2, Degraded: 3, PartialOutage: 4, MajorOutage: 5}

func worse(a, b string) string {
	if severity[b] > severity[a] {
		return b
	}
	return a
}

// impactState is the state an open incident of an impact puts its components in.
var impactState = map[string]string{"none": Operational, "minor": Degraded, "major": PartialOutage, "critical": MajorOutage}

// Incident and maintenance statuses.
var (
	incidentStatuses    = []string{"investigating", "identified", "monitoring", "resolved"}
	maintenanceStatuses = []string{"scheduled", "in_progress", "completed"}
	impacts             = []string{"none", "minor", "major", "critical"}
	componentKinds      = []string{"probe", "source", "group", "manual"}
	overrides           = []string{Operational, Degraded, PartialOutage, MajorOutage, Maintenance}
)

var (
	ErrNotFound  = errors.New("not found")
	ErrSlugTaken = errors.New("that address is taken")
	ErrInvalid   = errors.New("invalid")
	ErrDisabled  = errors.New("this status page is not published")
)

// History is how many days of history the page shows.
const History = 90

// Silence is how long a source may go without a push before its component is down; an ECS service, read
// every minute or two, gets longer.
const (
	SourceSilence  = 10 * time.Minute
	ServiceSilence = 15 * time.Minute
)

type Service struct {
	DB *sql.DB
	// PeopleDB is the collector's first database, where page addresses are unique across organizations;
	// DB itself when nil.
	PeopleDB *sql.DB
	Org      int64
	OrgName  string
	Store    store.Tenant
	// Hour is the hour rollup tier, for check history past the raw samples; nil keeps the raw ones only.
	Hour    rollup.Reader
	Alarms  func() ([]alarm.Alarm, error)
	Deploys func() ([]deploy.Deployment, error)
	Groups  func() (map[string]string, error)
	// Probes lists the organization's uptime checks by name; Skip says a source is not one to list (a
	// task-mode agent, say).
	Probes func() []string
	Skip   func(source string) bool
	Mail   wtmail.Sender
	// BaseURL is the collector's public origin, for links in email.
	BaseURL string
	// Domain, when set, serves the page at https://<address>.<Domain> as well, which links then use.
	Domain string
	// Address, when set, is the organization's own address (https://acme.watchtower.example.com, or the
	// collector's for the home organization), whose /status is the page.
	Address string
	Now     func() time.Time
	Logger  *slog.Logger

	syncMu sync.Mutex
	synced time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) pdb() *sql.DB {
	if s.PeopleDB != nil {
		return s.PeopleDB
	}
	return s.DB
}

func (s *Service) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

// Page is a status page's settings.
type Page struct {
	Enabled         bool   `json:"enabled"`
	Slug            string `json:"slug"`
	Title           string `json:"title"`
	Description     string `json:"description"`
	ShowDeployments bool   `json:"show_deployments"`
	// Auto keeps a component for everything in the fleet of AutoKinds whose name no Exclude pattern
	// matches; SetAuto changes them, SetPage leaves them.
	Auto      bool     `json:"auto"`
	AutoKinds []string `json:"auto_kinds"`
	Exclude   []string `json:"exclude"`
}

func (s *Service) Page() (Page, error) {
	var p Page
	var kinds, exclude string
	err := s.DB.QueryRow(`SELECT enabled, slug, title, description, show_deployments, auto, auto_kinds, exclude FROM status_page WHERE id = 1`).
		Scan(&p.Enabled, &p.Slug, &p.Title, &p.Description, &p.ShowDeployments, &p.Auto, &kinds, &exclude)
	if errors.Is(err, sql.ErrNoRows) {
		return Page{ShowDeployments: true, Title: s.OrgName, AutoKinds: Recommended, Exclude: []string{}}, nil
	}
	p.AutoKinds, p.Exclude = lines(kinds, ","), lines(exclude, "\n")
	return p, err
}

var slugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$`)

// SetPage saves the page's settings. Its address (slug) is unique across the collector.
func (s *Service) SetPage(p Page) error {
	p.Slug = strings.ToLower(strings.TrimSpace(p.Slug))
	p.Title = strings.TrimSpace(p.Title)
	if s.Address != "" {
		// The organization's own address carries the page at /status: no separate page address.
		if p.Title == "" || len(p.Title) > 100 || len(p.Description) > 1000 {
			return fmt.Errorf("%w: the title is 1 to 100 characters and the description at most 1000", ErrInvalid)
		}
		_, err := s.DB.Exec(upsertPage, p.Enabled, "", p.Title, p.Description, p.ShowDeployments, s.now().Unix())
		return err
	}
	switch {
	case !slugRE.MatchString(p.Slug):
		return fmt.Errorf("%w: the address is 3 to 40 lower-case letters, digits and dashes", ErrInvalid)
	case slices.Contains(Reserved, p.Slug):
		return fmt.Errorf("%w: %q is kept for the service itself; choose another address", ErrInvalid, p.Slug)
	case p.Title == "" || len(p.Title) > 100:
		return fmt.Errorf("%w: the title is 1 to 100 characters", ErrInvalid)
	case len(p.Description) > 1000:
		return fmt.Errorf("%w: the description is at most 1000 characters", ErrInvalid)
	}
	tx, err := s.pdb().Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var owner int64
	err = tx.QueryRow(`SELECT org_id FROM status_slugs WHERE slug = ?`, p.Slug).Scan(&owner)
	if err == nil && owner != s.Org {
		return ErrSlugTaken
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM status_slugs WHERE org_id = ?`, s.Org); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO status_slugs (slug, org_id) VALUES (?, ?)`, p.Slug, s.Org); err != nil {
		return err
	}
	if s.PeopleDB != nil && s.PeopleDB != s.DB {
		// The organization's own database is a different file: commit the address first, then the page.
		if err := tx.Commit(); err != nil {
			return err
		}
		_, err = s.DB.Exec(upsertPage, p.Enabled, p.Slug, p.Title, p.Description, p.ShowDeployments, s.now().Unix())
		return err
	}
	if _, err := tx.Exec(upsertPage, p.Enabled, p.Slug, p.Title, p.Description, p.ShowDeployments, s.now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

const upsertPage = `INSERT INTO status_page (id, enabled, slug, title, description, show_deployments, updated) VALUES (1, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(id) DO UPDATE SET enabled = excluded.enabled, slug = excluded.slug, title = excluded.title,
	description = excluded.description, show_deployments = excluded.show_deployments, updated = excluded.updated`

// OrgForSlug is the organization a page address belongs to.
func OrgForSlug(people *sql.DB, slug string) (int64, error) {
	var id int64
	err := people.QueryRow(`SELECT org_id FROM status_slugs WHERE slug = ?`, strings.ToLower(slug)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return id, err
}

// ForgetSlug releases a deleted organization's page address.
func ForgetSlug(people *sql.DB, org int64) error {
	_, err := people.Exec(`DELETE FROM status_slugs WHERE org_id = ?`, org)
	return err
}

// Component is one thing the page shows a state for. Kind says what it follows: an uptime check (probe,
// by name), a source, a group of sources, or nothing (manual, operational unless overridden or in an
// incident). Override, when set, replaces what the collector works out.
type Component struct {
	ID int64 `json:"id"`
	// Auto says the page added it by itself, from the fleet.
	Auto        bool   `json:"auto,omitempty"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Kind        string `json:"kind"`
	Ref         string `json:"ref"`
	Position    int    `json:"position"`
	Override    string `json:"override,omitempty"`
	// Created is when it was added (unix seconds).
	Created int64 `json:"created"`
}

func (s *Service) Components() ([]Component, error) {
	rows, err := s.DB.Query(`SELECT id, name, description, kind, ref, position, COALESCE(override, ''), auto, created FROM status_components ORDER BY position, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Component{}
	for rows.Next() {
		var c Component
		if err := rows.Scan(&c.ID, &c.Name, &c.Description, &c.Kind, &c.Ref, &c.Position, &c.Override, &c.Auto, &c.Created); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func checkComponent(c *Component) error {
	c.Name, c.Ref = strings.TrimSpace(c.Name), strings.TrimSpace(c.Ref)
	switch {
	case c.Name == "" || len(c.Name) > 80:
		return fmt.Errorf("%w: a component's name is 1 to 80 characters", ErrInvalid)
	case len(c.Description) > 300:
		return fmt.Errorf("%w: a component's description is at most 300 characters", ErrInvalid)
	case !slices.Contains(componentKinds, c.Kind):
		return fmt.Errorf("%w: kind is probe, source, group or manual", ErrInvalid)
	case c.Kind != "manual" && c.Ref == "":
		return fmt.Errorf("%w: say which %s it follows", ErrInvalid, c.Kind)
	case c.Override != "" && !slices.Contains(overrides, c.Override):
		return fmt.Errorf("%w: override is one of %s", ErrInvalid, strings.Join(overrides, ", "))
	}
	return nil
}

// MaxComponents caps a page.
const MaxComponents = 50

func (s *Service) AddComponent(c Component) (Component, error) {
	if err := checkComponent(&c); err != nil {
		return c, err
	}
	var n int
	s.DB.QueryRow(`SELECT count(*), COALESCE(max(position), 0) FROM status_components`).Scan(&n, &c.Position)
	if n >= MaxComponents {
		return c, fmt.Errorf("%w: at most %d components", ErrInvalid, MaxComponents)
	}
	c.Position++
	res, err := s.DB.Exec(`INSERT INTO status_components (name, description, kind, ref, position, override, created) VALUES (?, ?, ?, ?, ?, NULLIF(?, ''), ?)`,
		c.Name, c.Description, c.Kind, c.Ref, c.Position, c.Override, s.now().Unix())
	if err != nil {
		return c, err
	}
	c.ID, err = res.LastInsertId()
	return c, err
}

func (s *Service) UpdateComponent(c Component) error {
	if err := checkComponent(&c); err != nil {
		return err
	}
	res, err := s.DB.Exec(`UPDATE status_components SET name = ?, description = ?, kind = ?, ref = ?, position = ?, override = NULLIF(?, '') WHERE id = ?`,
		c.Name, c.Description, c.Kind, c.Ref, c.Position, c.Override, c.ID)
	return oneRow(res, err)
}

func (s *Service) DeleteComponent(id int64) error {
	res, err := s.DB.Exec(`DELETE FROM status_components WHERE id = ?`, id)
	return oneRow(res, err)
}

func oneRow(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// Update is one post on an incident's timeline.
type Update struct {
	At        int64  `json:"at_ms"`
	Status    string `json:"status"`
	Body      string `json:"body"`
	CreatedBy string `json:"-"`
}

// Incident is an incident or a planned maintenance, with its timeline newest first.
type Incident struct {
	ID         int64    `json:"id"`
	Kind       string   `json:"kind"`
	Title      string   `json:"title"`
	Impact     string   `json:"impact"`
	Status     string   `json:"status"`
	Starts     int64    `json:"starts_ms"`
	Ends       *int64   `json:"ends_ms,omitempty"`
	Resolved   *int64   `json:"resolved_ms,omitempty"`
	Created    int64    `json:"created_ms"`
	Components []int64  `json:"components"`
	Updates    []Update `json:"updates"`
}

// open says whether an incident still affects its components at t: an incident until resolved, a
// maintenance from its start until its end or until completed.
func (in Incident) open(t int64) bool {
	if in.Resolved != nil && *in.Resolved <= t {
		return false
	}
	if in.Kind == "maintenance" {
		return in.Starts <= t && (in.Ends == nil || t < *in.Ends)
	}
	return in.Starts <= t
}

// effective is a maintenance's status by the clock: scheduled before it starts, completed after it ends.
func (in Incident) effective(t int64) string {
	if in.Kind != "maintenance" || in.Status == "completed" {
		return in.Status
	}
	switch {
	case t < in.Starts:
		return "scheduled"
	case in.Ends != nil && t >= *in.Ends:
		return "completed"
	}
	return "in_progress"
}

// Incidents lists incidents and maintenance that were open at some point since since (unix ms), or are
// still to come, newest first.
func (s *Service) Incidents(since int64) ([]Incident, error) {
	rows, err := s.DB.Query(`SELECT id, kind, title, impact, status, starts, ends, resolved, created FROM incidents
		WHERE resolved IS NULL OR resolved >= ? OR (ends IS NOT NULL AND ends >= ?) ORDER BY starts DESC, id DESC`, since, since)
	if err != nil {
		return nil, err
	}
	var out []Incident
	for rows.Next() {
		var in Incident
		var ends, resolved sql.NullInt64
		if err := rows.Scan(&in.ID, &in.Kind, &in.Title, &in.Impact, &in.Status, &in.Starts, &ends, &resolved, &in.Created); err != nil {
			rows.Close()
			return nil, err
		}
		if ends.Valid {
			in.Ends = &ends.Int64
		}
		if resolved.Valid {
			in.Resolved = &resolved.Int64
		}
		out = append(out, in)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if err := s.fill(&out[i]); err != nil {
			return nil, err
		}
	}
	if out == nil {
		out = []Incident{}
	}
	return out, nil
}

func (s *Service) fill(in *Incident) error {
	in.Components = []int64{}
	rows, err := s.DB.Query(`SELECT component_id FROM incident_components WHERE incident_id = ? ORDER BY component_id`, in.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		in.Components = append(in.Components, id)
	}
	rows.Close()
	in.Updates = []Update{}
	rows, err = s.DB.Query(`SELECT at, status, body, created_by FROM incident_updates WHERE incident_id = ? ORDER BY at DESC, id DESC`, in.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var u Update
		if err := rows.Scan(&u.At, &u.Status, &u.Body, &u.CreatedBy); err != nil {
			return err
		}
		in.Updates = append(in.Updates, u)
	}
	return rows.Err()
}

func (s *Service) Incident(id int64) (Incident, error) {
	var in Incident
	var ends, resolved sql.NullInt64
	err := s.DB.QueryRow(`SELECT id, kind, title, impact, status, starts, ends, resolved, created FROM incidents WHERE id = ?`, id).
		Scan(&in.ID, &in.Kind, &in.Title, &in.Impact, &in.Status, &in.Starts, &ends, &resolved, &in.Created)
	if errors.Is(err, sql.ErrNoRows) {
		return in, ErrNotFound
	} else if err != nil {
		return in, err
	}
	if ends.Valid {
		in.Ends = &ends.Int64
	}
	if resolved.Valid {
		in.Resolved = &resolved.Int64
	}
	return in, s.fill(&in)
}

// NewIncident is what an incident or a maintenance starts with: its first update is Body.
type NewIncident struct {
	Kind       string  `json:"kind"`
	Title      string  `json:"title"`
	Impact     string  `json:"impact"`
	Status     string  `json:"status"`
	Body       string  `json:"body"`
	Starts     int64   `json:"starts_ms"`
	Ends       *int64  `json:"ends_ms"`
	Components []int64 `json:"components"`
	// Notify mails the subscribers; on by default in the dashboard.
	Notify bool `json:"notify"`
}

func (s *Service) checkStatus(kind, status string) error {
	list := incidentStatuses
	if kind == "maintenance" {
		list = maintenanceStatuses
	}
	if !slices.Contains(list, status) {
		return fmt.Errorf("%w: a %s's status is one of %s", ErrInvalid, kind, strings.Join(list, ", "))
	}
	return nil
}

// Create opens an incident or schedules a maintenance, and mails the subscribers when asked.
func (s *Service) Create(actor string, n NewIncident) (Incident, error) {
	now := s.now().UnixMilli()
	n.Title, n.Body = strings.TrimSpace(n.Title), strings.TrimSpace(n.Body)
	if n.Kind == "" {
		n.Kind = "incident"
	}
	if n.Status == "" {
		n.Status = map[string]string{"incident": "investigating", "maintenance": "scheduled"}[n.Kind]
	}
	if n.Impact == "" {
		n.Impact = map[string]string{"incident": "minor", "maintenance": "none"}[n.Kind]
	}
	switch {
	case n.Kind != "incident" && n.Kind != "maintenance":
		return Incident{}, fmt.Errorf("%w: kind is incident or maintenance", ErrInvalid)
	case n.Title == "" || len(n.Title) > 200:
		return Incident{}, fmt.Errorf("%w: the title is 1 to 200 characters", ErrInvalid)
	case n.Body == "" || len(n.Body) > 5000:
		return Incident{}, fmt.Errorf("%w: the message is 1 to 5000 characters", ErrInvalid)
	case !slices.Contains(impacts, n.Impact):
		return Incident{}, fmt.Errorf("%w: impact is none, minor, major or critical", ErrInvalid)
	case n.Kind == "maintenance" && (n.Starts == 0 || n.Ends == nil || *n.Ends <= n.Starts):
		return Incident{}, fmt.Errorf("%w: a maintenance needs a start and an end after it", ErrInvalid)
	}
	if err := s.checkStatus(n.Kind, n.Status); err != nil {
		return Incident{}, err
	}
	if n.Kind == "incident" && (n.Starts == 0 || n.Starts > now) {
		n.Starts = now
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return Incident{}, err
	}
	defer tx.Rollback()
	var resolved any
	if n.Status == "resolved" || n.Status == "completed" {
		resolved = now
	}
	res, err := tx.Exec(`INSERT INTO incidents (kind, title, impact, status, starts, ends, resolved, created, created_by) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		n.Kind, n.Title, n.Impact, n.Status, n.Starts, n.Ends, resolved, now, actor)
	if err != nil {
		return Incident{}, err
	}
	id, _ := res.LastInsertId()
	if err := setComponents(tx, id, n.Components); err != nil {
		return Incident{}, err
	}
	if _, err := tx.Exec(`INSERT INTO incident_updates (incident_id, at, status, body, created_by) VALUES (?, ?, ?, ?, ?)`, id, now, n.Status, n.Body, actor); err != nil {
		return Incident{}, err
	}
	if err := tx.Commit(); err != nil {
		return Incident{}, err
	}
	in, err := s.Incident(id)
	if err == nil && n.Notify {
		s.announce(in, true)
	}
	return in, err
}

func setComponents(tx *sql.Tx, id int64, components []int64) error {
	if _, err := tx.Exec(`DELETE FROM incident_components WHERE incident_id = ?`, id); err != nil {
		return err
	}
	for _, c := range components {
		var n int
		tx.QueryRow(`SELECT count(*) FROM status_components WHERE id = ?`, c).Scan(&n)
		if n == 0 {
			return fmt.Errorf("%w: no component %d", ErrInvalid, c)
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO incident_components (incident_id, component_id) VALUES (?, ?)`, id, c); err != nil {
			return err
		}
	}
	return nil
}

// PostUpdate is a new post on an incident's timeline: its status (resolved or completed closes it) and a
// message. Impact and components change with it when given.
type PostUpdate struct {
	Status     string  `json:"status"`
	Body       string  `json:"body"`
	Impact     string  `json:"impact"`
	Components []int64 `json:"components"`
	Notify     bool    `json:"notify"`
}

func (s *Service) Post(actor string, id int64, u PostUpdate) (Incident, error) {
	in, err := s.Incident(id)
	if err != nil {
		return in, err
	}
	u.Body = strings.TrimSpace(u.Body)
	if u.Body == "" || len(u.Body) > 5000 {
		return in, fmt.Errorf("%w: the message is 1 to 5000 characters", ErrInvalid)
	}
	if err := s.checkStatus(in.Kind, u.Status); err != nil {
		return in, err
	}
	if u.Impact != "" && !slices.Contains(impacts, u.Impact) {
		return in, fmt.Errorf("%w: impact is none, minor, major or critical", ErrInvalid)
	}
	if u.Impact == "" {
		u.Impact = in.Impact
	}
	now := s.now().UnixMilli()
	tx, err := s.DB.Begin()
	if err != nil {
		return in, err
	}
	defer tx.Rollback()
	var resolved any
	if u.Status == "resolved" || u.Status == "completed" {
		resolved = now
	}
	if _, err := tx.Exec(`UPDATE incidents SET status = ?, impact = ?, resolved = ? WHERE id = ?`, u.Status, u.Impact, resolved, id); err != nil {
		return in, err
	}
	if u.Components != nil {
		if err := setComponents(tx, id, u.Components); err != nil {
			return in, err
		}
	}
	if _, err := tx.Exec(`INSERT INTO incident_updates (incident_id, at, status, body, created_by) VALUES (?, ?, ?, ?, ?)`, id, now, u.Status, u.Body, actor); err != nil {
		return in, err
	}
	if err := tx.Commit(); err != nil {
		return in, err
	}
	in, err = s.Incident(id)
	if err == nil && u.Notify {
		s.announce(in, false)
	}
	return in, err
}

func (s *Service) DeleteIncident(id int64) error {
	res, err := s.DB.Exec(`DELETE FROM incidents WHERE id = ?`, id)
	return oneRow(res, err)
}

// View is the public page.
type View struct {
	Title       string          `json:"title"`
	Description string          `json:"description"`
	State       string          `json:"state"`
	Components  []ViewComponent `json:"components"`
	// Active are open incidents and maintenance in progress; Upcoming, maintenance still to start;
	// Recent, incidents and maintenance closed in the last 14 days.
	Active      []Incident   `json:"active"`
	Upcoming    []Incident   `json:"upcoming"`
	Recent      []Incident   `json:"recent"`
	Deployments []ViewDeploy `json:"deployments"`
	Days        []string     `json:"days"`
	Updated     int64        `json:"updated_ms"`
}

type ViewComponent struct {
	ID          int64    `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	State       string   `json:"state"`
	Deploying   bool     `json:"deploying,omitempty"`
	History     []Day    `json:"history"`
	Uptime      *float64 `json:"uptime_pct,omitempty"`
}

// Day is one day of a component's history: the share of checks that passed, for a component that follows
// a check, and the worst incident or maintenance open on it that day.
type Day struct {
	Uptime *float64 `json:"uptime_pct,omitempty"`
	Worst  string   `json:"worst,omitempty"`
}

type ViewDeploy struct {
	Target     string  `json:"target"`
	Started    int64   `json:"started_ms"`
	Components []int64 `json:"components"`
}

// Public is the page as anyone sees it; ErrDisabled when it is not published.
func (s *Service) Public(ctx context.Context) (View, error) {
	page, err := s.Page()
	if err != nil {
		return View{}, err
	}
	if !page.Enabled {
		return View{}, ErrDisabled
	}
	if page.Auto {
		s.maybeSync()
	}
	return s.view(ctx, page)
}

// Preview is the page as it would be published, for its admins.
func (s *Service) Preview(ctx context.Context) (View, error) {
	page, err := s.Page()
	if err != nil {
		return View{}, err
	}
	return s.view(ctx, page)
}

func (s *Service) view(ctx context.Context, page Page) (View, error) {
	now := s.now()
	nowMs := now.UnixMilli()
	v := View{Title: page.Title, Description: page.Description, State: Operational, Updated: nowMs,
		Active: []Incident{}, Upcoming: []Incident{}, Recent: []Incident{}, Deployments: []ViewDeploy{}, Components: []ViewComponent{}}
	comps, err := s.Components()
	if err != nil {
		return v, err
	}
	first := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -(History - 1))
	for d := 0; d < History; d++ {
		v.Days = append(v.Days, first.AddDate(0, 0, d).Format("2006-01-02"))
	}
	incidents, err := s.Incidents(first.UnixMilli())
	if err != nil {
		return v, err
	}
	for _, in := range incidents {
		in.Status = in.effective(nowMs)
		switch {
		case in.open(nowMs):
			v.Active = append(v.Active, in)
		case in.Kind == "maintenance" && in.Starts > nowMs && in.Resolved == nil:
			v.Upcoming = append(v.Upcoming, in)
		case closedAt(in) >= now.Add(-14*24*time.Hour).UnixMilli():
			v.Recent = append(v.Recent, in)
		}
	}
	slices.Reverse(v.Upcoming)
	alarms, _ := s.alarms()
	groups, _ := s.groups()
	sources := map[string]store.Source{}
	for _, src := range s.Store.Sources() {
		sources[src.Name] = src
	}
	var running []deploy.Deployment
	if page.ShowDeployments && s.Deploys != nil {
		running, _ = s.Deploys()
	}
	deploying := map[int64]bool{}
	for _, c := range comps {
		vc := ViewComponent{ID: c.ID, Name: c.Name, Description: c.Description}
		vc.State = s.followed(c, now, alarms, groups, sources)
		for _, in := range v.Active {
			if slices.Contains(in.Components, c.ID) {
				if in.Kind == "maintenance" {
					vc.State = worse(vc.State, Maintenance)
				} else {
					vc.State = worse(vc.State, impactState[in.Impact])
				}
			}
		}
		if c.Override != "" {
			vc.State = c.Override
		}
		for _, d := range running {
			if covers(c, d.Scope, groups) {
				vc.Deploying, deploying[c.ID] = true, true
			}
		}
		vc.History, vc.Uptime = s.history(ctx, c, first, now, incidents)
		v.State = worse(v.State, vc.State)
		v.Components = append(v.Components, vc)
	}
	for _, d := range running {
		vd := ViewDeploy{Target: d.Target, Started: d.StartedMs, Components: []int64{}}
		for _, c := range comps {
			if covers(c, d.Scope, groups) {
				vd.Components = append(vd.Components, c.ID)
			}
		}
		if len(vd.Components) > 0 {
			v.Deployments = append(v.Deployments, vd)
		}
	}
	if v.State == Unknown {
		v.State = Operational
	}
	return v, nil
}

func closedAt(in Incident) int64 {
	if in.Resolved != nil {
		return *in.Resolved
	}
	if in.Ends != nil {
		return *in.Ends
	}
	return in.Starts
}

func (s *Service) alarms() ([]alarm.Alarm, error) {
	if s.Alarms == nil {
		return nil, nil
	}
	return s.Alarms()
}

func (s *Service) groups() (map[string]string, error) {
	if s.Groups == nil {
		return map[string]string{}, nil
	}
	return s.Groups()
}

// covers says whether a deployment's scope reaches what a component follows.
func covers(c Component, sc deploy.Scope, groups map[string]string) bool {
	switch c.Kind {
	case "probe":
		return sc.Covers(alarm.ProbeSource+"/"+c.Ref, groups)
	case "source":
		return sc.Covers(c.Ref, groups)
	case "group":
		return slices.Contains(sc.Groups, c.Ref)
	}
	return false
}

// followed is the state of what a component follows, before incidents: a check's last result and its
// alarm; a source's freshness and its alarms; the worst of a group's sources.
func (s *Service) followed(c Component, now time.Time, alarms []alarm.Alarm, groups map[string]string, sources map[string]store.Source) string {
	firing := func(source string) bool {
		for _, a := range alarms {
			if a.Source == source && a.State == alarm.StateFiring {
				return true
			}
		}
		return false
	}
	sourceState := func(name string) string {
		src, ok := sources[name]
		if !ok {
			return Unknown
		}
		silence := SourceSilence
		if strings.HasPrefix(name, "ecs-service:") {
			silence = ServiceSilence
		}
		if now.Sub(time.UnixMilli(src.LastPush)) > silence {
			return MajorOutage
		}
		if firing(name) {
			return Degraded
		}
		return Operational
	}
	switch c.Kind {
	case "probe":
		if firing(alarm.ProbeSource + "/" + c.Ref) {
			return MajorOutage
		}
		series, err := s.Store.Query(context.Background(), now.Add(-10*time.Minute).UnixMilli(), now.UnixMilli(),
			labels.MustNewMatcher(labels.MatchEqual, store.NameLabel, "probe.up"),
			labels.MustNewMatcher(labels.MatchEqual, "source", alarm.ProbeSource),
			labels.MustNewMatcher(labels.MatchEqual, "probe", c.Ref))
		if err != nil || len(series) == 0 || len(series[0].Points) == 0 {
			return Unknown
		}
		if pts := series[0].Points; pts[len(pts)-1].V < 1 {
			return MajorOutage
		}
		return Operational
	case "source":
		return sourceState(c.Ref)
	case "group":
		var n, down int
		state := Unknown
		for name, g := range groups {
			if g != c.Ref {
				continue
			}
			n++
			st := sourceState(name)
			if st == MajorOutage {
				down++
			} else {
				state = worse(state, st)
			}
		}
		switch {
		case n == 0:
			return Unknown
		case down == n:
			return MajorOutage
		case down > 0:
			return worse(state, PartialOutage)
		}
		return state
	}
	return Operational
}

// history is a component's last days: a check's share of passing results per day (raw samples for the
// last two days, the hour rollups before), and the worst incident or maintenance open on it each day.
func (s *Service) history(ctx context.Context, c Component, first, now time.Time, incidents []Incident) ([]Day, *float64) {
	days := make([]Day, History)
	for i := range days {
		start := first.AddDate(0, 0, i).UnixMilli()
		end := first.AddDate(0, 0, i+1).UnixMilli()
		for _, in := range incidents {
			if !slices.Contains(in.Components, c.ID) || in.Starts >= end || closedAt(in) < start && (in.Resolved != nil || in.Ends != nil) {
				continue
			}
			if in.Kind == "maintenance" && in.Starts > now.UnixMilli() {
				continue
			}
			w := impactState[in.Impact]
			if in.Kind == "maintenance" {
				w = Maintenance
			}
			days[i].Worst = worse(days[i].Worst, w)
		}
	}
	if c.Kind == "manual" {
		// Set by hand, it has no data of its own: from the day it was added, a day without an incident is
		// an up day, rather than a day with nothing to show.
		added := time.Unix(c.Created, 0).UTC().Truncate(24 * time.Hour)
		for i := range days {
			if d := first.AddDate(0, 0, i); !d.Before(added) && !d.After(now) && days[i].Worst == "" {
				up := 100.0
				days[i].Uptime = &up
			}
		}
		return days, nil
	}
	hours := s.hourly(ctx, c, first, now)
	if len(hours) == 0 {
		return days, nil
	}
	sum, count := make([]float64, History), make([]float64, History)
	for h, t := range hours {
		if d := int(time.UnixMilli(h).UTC().Sub(first) / (24 * time.Hour)); d >= 0 && d < History {
			sum[d] += t.pass
			count[d] += t.total
		}
	}
	var tSum, tCount float64
	for i := range days {
		if count[i] > 0 {
			u := math.Round(1000*sum[i]/count[i]) / 10
			days[i].Uptime = &u
			tSum += sum[i]
			tCount += count[i]
		}
	}
	if tCount == 0 {
		return days, nil
	}
	total := math.Round(10000*tSum/tCount) / 100
	return days, &total
}

// tally is one hour of a component's history: how much of it passed, of how much was measured.
type tally struct{ pass, total float64 }

// hourly is a component's history an hour at a time, from the hour rollups up to yesterday and the raw
// samples since:
//   - an uptime check: its passing results over its results;
//   - an ECS service: the hours it had at least one task running throughout;
//   - a host or an app: the hours it pushed in, from its first; an hour without a push is down;
//   - a group: the average of its members.
func (s *Service) hourly(ctx context.Context, c Component, first, now time.Time) map[int64]tally {
	recent := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	hour := func(t int64) int64 { return t - t%int64(time.Hour/time.Millisecond) }
	type reading struct {
		rollup string // the aggregate read from the hour tier
		fold   func(map[int64]tally, int64, float64)
	}
	read := func(r reading, m ...*labels.Matcher) map[int64]tally {
		out := map[int64]tally{}
		if s.Hour != nil {
			series, _ := s.Hour.Query(ctx, first.UnixMilli(), recent.UnixMilli()-1, append(m, labels.MustNewMatcher(labels.MatchEqual, rollup.AggLabel, r.rollup))...)
			for _, sr := range series {
				for _, p := range sr.Points {
					r.fold(out, hour(p.T), p.V)
				}
			}
		}
		if raw, err := s.Store.Query(ctx, recent.UnixMilli(), now.UnixMilli(), m...); err == nil {
			rawHours := map[int64]tally{}
			for _, sr := range raw {
				for _, p := range sr.Points {
					h := hour(p.T)
					t := rawHours[h]
					switch r.rollup {
					case "min": // a service: the hour is up while every reading has a task
						if t.total == 0 {
							t = tally{1, 1}
						}
						if p.V < 1 {
							t.pass = 0
						}
					default: // pushed in that hour
						t = tally{1, 1}
					}
					rawHours[h] = t
				}
			}
			for h, t := range rawHours {
				out[h] = t
			}
		}
		return out
	}
	name := func(metric string) *labels.Matcher {
		return labels.MustNewMatcher(labels.MatchEqual, store.NameLabel, metric)
	}
	source := func(ref string) map[int64]tally {
		if strings.HasPrefix(ref, "ecs-service:") {
			return read(reading{"min", func(m map[int64]tally, h int64, v float64) {
				up := 0.0
				if v >= 1 {
					up = 1
				}
				m[h] = tally{up, 1}
			}}, name("ecs.service.tasks_running"), labels.MustNewMatcher(labels.MatchEqual, "source", ref))
		}
		// One of the source's own series, which every push carries: a host's CPU, or else the first metric
		// it has pushed lately. (The collector's own record of each push is not rolled up.)
		metric := "host.cpu.seconds"
		if ms, _ := s.Store.MetricNames(ctx, ref, now.Add(-72*time.Hour).UnixMilli(), now.UnixMilli()); len(ms) > 0 && !slices.Contains(ms, metric) {
			slices.Sort(ms)
			metric = ms[0]
			for _, m := range ms {
				if m != store.SeqMetric {
					metric = m
					break
				}
			}
		}
		pushed := read(reading{"count", func(m map[int64]tally, h int64, v float64) {
			if v > 0 {
				m[h] = tally{1, 1}
			}
		}}, name(metric), labels.MustNewMatcher(labels.MatchEqual, "source", ref))
		// From its first push to the last whole hour, an hour with no push is an hour down.
		firstHour := int64(math.MaxInt64)
		for h := range pushed {
			firstHour = min(firstHour, h)
		}
		for h := firstHour; h < hour(now.UnixMilli()) && firstHour != math.MaxInt64; h += int64(time.Hour / time.Millisecond) {
			if _, ok := pushed[h]; !ok {
				pushed[h] = tally{0, 1}
			}
		}
		return pushed
	}
	switch c.Kind {
	case "probe":
		checks := map[int64]tally{}
		if s.Hour != nil {
			series, _ := s.Hour.Query(ctx, first.UnixMilli(), recent.UnixMilli()-1, name("probe.up"),
				labels.MustNewMatcher(labels.MatchEqual, "source", alarm.ProbeSource), labels.MustNewMatcher(labels.MatchEqual, "probe", c.Ref))
			for _, sr := range series {
				agg := sr.Labels.Get(rollup.AggLabel)
				for _, p := range sr.Points {
					t := checks[hour(p.T)]
					switch agg {
					case "sum":
						t.pass += p.V
					case "count":
						t.total += p.V
					}
					checks[hour(p.T)] = t
				}
			}
		}
		if raw, err := s.Store.Query(ctx, recent.UnixMilli(), now.UnixMilli(), name("probe.up"),
			labels.MustNewMatcher(labels.MatchEqual, "source", alarm.ProbeSource), labels.MustNewMatcher(labels.MatchEqual, "probe", c.Ref)); err == nil {
			for _, sr := range raw {
				for _, p := range sr.Points {
					t := checks[hour(p.T)]
					t.pass += p.V
					t.total++
					checks[hour(p.T)] = t
				}
			}
		}
		return checks
	case "source":
		return source(c.Ref)
	case "group":
		groups, _ := s.groups()
		sum := map[int64]tally{}
		for member, g := range groups {
			if g != c.Ref {
				continue
			}
			for h, t := range source(member) {
				x := sum[h]
				if t.total > 0 {
					x.pass += t.pass / t.total
					x.total++
				}
				sum[h] = x
			}
		}
		for h, t := range sum {
			if t.total > 0 {
				sum[h] = tally{t.pass / t.total, 1}
			}
		}
		return sum
	}
	return nil
}

// Subscriber is someone getting the page's email.
type Subscriber struct {
	ID          int64  `json:"id"`
	Email       string `json:"email"`
	Confirmed   bool   `json:"confirmed"`
	Incidents   bool   `json:"incidents"`
	Maintenance bool   `json:"maintenance"`
	Deployments bool   `json:"deployments"`
	Created     int64  `json:"created"`
}

// MaxSubscribers caps a page's subscribers, confirmed or waiting.
const MaxSubscribers = 10000

// ConfirmWithin is how long a subscription waits for its confirmation before it is dropped.
const ConfirmWithin = 48 * time.Hour

func newToken() (string, []byte) {
	var b [24]byte
	rand.Read(b[:])
	t := "wtu_" + base64.RawURLEncoding.EncodeToString(b[:])
	h := sha256.Sum256([]byte(t))
	return t, h[:]
}

func tokenHash(t string) []byte {
	h := sha256.Sum256([]byte(t))
	return h[:]
}

func (s *Service) link(path string) string { return s.PageURL() + path }

// PageURL is where the page is: Address + "/status" when the organization has an address of its own, else
// its own subdomain or path on the collector.
func (s *Service) PageURL() string {
	if s.Address != "" {
		return s.Address + "/status"
	}
	page, _ := s.Page()
	return s.URL(page.Slug)
}

// URL is where a page with an address is: its own subdomain when the collector serves them, else a path on
// the collector.
func (s *Service) URL(slug string) string {
	if s.Domain != "" {
		// The collector's own scheme and port: https and 443 on a real collector, plain http and a port in
		// development.
		scheme, port := "https", ""
		if u, err := url.Parse(s.BaseURL); err == nil && u.Scheme != "" {
			scheme, port = u.Scheme, u.Port()
		}
		host := slug + "." + s.Domain
		if port != "" {
			host += ":" + port
		}
		return scheme + "://" + host
	}
	return s.BaseURL + "/status/" + slug
}

// Reserved are addresses no page may take: as subdomains they would look like the service's own.
var Reserved = []string{"www", "api", "app", "admin", "auth", "mail", "smtp", "imap", "pop", "ftp", "status", "watchtower",
	"signin", "login", "signup", "docs", "help", "support", "cdn", "assets", "static", "dashboard", "console", "ns1", "ns2"}

// Subscribe asks an address to confirm a subscription to the kinds of email chosen. An address already
// confirmed gets a note with its unsubscribe link instead, so nobody can change another's choices. The
// answer is the same either way.
func (s *Service) Subscribe(email string, incidents, maintenance, deployments bool) error {
	page, err := s.Page()
	if err != nil {
		return err
	}
	if !page.Enabled {
		return ErrDisabled
	}
	a, err := mail.ParseAddress(strings.TrimSpace(email))
	if err != nil || a.Name != "" {
		return fmt.Errorf("%w: not an email address", ErrInvalid)
	}
	email = strings.ToLower(a.Address)
	if !incidents && !maintenance && !deployments {
		return fmt.Errorf("%w: choose at least one kind of email", ErrInvalid)
	}
	now := s.now()
	s.DB.Exec(`DELETE FROM status_subscribers WHERE confirmed = 0 AND created < ?`, now.Add(-ConfirmWithin).Unix())
	token, h := newToken()
	var confirmed bool
	err = s.DB.QueryRow(`SELECT confirmed FROM status_subscribers WHERE email = ?`, email).Scan(&confirmed)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		var n int
		s.DB.QueryRow(`SELECT count(*) FROM status_subscribers`).Scan(&n)
		if n >= MaxSubscribers {
			return fmt.Errorf("%w: this page has as many subscribers as it can take", ErrInvalid)
		}
		if _, err := s.DB.Exec(`INSERT INTO status_subscribers (email, token_hash, incidents, maintenance, deployments, created) VALUES (?, ?, ?, ?, ?, ?)`,
			email, h, incidents, maintenance, deployments, now.Unix()); err != nil {
			return err
		}
	case err != nil:
		return err
	case !confirmed:
		if _, err := s.DB.Exec(`UPDATE status_subscribers SET token_hash = ?, incidents = ?, maintenance = ?, deployments = ?, created = ? WHERE email = ?`,
			h, incidents, maintenance, deployments, now.Unix(), email); err != nil {
			return err
		}
	default:
		var id int64
		s.DB.QueryRow(`SELECT id FROM status_subscribers WHERE email = ?`, email).Scan(&id)
		unsub, err := s.unsubscribeToken(id, email)
		if err != nil {
			return err
		}
		return s.Mail.Send(wtmail.Message{To: email, Subject: "You're subscribed to " + page.Title + " status",
			Body: "This address already gets " + page.Title + "'s status email.\n\nTo stop, open:\n" + s.link("/unsubscribe?token="+unsub) + "\n"})
	}
	var kinds []string
	for k, on := range map[string]bool{"incidents": incidents, "planned maintenance": maintenance, "deployments": deployments} {
		if on {
			kinds = append(kinds, k)
		}
	}
	slices.Sort(kinds)
	return s.Mail.Send(wtmail.Message{To: email, Subject: "Confirm your subscription to " + page.Title + " status",
		Body: "Confirm that you want email about " + page.Title + "'s " + strings.Join(kinds, ", ") + ":\n" + s.link("/confirm?token="+token) +
			"\n\nThe link works for 48 hours. If you did not ask for this, ignore it and nothing more will come.\n"})
}

// Confirm turns a waiting subscription on.
func (s *Service) Confirm(token string) (string, error) {
	var email string
	err := s.DB.QueryRow(`SELECT email FROM status_subscribers WHERE token_hash = ? AND (confirmed = 1 OR created >= ?)`,
		tokenHash(token), s.now().Add(-ConfirmWithin).Unix()).Scan(&email)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	} else if err != nil {
		return "", err
	}
	_, err = s.DB.Exec(`UPDATE status_subscribers SET confirmed = 1 WHERE token_hash = ?`, tokenHash(token))
	return email, err
}

// key is the page's secret for unsubscribe links, made on first use.
func (s *Service) key() ([]byte, error) {
	var k []byte
	err := s.DB.QueryRow(`SELECT key FROM status_keys WHERE id = 1`).Scan(&k)
	if errors.Is(err, sql.ErrNoRows) {
		k = make([]byte, 32)
		rand.Read(k)
		if _, err := s.DB.Exec(`INSERT OR IGNORE INTO status_keys (id, key) VALUES (1, ?)`, k); err != nil {
			return nil, err
		}
		return s.key()
	}
	return k, err
}

// unsubscribeToken is a subscriber's own unsubscribe link token, the same in every email they get, so an
// old email's link still works: their id and a MAC of it and their address.
func (s *Service) unsubscribeToken(id int64, email string) (string, error) {
	k, err := s.key()
	if err != nil {
		return "", err
	}
	m := hmac.New(sha256.New, k)
	fmt.Fprintf(m, "unsubscribe:%d:%s", id, email)
	return fmt.Sprintf("wtu_%d.%s", id, base64.RawURLEncoding.EncodeToString(m.Sum(nil))), nil
}

// Unsubscribe removes the subscription an unsubscribe link, or a confirmation link, was sent for.
func (s *Service) Unsubscribe(token string) (string, error) {
	var email string
	var id int64
	err := s.DB.QueryRow(`SELECT id, email FROM status_subscribers WHERE token_hash = ?`, tokenHash(token)).Scan(&id, &email)
	if errors.Is(err, sql.ErrNoRows) {
		idText, _, _ := strings.Cut(strings.TrimPrefix(token, "wtu_"), ".")
		id, _ = strconv.ParseInt(idText, 10, 64)
		if s.DB.QueryRow(`SELECT email FROM status_subscribers WHERE id = ?`, id).Scan(&email) != nil {
			return "", ErrNotFound
		}
		want, err := s.unsubscribeToken(id, email)
		if err != nil {
			return "", err
		}
		if !hmac.Equal([]byte(want), []byte(token)) {
			return "", ErrNotFound
		}
	} else if err != nil {
		return "", err
	}
	_, err = s.DB.Exec(`DELETE FROM status_subscribers WHERE id = ?`, id)
	return email, err
}

func (s *Service) Subscribers() ([]Subscriber, error) {
	rows, err := s.DB.Query(`SELECT id, email, confirmed, incidents, maintenance, deployments, created FROM status_subscribers ORDER BY email`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Subscriber{}
	for rows.Next() {
		var x Subscriber
		if err := rows.Scan(&x.ID, &x.Email, &x.Confirmed, &x.Incidents, &x.Maintenance, &x.Deployments, &x.Created); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func (s *Service) RemoveSubscriber(id int64) error {
	res, err := s.DB.Exec(`DELETE FROM status_subscribers WHERE id = ?`, id)
	return oneRow(res, err)
}

var statusWords = map[string]string{"investigating": "Investigating", "identified": "Identified", "monitoring": "Monitoring",
	"resolved": "Resolved", "scheduled": "Scheduled", "in_progress": "In progress", "completed": "Completed"}

// announce mails an incident's or maintenance's newest update to the subscribers who want that kind.
func (s *Service) announce(in Incident, opened bool) {
	page, err := s.Page()
	if err != nil || !page.Enabled || len(in.Updates) == 0 {
		return
	}
	u := in.Updates[0]
	kind := "incidents"
	subject := fmt.Sprintf("[%s status] %s: %s", page.Title, statusWords[u.Status], in.Title)
	if in.Kind == "maintenance" {
		kind = "maintenance"
		if opened {
			subject = fmt.Sprintf("[%s status] Planned maintenance: %s", page.Title, in.Title)
		}
	}
	body := u.Body + "\n"
	if in.Kind == "maintenance" && in.Ends != nil {
		body += fmt.Sprintf("\nFrom %s to %s.\n", time.UnixMilli(in.Starts).UTC().Format("Mon 2 Jan 15:04 MST"), time.UnixMilli(*in.Ends).UTC().Format("Mon 2 Jan 15:04 MST"))
	}
	if names := s.componentNames(in.Components); names != "" {
		body += "\nAffects: " + names + "\n"
	}
	go s.send(kind, subject, body)
}

func (s *Service) componentNames(ids []int64) string {
	comps, _ := s.Components()
	var names []string
	for _, c := range comps {
		if slices.Contains(ids, c.ID) {
			names = append(names, c.Name)
		}
	}
	return strings.Join(names, ", ")
}

// Deployment mails the subscribers who want deployments when a deployment that reaches one of the page's
// components starts or ends, if the page shows deployments.
func (s *Service) Deployment(d deploy.Deployment, event string) {
	page, err := s.Page()
	if err != nil || !page.Enabled || !page.ShowDeployments {
		return
	}
	comps, _ := s.Components()
	groups, _ := s.groups()
	var ids []int64
	for _, c := range comps {
		if covers(c, d.Scope, groups) {
			ids = append(ids, c.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	var subject string
	switch event {
	case "start":
		subject = fmt.Sprintf("[%s status] Deployment started: %s", page.Title, d.Target)
	case "done":
		subject = fmt.Sprintf("[%s status] Deployment finished: %s", page.Title, d.Target)
	default:
		return
	}
	go s.send("deployments", subject, "Affects: "+s.componentNames(ids)+"\n")
}

func (s *Service) send(kind, subject, body string) {
	col := map[string]string{"incidents": "incidents", "maintenance": "maintenance", "deployments": "deployments"}[kind]
	rows, err := s.DB.Query(`SELECT id, email FROM status_subscribers WHERE confirmed = 1 AND ` + col + ` = 1`)
	if err != nil {
		s.logger().Error("status subscribers", "err", err)
		return
	}
	type sub struct {
		id    int64
		email string
	}
	var to []sub
	for rows.Next() {
		var x sub
		rows.Scan(&x.id, &x.email)
		to = append(to, x)
	}
	rows.Close()
	for _, x := range to {
		token, err := s.unsubscribeToken(x.id, x.email)
		if err != nil {
			continue
		}
		email := x.email
		msg := body + "\n" + s.link("") + "\n\nUnsubscribe: " + s.link("/unsubscribe?token="+token) + "\n"
		if err := s.Mail.Send(wtmail.Message{To: email, Subject: subject, Body: msg}); err != nil {
			s.logger().Warn("status email", "to", email, "err", err)
		}
	}
}
