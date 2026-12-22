// Package tenant runs the collector's organizations. Each one has its own database (the home
// organization's is the collector's first, which also holds everyone's people and sessions), its own part
// of the shared store, and its own alarm engine, deployments, checks, live view and API server, all built
// on those, so nothing one organization's code can reach belongs to another.
package tenant

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/alarm"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/api"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/brand"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/deploy"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/ecsimport"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/events"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/live"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/mail"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/names"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/probe"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/rollup"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/sso"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/status"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

// Registry holds the running organizations.
type Registry struct {
	// Dir holds each organization's database but the home one's, as orgs/<id>.db.
	Dir string
	// People is the collector's first database: everyone's people and sessions, and the home
	// organization's own tables.
	People *sql.DB
	Store  *store.Store
	// Minute and Hour are the rollup tiers; nil leaves the host page to raw samples.
	Minute, Hour *rollup.Tier
	// HomeRules are the home organization's, from the rules file; HomeECSTasks is the database the ECS
	// import keeps tasks in, when it tracks them.
	HomeRules    *alarm.Rules
	HomeECSTasks *sql.DB
	// Multi turns organizations on: people can make, switch and delete them, and edit their rules.
	Multi bool
	// SignUp lets anyone make an organization with a confirmed address; it needs Multi.
	SignUp bool
	// DeployHooksPrivate lets deploy hooks call loopback and private addresses, and plain HTTP.
	DeployHooksPrivate bool
	// Limits apply to every organization but the home one.
	Limits *api.Limits

	BaseURL      string
	Mail         mail.Sender
	WebAuthn     *webauthn.WebAuthn
	Origin       string
	RawRetention time.Duration
	UI           http.Handler
	Logger       *slog.Logger
	Now          func() time.Time
	// ProbeClient is the home organization's HTTP client for checks; others get probe.PublicClient.
	ProbeClient *http.Client
	// Version is the collector's; AgentReleases the directory of agent tarballs it offers.
	Version string
	// Commit is the git commit the collector was built from, when known.
	Commit        string
	AgentReleases string
	// Brand is the collector's own name and art, for every organization's dashboard.
	Brand *brand.Brand
	// Domain, when set, gives each organization but the home one its own address, <handle>.<Domain>, where
	// its people sign in and its status page is /status; the home organization keeps Origin.
	Domain string
	// AlarmEvery is how often each organization's alarm engine evaluates; zero is alarm.Interval.
	AlarmEvery time.Duration
	// Ingest, when set, caps agent pushes in progress at once across every organization.
	Ingest *api.IngestGate
	// SSO, when set, is the OpenID Connect provider people may link their accounts to. Its callback is on
	// Origin, so with Domain set only the collector's own address offers it.
	SSO *sso.Client
	// Configure, when set, adjusts each organization's API server before it serves, for tests.
	Configure func(*api.Server)

	ctx     context.Context
	mu      sync.Mutex
	tenants map[int64]*Tenant
}

// Tenant is one running organization.
type Tenant struct {
	ID      int64
	DB      *sql.DB
	Auth    *auth.Service
	Store   store.Tenant
	Hub     *live.Hub
	Engine  *alarm.Engine
	Deploys *deploy.Service
	Events  *events.Store
	Retired *store.Retired
	Rules   *alarm.Rules
	Status  *status.Service
	Names   *names.Reported
	Server  *api.Server
	Handler http.Handler

	cancel context.CancelFunc
	done   sync.WaitGroup
}

func (r *Registry) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Registry) logger() *slog.Logger {
	if r.Logger != nil {
		return r.Logger
	}
	return slog.Default()
}

// Start opens every organization and starts its work, until ctx ends.
func (r *Registry) Start(ctx context.Context) error {
	r.ctx = ctx
	r.mu.Lock()
	r.tenants = map[int64]*Tenant{}
	r.mu.Unlock()
	home := &auth.Service{DB: r.People}
	orgs, err := home.AllOrgs()
	if err != nil {
		return err
	}
	for _, o := range orgs {
		if o.ID != 1 && r.Domain != "" {
			if _, err := status.EnsureHandle(r.People, o.ID, o.Name); err != nil {
				return err
			}
		}
		if _, err := r.open(o.ID); err != nil {
			return fmt.Errorf("organization %d: %w", o.ID, err)
		}
	}
	deleted, err := home.DeletedOrgs()
	if err != nil {
		return err
	}
	for _, id := range deleted {
		r.Store.Forget(store.OrgValue(id))
		go r.removeSeries(id)
	}
	return nil
}

// Home is the home organization.
func (r *Registry) Home() *Tenant { return r.Get(1) }

// Get is a running organization, opening one made since Start (a sign-up link makes one); nil when
// there is no such organization, or before Start.
func (r *Registry) Get(id int64) *Tenant {
	r.mu.Lock()
	t, started := r.tenants[id], r.tenants != nil
	r.mu.Unlock()
	if t != nil || !started {
		return t
	}
	if _, err := (&auth.Service{DB: r.People}).OrgName(id); err != nil {
		return nil
	}
	t, err := r.open(id)
	if err != nil {
		r.logger().Error("open organization", "org", id, "err", err)
		return nil
	}
	return t
}

// Handler routes each request to its organization's API server.
func (r *Registry) Handler() http.Handler {
	return &api.Router{Home: r.Home().Handler, Auth: r.Home().Auth, Org: func(id int64) http.Handler {
		if t := r.Get(id); t != nil {
			return t.Handler
		}
		return nil
	}, Domain: r.Domain, HomeURL: r.Origin, Slug: func(slug string) int64 {
		id, _ := status.OrgForSlug(r.People, slug)
		return id
	}}
}

// Stored hands a push to the live view of the organization it belongs to.
func (r *Registry) Stored(org, source string, batches []*pb.Batch) {
	id, err := strconv.ParseInt(org, 10, 64)
	if err != nil {
		return
	}
	r.mu.Lock()
	t := r.tenants[id]
	r.mu.Unlock()
	if t != nil {
		t.Hub.Stored(source, batches)
	}
}

// Named hands a name a source reported for itself to the organization it belongs to ("" for the home one).
func (r *Registry) Named(org, source, name string) {
	id := int64(1)
	if org != "" {
		var err error
		if id, err = strconv.ParseInt(org, 10, 64); err != nil {
			return
		}
	}
	r.mu.Lock()
	t := r.tenants[id]
	r.mu.Unlock()
	if t != nil {
		t.Names.Report(source, name)
	}
}

// LiveSources is how many sources the organizations' live hubs hold, together.
func (r *Registry) LiveSources() int {
	r.mu.Lock()
	hubs := make([]*live.Hub, 0, len(r.tenants))
	for _, t := range r.tenants {
		hubs = append(hubs, t.Hub)
	}
	r.mu.Unlock()
	n := 0
	for _, h := range hubs {
		if h != nil {
			n += h.Sources()
		}
	}
	return n
}

func (r *Registry) dbPath(id int64) string {
	return filepath.Join(r.Dir, "orgs", strconv.FormatInt(id, 10)+".db")
}

// open builds an organization's parts and starts its work. A second open of a running one returns it.
func (r *Registry) open(id int64) (*Tenant, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t := r.tenants[id]; t != nil {
		return t, nil
	}
	t := &Tenant{ID: id}
	var err error
	if id == 1 {
		t.DB = r.People
		t.Rules = r.HomeRules
		if t.Rules == nil {
			t.Rules = &alarm.Rules{}
		}
	} else {
		if err := os.MkdirAll(filepath.Dir(r.dbPath(id)), 0o700); err != nil {
			return nil, err
		}
		if t.DB, err = auth.OpenDB(r.dbPath(id)); err != nil {
			return nil, err
		}
		if t.Rules, err = savedRules(t.DB); err != nil {
			r.logger().Error("organization's saved rules", "org", id, "err", err)
			t.Rules = &alarm.Rules{}
		}
	}
	t.Auth = &auth.Service{DB: t.DB, Org: id, BaseURL: r.BaseURL, Mail: r.Mail, Now: r.now}
	if id != 1 {
		t.Auth.PeopleDB = r.People
	}
	t.Store = r.Store.Org(store.OrgValue(id))
	t.Hub = &live.Hub{}
	if t.Retired, err = store.OpenRetired(t.DB); err != nil {
		return nil, err
	}
	t.Events = &events.Store{DB: t.DB}
	if err := t.Events.Init(); err != nil {
		return nil, err
	}
	t.Names = &names.Reported{DB: t.DB, Groups: t.Auth.SourceGroups, Now: r.now, Logger: r.logger().With("org", id), Sources: func() []string {
		var out []string
		for _, src := range t.Store.Sources() {
			out = append(out, src.Name)
		}
		return out
	}}
	if err := r.build(t); err != nil {
		return nil, err
	}
	r.tenants[id] = t
	r.run(t)
	return t, nil
}

// build makes the parts that read the rules: the alarm engine, the deployments, and the API server.
func (r *Registry) build(t *Tenant) error {
	orgName := ""
	if t.ID != 1 {
		orgName, _ = t.Auth.OrgName(t.ID)
	}
	t.Engine = &alarm.Engine{OrgName: orgName, Retired: t.Retired.All, MustStay: t.Auth.MustStay, Ignore: ecsimport.Leftover, DB: t.DB, Store: t.Store, Rules: t.Rules, Mail: r.Mail,
		Groups: t.Auth.SourceGroups, ReportedName: t.Names.Of, People: t.Auth.EveryonesMail, Audit: t.Auth.Audit, Now: r.now, Logger: r.logger().With("org", t.ID)}
	if err := t.Engine.Init(); err != nil {
		return err
	}
	t.Deploys = &deploy.Service{DB: t.DB, Store: t.Store, Alarms: t.Engine, Events: t.Events, Groups: t.Auth.SourceGroups, Now: r.now, Logger: r.logger().With("org", t.ID),
		HooksPrivate: r.DeployHooksPrivate}
	t.Engine.Hold = t.Deploys.Holding
	t.Status = &status.Service{DB: t.DB, Org: t.ID, OrgName: orgName, Store: t.Store, Alarms: t.Engine.Current, Deploys: t.Deploys.Running,
		Groups: t.Auth.SourceGroups, Mail: r.Mail, BaseURL: r.BaseURL, Now: r.now, Logger: r.logger().With("org", t.ID)}
	if t.ID != 1 {
		t.Status.PeopleDB = r.People
	}
	rules := t.Rules
	t.Status.Probes = func() []string {
		var out []string
		for _, p := range rules.Probes.HTTP {
			out = append(out, p.Name)
		}
		for _, p := range rules.Probes.SQL {
			out = append(out, p.Name)
		}
		return out
	}
	// A task-mode computer comes and goes with its task; it is no thing for a public page.
	t.Status.Skip = func(source string) bool {
		groups, _ := t.Auth.SourceGroups()
		return groups[source] == auth.ComputersGroup
	}
	if r.Hour != nil {
		t.Status.Hour = r.Hour.Org(store.OrgValue(t.ID))
	}
	if t.Status.OrgName == "" {
		t.Status.OrgName, _ = t.Auth.OrgName(t.ID)
	}
	t.Deploys.OnEvent = t.Status.Deployment
	address, wa := r.Origin, r.WebAuthn
	if r.Domain != "" {
		address = r.URL(t.ID)
		t.Status.Address = address
		t.Auth.BaseURL = address
		if t.ID != 1 && r.WebAuthn != nil {
			// Passkeys belong to the collector's own name, which every address is under; this server takes
			// its own address as the origin of a ceremony.
			var err error
			if wa, err = api.NewWebAuthnFor(r.Origin, address); err != nil {
				return err
			}
		}
	}
	srv := &api.Server{Status: t.Status, Names: t.Names, Version: r.Version, Commit: r.Commit, AgentReleases: r.AgentReleases, Brand: r.Brand, HostMode: r.Domain != "", CookieDomain: r.cookieDomain(), Store: t.Store, Auth: t.Auth, Live: t.Hub, Alarms: t.Engine, Retired: t.Retired, Deploys: t.Deploys, Events: t.Events,
		RawRetention: r.RawRetention, WebAuthn: wa, Origin: address, Logger: r.logger(), UI: r.UI, Now: r.now, Ingest: r.Ingest}
	if r.Minute != nil {
		srv.Minute, srv.Hour = r.Minute.Org(store.OrgValue(t.ID)), r.Hour.Org(store.OrgValue(t.ID))
	}
	if t.ID == 1 {
		srv.ECSTasks = r.HomeECSTasks
	} else {
		srv.Limits = r.Limits
	}
	if r.SSO != nil && (r.Domain == "" || t.ID == 1) {
		srv.SSO = r.SSO
	}
	if r.Multi {
		srv.Orgs = r
		srv.SignUp = r.SignUp
	}
	if r.Configure != nil {
		r.Configure(srv)
	}
	t.Server, t.Handler = srv, srv.Handler()
	return nil
}

// run starts an organization's alarm engine, deployments and checks.
func (r *Registry) run(t *Tenant) {
	ctx, cancel := context.WithCancel(r.ctx)
	t.cancel = cancel
	// The home organization's checks may reach its own network; everyone else's reach the internet only.
	client := probe.PublicClient(probe.DefaultHTTPTimeout)
	if t.ID == 1 {
		client = r.ProbeClient
		if client == nil {
			client = &http.Client{Timeout: probe.DefaultHTTPTimeout}
		}
	}
	probes := &probe.Runner{Store: t.Store, Rules: t.Rules, Client: client, Logger: r.logger().With("org", t.ID)}
	t.done.Add(4)
	every := r.AlarmEvery
	if every == 0 {
		every = alarm.Interval
	}
	go func() { defer t.done.Done(); t.Engine.Run(ctx, every) }()
	go func() { defer t.done.Done(); t.Deploys.Run(ctx, deploy.TickEvery) }()
	go func() { defer t.done.Done(); probes.Run(ctx) }()
	go func() { defer t.done.Done(); t.Names.Run(ctx) }()
}

func (t *Tenant) stop() {
	if t.cancel != nil {
		t.cancel()
	}
	t.done.Wait()
}

// Started gives an organization made by the API its address and opens it.
func (r *Registry) Started(id int64) error {
	name, err := (&auth.Service{DB: r.People}).OrgName(id)
	if err != nil {
		return err
	}
	if r.Domain != "" {
		if _, err := status.EnsureHandle(r.People, id, name); err != nil {
			return err
		}
	}
	_, err = r.open(id)
	return err
}

// Delete stops an organization and removes its database, its series and its record.
func (r *Registry) Delete(ctx context.Context, id int64) error {
	if id == 1 {
		return errors.New("the home organization cannot be deleted")
	}
	r.mu.Lock()
	t := r.tenants[id]
	delete(r.tenants, id)
	r.mu.Unlock()
	if t != nil {
		t.stop()
		t.DB.Close()
	}
	people := &auth.Service{DB: r.People, Now: r.Now}
	if err := people.DeleteOrgRecord(id); err != nil {
		return err
	}
	if err := status.ForgetSlug(r.People, id); err != nil {
		return err
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(r.dbPath(id) + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	// Its series are out of reach now: no organization will have its id again. Removing them waits for
	// the store's compaction, which can take minutes, so it goes on after the answer, and again after a
	// restart until it is done.
	r.Store.Forget(store.OrgValue(id))
	go r.removeSeries(id)
	return nil
}

// removeSeries deletes a deleted organization's series from the store and the rollups, and marks it done.
func (r *Registry) removeSeries(id int64) {
	org := store.OrgValue(id)
	ctx := r.ctx
	err := r.Store.DeleteOrg(ctx, org)
	if err == nil && r.Minute != nil {
		err = r.Minute.DeleteOrg(ctx, org)
	}
	if err == nil && r.Hour != nil {
		err = r.Hour.DeleteOrg(ctx, org)
	}
	if err == nil {
		err = (&auth.Service{DB: r.People}).SeriesRemoved(id)
	}
	if err != nil && ctx.Err() == nil {
		r.logger().Error("removing a deleted organization's series", "org", id, "err", err)
		return
	}
	r.logger().Info("deleted organization's series removed", "org", id)
}

// Rules is an organization's rules as YAML. The home organization's come from the rules file and are not
// edited here.
func (r *Registry) Rules(id int64) (string, bool, error) {
	if id == 1 {
		return "", false, nil
	}
	t := r.Get(id)
	if t == nil {
		return "", false, auth.ErrNotFound
	}
	var yaml string
	err := t.DB.QueryRow(`SELECT yaml FROM rules_doc WHERE id = 1`).Scan(&yaml)
	if errors.Is(err, sql.ErrNoRows) {
		return "", true, nil
	}
	return yaml, true, err
}

// SetRules checks an organization's rules, saves them, and restarts its alarm engine and checks with them.
func (r *Registry) SetRules(id int64, yaml, actor string) error {
	if id == 1 {
		return errors.New("the home organization's rules are in its rules file")
	}
	rules, err := alarm.ParseTenantRules([]byte(yaml))
	if err != nil {
		return err
	}
	t := r.Get(id)
	if t == nil {
		return auth.ErrNotFound
	}
	if _, err := t.DB.Exec(`INSERT INTO rules_doc (id, yaml, updated_by, updated) VALUES (1, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET yaml = excluded.yaml, updated_by = excluded.updated_by, updated = excluded.updated`, yaml, actor, r.now().Unix()); err != nil {
		return err
	}
	t.Auth.Audit(actor, "rules", fmt.Sprintf("%d rules, %d checks", len(rules.Rules), len(rules.Probes.HTTP)))
	return r.restart(t, rules)
}

// Renamed rebuilds an organization's parts after its name changes, so its mail subjects and its status
// page's default title carry the new one at once.
func (r *Registry) Renamed(id int64) error {
	t := r.Get(id)
	if t == nil {
		return auth.ErrNotFound
	}
	return r.restart(t, t.Rules)
}

// restart stops an organization's work, builds its alarm engine, deployments, status page and API server
// again with rules, and starts them; on failure the old ones carry on.
func (r *Registry) restart(t *Tenant, rules *alarm.Rules) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	t.stop()
	next := &Tenant{ID: t.ID, DB: t.DB, Auth: t.Auth, Store: t.Store, Hub: t.Hub, Events: t.Events, Retired: t.Retired, Names: t.Names, Rules: rules}
	if err := r.build(next); err != nil {
		r.run(t)
		return err
	}
	r.tenants[t.ID] = next
	r.run(next)
	return nil
}

func savedRules(db *sql.DB) (*alarm.Rules, error) {
	var yaml string
	err := db.QueryRow(`SELECT yaml FROM rules_doc WHERE id = 1`).Scan(&yaml)
	if errors.Is(err, sql.ErrNoRows) {
		return &alarm.Rules{}, nil
	} else if err != nil {
		return nil, err
	}
	return alarm.ParseTenantRules([]byte(yaml))
}

// Close stops every organization's work and closes the databases of all but the home one.
func (r *Registry) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, t := range r.tenants {
		t.stop()
		if id != 1 {
			t.DB.Close()
		}
	}
}

// URL is an organization's address: the collector's own for the home organization, else its handle's
// subdomain of Domain. Without Domain every organization is at the collector's own.
func (r *Registry) URL(id int64) string {
	if r.Domain == "" || id == 1 {
		return r.Origin
	}
	return api.AddressURL(r.Origin, r.Domain, status.HandleOf(r.People, id))
}

// cookieDomain lets one sign-in work on every address under Domain. A single-label domain (localhost in
// development) cannot carry cookies for its subdomains, so each address signs in on its own there.
func (r *Registry) cookieDomain() string {
	if !strings.Contains(r.Domain, ".") {
		return ""
	}
	return r.Domain
}

// SetHandle gives an organization a new address and rebuilds it there.
func (r *Registry) SetHandle(id int64, handle string) error {
	if id == 1 {
		return errors.New("the home organization is at the collector's own address")
	}
	if err := status.SetHandle(r.People, id, handle); err != nil {
		return err
	}
	return r.Renamed(id)
}
