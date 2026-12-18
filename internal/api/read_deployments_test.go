package api_test

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/api/apitest"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
)

var windowKeys = []string{"deadline_ms", "ended_ms", "estimate_seconds", "id", "live_ms", "outcome", "ready_ms", "started_ms", "state", "target", "version"}

func TestReadTokenReadsDeploymentWindowsOfItsTargets(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	admin := h.SignIn(t, "a@example.com", auth.Admin)
	deployTok, _, err := h.Auth.CreateDeployToken("test", "devopsfoundry")
	if err != nil {
		t.Fatal(err)
	}
	deployCall := func(method, path string, body any) (int, string) {
		return bearerDo(t, method, h.URL+path, deployTok, body)
	}
	open := func(target string) string {
		t.Helper()
		code, body := deployCall("POST", "/api/v1/deployments", map[string]any{"target": target, "scope": map[string]any{"sources": []string{"web-1"}},
			"estimate_seconds": 600, "version": "v2", "caller": "deploy-app", "description": "by someone"})
		if code != http.StatusCreated {
			t.Fatalf("start %s: %d %s", target, code, body)
		}
		return field(t, body, "id").(string)
	}
	mine, theirs := open("agents-api"), open("other-api")

	// Making one: the scopes and targets are checked.
	for _, bad := range []map[string]any{
		{"name": "x", "scopes": []string{"events"}},
		{"name": "x", "targets": []string{"agents-api"}},
		{"name": "x", "scopes": []string{"deployments"}, "targets": []string{"Not A Target"}},
	} {
		if code, body := do(t, admin, "POST", h.URL+"/api/v1/admin/read-tokens", "", bad); code != http.StatusBadRequest {
			t.Errorf("made %v: %d %s", bad, code, body)
		}
	}
	code, body := do(t, admin, "POST", h.URL+"/api/v1/admin/read-tokens", "", map[string]any{"name": "computers", "scopes": []string{"deployments"}, "targets": []string{"agents-api"}})
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	var made struct{ Token string }
	json.Unmarshal([]byte(body), &made)
	read := func(method, path string, body any) (int, string) {
		return bearerDo(t, method, h.URL+path, made.Token, body)
	}

	_, list := do(t, admin, "GET", h.URL+"/api/v1/admin/tokens", "", nil)
	if !strings.Contains(list, `"scopes":["deployments"],"targets":["agents-api"]`) {
		t.Errorf("tokens = %s", list)
	}
	if code, _ := read("GET", "/api/v1/fleet", nil); code != http.StatusForbidden {
		t.Errorf("fleet with a deployments-only read token: %d, want 403", code)
	}

	// The list holds only its target's windows, and only what a window holds.
	code, body = read("GET", "/api/v1/deployments?state=running", nil)
	var got struct{ Deployments []json.RawMessage }
	json.Unmarshal([]byte(body), &got)
	if code != 200 || len(got.Deployments) != 1 || !reflect.DeepEqual(keys(t, string(got.Deployments[0])), windowKeys) ||
		field(t, string(got.Deployments[0]), "id") != mine || field(t, body, "learned") != nil {
		t.Fatalf("list: %d %s", code, body)
	}
	code, body = read("GET", "/api/v1/deployments?target=other-api", nil)
	wantError(t, "another target's list", code, body, http.StatusForbidden)
	code, body = read("GET", "/api/v1/deployments?state=maybe", nil)
	wantError(t, "a bad state", code, body, http.StatusBadRequest)

	code, body = read("GET", "/api/v1/deployments/"+mine, nil)
	if code != 200 || !reflect.DeepEqual(keys(t, body), windowKeys) || field(t, body, "state") != "running" || field(t, body, "version") != "v2" {
		t.Errorf("one window: %d %s", code, body)
	}
	for _, path := range []string{"/api/v1/deployments/" + theirs, "/api/v1/deployments/" + theirs + "/settled", "/api/v1/deployments/" + theirs + "/wait?timeout=1s"} {
		code, body := read("GET", path, nil)
		wantError(t, "another target's "+path, code, body, http.StatusNotFound)
	}
	if code, body := read("GET", "/api/v1/deployments/"+mine+"/settled", nil); code != 200 || field(t, body, "state") != "running" {
		t.Errorf("settled: %d %s", code, body)
	}

	// It writes nothing.
	for _, c := range []struct {
		path string
		body any
	}{
		{"/api/v1/deployments", map[string]any{"target": "agents-api", "scope": map[string]any{"sources": []string{"web-1"}}}},
		{"/api/v1/deployments/" + mine + "/extend", map[string]any{"seconds": 300}},
		{"/api/v1/deployments/" + mine + "/live", nil},
		{"/api/v1/deployments/" + mine + "/done", map[string]any{"outcome": "succeeded"}},
	} {
		code, body := read("POST", c.path, c.body)
		wantError(t, "POST "+c.path+" with a read token", code, body, http.StatusForbidden)
	}

	// A wait that times out answers with the window still running.
	for _, bad := range []string{"0s", "10m", "soon"} {
		code, body := read("GET", "/api/v1/deployments/"+mine+"/wait?timeout="+bad, nil)
		wantError(t, "timeout "+bad, code, body, http.StatusBadRequest)
	}
	began := time.Now()
	code, body = read("GET", "/api/v1/deployments/"+mine+"/wait?timeout=1", nil)
	if code != 200 || field(t, body, "state") != "running" || time.Since(began) < time.Second {
		t.Errorf("timed-out wait after %s: %d %s", time.Since(began), code, body)
	}

	type answer struct {
		code int
		body string
		took time.Duration
	}

	// A wait until live answers as soon as the deploy tool says the new version is live, with the window
	// still open; a plain wait keeps waiting for the end.
	code, body = read("GET", "/api/v1/deployments/"+mine+"/wait?until=soon", nil)
	wantError(t, "until soon", code, body, http.StatusBadRequest)
	live := make(chan answer, 1)
	began = time.Now()
	go func() {
		code, body := read("GET", "/api/v1/deployments/"+mine+"/wait?until=live&timeout=60s", nil)
		live <- answer{code, body, time.Since(began)}
	}()
	time.Sleep(200 * time.Millisecond)
	if code, body := deployCall("POST", "/api/v1/deployments/"+mine+"/live", map[string]any{"note": "v2 healthy"}); code != 200 || field(t, body, "live_ms") == nil {
		t.Fatalf("live: %d %s", code, body)
	}
	select {
	case a := <-live:
		if a.code != 200 || field(t, a.body, "state") != "running" || field(t, a.body, "live_ms") == nil || field(t, a.body, "ended_ms") != nil {
			t.Errorf("wait until live: %d %s", a.code, a.body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the wait until live did not wake when the deployment went live")
	}
	if code, body := deployCall("POST", "/api/v1/deployments/"+mine+"/live", nil); code != 200 {
		t.Errorf("live again: %d %s", code, body)
	}
	if code, body := read("GET", "/api/v1/deployments/"+mine+"/wait?until=live", nil); code != 200 || field(t, body, "live_ms") == nil {
		t.Errorf("wait until live on a live window: %d %s", code, body)
	}
	began = time.Now()
	if code, body := read("GET", "/api/v1/deployments/"+mine+"/wait?timeout=1s", nil); code != 200 || field(t, body, "state") != "running" || time.Since(began) < time.Second {
		t.Errorf("plain wait on a live window after %s: %d %s", time.Since(began), code, body)
	}

	// A wait answers as soon as the window closes.
	done := make(chan answer, 1)
	began = time.Now()
	go func() {
		code, body := read("GET", "/api/v1/deployments/"+mine+"/wait?timeout=60s", nil)
		done <- answer{code, body, time.Since(began)}
	}()
	time.Sleep(200 * time.Millisecond)
	if code, body := deployCall("POST", "/api/v1/deployments/"+mine+"/done", map[string]any{"outcome": "succeeded", "note": "fine"}); code != 200 {
		t.Fatalf("done: %d %s", code, body)
	}
	select {
	case a := <-done:
		if a.code != 200 || field(t, a.body, "state") != "done" || field(t, a.body, "outcome") != "succeeded" || field(t, a.body, "ended_ms") == nil ||
			!reflect.DeepEqual(keys(t, a.body), windowKeys) {
			t.Errorf("wait after done: %d %s", a.code, a.body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the wait did not wake when the window closed")
	}
	if code, body := deployCall("POST", "/api/v1/deployments/"+mine+"/live", nil); code != 200 {
		t.Errorf("live after done, already live: %d %s", code, body)
	}
	// A closed window answers at once, also until live, and one that ended before going live cannot.
	if code, body := read("GET", "/api/v1/deployments/"+theirs+"/wait?until=live&timeout=1s", nil); code != 404 {
		t.Errorf("another target's wait until live: %d %s", code, body)
	}
	if code, body := read("GET", "/api/v1/deployments/"+mine+"/wait", nil); code != 200 || field(t, body, "state") != "done" {
		t.Errorf("wait on a closed window: %d %s", code, body)
	}

	// A read token kept to no target reads every one; one that reads only sources reads none.
	_, body = do(t, admin, "POST", h.URL+"/api/v1/admin/read-tokens", "", map[string]any{"name": "everything", "scopes": []string{"sources", "deployments"}})
	json.Unmarshal([]byte(body), &made)
	if code, body := read("GET", "/api/v1/deployments", nil); code != 200 || strings.Count(body, `"id"`) != 2 || strings.Contains(body, "deploy-app") {
		t.Errorf("every target: %d %s", code, body)
	}
	if code, _ := read("GET", "/api/v1/fleet", nil); code != 200 {
		t.Errorf("fleet with sources and deployments: %d", code)
	}
	_, body = do(t, admin, "POST", h.URL+"/api/v1/admin/read-tokens", "", map[string]any{"name": "coverage"})
	json.Unmarshal([]byte(body), &made)
	code, body = read("GET", "/api/v1/deployments", nil)
	wantError(t, "a sources read token on deployments", code, body, http.StatusForbidden)

	// A person still sees the whole window, and the deploy token can wait too.
	if code, body := deployCall("GET", "/api/v1/deployments/"+theirs+"/wait?timeout=1s", nil); code != 200 || field(t, body, "caller") != "deploy-app" {
		t.Errorf("deploy token wait: %d %s", code, body)
	}
	if code, body := deployCall("POST", "/api/v1/deployments/"+theirs+"/done", map[string]any{"outcome": "failed"}); code != 200 {
		t.Fatalf("done: %d %s", code, body)
	}
	code, body = deployCall("POST", "/api/v1/deployments/"+theirs+"/live", nil)
	wantError(t, "live after a failed end", code, body, http.StatusConflict)
	if code, body := do(t, admin, "GET", h.URL+"/api/v1/deployments/"+theirs, "", nil); code != 200 || field(t, body, "description") != "by someone" {
		t.Errorf("a person's read of one: %d %s", code, body)
	}
}
