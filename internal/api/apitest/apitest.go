// Package apitest runs the collector's real HTTP API in tests, with its store, auth database and a local
// SMTP stand-in.
package apitest

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/api"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/deploy"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/events"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/live"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/mail"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/mail/mailtest"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/rollup"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
)

type Options struct {
	// Now is the store's clock, for the seq series' timestamps.
	Now func() time.Time
	// Wrap, when set, wraps the API handler, to record or fail requests.
	Wrap func(http.Handler) http.Handler
	// UI, when set, serves the pages the API does not claim, as the dashboard does.
	UI http.Handler
}

type Harness struct {
	URL          string
	Minute, Hour *rollup.Tier
	Roller       *rollup.Roller
	Server       *httptest.Server
	API          *api.Server
	Store        *store.Store
	Auth         *auth.Service
	Deploys      *deploy.Service
	SMTP         *mailtest.Server
}

func New(t testing.TB, o Options) *Harness {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	hub := &live.Hub{}
	so := store.DefaultOptions()
	so.Logger = logger
	so.OnStored = hub.Stored
	if o.Now != nil {
		so.Now = o.Now
	}
	st, err := store.Open(t.TempDir(), so)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	db, err := auth.OpenDB(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	smtp, err := mailtest.Start("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { smtp.Close() })

	minute, err := rollup.OpenTier(filepath.Join(t.TempDir(), "minute"), "minute", time.Minute, rollup.MinuteRetention, 2*time.Hour, 24*time.Hour, logger)
	if err != nil {
		t.Fatal(err)
	}
	hour, err := rollup.OpenTier(filepath.Join(t.TempDir(), "hour"), "hour", time.Hour, rollup.HourRetention, rollup.HourBlock, 31*24*time.Hour, logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { minute.Close(); hour.Close() })
	h := &Harness{Store: st, SMTP: smtp, Minute: minute, Hour: hour}
	now := time.Now
	if o.Now != nil {
		now = o.Now
	}
	h.Roller = &rollup.Roller{Raw: st, Minute: minute, Hour: hour, Delay: 0, Now: now, Logger: logger}
	h.Auth = &auth.Service{DB: db, Mail: mail.SMTP{Addr: smtp.Addr(), From: "wt@localhost"}}
	evs := &events.Store{DB: db}
	if err := evs.Init(); err != nil {
		t.Fatal(err)
	}
	retired, err := store.OpenRetired(db)
	if err != nil {
		t.Fatal(err)
	}
	h.Deploys = &deploy.Service{DB: db, Store: st, Events: evs, Groups: h.Auth.SourceGroups, Now: now, Logger: logger}
	h.API = &api.Server{Store: st, Auth: h.Auth, Live: hub, Events: evs, Minute: minute, Hour: hour, Logger: logger, Retired: retired,
		Deploys: h.Deploys, UI: o.UI}
	var handler http.Handler = h.API.Handler()
	if o.Wrap != nil {
		handler = o.Wrap(handler)
	}
	h.Server = httptest.NewUnstartedServer(handler)
	var p http.Protocols
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)
	h.Server.Config.Protocols = &p
	h.Server.Start()
	t.Cleanup(h.Server.Close)
	// WebAuthn needs a domain, not an IP address.
	h.URL = strings.Replace(h.Server.URL, "127.0.0.1", "localhost", 1)
	h.API.Origin = h.URL
	h.Auth.BaseURL = h.URL
	wa, err := api.NewWebAuthn(h.URL)
	if err != nil {
		t.Fatal(err)
	}
	h.API.WebAuthn = wa
	return h
}

// Token enrolls source in group "test" and returns its push token.
func (h *Harness) Token(t testing.TB, source string) string {
	t.Helper()
	code, err := h.Auth.CreateEnrollmentCode("test", "test")
	if err != nil {
		t.Fatal(err)
	}
	token, err := h.Auth.Enroll(code, source)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// SignIn makes a person with role and returns a client holding their session cookie, which adds the
// collector's Origin to every request as a browser would.
func (h *Harness) SignIn(t testing.TB, email string, role auth.Role) *http.Client {
	t.Helper()
	link, err := h.Auth.Invite("test", email, role, false)
	if err != nil {
		t.Fatal(err)
	}
	p, err := h.Auth.ConsumeLink(strings.SplitN(link, "token=", 2)[1])
	if err != nil {
		t.Fatal(err)
	}
	session, err := h.Auth.NewSession(p)
	if err != nil {
		t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	u, _ := url.Parse(h.URL)
	jar.SetCookies(u, []*http.Cookie{{Name: "wt_session", Value: session, Path: "/"}})
	return &http.Client{Jar: jar, Transport: originTransport{origin: h.URL}}
}

type originTransport struct{ origin string }

func (o originTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Origin", o.origin)
	return http.DefaultTransport.RoundTrip(r)
}
