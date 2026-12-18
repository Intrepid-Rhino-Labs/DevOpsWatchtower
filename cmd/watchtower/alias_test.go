package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAliasHostsAreLowercasedAndExcludeTheOwnName(t *testing.T) {
	got := aliasHosts(" Old.Example.com., old.example.com, new.example.com,, other.example.com ", "NEW.example.com")
	if !slices.Equal(got, []string{"old.example.com", "other.example.com"}) {
		t.Errorf("got %v", got)
	}
	if aliasHosts("", "new.example.com") != nil {
		t.Error("no aliases from an empty flag")
	}
}

// An alias passes the host policy, so the CA is asked for it; any other name is refused before that.
func TestAnAliasGetsACertificate(t *testing.T) {
	cfg, err := config{acmeDomain: "new.example.com", acmeAliases: "old.example.com", dataDir: t.TempDir(), acmeDirectory: "http://127.0.0.1:1/dir"}.tlsConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.GetCertificate(&tls.ClientHelloInfo{ServerName: "old.example.com"}); err == nil || strings.Contains(err.Error(), "HostWhitelist") {
		t.Errorf("the alias must pass the host policy and fail only on reaching the CA, got %v", err)
	}
	if _, err := cfg.GetCertificate(&tls.ClientHelloInfo{ServerName: "other.example.com"}); err == nil || !strings.Contains(err.Error(), "HostWhitelist") {
		t.Errorf("another name must be refused by the host policy, got %v", err)
	}
}

func TestOnAnAliasAPageLoadIsRedirectedAndEverythingElseServed(t *testing.T) {
	counts := newAliasCounts([]string{"old.example.com"})
	served := 0
	h := withAliases(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { served++ }), "https://new.example.com/", counts)
	do := func(method, host, path, accept string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		r.Host = host
		if accept != "" {
			r.Header.Set("Accept", accept)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	w := do(http.MethodGet, "OLD.example.com:443", "/hosts/web-1?range=1h", "text/html,application/xhtml+xml")
	if w.Code != http.StatusPermanentRedirect || w.Header().Get("Location") != "https://new.example.com/hosts/web-1?range=1h" {
		t.Errorf("page load on the alias: %d %q", w.Code, w.Header().Get("Location"))
	}
	if served != 0 {
		t.Error("a redirected page load must not reach the collector")
	}
	// An agent's push, an API read that asks for HTML, and anything on the own name are served as they are.
	for _, c := range []struct{ method, host, path, accept string }{
		{http.MethodPost, "old.example.com", "/api/v1/push", ""},
		{http.MethodGet, "old.example.com", "/api/v1/deployments", "text/html"},
		{http.MethodGet, "old.example.com", "/healthz", "*/*"},
		{http.MethodGet, "new.example.com", "/hosts", "text/html"},
	} {
		if w := do(c.method, c.host, c.path, c.accept); w.Code != http.StatusOK {
			t.Errorf("%s %s%s: %d, want it served", c.method, c.host, c.path, w.Code)
		}
	}
	if served != 4 {
		t.Errorf("served %d, want 4", served)
	}

	got := counts.take()
	want := map[string]int{"/hosts/web-1": 1, "/api/v1": 2, "/healthz": 1}
	if len(got["old.example.com"]) != len(want) {
		t.Errorf("counted %v, want %v", got, want)
	}
	for p, n := range want {
		if got["old.example.com"][p] != n {
			t.Errorf("path %s: %d, want %d", p, got["old.example.com"][p], n)
		}
	}
	if after := counts.take(); len(after["old.example.com"]) != 0 {
		t.Errorf("take must start again from zero, got %v", after)
	}
}

func TestNoAliasesLeavesTheHandlerAsItIs(t *testing.T) {
	next := http.NotFoundHandler()
	if h := withAliases(next, "https://new.example.com", newAliasCounts(nil)); h == nil {
		t.Fatal("nil handler")
	}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Accept", "text/html")
	w := httptest.NewRecorder()
	withAliases(next, "https://new.example.com", newAliasCounts(nil)).ServeHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Errorf("got %d", w.Code)
	}
}

// The hourly line says zero too, which is what shows an old name is no longer used.
func TestTheReportLogsEachAliasZeroIncluded(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	counts := newAliasCounts([]string{"old.example.com"})
	counts.add("old.example.com", "/api/v1/push")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { reportAliases(ctx, logger, 20*time.Millisecond, counts); close(done) }()
	time.Sleep(70 * time.Millisecond)
	cancel()
	<-done
	out := buf.String()
	if !strings.Contains(out, `msg="alias requests" host=old.example.com requests=1 every=20ms path:/api/v1=1`) {
		t.Errorf("first line: %s", out)
	}
	if !strings.Contains(out, "host=old.example.com requests=0") {
		t.Errorf("a later hour with no requests must still be logged: %s", out)
	}
}
