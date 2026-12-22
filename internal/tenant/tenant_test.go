package tenant_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/api"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/brand"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/mail"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/mail/mailtest"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/status"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/tenant"
)

type rig struct {
	t    *testing.T
	reg  *tenant.Registry
	srv  *httptest.Server
	smtp *mailtest.Server
	dir  string
}

func newRig(t *testing.T, limits *api.Limits, configure ...func(*tenant.Registry)) *rig {
	t.Helper()
	dir := t.TempDir()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	db, err := auth.OpenDB(filepath.Join(dir, "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	smtp, err := mailtest.Start("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var handler http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.ServeHTTP(w, r) }))
	reg := &tenant.Registry{Dir: dir, People: db, Multi: true, SignUp: true, Limits: limits, Logger: quiet, Origin: srv.URL, BaseURL: srv.URL,
		Mail: mail.SMTP{Addr: smtp.Addr(), From: "wt@example.com"}}
	opts := store.DefaultOptions()
	opts.Logger = quiet
	opts.OnStoredOrg = reg.Stored
	opts.OnName = reg.Named
	st, err := store.Open(filepath.Join(dir, "tsdb"), opts)
	if err != nil {
		t.Fatal(err)
	}
	reg.Store = st
	for _, c := range configure {
		c(reg)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := reg.Start(ctx); err != nil {
		t.Fatal(err)
	}
	handler = reg.Handler()
	t.Cleanup(func() {
		srv.Close()
		cancel()
		reg.Close()
		st.Close()
		db.Close()
		smtp.Close()
	})
	return &rig{t: t, reg: reg, srv: srv, smtp: smtp, dir: dir}
}

type originTransport struct{ origin string }

func (o originTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Origin", o.origin)
	return http.DefaultTransport.RoundTrip(r)
}

// signIn invites a person to the home organization and returns a browser holding their session.
func (r *rig) signIn(email string, role auth.Role) *http.Client {
	r.t.Helper()
	home := r.reg.Home().Auth
	link, err := home.Invite("test", email, role, false)
	if err != nil {
		r.t.Fatal(err)
	}
	p, err := home.ConsumeLink(strings.SplitN(link, "token=", 2)[1])
	if err != nil {
		r.t.Fatal(err)
	}
	return r.browser(p)
}

func (r *rig) browser(p *auth.Person) *http.Client {
	r.t.Helper()
	session, err := r.reg.Home().Auth.NewSession(p)
	if err != nil {
		r.t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	u, _ := url.Parse(r.srv.URL)
	jar.SetCookies(u, []*http.Cookie{{Name: "wt_session", Value: session, Path: "/"}})
	return &http.Client{Jar: jar, Transport: originTransport{origin: r.srv.URL}}
}

func (r *rig) do(c *http.Client, method, path string, body any, out any) int {
	r.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, r.srv.URL+path, rd)
	req.Header.Set("Content-Type", "application/json")
	if c == nil {
		c = http.DefaultClient
	}
	res, err := c.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	if out != nil && res.StatusCode < 300 {
		if err := json.Unmarshal(data, out); err != nil {
			r.t.Fatalf("%s %s: %s", method, path, data)
		}
	}
	if res.StatusCode >= 300 {
		r.t.Logf("%s %s: %d %s", method, path, res.StatusCode, strings.TrimSpace(string(data)))
	}
	return res.StatusCode
}

func (r *rig) push(token, source string, value float64) int {
	r.t.Helper()
	b, _ := json.Marshal(map[string]any{"source": source, "samples": []map[string]any{{"metric": "app.value", "type": "gauge", "value": value}}})
	req, _ := http.NewRequest("POST", r.srv.URL+"/api/v1/push", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

type fleet struct {
	Sources []struct {
		Source string `json:"source"`
	} `json:"sources"`
}

func (r *rig) sources(c *http.Client) []string {
	r.t.Helper()
	var f fleet
	if code := r.do(c, "GET", "/api/v1/fleet", nil, &f); code != 200 {
		r.t.Fatalf("fleet: %d", code)
	}
	var out []string
	for _, s := range f.Sources {
		out = append(out, s.Source)
	}
	return out
}

type me struct {
	Email string `json:"email"`
	Role  string `json:"role"`
	Org   struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	} `json:"org"`
}

func (r *rig) appToken(c *http.Client, name string) string {
	r.t.Helper()
	var tok struct {
		Token string `json:"token"`
	}
	if code := r.do(c, "POST", "/api/v1/admin/app-tokens", map[string]string{"name": name}, &tok); code != 200 {
		r.t.Fatalf("app token: %d", code)
	}
	return tok.Token
}

// Two organizations, each with a source named api: each sees only its own, by session and by token;
// a session or token of one cannot reach the other; deleting one removes its series and record.
func TestOrganizationsStayApart(t *testing.T) {
	r := newRig(t, nil)
	alice := r.signIn("alice@example.com", auth.Admin)
	homeToken := r.appToken(alice, "api")
	if code := r.push(homeToken, "api", 1); code != 200 {
		t.Fatalf("home push: %d", code)
	}

	var made struct {
		ID int64 `json:"id"`
	}
	if code := r.do(alice, "POST", "/api/v1/orgs", map[string]string{"name": "Acme"}, &made); code != 200 || made.ID < 2 {
		t.Fatalf("create org: %d %+v", code, made)
	}
	var m me
	r.do(alice, "GET", "/api/v1/me", nil, &m)
	if m.Org.ID != made.ID || m.Org.Name != "Acme" || m.Role != "admin" {
		t.Fatalf("me after making Acme = %+v", m)
	}
	if got := r.sources(alice); len(got) != 0 {
		t.Errorf("Acme starts with sources %v", got)
	}
	acmeToken := r.appToken(alice, "api")
	if auth.OrgOf(acmeToken) != made.ID {
		t.Errorf("Acme's token %q names org %d", acmeToken[:8], auth.OrgOf(acmeToken))
	}
	if code := r.push(acmeToken, "api", 2); code != 200 {
		t.Fatalf("acme push: %d", code)
	}
	if code := r.push(r.appToken(alice, "worker"), "worker", 3); code != 200 {
		t.Fatalf("acme push: %d", code)
	}
	if got := strings.Join(r.sources(alice), ","); got != "api,worker" && got != "worker,api" {
		t.Errorf("Acme's fleet = %s", got)
	}
	var q struct {
		Series []struct {
			Points [][2]float64 `json:"points"`
		} `json:"series"`
	}
	r.do(alice, "GET", "/api/v1/query?metric=app.value&source=api", nil, &q)
	if len(q.Series) != 1 || q.Series[0].Points[len(q.Series[0].Points)-1][1] != 2 {
		t.Errorf("Acme's api = %+v", q)
	}

	// Back home: only the home api, with its own value.
	if code := r.do(alice, "POST", "/api/v1/orgs/switch", map[string]int64{"id": 1}, nil); code != 200 {
		t.Fatalf("switch home: %d", code)
	}
	if got := r.sources(alice); len(got) != 1 || got[0] != "api" {
		t.Errorf("home fleet = %v", got)
	}
	r.do(alice, "GET", "/api/v1/query?metric=app.value&source=api", nil, &q)
	if len(q.Series) != 1 || q.Series[0].Points[len(q.Series[0].Points)-1][1] != 1 {
		t.Errorf("home api = %+v", q)
	}
	// A home token cannot push as Acme's source by guessing; it pushes into home.
	if code := r.push(homeToken, "worker", 9); code != 403 {
		t.Errorf("home token for another source: %d", code)
	}
	// Someone who is not in Acme cannot switch to it.
	bob := r.signIn("bob@example.com", auth.Admin)
	if code := r.do(bob, "POST", "/api/v1/orgs/switch", map[string]int64{"id": made.ID}, nil); code != 404 {
		t.Errorf("bob switches to Acme: %d", code)
	}
	if got := r.sources(bob); len(got) != 1 {
		t.Errorf("bob sees %v", got)
	}

	// Rules: the home organization's are not edited here; Acme's are checked and saved.
	var rules struct {
		YAML     string `json:"yaml"`
		Editable bool   `json:"editable"`
	}
	r.do(alice, "GET", "/api/v1/admin/rules", nil, &rules)
	if rules.Editable {
		t.Error("home rules editable")
	}
	r.do(alice, "POST", "/api/v1/orgs/switch", map[string]int64{"id": made.ID}, nil)
	if code := r.do(alice, "PUT", "/api/v1/admin/rules", map[string]string{"yaml": "notify: [x@example.com]\n"}, nil); code != 400 {
		t.Errorf("rules with a notify list: %d", code)
	}
	if code := r.do(alice, "PUT", "/api/v1/admin/rules", map[string]string{"yaml": "probes:\n  sql:\n    - {name: db, dsn_env: HOME, every: 1m}\n"}, nil); code != 400 {
		t.Errorf("rules with an sql check: %d", code)
	}
	good := "rules:\n  - {name: api-silent, kind: absence, after: 5m}\n"
	if code := r.do(alice, "PUT", "/api/v1/admin/rules", map[string]string{"yaml": good}, nil); code != 200 {
		t.Fatalf("good rules: %d", code)
	}
	r.do(alice, "GET", "/api/v1/admin/rules", nil, &rules)
	if !rules.Editable || rules.YAML != good {
		t.Errorf("rules after saving = %+v", rules)
	}
	var alarms struct {
		Rules []struct {
			Name string `json:"name"`
		} `json:"rules"`
	}
	r.do(alice, "GET", "/api/v1/alarms", nil, &alarms)
	if len(alarms.Rules) != 1 || alarms.Rules[0].Name != "api-silent" {
		t.Errorf("Acme's alarms page rules = %+v", alarms)
	}
	// A host enrolls with Acme's code into Acme: the code is in the body, which the router reads.
	var code struct {
		Code string `json:"code"`
	}
	r.do(alice, "POST", "/api/v1/admin/enrollment-codes", map[string]string{"group": "hosts"}, &code)
	var enrolled struct {
		Token string `json:"token"`
	}
	if status := r.do(nil, "POST", "/api/v1/enroll", map[string]string{"code": code.Code, "source": "host-1"}, &enrolled); status != 200 || auth.OrgOf(enrolled.Token) != made.ID {
		t.Errorf("enroll with Acme's code: %d, token org %d", status, auth.OrgOf(enrolled.Token))
	}
	// A new name reaches its mail at once.
	if code := r.do(alice, "PUT", "/api/v1/admin/org", map[string]string{"name": "Acme Two"}, nil); code != 200 {
		t.Fatalf("rename: %d", code)
	}
	if got := r.reg.Get(made.ID).Engine.OrgName; got != "Acme Two" {
		t.Errorf("mail names the organization %q after the rename", got)
	}
	r.do(alice, "PUT", "/api/v1/admin/org", map[string]string{"name": "Acme"}, nil)
	// Acme still answers after its restart, and still has its sources.
	if got := r.sources(alice); len(got) != 2 {
		t.Errorf("Acme after new rules: %v", got)
	}

	// Delete needs the name; it removes the series, the database and the record, and moves the session home.
	if code := r.do(alice, "DELETE", "/api/v1/admin/org", map[string]string{"confirm": "acme"}, nil); code != 400 {
		t.Errorf("delete without the exact name: %d", code)
	}
	if code := r.do(alice, "DELETE", "/api/v1/admin/org", map[string]string{"confirm": "Acme"}, nil); code != 200 {
		t.Fatalf("delete: %d", code)
	}
	r.do(alice, "GET", "/api/v1/me", nil, &m)
	if m.Org.ID != 1 {
		t.Errorf("after delete, working in %+v", m.Org)
	}
	if n := len(r.reg.Store.Org(store.OrgValue(made.ID)).Sources()); n != 0 {
		t.Errorf("Acme's sources after delete: %d", n)
	}
	if _, err := os.Stat(filepath.Join(r.dir, "orgs")); err == nil {
		if entries, _ := os.ReadDir(filepath.Join(r.dir, "orgs")); len(entries) != 0 {
			t.Errorf("left in orgs/: %v", entries)
		}
	}
	if code := r.push(acmeToken, "api", 4); code != 401 {
		t.Errorf("Acme's token after delete: %d", code)
	}
	if got := r.sources(alice); len(got) != 1 || got[0] != "api" {
		t.Errorf("home after Acme's delete: %v", got)
	}
}

var linkRE = regexp.MustCompile(`/auth/link\?token=(\S+)`)

// Anyone can sign up: the link makes the organization and its admin, who can then invite others.
func TestSignUpAndLimits(t *testing.T) {
	r := newRig(t, &api.Limits{Sources: 1})
	if code := r.do(nil, "POST", "/api/v1/signup", map[string]string{"email": "carol@example.com", "name": "Carol's Co"}, nil); code != 403 && code != 202 {
		t.Fatalf("sign-up: %d", code)
	}
	// The browser's origin check applies to sign-up as to sign-in.
	browser := &http.Client{Transport: originTransport{origin: r.srv.URL}}
	if code := r.do(browser, "POST", "/api/v1/signup", map[string]string{"email": "carol@example.com", "name": "Carol's Co"}, nil); code != 202 {
		t.Fatalf("sign-up: %d", code)
	}
	var token string
	for _, msg := range r.smtp.Messages() {
		if msg.To == "carol@example.com" {
			if m := linkRE.FindStringSubmatch(msg.Data); m != nil {
				token = m[1]
			}
		}
	}
	if token == "" {
		t.Fatal("no sign-up link mailed")
	}
	p, err := r.reg.Home().Auth.ConsumeLink(token)
	if err != nil {
		t.Fatal(err)
	}
	carol := r.browser(p)
	var m me
	r.do(carol, "GET", "/api/v1/me", nil, &m)
	if m.Org.Name != "Carol's Co" || m.Role != "admin" || m.Org.ID < 2 {
		t.Fatalf("carol = %+v", m)
	}
	// The organization made by the link starts on first use.
	tok := r.appToken(carol, "one")
	if code := r.push(tok, "one", 1); code != 200 {
		t.Fatalf("first source: %d", code)
	}
	tok2 := r.appToken(carol, "two")
	if code := r.push(tok2, "two", 1); code != 429 {
		t.Errorf("a second source past the limit of 1: %d", code)
	}
	if code := r.push(tok, "one", 2); code != 200 {
		t.Errorf("the first source again: %d", code)
	}
	// The home organization has no limits.
	alice := r.signIn("alice@example.com", auth.Admin)
	for _, name := range []string{"a", "b"} {
		if code := r.push(r.appToken(alice, name), name, 1); code != 200 {
			t.Errorf("home source %s: %d", name, code)
		}
	}
	// Carol's invite brings dave into Carol's Co only.
	if code := r.do(carol, "POST", "/api/v1/admin/invites", map[string]string{"email": "dave@example.com", "role": "viewer"}, nil); code != 200 {
		t.Fatalf("invite: %d", code)
	}
	time.Sleep(10 * time.Millisecond)
	for _, msg := range r.smtp.Messages() {
		if msg.To == "dave@example.com" {
			token = linkRE.FindStringSubmatch(msg.Data)[1]
		}
	}
	d, err := r.reg.Home().Auth.ConsumeLink(token)
	if err != nil {
		t.Fatal(err)
	}
	dave := r.browser(d)
	r.do(dave, "GET", "/api/v1/me", nil, &m)
	if m.Org.Name != "Carol's Co" || m.Role != "viewer" {
		t.Errorf("dave = %+v", m)
	}
	if code := r.do(dave, "POST", "/api/v1/orgs/switch", map[string]int64{"id": 1}, nil); code != 404 {
		t.Errorf("dave into home: %d", code)
	}
	var people struct {
		People []struct {
			Email string `json:"email"`
		} `json:"people"`
	}
	r.do(carol, "GET", "/api/v1/admin/people", nil, &people)
	if len(people.People) != 2 {
		t.Errorf("Carol's Co people = %+v", people)
	}
}

// A public status page is found by its address, whichever organization it belongs to, with no session.
func TestStatusPagesAreFoundByAddress(t *testing.T) {
	r := newRig(t, nil)
	alice := r.signIn("alice@example.com", auth.Admin)
	var made struct {
		ID int64 `json:"id"`
	}
	r.do(alice, "POST", "/api/v1/orgs", map[string]string{"name": "Acme"}, &made)
	if code := r.do(alice, "PUT", "/api/v1/admin/status/page", map[string]any{"enabled": true, "slug": "acme", "title": "Acme", "show_deployments": true}, nil); code != 200 {
		t.Fatalf("set page: %d", code)
	}
	if code := r.do(alice, "POST", "/api/v1/admin/status/components", map[string]string{"name": "API", "kind": "manual"}, nil); code != 200 {
		t.Fatalf("component: %d", code)
	}
	var page struct {
		Title      string `json:"title"`
		Components []struct {
			Name string `json:"name"`
		} `json:"components"`
	}
	if code := r.do(nil, "GET", "/api/v1/status/acme", nil, &page); code != 200 || page.Title != "Acme" || len(page.Components) != 1 {
		t.Fatalf("public page: %d %+v", code, page)
	}
	if code := r.do(nil, "GET", "/status/acme/feed.atom", nil, nil); code != 200 {
		t.Errorf("feed: %d", code)
	}
	// Home has no page; another organization cannot take Acme's address.
	if code := r.do(nil, "GET", "/api/v1/status/home", nil, nil); code != 404 {
		t.Errorf("a page nobody published: %d", code)
	}
	r.do(alice, "POST", "/api/v1/orgs/switch", map[string]int64{"id": 1}, nil)
	if code := r.do(alice, "PUT", "/api/v1/admin/status/page", map[string]any{"enabled": true, "slug": "acme", "title": "Home"}, nil); code != 400 {
		t.Errorf("home taking acme's address: %d", code)
	}
	// Deleting Acme frees its address.
	r.do(alice, "POST", "/api/v1/orgs/switch", map[string]int64{"id": made.ID}, nil)
	r.do(alice, "DELETE", "/api/v1/admin/org", map[string]string{"confirm": "Acme"}, nil)
	if code := r.do(nil, "GET", "/api/v1/status/acme", nil, nil); code != 404 {
		t.Errorf("deleted organization's page: %d", code)
	}
	if code := r.do(alice, "PUT", "/api/v1/admin/status/page", map[string]any{"enabled": true, "slug": "acme", "title": "Home"}, nil); code != 200 {
		t.Errorf("home taking the freed address: %d", code)
	}
}

// The collector offers the agent tarballs it has; an agent learns from its own token whether it has been
// asked to update, and the request clears when it reports the new version.
func TestAgentUpdatesAreOfferedAndRequested(t *testing.T) {
	releases := t.TempDir()
	name := "watchtower-agent_v0.14.0_linux_arm64.tar.gz"
	os.WriteFile(filepath.Join(releases, name), []byte("tarball"), 0o644)
	os.WriteFile(filepath.Join(releases, "SHA256SUMS"), []byte(strings.Repeat("a", 64)+"  "+name+"\n"), 0o644)
	r := newRig(t, nil, func(reg *tenant.Registry) { reg.AgentReleases = releases })
	alice := r.signIn("alice@example.com", auth.Admin)
	token := r.appToken(alice, "web-1")
	release := func(version string) (int, bool) {
		req, _ := http.NewRequest("GET", r.srv.URL+"/api/v1/agent/release?version="+version, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var rel struct {
			Version string `json:"version"`
			Update  bool   `json:"update"`
		}
		json.NewDecoder(res.Body).Decode(&rel)
		if res.StatusCode == 200 && rel.Version != "v0.14.0" {
			t.Errorf("offered %q", rel.Version)
		}
		return res.StatusCode, rel.Update
	}
	if code, update := release("v0.13.0"); code != 200 || update {
		t.Fatalf("before a request: %d update=%v", code, update)
	}
	if code := r.do(alice, "POST", "/api/v1/admin/agents/update", map[string][]string{"sources": {"web-1"}}, nil); code != 200 {
		t.Fatalf("request: %d", code)
	}
	var f struct {
		Agents struct {
			Version  string   `json:"version"`
			Updating []string `json:"updating"`
		} `json:"agents"`
	}
	r.do(alice, "GET", "/api/v1/fleet", nil, &f)
	if f.Agents.Version != "v0.14.0" || len(f.Agents.Updating) != 1 {
		t.Errorf("fleet agents = %+v", f.Agents)
	}
	if _, update := release("v0.13.0"); !update {
		t.Error("the agent was not told to update")
	}
	if _, update := release("v0.14.0"); update {
		t.Error("an agent at the release was told to update")
	}
	if _, update := release("v0.13.0"); update {
		t.Error("the request did not clear when the agent reached the release")
	}
	if code := r.do(nil, "GET", "/api/v1/agent/release/"+name, nil, nil); code != 200 {
		t.Errorf("download: %d", code)
	}
	if code := r.do(nil, "GET", "/api/v1/agent/release/..%2fSHA256SUMS", nil, nil); code != 404 {
		t.Errorf("a file not offered: %d", code)
	}
	// Without a token, the release is public; a bad token is refused.
	if code := r.do(nil, "GET", "/api/v1/agent/release", nil, nil); code != 200 {
		t.Errorf("no token: %d", code)
	}
	token = "wtm_nope"
	if code, _ := release("v0.13.0"); code != 401 {
		t.Errorf("bad token: %d", code)
	}
}

// A collector's brand directory names it and serves its art at the page's own paths, to anyone, in every
// organization; what it lacks is the dashboard's own.
func TestBrandIsServed(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "brand.json"), []byte(`{"name": "Acme Monitoring"}`), 0o644)
	os.WriteFile(filepath.Join(dir, "logo-light.svg"), []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`), 0o644)
	os.WriteFile(filepath.Join(dir, "favicon.png"), []byte("acme-icon"), 0o644)
	b, err := brand.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	ui := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "built-in "+r.URL.Path) })
	r := newRig(t, nil, func(reg *tenant.Registry) {
		reg.Brand = b
		reg.Version = "v9.9.9"
		reg.Commit = "0123456789abcdef0123456789abcdef01234567"
		reg.UI = ui
	})
	var info struct {
		Name    string   `json:"name"`
		Files   []string `json:"files"`
		Version string   `json:"version"`
		Commit  string   `json:"commit"`
	}
	if code := r.do(nil, "GET", "/api/v1/brand", nil, &info); code != 200 || info.Name != "Acme Monitoring" || info.Version != "v9.9.9" ||
		info.Commit != "0123456789abcdef0123456789abcdef01234567" ||
		strings.Join(info.Files, ",") != "/logo-light.svg,/logo-dark.svg,/icon.svg" {
		t.Errorf("brand = %d %+v", code, info)
	}
	body := func(path string) string {
		t.Helper()
		res, err := http.Get(r.srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return string(b)
	}
	for path, want := range map[string]string{
		"/icon.svg": "acme-icon", "/favicon.png": "acme-icon", "/logo-dark.svg": "<svg", "/brand/logo-light.svg": "<svg",
		"/icon-512.png": "built-in /icon-512.png", "/apple-touch-icon.png": "built-in /apple-touch-icon.png",
	} {
		if got := body(path); !strings.HasPrefix(got, want) {
			t.Errorf("%s = %q", path, got)
		}
	}
	if got := body("/manifest.webmanifest"); !strings.Contains(got, `"name":"Acme Monitoring"`) {
		t.Errorf("manifest = %s", got)
	}
	if code := r.do(nil, "GET", "/brand/brand.json", nil, nil); code != 404 {
		t.Errorf("brand.json served: %d", code)
	}
}

// Without a brand, the old tab icon address points at the built-in icon.
func TestNoBrandServesBuiltIn(t *testing.T) {
	ui := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "built-in "+r.URL.Path) })
	r := newRig(t, nil, func(reg *tenant.Registry) { reg.UI = ui })
	res, err := http.Get(r.srv.URL + "/favicon.png")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(got) != "built-in /icon.svg" {
		t.Errorf("favicon.png = %q", got)
	}
	res, err = http.Get(r.srv.URL + "/manifest.webmanifest")
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if !strings.Contains(string(got), `"name":"DevOpsWatchtower"`) || res.Header.Get("Content-Type") != "application/manifest+json" {
		t.Errorf("manifest = %s", got)
	}
}

// With a domain, each organization but the home one is at its own address, where its people sign in and its
// status page is /status; the collector's own name is the home organization's alone.
func TestOrganizationAddresses(t *testing.T) {
	r := newRig(t, nil, func(reg *tenant.Registry) { reg.Domain = "watch.example.com" })
	alice := r.signIn("alice@example.com", auth.Admin)
	bob := r.signIn("bob@example.com", auth.Admin)
	var made struct {
		ID  int64  `json:"id"`
		URL string `json:"url"`
	}
	r.do(alice, "POST", "/api/v1/orgs", map[string]string{"name": "Acme Corp"}, &made)
	if !strings.HasPrefix(made.URL, "http://acme-corp.watch.example.com:") {
		t.Fatalf("new organization's address = %q", made.URL)
	}
	at := func(c *http.Client, host, method, path, origin string, body any) (int, string, http.Header) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, r.srv.URL+path, rd)
		req.Host = host
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		req.Header.Set("Content-Type", "application/json")
		// The client's jar does not send cookies for a request whose Host is set, so they go by hand.
		if c != nil && c.Jar != nil {
			for _, ck := range c.Jar.Cookies(req.URL) {
				req.AddCookie(ck)
			}
		}
		noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		res, err := noFollow.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(data), res.Header
	}
	acme, main := "acme-corp.watch.example.com", "home.example"
	addr := strings.TrimSuffix(made.URL, "/")
	// Alice, a member, is in Acme at its address; Bob, not one, is refused there.
	if code, body, _ := at(alice, acme, "GET", "/api/v1/me", "", nil); code != 200 || !strings.Contains(body, `"name":"Acme Corp"`) {
		t.Errorf("alice at acme: %d %s", code, body)
	}
	if code, _, _ := at(bob, acme, "GET", "/api/v1/me", "", nil); code != 401 {
		t.Errorf("bob at acme: %d", code)
	}
	// The collector's own name is the home organization's, whatever the session last worked in.
	if code, body, _ := at(alice, main, "GET", "/api/v1/me", "", nil); code != 200 || !strings.Contains(body, `"home":true`) {
		t.Errorf("alice at the collector's name: %d %s", code, body)
	}
	// A change at Acme's address needs Acme's address as its origin.
	if code, _, _ := at(alice, acme, "POST", "/api/v1/admin/app-tokens", addr, map[string]string{"name": "api"}); code != 200 {
		t.Errorf("token at acme from its own origin: %d", code)
	}
	if code, _, _ := at(alice, acme, "POST", "/api/v1/admin/app-tokens", r.srv.URL, map[string]string{"name": "api2"}); code != 403 {
		t.Errorf("token at acme from the collector's origin: %d", code)
	}
	// Sign-in links go to members only, and lead to the address.
	at(nil, acme, "POST", "/api/v1/auth/email", addr, map[string]string{"email": "bob@example.com"})
	at(nil, acme, "POST", "/api/v1/auth/email", addr, map[string]string{"email": "alice@example.com"})
	var toAlice, toBob int
	for _, m := range r.smtp.Messages() {
		if strings.Contains(m.Data, "Sign in") && m.To == "alice@example.com" && strings.Contains(m.Data, addr+"/auth/link?token=") {
			toAlice++
		}
		if strings.Contains(m.Data, "Sign in") && m.To == "bob@example.com" {
			toBob++
		}
	}
	if toAlice != 1 || toBob != 0 {
		t.Errorf("sign-in mail: alice %d (at the address), bob %d", toAlice, toBob)
	}
	// Each address's /status is its own page.
	if code, _, _ := at(alice, acme, "PUT", "/api/v1/admin/status/page", addr, map[string]any{"enabled": true, "title": "Acme status"}); code != 200 {
		t.Fatalf("acme page: %d", code)
	}
	if code, body, _ := at(nil, acme, "GET", "/api/v1/page", "", nil); code != 200 || !strings.Contains(body, "Acme status") {
		t.Errorf("acme page api: %d %s", code, body)
	}
	if code, body, _ := at(nil, acme, "GET", "/status/feed.atom", "", nil); code != 200 || !strings.Contains(body, "<feed") {
		t.Errorf("acme feed: %d", code)
	}
	if code, _, h := at(nil, acme, "GET", "/feed.atom", "", nil); code != 301 || h.Get("Location") != "/status/feed.atom" {
		t.Errorf("old feed path: %d %s", code, h.Get("Location"))
	}
	if code, _, h := at(nil, main, "GET", "/status/acme-corp/feed.atom", "", nil); code != 301 || h.Get("Location") != addr+"/status/feed.atom" {
		t.Errorf("old page path on the collector's name: %d %s", code, h.Get("Location"))
	}
	if code, _, _ := at(nil, main, "GET", "/api/v1/page", "", nil); code != 404 {
		t.Errorf("home page before it is published: %d", code)
	}
	// The home organization's old address leads to the collector's own.
	status.SetHandle(r.reg.People, 1, "public")
	if code, _, h := at(nil, "public.watch.example.com", "GET", "/", "", nil); code != 301 || h.Get("Location") != r.srv.URL+"/status" {
		t.Errorf("home's old address: %d %s", code, h.Get("Location"))
	}
	if code, _, _ := at(nil, "nobody.watch.example.com", "GET", "/", "", nil); code != 404 {
		t.Errorf("an address nobody has: %d", code)
	}
	// Agents push to the collector's own name; the token says which organization.
	var tok struct {
		Token string `json:"token"`
	}
	at(alice, acme, "POST", "/api/v1/admin/app-tokens", addr, map[string]string{"name": "web"})
	_, body, _ := at(alice, acme, "POST", "/api/v1/admin/app-tokens", addr, map[string]string{"name": "web2"})
	json.Unmarshal([]byte(body), &tok)
	if code := r.push(tok.Token, "web2", 1); code != 200 {
		t.Errorf("push to the collector's name with acme's token: %d", code)
	}
	if n := len(r.reg.Store.Org(store.OrgValue(made.ID)).Sources()); n != 1 {
		t.Errorf("acme's sources = %d", n)
	}
	// A new handle moves Acme; the old address is gone.
	code, body, _ := at(alice, acme, "PUT", "/api/v1/admin/org", addr, map[string]string{"name": "Acme Corp", "handle": "acme"})
	if code != 200 || !strings.Contains(body, "acme.watch.example.com") {
		t.Fatalf("new handle: %d %s", code, body)
	}
	if code, _, _ := at(alice, acme, "GET", "/api/v1/me", "", nil); code != 404 {
		t.Errorf("old address after the move: %d", code)
	}
	if code, _, _ := at(alice, "acme.watch.example.com", "GET", "/api/v1/me", "", nil); code != 200 {
		t.Errorf("new address: %d", code)
	}
	if code, _, _ := at(alice, "acme.watch.example.com", "PUT", "/api/v1/admin/org", strings.Replace(addr, "acme-corp", "acme", 1), map[string]string{"name": "Acme", "handle": "www"}); code != 400 {
		t.Errorf("a reserved handle: %d", code)
	}
}

// The Mac installer the collector serves fetches the tarball for the Mac's chip, checks its SHA-256 and
// runs the install-macos.sh inside with this collector set. It runs here against a fake Mac: uname and id
// are stand-ins on PATH, and the tarball's install-macos.sh only writes down what it was given.
func TestMacInstallerFetchesChecksAndRuns(t *testing.T) {
	for _, tool := range []string{"sh", "curl", "shasum", "tar"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("needs " + tool)
		}
	}
	releases := t.TempDir()
	if code := newRig(t, nil, func(reg *tenant.Registry) { reg.AgentReleases = releases }).do(nil, "GET", "/api/v1/agent/install-macos.sh", nil, nil); code != 404 {
		t.Errorf("no releases: %d, want 404", code)
	}
	// A Linux-only release offers no Mac installer.
	linux := "watchtower-agent_v0.26.0_linux_arm64.tar.gz"
	os.WriteFile(filepath.Join(releases, "SHA256SUMS"), []byte(strings.Repeat("a", 64)+"  "+linux+"\n"), 0o644)
	r := newRig(t, nil, func(reg *tenant.Registry) { reg.AgentReleases = releases })
	if code := r.do(nil, "GET", "/api/v1/agent/install-macos.sh", nil, nil); code != 404 {
		t.Errorf("no darwin agents: %d, want 404", code)
	}

	name := "watchtower-agent_v0.26.0_darwin_arm64"
	var tgz bytes.Buffer
	gz := gzip.NewWriter(&tgz)
	tw := tar.NewWriter(gz)
	script := "#!/bin/sh\necho \"collector=$WATCHTOWER_COLLECTOR code=$WATCHTOWER_CODE source=${WATCHTOWER_SOURCE:-}\" > \"$OUT\"\n"
	tw.WriteHeader(&tar.Header{Name: name + "/install-macos.sh", Mode: 0o755, Size: int64(len(script)), Typeflag: tar.TypeReg})
	tw.Write([]byte(script))
	tw.Close()
	gz.Close()
	os.WriteFile(filepath.Join(releases, name+".tar.gz"), tgz.Bytes(), 0o644)
	sum := sha256.Sum256(tgz.Bytes())
	os.WriteFile(filepath.Join(releases, "SHA256SUMS"), []byte(hex.EncodeToString(sum[:])+"  "+name+".tar.gz\n"), 0o644)

	res, err := http.Get(r.srv.URL + "/api/v1/agent/install-macos.sh")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(body), "collector='"+r.srv.URL+"'") {
		t.Fatalf("installer %d:\n%s", res.StatusCode, body)
	}
	dir := t.TempDir()
	installer := filepath.Join(dir, "install.sh")
	os.WriteFile(installer, body, 0o644)
	bin := filepath.Join(dir, "bin")
	os.Mkdir(bin, 0o755)
	fake := func(name, out string) { os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+out+"\n"), 0o755) }
	fake("id", "echo 0")
	run := func(machine string, env ...string) (string, error) {
		fake("uname", `case "$1" in -s) echo Darwin ;; -m) echo `+machine+` ;; esac`)
		out := filepath.Join(dir, "out")
		os.Remove(out)
		cmd := exec.Command("sh", installer)
		cmd.Env = append([]string{"PATH=" + bin + ":" + os.Getenv("PATH"), "OUT=" + out}, env...)
		msg, err := cmd.CombinedOutput()
		got, _ := os.ReadFile(out)
		return strings.TrimSpace(string(got)) + string(msg), err
	}
	if got, err := run("arm64", "WATCHTOWER_CODE=ABCDE-FGHJK", "WATCHTOWER_SOURCE=my-mac"); err != nil || got != "collector="+r.srv.URL+" code=ABCDE-FGHJK source=my-mac" {
		t.Errorf("arm64 Mac: %q, %v", got, err)
	}
	if got, err := run("x86_64", "WATCHTOWER_CODE=ABCDE-FGHJK"); err == nil || !strings.Contains(got, "no DevOpsWatchtower agent for a x86_64 Mac") {
		t.Errorf("Intel Mac with only an arm64 agent: %q, %v", got, err)
	}
	if got, err := run("arm64"); err == nil || !strings.Contains(got, "WATCHTOWER_CODE is not set") {
		t.Errorf("no code: %q, %v", got, err)
	}
	// A tarball that is not the one SHA256SUMS names is refused before anything runs.
	os.WriteFile(filepath.Join(releases, name+".tar.gz"), append(tgz.Bytes(), 0), 0o644)
	if got, err := run("arm64", "WATCHTOWER_CODE=ABCDE-FGHJK"); err == nil || !strings.Contains(got, "does not match") {
		t.Errorf("tampered tarball: %q, %v", got, err)
	}
}

// A deployment window opened, marked live or ended with a session is refused at an organization's address
// unless the session's person is an admin of that organization: an admin elsewhere is not one here.
func TestDeploymentWritesNeedThisOrganizationsAdmin(t *testing.T) {
	r := newRig(t, nil, func(reg *tenant.Registry) { reg.Domain = "watch.example.com" })
	alice := r.signIn("alice@example.com", auth.Admin)
	bob := r.signIn("bob@example.com", auth.Admin)
	var made struct {
		URL string `json:"url"`
	}
	r.do(alice, "POST", "/api/v1/orgs", map[string]string{"name": "Acme Corp"}, &made)
	acme, addr := "acme-corp.watch.example.com", strings.TrimSuffix(made.URL, "/")
	post := func(c *http.Client, path string, body any) (int, string) {
		t.Helper()
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", r.srv.URL+path, bytes.NewReader(b))
		req.Host = acme
		req.Header.Set("Origin", addr)
		req.Header.Set("Content-Type", "application/json")
		for _, ck := range c.Jar.Cookies(req.URL) {
			req.AddCookie(ck)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(data)
	}
	start := map[string]any{"target": "acme-api", "scope": map[string]any{"sources": []string{"web-1"}}, "estimate_seconds": 300}
	if code, body := post(bob, "/api/v1/deployments", start); code != 401 {
		t.Errorf("bob, an admin at home only, opened a window at acme: %d %s", code, body)
	}
	code, body := post(alice, "/api/v1/deployments", start)
	if code != 201 {
		t.Fatalf("alice at acme: %d %s", code, body)
	}
	var d struct {
		ID string `json:"id"`
	}
	json.Unmarshal([]byte(body), &d)
	if code, body := post(bob, "/api/v1/deployments/"+d.ID+"/done", map[string]string{"outcome": "failed"}); code != 401 {
		t.Errorf("bob ended acme's window: %d %s", code, body)
	}
}
