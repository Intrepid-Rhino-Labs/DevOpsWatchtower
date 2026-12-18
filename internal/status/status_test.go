package status

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/alarm"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/deploy"
	wtmail "github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/mail"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

type outbox struct {
	mu   sync.Mutex
	msgs []wtmail.Message
}

func (o *outbox) Send(m wtmail.Message) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.msgs = append(o.msgs, m)
	return nil
}

func (o *outbox) to(addr string) []wtmail.Message {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []wtmail.Message
	for _, m := range o.msgs {
		if m.To == addr {
			out = append(out, m)
		}
	}
	return out
}

// wait gives the background sends a moment.
func (o *outbox) wait(addr string, n int) []wtmail.Message {
	for i := 0; i < 100; i++ {
		if m := o.to(addr); len(m) >= n {
			return m
		}
		time.Sleep(10 * time.Millisecond)
	}
	return o.to(addr)
}

type rig struct {
	s      *Service
	st     *store.Store
	mail   *outbox
	now    time.Time
	alarms []alarm.Alarm
	groups map[string]string
	deploy []deploy.Deployment
	seq    uint64
}

func newRig(t *testing.T) *rig {
	t.Helper()
	db, err := auth.OpenDB(filepath.Join(t.TempDir(), "org.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	r := &rig{mail: &outbox{}, now: time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC), groups: map[string]string{}}
	opts := store.DefaultOptions()
	opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	opts.Now = func() time.Time { return r.now }
	r.st, err = store.Open(filepath.Join(t.TempDir(), "tsdb"), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.st.Close() })
	r.s = &Service{DB: db, Org: 1, OrgName: "Acme", Store: r.st, Mail: r.mail, BaseURL: "https://wt.example", Now: func() time.Time { return r.now },
		Alarms: func() ([]alarm.Alarm, error) { return r.alarms, nil }, Groups: func() (map[string]string, error) { return r.groups, nil },
		Deploys: func() ([]deploy.Deployment, error) { return r.deploy, nil }}
	if err := r.s.SetPage(Page{Enabled: true, Slug: "acme", Title: "Acme", ShowDeployments: true}); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *rig) push(t *testing.T, source, metric string, at time.Time, v float64, labels ...string) {
	t.Helper()
	r.seq++
	var ls []*pb.Label
	for i := 0; i < len(labels); i += 2 {
		ls = append(ls, &pb.Label{Name: labels[i], Value: labels[i+1]})
	}
	if _, err := r.st.Ingest(context.Background(), &pb.PushRequest{Source: source, Stream: "s-" + source, Batches: []*pb.Batch{{Seq: r.seq,
		Series: []*pb.Series{{Metric: metric, Labels: ls, TimestampsMs: []int64{at.UnixMilli()}, Values: []float64{v}}}}}}); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) view(t *testing.T) View {
	t.Helper()
	v, err := r.s.Public(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func state(v View, name string) string {
	for _, c := range v.Components {
		if c.Name == name {
			return c.State
		}
	}
	return "missing"
}

func TestPageAddressesAreUniqueAcrossOrganizations(t *testing.T) {
	r := newRig(t)
	other := &Service{DB: r.s.DB, Org: 2}
	// A second organization shares the first database for addresses; its own page is in a different row
	// space only in real use, so give it its own database here.
	db2, _ := auth.OpenDB(filepath.Join(t.TempDir(), "two.db"))
	defer db2.Close()
	other.DB, other.PeopleDB = db2, r.s.DB
	if err := other.SetPage(Page{Slug: "acme", Title: "Other"}); !errors.Is(err, ErrSlugTaken) {
		t.Errorf("taking another's address: %v", err)
	}
	if err := other.SetPage(Page{Slug: "other", Title: "Other"}); err != nil {
		t.Fatal(err)
	}
	if id, _ := OrgForSlug(r.s.DB, "OTHER"); id != 2 {
		t.Errorf("other's address belongs to %d", id)
	}
	for _, bad := range []string{"a", "-ab", "has space", "UPPER_", strings.Repeat("a", 41)} {
		if err := r.s.SetPage(Page{Slug: bad, Title: "x"}); !errors.Is(err, ErrInvalid) {
			t.Errorf("slug %q: %v", bad, err)
		}
	}
	r.s.SetPage(Page{Slug: "acme", Title: "Acme"})
	if _, err := r.s.Public(context.Background()); !errors.Is(err, ErrDisabled) {
		t.Errorf("unpublished page: %v", err)
	}
}

func TestComponentStatesFollowChecksSourcesAndIncidents(t *testing.T) {
	r := newRig(t)
	add := func(c Component) Component {
		c, err := r.s.AddComponent(c)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	site := add(Component{Name: "Website", Kind: "probe", Ref: "site"})
	api := add(Component{Name: "API", Kind: "source", Ref: "api-1"})
	add(Component{Name: "Workers", Kind: "group", Ref: "workers"})
	billing := add(Component{Name: "Billing", Kind: "manual"})
	if _, err := r.s.AddComponent(Component{Name: "x", Kind: "probe"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("a probe component with no probe: %v", err)
	}

	// Three passing checks and one failing earlier today; the last passes.
	for i, up := range []float64{1, 0, 1, 1} {
		r.push(t, alarm.ProbeSource, "probe.up", r.now.Add(time.Duration(i-4)*time.Minute), up, "probe", "site")
	}
	r.push(t, "api-1", "app.x", r.now.Add(-time.Minute), 1)
	r.push(t, "w-1", "app.x", r.now.Add(-time.Minute), 1)
	// w-2 last pushed an hour ago: the store stamps a push with its own clock.
	r.now = r.now.Add(-time.Hour)
	r.push(t, "w-2", "app.x", r.now, 1)
	r.now = r.now.Add(time.Hour)
	r.groups = map[string]string{"w-1": "workers", "w-2": "workers"}
	v := r.view(t)
	for name, want := range map[string]string{"Website": Operational, "API": Operational, "Workers": PartialOutage, "Billing": Operational} {
		if got := state(v, name); got != want {
			t.Errorf("%s = %s, want %s", name, got, want)
		}
	}
	if v.State != PartialOutage {
		t.Errorf("overall = %s", v.State)
	}
	if u := v.Components[0].History[History-1].Uptime; u == nil || *u != 75 {
		t.Errorf("today's uptime = %v, want 75", u)
	}
	if v.Days[History-1] != "2026-11-14" || len(v.Days) != History {
		t.Errorf("days end %v", v.Days[len(v.Days)-1])
	}

	// A failing check, and a firing alarm on the API, show at once.
	r.push(t, alarm.ProbeSource, "probe.up", r.now, 0, "probe", "site")
	r.alarms = []alarm.Alarm{{Rule: "errors", Source: "api-1", State: alarm.StateFiring}}
	v = r.view(t)
	if state(v, "Website") != MajorOutage || state(v, "API") != Degraded {
		t.Errorf("website %s, api %s", state(v, "Website"), state(v, "API"))
	}

	// A major incident on Billing; resolved, it leaves Billing operational and its day marked.
	in, err := r.s.Create("a@example.com", NewIncident{Title: "Payments failing", Impact: "major", Body: "Looking into it.", Components: []int64{billing.ID}})
	if err != nil {
		t.Fatal(err)
	}
	v = r.view(t)
	if state(v, "Billing") != PartialOutage || len(v.Active) != 1 || v.Active[0].Status != "investigating" {
		t.Errorf("billing %s, active %+v", state(v, "Billing"), v.Active)
	}
	r.now = r.now.Add(time.Hour)
	if _, err := r.s.Post("a@example.com", in.ID, PostUpdate{Status: "resolved", Body: "Fixed."}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.Post("a@example.com", in.ID, PostUpdate{Status: "scheduled", Body: "x"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("a maintenance status on an incident: %v", err)
	}
	v = r.view(t)
	if state(v, "Billing") != Operational || len(v.Active) != 0 || len(v.Recent) != 1 || len(v.Recent[0].Updates) != 2 {
		t.Errorf("after resolving: billing %s, recent %+v", state(v, "Billing"), v.Recent)
	}
	for _, c := range v.Components {
		if c.Name == "Billing" && c.History[History-1].Worst != PartialOutage {
			t.Errorf("billing's day = %+v", c.History[History-1])
		}
	}

	// Maintenance tomorrow is upcoming; during it, the component is in maintenance; an override wins.
	start, end := r.now.Add(24*time.Hour).UnixMilli(), r.now.Add(26*time.Hour).UnixMilli()
	r.push(t, "api-1", "app.x", r.now, 1)
	if _, err := r.s.Create("a@example.com", NewIncident{Kind: "maintenance", Title: "Database upgrade", Body: "Two hours.", Starts: start, Ends: &end, Components: []int64{api.ID}}); err != nil {
		t.Fatal(err)
	}
	if v = r.view(t); len(v.Upcoming) != 1 || state(v, "API") != Degraded {
		t.Errorf("before: upcoming %d, api %s", len(v.Upcoming), state(v, "API"))
	}
	r.now = r.now.Add(25 * time.Hour)
	r.alarms = nil
	r.push(t, "api-1", "app.x", r.now, 1)
	if v = r.view(t); state(v, "API") != Maintenance || len(v.Active) != 1 || v.Active[0].Status != "in_progress" {
		t.Errorf("during: api %s, active %+v", state(v, "API"), v.Active)
	}
	site.Override = Operational
	r.s.UpdateComponent(site)
	if v = r.view(t); state(v, "Website") != Operational {
		t.Errorf("override: %s", state(v, "Website"))
	}
	// A running deployment that reaches the API marks it, without changing its state.
	r.deploy = []deploy.Deployment{{Target: "api", Scope: deploy.Scope{Sources: []string{"api-1"}}, StartedMs: r.now.UnixMilli()}}
	if v = r.view(t); len(v.Deployments) != 1 || !v.Components[1].Deploying {
		t.Errorf("deployments %+v", v.Deployments)
	}
}

var tokenRE = regexp.MustCompile(`token=(wtu_\S+)`)

func TestSubscribersConfirmGetNewsAndUnsubscribe(t *testing.T) {
	r := newRig(t)
	c, _ := r.s.AddComponent(Component{Name: "API", Kind: "source", Ref: "api-1"})
	if err := r.s.Subscribe("Ann@Example.com", true, false, true); err != nil {
		t.Fatal(err)
	}
	r.s.Subscribe("bob@example.com", true, true, false) // never confirms
	confirm := r.mail.to("ann@example.com")
	if len(confirm) != 1 || !strings.Contains(confirm[0].Body, "https://wt.example/status/acme/confirm?token=") {
		t.Fatalf("confirmation = %+v", confirm)
	}
	if _, err := r.s.Confirm("wtu_nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("confirm with a bad token: %v", err)
	}
	if email, err := r.s.Confirm(tokenRE.FindStringSubmatch(confirm[0].Body)[1]); err != nil || email != "ann@example.com" {
		t.Fatalf("confirm: %q %v", email, err)
	}
	// Asked again, a confirmed address gets a note, and its choices do not change.
	r.s.Subscribe("ann@example.com", false, true, false)
	if notes := r.mail.to("ann@example.com"); len(notes) != 2 || !strings.Contains(notes[1].Subject, "subscribed") {
		t.Errorf("second subscribe = %+v", notes)
	}
	subs, _ := r.s.Subscribers()
	if len(subs) != 2 || !subs[0].Confirmed || subs[0].Maintenance || subs[1].Confirmed {
		t.Errorf("subscribers = %+v", subs)
	}

	in, err := r.s.Create("a@example.com", NewIncident{Title: "API errors", Impact: "minor", Body: "Some requests fail.", Components: []int64{c.ID}, Notify: true})
	if err != nil {
		t.Fatal(err)
	}
	news := r.mail.wait("ann@example.com", 3)
	if len(news) != 3 || news[2].Subject != "[Acme status] Investigating: API errors" || !strings.Contains(news[2].Body, "Affects: API") {
		t.Fatalf("incident mail = %+v", news)
	}
	if len(r.mail.to("bob@example.com")) != 1 {
		t.Error("an unconfirmed subscriber got the incident")
	}
	// The unsubscribe link in an older email still works after newer ones.
	oldLink := tokenRE.FindStringSubmatch(news[2].Body)[1]
	r.s.Post("a@example.com", in.ID, PostUpdate{Status: "resolved", Body: "Fixed.", Notify: true})
	news = r.mail.wait("ann@example.com", 4)
	if len(news) != 4 || tokenRE.FindStringSubmatch(news[3].Body)[1] != oldLink {
		t.Errorf("the unsubscribe link changed between emails")
	}

	// A deployment that reaches the API goes to those who want deployments.
	r.s.Deployment(deploy.Deployment{Target: "api", Scope: deploy.Scope{Sources: []string{"api-1"}}}, "start")
	if news = r.mail.wait("ann@example.com", 5); len(news) != 5 || !strings.Contains(news[4].Subject, "Deployment started: api") {
		t.Errorf("deployment mail = %+v", news[len(news)-1])
	}
	r.s.Deployment(deploy.Deployment{Target: "other", Scope: deploy.Scope{Sources: []string{"elsewhere"}}}, "start")

	if _, err := r.s.Unsubscribe(oldLink + "x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a forged unsubscribe: %v", err)
	}
	if email, err := r.s.Unsubscribe(oldLink); err != nil || email != "ann@example.com" {
		t.Errorf("unsubscribe: %q %v", email, err)
	}
	if subs, _ := r.s.Subscribers(); len(subs) != 1 {
		t.Errorf("after unsubscribe: %+v", subs)
	}
	if err := r.s.Subscribe("x@example.com", false, false, false); !errors.Is(err, ErrInvalid) {
		t.Errorf("subscribing to nothing: %v", err)
	}
	// Waiting subscriptions lapse after 48 hours.
	r.now = r.now.Add(49 * time.Hour)
	r.s.Subscribe("carol@example.com", true, false, false)
	if subs, _ := r.s.Subscribers(); len(subs) != 1 || subs[0].Email != "carol@example.com" {
		t.Errorf("after the lapse: %+v", subs)
	}
}

// The page lists the fleet by itself: the recommended kinds, less what a pattern excludes; what an admin
// takes off stays off, what they add by hand stays, and what leaves the fleet leaves the page.
func TestAutomaticListingFollowsTheFleet(t *testing.T) {
	r := newRig(t)
	probes := []string{"site", "api-health"}
	r.s.Probes = func() []string { return probes }
	service := func(name string) {
		r.seq++
		if _, err := r.st.Ingest(context.Background(), &pb.PushRequest{Source: "ecs-service:" + name, Stream: "ecs-import", Batches: []*pb.Batch{{Seq: r.seq,
			Series: []*pb.Series{{Metric: "ecs.service.tasks_running", TimestampsMs: []int64{r.now.UnixMilli()}, Values: []float64{1}}}}}}); err != nil {
			t.Fatal(err)
		}
	}
	service("web")
	service("web-staging")
	r.push(t, "host-1", "app.x", r.now, 1)
	r.push(t, "host-staging", "app.x", r.now, 1)
	r.push(t, alarm.ProbeSource, "probe.up", r.now, 1, "probe", "site")
	names := func() []string {
		t.Helper()
		comps, err := r.s.Components()
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, c := range comps {
			out = append(out, c.Name)
		}
		slices.Sort(out)
		return out
	}
	cands, _ := r.s.Candidates()
	if len(cands) != 6 || len(names()) != 0 {
		t.Fatalf("before: candidates %+v, components %v", cands, names())
	}
	if err := r.s.SetAuto(true, Recommended, []string{"*-staging", "bad["}); !errors.Is(err, ErrInvalid) {
		t.Errorf("a bad pattern: %v", err)
	}
	if err := r.s.SetAuto(true, Recommended, []string{"*-staging"}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(names(), ","); got != "api-health,site,web" {
		t.Fatalf("recommended view = %s", got)
	}
	// Added by hand, a host stays; taken off, an automatic service stays off.
	if err := r.s.Show(KindSource, "host-1", "Primary host", true); err != nil {
		t.Fatal(err)
	}
	if err := r.s.Show(KindService, "ecs-service:web", "", false); err != nil {
		t.Fatal(err)
	}
	r.s.Sync()
	if got := strings.Join(names(), ","); got != "Primary host,api-health,site" {
		t.Errorf("after hand changes = %s", got)
	}
	if page, _ := r.s.Page(); !slices.Contains(page.Exclude, "web") {
		t.Errorf("exclude = %v", page.Exclude)
	}
	// Shown by hand, an excluded service comes off the pattern that kept it off.
	if err := r.s.Show(KindService, "ecs-service:web-staging", "", true); err != nil {
		t.Fatal(err)
	}
	if page, _ := r.s.Page(); slices.Contains(page.Exclude, "*-staging") {
		t.Errorf("exclude still has *-staging: %v", page.Exclude)
	}
	// A check that goes away leaves; a new one comes; the hand-added host stays when the listing turns off.
	probes = []string{"site", "checkout"}
	r.s.Sync()
	if got := strings.Join(names(), ","); got != "Primary host,checkout,site,web-staging" {
		t.Errorf("after the checks changed = %s", got)
	}
	if err := r.s.SetAuto(false, Recommended, nil); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(names(), ","); got != "Primary host,web-staging" {
		t.Errorf("after turning it off = %s", got)
	}
	cands, _ = r.s.Candidates()
	for _, c := range cands {
		if c.Ref == "host-1" && (!c.Shown || c.Name != "Primary host") {
			t.Errorf("host-1 candidate = %+v", c)
		}
	}
	if err := r.s.Show(KindSource, "nope", "", true); !errors.Is(err, ErrNotFound) {
		t.Errorf("showing what the fleet does not have: %v", err)
	}
}

// A host's history is the hours it pushed in, a silent hour counting as down; a service's, the hours it had
// a task running.
func TestHostAndServiceHistory(t *testing.T) {
	r := newRig(t)
	start := r.now
	host, _ := r.s.AddComponent(Component{Name: "Host", Kind: "source", Ref: "host-1"})
	svc, _ := r.s.AddComponent(Component{Name: "Service", Kind: "source", Ref: "ecs-service:web"})
	for i, tasks := range []float64{1, 1, 0, 1} {
		r.now = start.Add(time.Duration(i) * time.Hour)
		if i != 2 { // host-1 is silent in the third hour
			r.push(t, "host-1", "app.x", r.now, 1)
		}
		r.seq++
		if _, err := r.st.Ingest(context.Background(), &pb.PushRequest{Source: "ecs-service:web", Stream: "ecs-import", Batches: []*pb.Batch{{Seq: r.seq,
			Series: []*pb.Series{{Metric: "ecs.service.tasks_running", TimestampsMs: []int64{r.now.UnixMilli()}, Values: []float64{tasks}}}}}}); err != nil {
			t.Fatal(err)
		}
	}
	v := r.view(t)
	byID := map[int64]ViewComponent{}
	for _, c := range v.Components {
		byID[c.ID] = c
	}
	today := func(id int64) float64 {
		u := byID[id].History[History-1].Uptime
		if u == nil {
			t.Fatalf("component %d has no uptime today", id)
		}
		return *u
	}
	if got := today(host.ID); got != 75 {
		t.Errorf("host today = %v%%, want 75 (3 of 4 hours)", got)
	}
	if got := today(svc.ID); got != 75 {
		t.Errorf("service today = %v%%, want 75 (3 of 4 hours with a task)", got)
	}
	if u := byID[host.ID].History[History-2].Uptime; u != nil {
		t.Errorf("host yesterday, before its first push = %v, want no data", *u)
	}
}

// A display name given once is the name everywhere the page shows the thing, and sorting orders by it.
func TestDisplayNamesAndSorting(t *testing.T) {
	r := newRig(t)
	r.s.Probes = func() []string { return []string{"zz-site"} }
	r.push(t, "host-b", "app.x", r.now, 1)
	if err := r.s.SetAuto(true, []string{KindCheck, KindSource}, nil); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetName("a@example.com", NameKey(KindCheck, "zz-site"), "Website"); err != nil {
		t.Fatal(err)
	}
	// Renamed on the status page, a host takes the name in the fleet too.
	if err := r.s.Show(KindSource, "host-b", "Billing host", true); err != nil {
		t.Fatal(err)
	}
	names, _ := r.s.Names()
	if names["probe:zz-site"] != "Website" || names["host-b"] != "Billing host" {
		t.Errorf("names = %v", names)
	}
	r.s.Sync()
	if err := r.s.SortComponents(); err != nil {
		t.Fatal(err)
	}
	comps, _ := r.s.Components()
	if len(comps) != 2 || comps[0].Name != "Billing host" || comps[1].Name != "Website" {
		t.Errorf("sorted = %+v", comps)
	}
	// Patterns still match a renamed thing by its own name.
	r.s.SetAuto(true, []string{KindCheck, KindSource}, []string{"zz-*"})
	if comps, _ := r.s.Components(); len(comps) != 1 || comps[0].Name != "Billing host" {
		t.Errorf("after zz-* = %+v", comps)
	}
	// Clearing the name brings back its own.
	r.s.SetName("a@example.com", "host-b", "")
	if comps, _ := r.s.Components(); comps[0].Name != "host-b" {
		t.Errorf("after clearing = %+v", comps)
	}
}
