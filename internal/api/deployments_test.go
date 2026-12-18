package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/api/apitest"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/push"
)

// keys returns a JSON object's keys, sorted, and fails unless body is one.
func keys(t *testing.T, body string) []string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("not a JSON object: %q", body)
	}
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func field(t *testing.T, body, name string) any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("not a JSON object: %q", body)
	}
	return m[name]
}

// wantError checks an error answer: its status, and a JSON body with an error message.
func wantError(t *testing.T, what string, code int, body string, want int) {
	t.Helper()
	if code != want {
		t.Errorf("%s: %d %s, want %d", what, code, body, want)
		return
	}
	if msg, _ := field(t, body, "error").(string); msg == "" {
		t.Errorf("%s: body %q has no error", what, body)
	}
}

func TestDeploymentsContractWithADeployToken(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	token, _, err := h.Auth.CreateDeployToken("test", "devopsfoundry")
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path string, body any) (int, string) { return bearerDo(t, method, h.URL+path, token, body) }
	start := map[string]any{"target": "agents-api", "scope": map[string]any{"sources": []string{"web-1"}, "groups": []string{"servers"}, "probes": []string{"api"}},
		"estimate_seconds": 600, "description": "deploy 42", "version": "v1.2.3", "caller": "deploy-app"}

	code, body := call("POST", "/api/v1/deployments", start)
	if code != http.StatusCreated || !reflect.DeepEqual(keys(t, body), []string{"deadline_ms", "estimate_seconds", "hooks", "id", "ready_ms", "settle_window_seconds"}) {
		t.Fatalf("start: %d %s", code, body)
	}
	id := field(t, body, "id").(string)
	deadline := field(t, body, "deadline_ms").(float64)
	if field(t, body, "estimate_seconds").(float64) != 600 || field(t, body, "settle_window_seconds").(float64) != 120 {
		t.Errorf("start answer: %s", body)
	}
	code, body = call("POST", "/api/v1/deployments", start)
	wantError(t, "a second running deployment", code, body, http.StatusConflict)
	if field(t, body, "running_id") != id {
		t.Errorf("409 body %s, want running_id %s", body, id)
	}

	code, body = call("POST", "/api/v1/deployments/"+id+"/extend", map[string]any{"seconds": 300, "reason": "slow roll"})
	if code != 200 || !reflect.DeepEqual(keys(t, body), []string{"deadline_ms"}) || field(t, body, "deadline_ms").(float64) != deadline+300_000 {
		t.Fatalf("extend: %d %s", code, body)
	}
	code, body = call("GET", "/api/v1/deployments/"+id+"/settled", nil)
	if code != 200 || !reflect.DeepEqual(keys(t, body), []string{"deadline_ms", "normal_for_seconds", "reasons", "settle_window_seconds", "settled", "state"}) ||
		field(t, body, "state") != "running" || field(t, body, "settled") != false {
		t.Fatalf("settled: %d %s", code, body)
	}
	if reasons, ok := field(t, body, "reasons").([]any); !ok || len(reasons) == 0 {
		t.Errorf("settled reasons: %s", body)
	}

	code, body = call("POST", "/api/v1/deployments/"+id+"/done", map[string]any{"outcome": "succeeded", "note": "healthy"})
	if code != 200 || body != `{"state":"done"}`+"\n" {
		t.Fatalf("done: %d %q", code, body)
	}
	if code, body = call("POST", "/api/v1/deployments/"+id+"/done", map[string]any{"outcome": "succeeded"}); code != 200 || field(t, body, "state") != "done" {
		t.Errorf("done again: %d %s", code, body)
	}
	code, body = call("POST", "/api/v1/deployments/"+id+"/done", map[string]any{"outcome": "failed"})
	wantError(t, "done with another outcome", code, body, http.StatusConflict)
	code, body = call("POST", "/api/v1/deployments/"+id+"/extend", map[string]any{"seconds": 300})
	wantError(t, "extend after done", code, body, http.StatusConflict)

	// rolled-back ends a deployment as failed.
	code, body = call("POST", "/api/v1/deployments", map[string]any{"target": "agents-api", "scope": map[string]any{"sources": []string{"web-1"}}})
	if code != http.StatusCreated || field(t, body, "estimate_seconds").(float64) != 900 {
		t.Fatalf("start with no estimate: %d %s", code, body)
	}
	second := field(t, body, "id").(string)
	if code, body := call("POST", "/api/v1/deployments/"+second+"/done", map[string]any{"outcome": "rolled-back"}); code != 200 || field(t, body, "state") != "failed" {
		t.Errorf("rolled back: %d %s", code, body)
	}

	code, body = call("GET", "/api/v1/deployments?target=agents-api&limit=1", nil)
	if code != 200 || !reflect.DeepEqual(keys(t, body), []string{"deployments", "learned"}) {
		t.Fatalf("list: %d %s", code, body)
	}
	var list struct {
		Deployments []map[string]any `json:"deployments"`
		Learned     map[string]any   `json:"learned"`
	}
	json.Unmarshal([]byte(body), &list)
	if len(list.Deployments) != 1 || list.Deployments[0]["id"] != second || list.Deployments[0]["state"] != "failed" ||
		!reflect.DeepEqual(list.Learned, map[string]any{"estimate_seconds": 900.0, "settle_window_seconds": 120.0, "history": 2.0}) {
		t.Errorf("list: %s", body)
	}

	for _, c := range []struct {
		what, method, path string
		body               any
		want               int
	}{
		{"unknown id, extend", "POST", "/api/v1/deployments/dep_nope/extend", map[string]any{"seconds": 60}, 404},
		{"unknown id, settled", "GET", "/api/v1/deployments/dep_nope/settled", nil, 404},
		{"unknown id, done", "POST", "/api/v1/deployments/dep_nope/done", map[string]any{"outcome": "succeeded"}, 404},
		{"not JSON", "POST", "/api/v1/deployments", "target=x", 400},
		{"estimate too short", "POST", "/api/v1/deployments", map[string]any{"target": "x", "scope": map[string]any{"sources": []string{"a"}}, "estimate_seconds": 59}, 400},
		{"empty scope", "POST", "/api/v1/deployments", map[string]any{"target": "x", "scope": map[string]any{}}, 400},
		{"long target", "POST", "/api/v1/deployments", map[string]any{"target": strings.Repeat("x", 101), "scope": map[string]any{"sources": []string{"a"}}}, 400},
		{"extend too far", "POST", "/api/v1/deployments/" + second + "/extend", map[string]any{"seconds": 86401}, 400},
		{"extend with no seconds", "POST", "/api/v1/deployments/" + second + "/extend", map[string]any{}, 400},
		{"unknown outcome", "POST", "/api/v1/deployments/" + second + "/done", map[string]any{"outcome": "fine"}, 400},
		{"bad limit", "GET", "/api/v1/deployments?limit=0", nil, 400},
	} {
		code, body := call(c.method, c.path, c.body)
		wantError(t, c.what, code, body, c.want)
	}

	// Credentials.
	code, body = do(t, http.DefaultClient, "POST", h.URL+"/api/v1/deployments", "", start)
	wantError(t, "no credentials", code, body, http.StatusUnauthorized)
	code, body = bearerDo(t, "GET", h.URL+"/api/v1/deployments", h.Token(t, "web-1"), nil)
	wantError(t, "a source token", code, body, http.StatusUnauthorized)
	tokens, _ := h.Auth.Tokens()
	for _, tk := range tokens {
		if tk.Kind == "deploy" {
			h.Auth.RevokeToken("test", tk.ID)
		}
	}
	code, body = call("GET", "/api/v1/deployments", nil)
	wantError(t, "a revoked deploy token", code, body, http.StatusUnauthorized)
}

func TestDeploymentsBySessionAdminsWriteViewersRead(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	admin := h.SignIn(t, "a@example.com", auth.Admin)
	viewer := h.SignIn(t, "v@example.com", auth.Viewer)
	start := map[string]any{"target": "site", "scope": map[string]any{"sources": []string{"web-1"}}}

	code, body := do(t, &http.Client{Jar: admin.Jar}, "POST", h.URL+"/api/v1/deployments", "https://evil.example", start)
	wantError(t, "an admin cross-origin", code, body, http.StatusForbidden)
	code, body = do(t, viewer, "POST", h.URL+"/api/v1/deployments", "", start)
	wantError(t, "a viewer starting", code, body, http.StatusForbidden)
	code, body = do(t, admin, "POST", h.URL+"/api/v1/deployments", "", start)
	if code != http.StatusCreated {
		t.Fatalf("admin start: %d %s", code, body)
	}
	id := field(t, body, "id").(string)
	code, body = do(t, viewer, "POST", h.URL+"/api/v1/deployments/"+id+"/extend", "", map[string]any{"seconds": 600})
	wantError(t, "a viewer extending", code, body, http.StatusForbidden)
	if code, body := do(t, admin, "POST", h.URL+"/api/v1/deployments/"+id+"/extend", "", map[string]any{"seconds": 600}); code != 200 {
		t.Errorf("admin extend: %d %s", code, body)
	}
	if code, body := do(t, viewer, "GET", h.URL+"/api/v1/deployments", "", nil); code != 200 || !strings.Contains(body, id) || !strings.Contains(body, `"created_by":"a@example.com"`) {
		t.Errorf("viewer list: %d %s", code, body)
	}
	if code, body := do(t, viewer, "GET", h.URL+"/api/v1/deployments/"+id+"/settled", "", nil); code != 200 {
		t.Errorf("viewer settled: %d %s", code, body)
	}
	code, body = do(t, viewer, "GET", h.URL+"/api/v1/hosts/web-1/deployments?start=1h", "", nil)
	if code != 200 || !strings.Contains(body, `"target":"site"`) || !strings.Contains(body, `"ended_ms":null`) {
		t.Errorf("host windows: %d %s", code, body)
	}
	if _, body := do(t, viewer, "GET", h.URL+"/api/v1/hosts/web-2/deployments", "", nil); strings.Contains(body, "site") {
		t.Errorf("web-2 windows: %s", body)
	}
	// Settings makes deploy tokens too.
	code, body = do(t, admin, "POST", h.URL+"/api/v1/admin/deploy-tokens", "", map[string]string{"name": "ci"})
	if tok, _ := field(t, body, "token").(string); code != 200 || !strings.HasPrefix(tok, "wtd_") {
		t.Fatalf("deploy token from Settings: %d %s", code, body)
	}
	if code, _ := do(t, viewer, "POST", h.URL+"/api/v1/admin/deploy-tokens", "", map[string]string{"name": "ci2"}); code != http.StatusForbidden {
		t.Errorf("a viewer made a deploy token: %d", code)
	}
}

func TestADeployTokenCannotPush(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	token, _, err := h.Auth.CreateDeployToken("test", "web-1")
	if err != nil {
		t.Fatal(err)
	}
	c := push.NewClient(h.URL)
	c.Token = token
	if _, err := c.Push(context.Background(), "web-1", "s", [][]byte{encodedBatch(t, 1, 1)}); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("agent push with a deploy token: %v", err)
	}
	sample := map[string]any{"source": "web-1", "samples": []map[string]any{{"metric": "m", "value": 1}}}
	if code, body := bearerDo(t, "POST", h.URL+"/api/v1/push", token, sample); code != http.StatusUnauthorized {
		t.Errorf("JSON push with a deploy token: %d %s", code, body)
	}
	if code, body := bearerDo(t, "POST", h.URL+"/api/v1/events", token, map[string]any{"source": "web-1", "title": "x"}); code != http.StatusForbidden {
		t.Errorf("event with a deploy token: %d %s", code, body)
	}
	if len(h.Store.Sources()) != 0 {
		t.Errorf("sources after the refused pushes: %+v", h.Store.Sources())
	}
}
