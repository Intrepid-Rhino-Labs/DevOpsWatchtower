package api

import (
	"errors"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/sso"
)

const (
	// ssoStateCookie binds a flow's state to the browser that started it.
	ssoStateCookie = "wt_sso_state"
	// ssoLinkedCookie marks a browser that linked or signed in with the provider, so a later visit there
	// tries a silent sign-in. It holds no secret.
	ssoLinkedCookie = "wt_sso_linked"
	ssoLinkedTTL    = 400 * 24 * time.Hour
	// ssoTriedCookie, kept for the browser session, stops a second silent attempt after one failed or the
	// person signed out, so a provider without a session never sends the browser round in a loop.
	ssoTriedCookie = "wt_sso_tried"
)

func (s *Server) ssoRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/auth/sso", s.ssoInfo)
	mux.HandleFunc("GET /auth/sso/start", s.limited(s.ssoStart))
	mux.HandleFunc("GET /auth/sso/callback", s.limited(s.ssoCallback))
	mux.HandleFunc("POST /api/v1/me/sso", s.signedIn(false, s.ssoLinkBegin))
	mux.HandleFunc("DELETE /api/v1/me/sso", s.signedIn(false, s.ssoUnlink))
}

// ssoInfo tells the sign-in page whether to offer the provider, and its name.
func (s *Server) ssoInfo(w http.ResponseWriter, r *http.Request) {
	if s.SSO == nil {
		writeJSON(w, map[string]any{"enabled": false})
		return
	}
	writeJSON(w, map[string]any{"enabled": true, "name": s.SSO.Name()})
}

// safeNext keeps a return path on this collector: an absolute path, not a scheme-relative URL.
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/\\") || strings.ContainsAny(next, "\r\n") {
		return "/"
	}
	return next
}

// signInPage is the sign-in page, with what to report (an sso code the page explains) and where to go after.
func signInPage(code, next string) string {
	q := url.Values{}
	if code != "" {
		q.Set("sso", code)
	}
	if next != "/" && next != "" {
		q.Set("next", next)
	}
	if len(q) == 0 {
		return "/signin"
	}
	return "/signin?" + q.Encode()
}

func (s *Server) hasCookie(r *http.Request, name string) bool {
	_, err := r.Cookie(name)
	return err == nil
}

func (s *Server) markTried(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: ssoTriedCookie, Value: "1", Path: "/", Domain: s.CookieDomain,
		HttpOnly: true, Secure: s.secureCookies(), SameSite: http.SameSiteLaxMode})
}

func (s *Server) ssoStart(w http.ResponseWriter, r *http.Request) {
	if s.SSO == nil {
		http.NotFound(w, r)
		return
	}
	next := safeNext(r.URL.Query().Get("next"))
	silent := r.URL.Query().Get("silent") == "1"
	state, to, err := s.SSO.Begin(r.Context(), sso.Flow{Purpose: sso.SignIn, Next: next, Silent: silent})
	if err != nil {
		s.logger().Warn("single sign-on unavailable", "err", err)
		if silent {
			s.markTried(w)
			http.Redirect(w, r, signInPage("", next), http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, signInPage("unavailable", next), http.StatusSeeOther)
		return
	}
	s.setCookie(w, ssoStateCookie, state, sso.FlowTTL)
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// ssoLinkBegin starts linking the signed-in person's account; the page sends the browser to the URL.
func (s *Server) ssoLinkBegin(w http.ResponseWriter, r *http.Request) {
	if s.SSO == nil {
		http.Error(w, "no single sign-on provider is set up", http.StatusNotFound)
		return
	}
	state, to, err := s.SSO.Begin(r.Context(), sso.Flow{Purpose: sso.Link, Person: person(r).ID})
	if errors.Is(err, sso.ErrUnavailable) {
		http.Error(w, s.SSO.Name()+" did not answer; try again later", http.StatusBadGateway)
		return
	} else if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	s.setCookie(w, ssoStateCookie, state, sso.FlowTTL)
	writeJSON(w, map[string]string{"url": to})
}

func (s *Server) ssoUnlink(w http.ResponseWriter, r *http.Request) {
	if s.SSO == nil {
		http.Error(w, "no single sign-on provider is set up", http.StatusNotFound)
		return
	}
	err := s.Auth.UnlinkSSO(person(r), s.SSO.Issuer())
	if errors.Is(err, auth.ErrNotFound) {
		http.Error(w, "this account is not linked", http.StatusNotFound)
		return
	}
	if err == nil {
		s.setCookie(w, ssoLinkedCookie, "", -time.Second)
	}
	respond(w, map[string]string{"status": "unlinked"}, err)
}

// ssoCallback is where the provider sends the browser back. The state must match the cookie of the
// browser that started the flow and a flow still held; then the code is traded and the ID token checked.
// A sign-in takes the person who linked the identity, and only with a second factor when that is required.
func (s *Server) ssoCallback(w http.ResponseWriter, r *http.Request) {
	if s.SSO == nil {
		http.NotFound(w, r)
		return
	}
	q := r.URL.Query()
	c, err := r.Cookie(ssoStateCookie)
	s.setCookie(w, ssoStateCookie, "", -time.Second)
	if err != nil || q.Get("state") == "" || c.Value != q.Get("state") {
		s.markTried(w)
		http.Redirect(w, r, signInPage("state", "/"), http.StatusSeeOther)
		return
	}
	f, ok := s.SSO.Take(q.Get("state"))
	if !ok {
		s.markTried(w)
		http.Redirect(w, r, signInPage("state", "/"), http.StatusSeeOther)
		return
	}
	fail := func(code string) {
		if f.Silent {
			s.markTried(w)
		}
		if f.Purpose == sso.Link {
			http.Redirect(w, r, "/settings/profile?sso="+code, http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, signInPage(code, f.Next), http.StatusSeeOther)
	}
	if e := q.Get("error"); e != "" {
		if f.Silent {
			// login_required and its kin: nobody is signed in there, so the normal page, with nothing to report.
			fail("")
			return
		}
		fail("refused")
		return
	}
	id, err := s.SSO.Finish(r.Context(), f, q.Get("code"))
	if err != nil {
		s.logger().Warn("single sign-on refused", "err", err)
		if errors.Is(err, sso.ErrUnavailable) {
			fail("unavailable")
			return
		}
		fail("invalid")
		return
	}
	if f.Purpose == sso.Link {
		s.ssoLink(w, r, f, id)
		return
	}
	if s.SSO.NeedsSecondFactor() && !id.SecondFactor {
		s.Auth.Audit(id.Email, "sign in refused", "single sign-on without a second factor")
		fail("second_factor")
		return
	}
	p, err := s.Auth.PersonBySSO(id.Issuer, id.Subject)
	if errors.Is(err, auth.ErrNotFound) {
		fail("unlinked")
		return
	} else if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := s.startSession(w, p); errors.Is(err, errNotMember) {
		fail("member")
		return
	} else if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.Auth.Audit(p.Email, "sign in", "single sign-on")
	s.setCookie(w, ssoLinkedCookie, "1", ssoLinkedTTL)
	http.Redirect(w, r, f.Next, http.StatusSeeOther)
}

// ssoLink finishes a link: the browser must still hold the session of the person who started it.
func (s *Server) ssoLink(w http.ResponseWriter, r *http.Request, f sso.Flow, id sso.Identity) {
	back := func(code string) { http.Redirect(w, r, "/settings/profile?sso="+code, http.StatusSeeOther) }
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		back("state")
		return
	}
	p, err := s.Auth.Session(c.Value)
	if err != nil || p.ID != f.Person {
		back("state")
		return
	}
	if err := s.Auth.LinkSSO(p, id.Issuer, id.Subject, id.Email); errors.Is(err, auth.ErrLinkTaken) {
		back("taken")
		return
	} else if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.setCookie(w, ssoLinkedCookie, "1", ssoLinkedTTL)
	back("linked")
}

// silentSignIn sends an unauthenticated browser opening a dashboard page to the provider with prompt=none
// first, when the provider is set up for it, and once per browser session at most.
func (s *Server) silentSignIn(ui http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.SSO != nil && s.SSO.TrySilent(s.hasCookie(r, ssoLinkedCookie)) && !s.hasCookie(r, ssoTriedCookie) &&
			navigation(r) && dashboardPage(r.URL.Path) && !s.liveSession(r) {
			http.Redirect(w, r, "/auth/sso/start?silent=1&next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
			return
		}
		ui.ServeHTTP(w, r)
	})
}

// navigation says whether a request is a browser opening a page, not a script or an asset.
func navigation(r *http.Request) bool {
	if mode := r.Header.Get("Sec-Fetch-Mode"); mode != "" {
		return mode == "navigate" && r.Header.Get("Sec-Fetch-Dest") != "iframe"
	}
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

// dashboardPage says whether a path is one of the dashboard's signed-in pages: not the sign-in pages, a
// status page, or a file.
func dashboardPage(p string) bool {
	for _, prefix := range []string{"/signin", "/signup", "/auth/", "/status", "/assets/", "/brand/"} {
		if strings.HasPrefix(p, prefix) {
			return false
		}
	}
	return path.Ext(p) == ""
}

func (s *Server) liveSession(r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	_, err = s.Auth.Session(c.Value)
	return err == nil
}
