package api_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/api/apitest"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
)

// An admin registers a hook in Settings, sees its secret once, tests and deletes it; a deploy tool waits
// until=ready, which answers once the hook has; a viewer can do none of it.
func TestDeployHooksFromSettingsAndWaitUntilReady(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	h.Deploys.HooksPrivate = true // the hook below is on loopback, over plain http
	t.Cleanup(h.Deploys.WaitHooks)
	admin := h.SignIn(t, "a@example.com", auth.Admin)
	viewer := h.SignIn(t, "v@example.com", auth.Viewer)
	answered := make(chan string, 10)
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answered <- r.Header.Get("Watchtower-Event")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer svc.Close()

	add := map[string]any{"target": "agents-api", "url": svc.URL + "/hook", "timeout_seconds": 5, "on_timeout": "hold"}
	if code, _ := do(t, viewer, "POST", h.URL+"/api/v1/admin/deploy-hooks", "", add); code != http.StatusForbidden {
		t.Errorf("a viewer added a hook: %d", code)
	}
	code, body := do(t, admin, "POST", h.URL+"/api/v1/admin/deploy-hooks", "", map[string]any{"target": "agents-api", "url": "ftp://x.example"})
	wantError(t, "a bad url", code, body, http.StatusBadRequest)
	code, body = do(t, admin, "POST", h.URL+"/api/v1/admin/deploy-hooks", "", add)
	secret, _ := field(t, body, "secret").(string)
	if code != 200 || !strings.HasPrefix(secret, "whs_") {
		t.Fatalf("add: %d %s", code, body)
	}
	id := field(t, body, "hook").(map[string]any)["id"].(string)
	code, body = do(t, admin, "GET", h.URL+"/api/v1/admin/deploy-hooks", "", nil)
	if code != 200 || !strings.Contains(body, id) || strings.Contains(body, secret) || !strings.Contains(body, `"private":true`) {
		t.Fatalf("list: %d %s", code, body)
	}

	code, body = do(t, admin, "POST", h.URL+"/api/v1/admin/deploy-hooks/"+id+"/test", "", nil)
	if code != 200 || field(t, body, "state") != "answered" || <-answered != "deployment.test" {
		t.Fatalf("test: %d %s", code, body)
	}

	token, _, err := h.Auth.CreateDeployToken("test", "ci")
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path string, body any) (int, string) { return bearerDo(t, method, h.URL+path, token, body) }
	code, body = call("POST", "/api/v1/deployments", map[string]any{"target": "agents-api", "scope": map[string]any{"sources": []string{"web-1"}}})
	if code != http.StatusCreated || field(t, body, "hooks").(float64) != 1 {
		t.Fatalf("start: %d %s", code, body)
	}
	dep := field(t, body, "id").(string)
	code, body = call("GET", "/api/v1/deployments/"+dep+"/wait?until=ready&timeout=10s", nil)
	if code != 200 || field(t, body, "ready_ms") == nil || len(field(t, body, "hooks_failed").([]any)) != 0 {
		t.Fatalf("wait until ready: %d %s", code, body)
	}
	if <-answered != "deployment.starting" {
		t.Errorf("the hook did not hear deployment.starting")
	}
	code, body = call("GET", "/api/v1/deployments/"+dep+"/wait?until=soon", nil)
	wantError(t, "a bad until", code, body, http.StatusBadRequest)

	if code, _ := do(t, viewer, "DELETE", h.URL+"/api/v1/admin/deploy-hooks/"+id, "", nil); code != http.StatusForbidden {
		t.Errorf("a viewer deleted a hook: %d", code)
	}
	if code, body := do(t, admin, "DELETE", h.URL+"/api/v1/admin/deploy-hooks/"+id, "", nil); code != 200 {
		t.Fatalf("delete: %d %s", code, body)
	}
	code, body = do(t, admin, "DELETE", h.URL+"/api/v1/admin/deploy-hooks/"+id, "", nil)
	wantError(t, "a second delete", code, body, http.StatusNotFound)
	if _, body := do(t, admin, "GET", h.URL+"/api/v1/admin/audit", "", nil); !strings.Contains(body, "deploy hook added") || !strings.Contains(body, "deploy hook deleted") {
		t.Errorf("audit: %s", body)
	}
}

// A collector without --deploy-hooks-private takes only https hooks.
func TestDeployHooksArePlainHTTPOnlyWhenPrivate(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	admin := h.SignIn(t, "a@example.com", auth.Admin)
	code, body := do(t, admin, "POST", h.URL+"/api/v1/admin/deploy-hooks", "", map[string]any{"target": "agents-api", "url": "http://10.0.0.5/hook"})
	wantError(t, "plain http", code, body, http.StatusBadRequest)
	if code, body := do(t, admin, "POST", h.URL+"/api/v1/admin/deploy-hooks", "", map[string]any{"target": "agents-api", "url": "https://app.example.com/hook"}); code != 200 {
		t.Errorf("https: %d %s", code, body)
	}
}
