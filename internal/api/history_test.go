package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/api/apitest"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
)

func readToken(t *testing.T, h *apitest.Harness, scopes ...string) string {
	t.Helper()
	token, _, err := h.Auth.CreateReadToken("test", "agents", scopes, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestHistoryReadToken(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	h := apitest.New(t, apitest.Options{Now: func() time.Time { return now }})
	pushHost(t, h, "web-1", now.Add(-time.Second), 1200)
	if err := h.Roller.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	history := readToken(t, h, auth.ReadHistory)
	reads := []string{
		"/api/v1/hosts/web-1?range=7d", "/api/v1/hosts/web-1?range=15m", "/api/v1/hosts/web-1/metrics",
		"/api/v1/hosts/web-1/containers", "/api/v1/query?metric=host.load.1&source=web-1&start=1h",
	}
	for _, path := range reads {
		if code, body := bearerDo(t, "GET", h.URL+path, history, nil); code != 200 {
			t.Errorf("%s with a history token: %d %s", path, code, body)
		}
	}
	// History alone is not the fleet, deployments, alarms or any write.
	for _, c := range []struct{ method, path string }{
		{"GET", "/api/v1/fleet"}, {"GET", "/api/v1/sources"}, {"GET", "/api/v1/deployments"}, {"GET", "/api/v1/alarms"},
		{"GET", "/api/v1/events"}, {"GET", "/api/v1/live/web-1"}, {"POST", "/api/v1/push"},
	} {
		if code, _ := bearerDo(t, c.method, h.URL+c.path, history, map[string]any{"source": "web-1", "samples": []any{}}); code < 400 {
			t.Errorf("%s %s with a history token: %d, want refused", c.method, c.path, code)
		}
	}
	// A sources token does not read history.
	sources := readToken(t, h, auth.ReadSources)
	for _, path := range reads {
		if code, _ := bearerDo(t, "GET", h.URL+path, sources, nil); code != http.StatusForbidden {
			t.Errorf("%s with a sources token: %d, want 403", path, code)
		}
	}
	// Both scopes read both.
	both := readToken(t, h, auth.ReadSources, auth.ReadHistory)
	for _, path := range []string{"/api/v1/fleet", reads[0]} {
		if code, _ := bearerDo(t, "GET", h.URL+path, both, nil); code != 200 {
			t.Errorf("%s with sources and history: %d", path, code)
		}
	}
}

func TestQueryReadsRollupTiers(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	h := apitest.New(t, apitest.Options{Now: func() time.Time { return now }})
	pushHost(t, h, "web-1", now.Add(-time.Second), 1200)
	if err := h.Roller.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	token := readToken(t, h, auth.ReadHistory)
	type queryBody struct {
		Tier   string `json:"tier"`
		Step   int64  `json:"step_ms"`
		Series []struct {
			Labels map[string]string `json:"labels"`
			Points [][2]float64      `json:"points"`
		} `json:"series"`
	}
	get := func(q string) (int, queryBody, string) {
		code, body := bearerDo(t, "GET", h.URL+"/api/v1/query?metric=host.load.1&source=web-1&"+q, token, nil)
		var out queryBody
		json.Unmarshal([]byte(body), &out)
		return code, out, body
	}

	// A start inside the raw retention reads raw samples.
	if code, out, body := get("start=1h"); code != 200 || out.Tier != "raw" || len(out.Series) != 1 || out.Series[0].Labels["agg"] != "" {
		t.Errorf("1h: %d %s", code, body)
	}
	// Further back than raw is kept, the minute tier, one series per aggregate unless agg picks one.
	code, out, body := get("start=96h")
	if code != 200 || out.Tier != "minute" || out.Step != time.Minute.Milliseconds() || len(out.Series) < 5 {
		t.Fatalf("96h: %d %s", code, body)
	}
	code, out, body = get("start=96h&agg=max")
	if code != 200 || len(out.Series) != 1 || out.Series[0].Labels["agg"] != "max" || len(out.Series[0].Points) == 0 {
		t.Fatalf("96h max: %d %s", code, body)
	}
	if v := out.Series[0].Points[len(out.Series[0].Points)-1][1]; v != 0.5 {
		t.Errorf("max load per minute = %v, want 0.5", v)
	}
	// Further back than the minute tier keeps, hours; and tier= picks one by hand.
	if code, out, body := get("start=2160h"); code != 200 || out.Tier != "hour" || out.Step != time.Hour.Milliseconds() {
		t.Errorf("90d: %d %s", code, body)
	}
	if code, out, body := get("start=1h&tier=minute&agg=last"); code != 200 || out.Tier != "minute" || len(out.Series) != 1 {
		t.Errorf("tier=minute: %d %s", code, body)
	}
	// agg alone asks for a rollup, even for a recent start.
	if code, out, body := get("start=1h&agg=max"); code != 200 || out.Tier != "minute" || len(out.Series) != 1 {
		t.Errorf("1h agg=max: %d %s", code, body)
	}
	for _, q := range []string{"start=1h&tier=day", "start=1h&tier=raw&agg=max"} {
		if code, _, body := get(q); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", q, code, body)
		}
	}
}

func TestFleetUptime(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	clock := now
	h := apitest.New(t, apitest.Options{Now: func() time.Time { return clock }})
	h.API.Now = func() time.Time { return clock }
	pushHost(t, h, "web-1", now, 30) // the last sample says 5029 s since boot
	viewer := h.SignIn(t, "v@example.com", auth.Viewer)
	uptime := func() (*float64, string) {
		_, body := do(t, viewer, "GET", h.URL+"/api/v1/fleet", "", nil)
		var out struct {
			Sources []struct {
				Source string   `json:"source"`
				Uptime *float64 `json:"uptime_s"`
			} `json:"sources"`
		}
		json.Unmarshal([]byte(body), &out)
		for _, r := range out.Sources {
			if r.Source == "web-1" {
				return r.Uptime, body
			}
		}
		t.Fatalf("no web-1: %s", body)
		return nil, body
	}
	if u, body := uptime(); u == nil || *u != 5029 {
		t.Errorf("uptime = %v, want 5029: %s", deref(u), body)
	}
	// Carried forward while the host is late.
	clock = now.Add(20 * time.Second)
	if u, _ := uptime(); u == nil || *u != 5049 {
		t.Errorf("uptime 20 s on = %v, want 5049", deref(u))
	}
	// A host that is down has none.
	clock = now.Add(10 * time.Minute)
	if u, body := uptime(); u != nil || !strings.Contains(body, `"status":"down"`) {
		t.Errorf("uptime of a down host = %v, want none: %s", deref(u), body)
	}
}
