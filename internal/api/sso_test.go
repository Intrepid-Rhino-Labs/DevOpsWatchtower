package api_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/api/apitest"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/sso"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/sso/ssotest"
)

// ssoHarness is a collector with a stand-in provider set up, and a dashboard stand-in that answers
// "dashboard" for every page the API does not claim.
type ssoHarness struct {
	*apitest.Harness
	idp *ssotest.Provider
}

func newSSOHarness(t *testing.T, mutate func(*sso.Config)) *ssoHarness {
	t.Helper()
	h := apitest.New(t, apitest.Options{UI: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "dashboard") })})
	idp := ssotest.Start("watchtower", "client-secret")
	t.Cleanup(idp.Close)
	cfg := sso.Config{Issuer: idp.URL, ClientID: "watchtower", ClientSecret: "client-secret", RedirectURL: h.URL + "/auth/sso/callback",
		Name: "Stand-in", SecondFactor: true}
	if mutate != nil {
		mutate(&cfg)
	}
	c, err := sso.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h.API.SSO = c
	idp.Subject, idp.Email, idp.AMR = "sub-1", "ada@example.com", []string{"hwk", "mfa"}
	return &ssoHarness{Harness: h, idp: idp}
}

// tab is a browser: it follows redirects through the provider and stops at the first collector page that
// is not part of the flow, whose address is in landed.
type tab struct {
	t      *testing.T
	h      *ssoHarness
	client *http.Client
}

func (h *ssoHarness) tab(t *testing.T, jar http.CookieJar) *tab {
	if jar == nil {
		jar, _ = cookiejar.New(nil)
	}
	collector, _ := url.Parse(h.URL)
	return &tab{t: t, h: h, client: &http.Client{Jar: jar, CheckRedirect: func(r *http.Request, _ []*http.Request) error {
		if r.URL.Host == collector.Host && !strings.HasPrefix(r.URL.Path, "/auth/sso/") {
			return http.ErrUseLastResponse
		}
		return nil
	}}}
}

// open navigates to u and returns where it landed (a path and query) and the body when it landed there.
func (b *tab) open(u string) (landed, body string) {
	b.t.Helper()
	req, _ := http.NewRequest("GET", u, nil)
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Accept", "text/html")
	res, err := b.client.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	if loc := res.Header.Get("Location"); loc != "" {
		return loc, ""
	}
	return res.Request.URL.RequestURI(), string(data)
}

func (b *tab) call(method, path string) (int, string) {
	b.t.Helper()
	req, _ := http.NewRequest(method, b.h.URL+path, nil)
	req.Header.Set("Origin", b.h.URL)
	res, err := b.client.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(data)
}

func (b *tab) cookie(name string) string {
	u, _ := url.Parse(b.h.URL)
	for _, c := range b.client.Jar.Cookies(u) {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}

// signedInTab is a tab holding a session of a new admin with email.
func (h *ssoHarness) signedInTab(t *testing.T, email string) *tab {
	return h.tab(t, h.SignIn(t, email, auth.Admin).Jar)
}

// link links the tab's person to whoever is signed in at the provider, and returns where it landed.
func (b *tab) link() string {
	b.t.Helper()
	code, body := b.call("POST", "/api/v1/me/sso")
	if code != 200 {
		b.t.Fatalf("link: %d %s", code, body)
	}
	var out struct{ URL string }
	json.Unmarshal([]byte(body), &out)
	landed, _ := b.open(out.URL)
	return landed
}

func (b *tab) me() (int, string) { return b.call("GET", "/api/v1/me") }

func TestSSOLinkThenSignInWithNoOtherStep(t *testing.T) {
	h := newSSOHarness(t, nil)
	owner := h.signedInTab(t, "ada@example.com")
	if landed := owner.link(); landed != "/settings/profile?sso=linked" {
		t.Fatalf("link landed on %s", landed)
	}
	if _, body := owner.me(); !strings.Contains(body, `"sso":{"email":"ada@example.com","linked":true,"name":"Stand-in"}`) {
		t.Fatalf("me after linking: %s", body)
	}
	a := h.idp.Authorizations[0]
	if a.Get("code_challenge_method") != "S256" || a.Get("code_challenge") == "" || a.Get("nonce") == "" || a.Get("prompt") != "" ||
		a.Get("redirect_uri") != h.URL+"/auth/sso/callback" || !strings.Contains(a.Get("scope"), "openid") {
		t.Fatalf("authorize request: %v", a)
	}

	// Another browser, signed in at the provider only: the button signs the linked person in.
	b := h.tab(t, nil)
	if landed, _ := b.open(h.URL + "/auth/sso/start?next=" + url.QueryEscape("/alarms?x=1")); landed != "/alarms?x=1" {
		t.Fatalf("sign-in landed on %s", landed)
	}
	if code, body := b.me(); code != 200 || !strings.Contains(body, `"email":"ada@example.com"`) {
		t.Fatalf("me after signing in: %d %s", code, body)
	}
	if b.cookie("wt_sso_linked") != "1" {
		t.Fatal("no linked-before cookie after signing in")
	}
	if h.idp.Exchanges != 2 || h.idp.PKCEFailures != 0 {
		t.Fatalf("exchanges %d, PKCE failures %d", h.idp.Exchanges, h.idp.PKCEFailures)
	}

	// Unlinked, the same provider sign-in no longer gets in.
	if code, body := owner.call("DELETE", "/api/v1/me/sso"); code != 200 {
		t.Fatalf("unlink: %d %s", code, body)
	}
	c := h.tab(t, nil)
	if landed, _ := c.open(h.URL + "/auth/sso/start"); landed != "/signin?sso=unlinked" {
		t.Fatalf("after unlinking, landed on %s", landed)
	}
}

func TestSSORefusesBadTokensUnlinkedSubjectsAndNoSecondFactor(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*ssotest.Provider)
		want  string
	}{
		{"wrong issuer", func(p *ssotest.Provider) {
			p.Tamper = func(c map[string]any) { c["iss"] = "https://other.example.com" }
		}, "invalid"},
		{"wrong audience", func(p *ssotest.Provider) { p.Tamper = func(c map[string]any) { c["aud"] = "someone-else" } }, "invalid"},
		{"issued to another client", func(p *ssotest.Provider) {
			p.Tamper = func(c map[string]any) {
				c["aud"] = []string{c["aud"].(string), "other-client"}
				c["azp"] = "other-client"
			}
		}, "invalid"},
		{"several audiences, no authorized party", func(p *ssotest.Provider) {
			p.Tamper = func(c map[string]any) { c["aud"] = []string{c["aud"].(string), "other-client"} }
		}, "invalid"},
		{"another client as the only audience's authorized party", func(p *ssotest.Provider) {
			p.Tamper = func(c map[string]any) { c["azp"] = "other-client" }
		}, "invalid"},
		{"wrong nonce", func(p *ssotest.Provider) { p.Tamper = func(c map[string]any) { c["nonce"] = "not-the-one" } }, "invalid"},
		{"no nonce", func(p *ssotest.Provider) { p.Tamper = func(c map[string]any) { delete(c, "nonce") } }, "invalid"},
		{"expired", func(p *ssotest.Provider) {
			p.Tamper = func(c map[string]any) { c["exp"] = time.Now().Add(-time.Minute).Unix() }
		}, "invalid"},
		{"signed by another key", func(p *ssotest.Provider) { p.WrongKey = true }, "invalid"},
		{"no second factor", func(p *ssotest.Provider) { p.AMR = []string{"hwk"} }, "second_factor"},
		{"unlinked subject", func(p *ssotest.Provider) { p.Subject = "sub-2" }, "unlinked"},
		{"refused at the provider", func(p *ssotest.Provider) { p.Subject = "" }, "refused"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newSSOHarness(t, nil)
			if landed := h.signedInTab(t, "ada@example.com").link(); landed != "/settings/profile?sso=linked" {
				t.Fatalf("link landed on %s", landed)
			}
			h.idp.Lock()
			tc.setup(h.idp)
			h.idp.Unlock()
			b := h.tab(t, nil)
			if landed, _ := b.open(h.URL + "/auth/sso/start"); landed != "/signin?sso="+tc.want {
				t.Fatalf("landed on %s, want sso=%s", landed, tc.want)
			}
			if code, _ := b.me(); code != http.StatusUnauthorized {
				t.Fatalf("signed in anyway: %d", code)
			}
		})
	}
}

func TestSSOTakesSeveralAudiencesWithThisClientAsAuthorizedParty(t *testing.T) {
	h := newSSOHarness(t, nil)
	h.signedInTab(t, "ada@example.com").link()
	h.idp.Lock()
	h.idp.Tamper = func(c map[string]any) { c["azp"] = c["aud"]; c["aud"] = []string{c["aud"].(string), "other-client"} }
	h.idp.Unlock()
	if landed, _ := h.tab(t, nil).open(h.URL + "/auth/sso/start"); landed != "/" {
		t.Fatalf("landed on %s", landed)
	}
}

func TestSSOSecondFactorByACRAndOptional(t *testing.T) {
	h := newSSOHarness(t, func(c *sso.Config) { c.SecondFactorACR = []string{"2fa"} })
	h.signedInTab(t, "ada@example.com").link()
	h.idp.ACR = "1fa" // amr still says mfa, but the acr setting decides
	if landed, _ := h.tab(t, nil).open(h.URL + "/auth/sso/start"); landed != "/signin?sso=second_factor" {
		t.Fatalf("acr 1fa landed on %s", landed)
	}
	h.idp.ACR = "2fa"
	if landed, _ := h.tab(t, nil).open(h.URL + "/auth/sso/start"); landed != "/" {
		t.Fatalf("acr 2fa landed on %s", landed)
	}

	off := newSSOHarness(t, func(c *sso.Config) { c.SecondFactor = false })
	off.signedInTab(t, "ada@example.com").link()
	off.idp.AMR = []string{"pwd"}
	if landed, _ := off.tab(t, nil).open(off.URL + "/auth/sso/start"); landed != "/" {
		t.Fatalf("with the second factor not required, landed on %s", landed)
	}
}

// step runs one leg of a flow by hand and returns the Location it answered.
func step(t *testing.T, c *http.Client, u string) string {
	t.Helper()
	res, err := c.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.Header.Get("Location")
}

func TestSSORefusesABadStateAndACodeFromAnotherFlow(t *testing.T) {
	h := newSSOHarness(t, nil)
	h.signedInTab(t, "ada@example.com").link()
	manual := func() (*http.Client, string) {
		c := browser()
		return c, step(t, c, step(t, c, h.URL+"/auth/sso/start"))
	}
	assertLanded := func(c *http.Client, callback, want string) {
		t.Helper()
		if loc := step(t, c, callback); loc != want {
			t.Fatalf("callback %s answered %s, want %s", callback, loc, want)
		}
	}

	// The state in the callback is not the one this browser holds.
	c, callback := manual()
	u, _ := url.Parse(callback)
	q := u.Query()
	q.Set("state", "forged")
	u.RawQuery = q.Encode()
	assertLanded(c, u.String(), "/signin?sso=state")

	// Another browser, without the state cookie, brings the callback.
	_, callback = manual()
	assertLanded(browser(), callback, "/signin?sso=state")

	// A browser in a flow of its own is brought another browser's callback (sign-in forgery).
	victim, _ := manual()
	_, attackers := manual()
	assertLanded(victim, attackers, "/signin?sso=state")

	// A state works once.
	c, callback = manual()
	assertLanded(c, callback, "/")
	assertLanded(c, callback, "/signin?sso=state")
	// Even with its cookie put back, as a copy of the browser would have it.
	u, _ = url.Parse(callback)
	collector, _ := url.Parse(h.URL)
	c.Jar.SetCookies(collector, []*http.Cookie{{Name: "wt_sso_state", Value: u.Query().Get("state"), Path: "/"}})
	assertLanded(c, callback, "/signin?sso=state")

	// A code from one flow, brought back with another flow's state: the verifier is the second flow's, so the
	// provider refuses the trade (PKCE).
	c = browser()
	first := step(t, c, step(t, c, h.URL+"/auth/sso/start"))
	second := step(t, c, step(t, c, h.URL+"/auth/sso/start")) // c now holds the second flow's state
	u1, _ := url.Parse(first)
	u2, _ := url.Parse(second)
	q = u2.Query()
	q.Set("code", u1.Query().Get("code"))
	u2.RawQuery = q.Encode()
	before := h.idp.PKCEFailures
	assertLanded(c, u2.String(), "/signin?sso=invalid")
	if h.idp.PKCEFailures != before+1 {
		t.Fatalf("PKCE failures %d, want %d", h.idp.PKCEFailures, before+1)
	}
}

func TestSSOSilentSignInFallsBackOnceWithoutLoops(t *testing.T) {
	h := newSSOHarness(t, nil)
	owner := h.signedInTab(t, "ada@example.com")
	owner.link()

	// A browser that never linked or signed in with the provider is not sent there.
	if landed, body := h.tab(t, nil).open(h.URL + "/fleet"); landed != "/fleet" || body != "dashboard" {
		t.Fatalf("browser without the linked cookie: %s %q", landed, body)
	}

	// Linked before, nobody signed in at the provider: login_required, then the sign-in page, once.
	jar, _ := cookiejar.New(nil)
	collector, _ := url.Parse(h.URL)
	jar.SetCookies(collector, []*http.Cookie{{Name: "wt_sso_linked", Value: "1", Path: "/"}})
	b := h.tab(t, jar)
	h.idp.Subject = ""
	n := len(h.idp.Authorizations)
	if landed, _ := b.open(h.URL + "/hosts/web-1"); landed != "/signin?next=%2Fhosts%2Fweb-1" {
		t.Fatalf("silent sign-in with no provider session landed on %s", landed)
	}
	if got := h.idp.Authorizations[n].Get("prompt"); got != "none" {
		t.Fatalf("silent attempt sent prompt %q", got)
	}
	if landed, body := b.open(h.URL + "/hosts/web-1"); landed != "/hosts/web-1" || body != "dashboard" {
		t.Fatalf("second visit tried again: %s", landed)
	}

	// Signed in at the provider: the visit signs in with nothing to press.
	h.idp.Subject = "sub-1"
	c := h.tab(t, nil)
	c.client.Jar.SetCookies(collector, []*http.Cookie{{Name: "wt_sso_linked", Value: "1", Path: "/"}})
	if landed, _ := c.open(h.URL + "/alarms"); landed != "/alarms" {
		t.Fatalf("silent sign-in landed on %s", landed)
	}
	if code, _ := c.me(); code != 200 {
		t.Fatalf("silent sign-in left no session: %d", code)
	}
	// Signed in, pages are served without a trip.
	m := len(h.idp.Authorizations)
	if _, body := c.open(h.URL + "/alarms"); body != "dashboard" || len(h.idp.Authorizations) != m {
		t.Fatalf("a signed-in visit went to the provider")
	}
	// Signing out stops silent sign-in for the rest of the browser session.
	if code, _ := c.call("POST", "/api/v1/auth/signout"); code != 200 {
		t.Fatal("sign out")
	}
	if landed, body := c.open(h.URL + "/alarms"); body != "dashboard" || len(h.idp.Authorizations) != m {
		t.Fatalf("after signing out, the visit went to the provider: %s", landed)
	}

	// Scripts and files are never sent to the provider.
	d := h.tab(t, jar)
	req, _ := http.NewRequest("GET", h.URL+"/assets/app.js", nil)
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	if res, _ := d.client.Do(req); res.StatusCode != 200 {
		t.Fatalf("asset: %d", res.StatusCode)
	}
}

func TestSSOProviderDownLeavesPasskeysAndLinks(t *testing.T) {
	h := newSSOHarness(t, nil)
	h.idp.Close()
	jar, _ := cookiejar.New(nil)
	collector, _ := url.Parse(h.URL)
	jar.SetCookies(collector, []*http.Cookie{{Name: "wt_sso_linked", Value: "1", Path: "/"}})
	b := h.tab(t, jar)
	if landed, _ := b.open(h.URL + "/"); landed != "/signin" {
		t.Fatalf("silent sign-in with the provider down landed on %s", landed)
	}
	if b.cookie("wt_sso_tried") != "1" {
		t.Fatal("no tried cookie after a failed silent attempt")
	}
	if landed, _ := h.tab(t, nil).open(h.URL + "/auth/sso/start"); landed != "/signin?sso=unavailable" {
		t.Fatalf("button with the provider down landed on %s", landed)
	}
	if code, body := b.call("POST", "/api/v1/auth/passkey/login/begin"); code != 200 || !strings.Contains(body, "challenge") {
		t.Fatalf("passkey sign-in with the provider down: %d %s", code, body)
	}
	owner := h.signedInTab(t, "ada@example.com")
	if code, _ := owner.call("POST", "/api/v1/me/sso"); code != http.StatusBadGateway {
		t.Fatalf("linking with the provider down: %d", code)
	}
}

func TestSSOLinkRules(t *testing.T) {
	h := newSSOHarness(t, nil)
	h.signedInTab(t, "ada@example.com").link()
	// Someone else cannot take a provider identity that is linked already.
	if landed := h.signedInTab(t, "bob@example.com").link(); landed != "/settings/profile?sso=taken" {
		t.Fatalf("second link landed on %s", landed)
	}
	// A link finishes only for the person who started it, though the browser's session changed meanwhile.
	cy := h.signedInTab(t, "cy@example.com")
	code, body := cy.call("POST", "/api/v1/me/sso")
	if code != 200 {
		t.Fatalf("link: %d %s", code, body)
	}
	var started struct{ URL string }
	json.Unmarshal([]byte(body), &started)
	collector, _ := url.Parse(h.URL)
	for _, c := range h.SignIn(t, "dee@example.com", auth.Admin).Jar.Cookies(collector) {
		if c.Name == "wt_session" {
			cy.client.Jar.SetCookies(collector, []*http.Cookie{{Name: c.Name, Value: c.Value, Path: "/"}})
		}
	}
	h.idp.Subject = "sub-3"
	if landed, _ := cy.open(started.URL); landed != "/settings/profile?sso=state" {
		t.Fatalf("link finished in another person's session: %s", landed)
	}
	h.idp.Subject = "sub-1"
	// A next that leaves the collector is dropped.
	if landed, _ := h.tab(t, nil).open(h.URL + "/auth/sso/start?next=" + url.QueryEscape("//evil.example.com/x")); landed != "/" {
		t.Fatalf("next left the collector: %s", landed)
	}
	// Linking is for signed-in people only, from the collector's own pages.
	if code, _ := do(t, browser(), "POST", h.URL+"/api/v1/me/sso", h.URL, nil); code != http.StatusUnauthorized {
		t.Fatalf("link without a session: %d", code)
	}
	if code, _ := do(t, h.SignIn(t, "eve@example.com", auth.Viewer), "POST", h.URL+"/api/v1/me/sso", "", nil); code != 200 {
		t.Fatalf("a viewer may link their own account: %d", code)
	}
}

func TestSSOOffUnlessConfigured(t *testing.T) {
	h := apitest.New(t, apitest.Options{UI: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "dashboard") })})
	if code, body := do(t, browser(), "GET", h.URL+"/api/v1/auth/sso", "", nil); code != 200 || !strings.Contains(body, `"enabled":false`) {
		t.Fatalf("info: %d %s", code, body)
	}
	if code, _ := do(t, browser(), "GET", h.URL+"/auth/sso/start", "", nil); code != http.StatusNotFound {
		t.Fatalf("start: %d", code)
	}
	_, body := do(t, h.SignIn(t, "ada@example.com", auth.Admin), "GET", h.URL+"/api/v1/me", "", nil)
	if strings.Contains(body, `"sso"`) {
		t.Fatalf("me offers sso: %s", body)
	}
}
