package deploy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// hookServer is a service's hook endpoint: it checks each call's signature with secret, keeps the events it
// heard, and answers with status after delay.
type hookServer struct {
	*httptest.Server
	mu      sync.Mutex
	secret  string
	status  int
	delay   time.Duration
	events  []string
	bodies  []hookBody
	badSigs int
	release chan struct{}
}

func newHookServer(t *testing.T, status int, delay time.Duration) *hookServer {
	t.Helper()
	hs := &hookServer{status: status, delay: delay, release: make(chan struct{})}
	hs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		hs.mu.Lock()
		sig, ts := r.Header.Get("Watchtower-Signature"), ""
		if p, ok := strings.CutPrefix(sig, "t="); ok {
			ts, _, _ = strings.Cut(p, ",")
		}
		n, _ := strconv.ParseInt(ts, 10, 64)
		at := time.Unix(n, 0)
		if hs.secret == "" || Sign(hs.secret, at, body) != sig || r.Header.Get("Watchtower-Delivery") == "" {
			hs.badSigs++
		}
		var b hookBody
		json.Unmarshal(body, &b)
		hs.events = append(hs.events, r.Header.Get("Watchtower-Event"))
		hs.bodies = append(hs.bodies, b)
		hs.mu.Unlock()
		select {
		case <-time.After(hs.delay):
		case <-hs.release:
		case <-r.Context().Done():
		}
		w.WriteHeader(hs.status)
	}))
	t.Cleanup(func() { close(hs.release); hs.Close() })
	return hs
}

func (hs *hookServer) heard() ([]string, int) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	return slices.Clone(hs.events), hs.badSigs
}

func (r *rig) addHook(t *testing.T, hs *hookServer, timeout int, onTimeout string) Hook {
	t.Helper()
	h, secret, err := r.svc.AddHook("admin@example.com", HookRequest{Target: "agents-api", URL: hs.URL + "/hooks/watchtower", TimeoutSeconds: timeout, OnTimeout: onTimeout})
	if err != nil {
		t.Fatal(err)
	}
	hs.mu.Lock()
	hs.secret = secret
	hs.mu.Unlock()
	return h
}

func (r *rig) startHooked(t *testing.T) Deployment {
	t.Helper()
	d, err := r.svc.Start(context.Background(), "deploy token", StartRequest{Target: "agents-api", Scope: Scope{Sources: []string{"web-1"}}, Version: "v2"})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func (r *rig) waitReady(t *testing.T, id string) Deployment {
	t.Helper()
	d, err := r.svc.Wait(context.Background(), id, 10*time.Second, WaitReady)
	if err != nil {
		t.Fatal(err)
	}
	if d.ReadyMs == nil {
		t.Fatalf("not ready after the wait: %+v", d)
	}
	return d
}

func hookRig(t *testing.T) *rig {
	r := newRig(t)
	r.svc.HooksPrivate = true // the hook servers are on loopback
	t.Cleanup(r.svc.WaitHooks)
	return r
}

func TestAWindowWithNoHooksIsReadyAtItsStart(t *testing.T) {
	r := hookRig(t)
	d := r.startHooked(t)
	if d.ReadyMs == nil || *d.ReadyMs != d.StartedMs || len(d.Hooks) != 0 || len(d.HooksFailed) != 0 {
		t.Fatalf("start = ready %v, hooks %v, failed %v", d.ReadyMs, d.Hooks, d.HooksFailed)
	}
	got, err := r.svc.Wait(context.Background(), d.ID, time.Second, WaitReady)
	if err != nil || got.ReadyMs == nil {
		t.Fatalf("wait = %+v, %v", got, err)
	}
}

func TestAWindowIsReadyOnceItsHooksAnswer(t *testing.T) {
	r := hookRig(t)
	hs := newHookServer(t, http.StatusNoContent, 200*time.Millisecond)
	h := r.addHook(t, hs, 5, "")
	d := r.startHooked(t)
	if d.ReadyMs != nil {
		t.Fatalf("ready at the start with a hook to call")
	}
	d = r.waitReady(t, d.ID)
	if len(d.Hooks) != 1 || d.Hooks[0].HookID != h.ID || d.Hooks[0].State != CallAnswered || *d.Hooks[0].Status != 204 || len(d.HooksFailed) != 0 {
		t.Fatalf("hooks %+v, failed %v", d.Hooks, d.HooksFailed)
	}
	events, bad := hs.heard()
	if !slices.Equal(events, []string{EventStarting}) || bad != 0 {
		t.Fatalf("heard %v with %d bad signatures", events, bad)
	}
	b := hs.bodies[0]
	if b.Target != "agents-api" || b.Deployment == nil || b.Deployment.ID != d.ID || b.Deployment.Version != "v2" || b.Deployment.State != Running {
		t.Fatalf("body %+v", b)
	}
	if raw, _ := json.Marshal(b); strings.Contains(string(raw), "web-1") || strings.Contains(string(raw), "deploy token") {
		t.Errorf("the body tells the scope or who opened it: %s", raw)
	}
}

func TestAHoldHookThatRefusesIsNamedInHooksFailed(t *testing.T) {
	r := hookRig(t)
	refusing := newHookServer(t, http.StatusInternalServerError, 0)
	ok := newHookServer(t, http.StatusOK, 0)
	hold := r.addHook(t, refusing, 5, HookHold)
	r.addHook(t, ok, 5, HookProceed)
	d := r.waitReady(t, r.startHooked(t).ID)
	if !slices.Equal(d.HooksFailed, []string{hold.ID}) {
		t.Fatalf("hooks_failed %v, want %s; calls %+v", d.HooksFailed, hold.ID, d.Hooks)
	}
	for _, c := range d.Hooks {
		if c.HookID == hold.ID && (c.State != CallRefused || *c.Status != 500) {
			t.Errorf("the refusing hook's call: %+v", c)
		}
	}
}

func TestAProceedHookThatTimesOutDoesNotHoldTheWindow(t *testing.T) {
	r := hookRig(t)
	slow := newHookServer(t, http.StatusOK, time.Minute)
	r.addHook(t, slow, 1, HookProceed)
	began := time.Now()
	d := r.waitReady(t, r.startHooked(t).ID)
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("ready after %s, want about the 1 s timeout", took)
	}
	if len(d.HooksFailed) != 0 || d.Hooks[0].State != CallUnreachable || !strings.Contains(d.Hooks[0].Detail, "no answer in 1s") {
		t.Fatalf("failed %v, call %+v", d.HooksFailed, d.Hooks[0])
	}
}

func TestTickMakesReadyAWindowWhoseHookCallsWereLost(t *testing.T) {
	r := hookRig(t)
	stuck := newHookServer(t, http.StatusOK, time.Minute)
	h := r.addHook(t, stuck, 60, HookHold)
	d := r.startHooked(t)
	// As if the collector restarted while it waited: its time has passed, and the call is still pending.
	r.now = r.now.Add(60*time.Second + hookGrace - time.Second)
	if err := r.svc.tickHooks(); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.svc.Get(d.ID); got.ReadyMs != nil {
		t.Fatalf("ready before its hooks' time had passed")
	}
	r.now = r.now.Add(2 * time.Second)
	if err := r.svc.tickHooks(); err != nil {
		t.Fatal(err)
	}
	got, _ := r.svc.Get(d.ID)
	if got.ReadyMs == nil || !slices.Equal(got.HooksFailed, []string{h.ID}) || got.Hooks[0].State != CallLost {
		t.Fatalf("after the tick: ready %v, failed %v, calls %+v", got.ReadyMs, got.HooksFailed, got.Hooks)
	}
}

func TestHooksHearLiveAndEnded(t *testing.T) {
	r := hookRig(t)
	hs := newHookServer(t, http.StatusOK, 0)
	r.addHook(t, hs, 5, "")
	d := r.waitReady(t, r.startHooked(t).ID)
	if _, err := r.svc.Live("deploy token", d.ID, "health 200"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.Finish("deploy token", d.ID, Succeeded, ""); err != nil {
		t.Fatal(err)
	}
	r.svc.WaitHooks()
	events, bad := hs.heard()
	slices.Sort(events)
	if !slices.Equal(events, []string{EventEnded, EventLive, EventStarting}) || bad != 0 {
		t.Fatalf("heard %v with %d bad signatures", events, bad)
	}
}

func TestHooksAreNotCalledAtPrivateAddressesUnlessAllowed(t *testing.T) {
	r := newRig(t)
	hs := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) }))
	defer hs.Close()
	h, _, err := r.svc.AddHook("admin", HookRequest{Target: "agents-api", URL: hs.URL, TimeoutSeconds: 2})
	if err != nil {
		t.Fatal(err)
	}
	c, err := r.svc.TestHook(context.Background(), h.ID)
	if err != nil || c.State != CallUnreachable || !strings.Contains(c.Detail, "private") {
		t.Fatalf("test of a loopback hook = %+v, %v", c, err)
	}
}

func TestCheckHookAddr(t *testing.T) {
	for _, tc := range []struct {
		ip              string
		public, private bool
	}{
		{"8.8.8.8", true, true},
		{"2606:4700::1111", true, true},
		{"127.0.0.1", false, true},
		{"10.1.2.3", false, true},
		{"::ffff:192.168.1.1", false, true},
		{"100.64.0.1", false, true},
		{"169.254.169.254", false, false},
		{"fe80::1", false, false},
		{"0.0.0.0", false, false},
		{"224.0.0.1", false, false},
	} {
		ip := netip.MustParseAddr(tc.ip)
		if got := checkHookAddr(ip, false) == nil; got != tc.public {
			t.Errorf("%s without private: allowed %v, want %v", tc.ip, got, tc.public)
		}
		if got := checkHookAddr(ip, true) == nil; got != tc.private {
			t.Errorf("%s with private: allowed %v, want %v", tc.ip, got, tc.private)
		}
	}
}

func TestAddHookChecksItsRequest(t *testing.T) {
	r := newRig(t)
	ok := HookRequest{Target: "agents-api", URL: "https://app.example.com/hooks/watchtower"}
	for name, req := range map[string]HookRequest{
		"bad target":    {Target: "Agents API", URL: ok.URL},
		"plain http":    {Target: ok.Target, URL: "http://app.example.com/hook"},
		"user in url":   {Target: ok.Target, URL: "https://me:pw@app.example.com/hook"},
		"not a url":     {Target: ok.Target, URL: "app.example.com/hook"},
		"ftp":           {Target: ok.Target, URL: "ftp://app.example.com/hook"},
		"long timeout":  {Target: ok.Target, URL: ok.URL, TimeoutSeconds: 301},
		"bad onTimeout": {Target: ok.Target, URL: ok.URL, OnTimeout: "wait"},
	} {
		if _, _, err := r.svc.AddHook("admin", req); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	h, secret, err := r.svc.AddHook("admin", ok)
	if err != nil || h.TimeoutSeconds != 30 || h.OnTimeout != HookProceed || !strings.HasPrefix(secret, "whs_") {
		t.Fatalf("defaults: %+v %q %v", h, secret, err)
	}
	if raw, _ := json.Marshal(h); strings.Contains(string(raw), secret) {
		t.Errorf("a hook's JSON holds its secret: %s", raw)
	}
	if _, _, err := AddHook(r.svc.DB, r.now, "admin", HookRequest{Target: "agents-api", URL: "http://10.0.0.5:8080/hook"}, true); err != nil {
		t.Errorf("plain http with allowHTTP: %v", err)
	}
	for range MaxHooksPerTarget - 2 {
		if _, _, err := r.svc.AddHook("admin", ok); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := r.svc.AddHook("admin", ok); err == nil {
		t.Errorf("an eleventh hook for one target was accepted")
	}
	if _, err := r.svc.DeleteHook(h.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.DeleteHook(h.ID); err != ErrNotFound {
		t.Errorf("a second delete: %v, want ErrNotFound", err)
	}
}
