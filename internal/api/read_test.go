package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/api/apitest"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
)

func TestReadTokensListSourcesAndNothingElse(t *testing.T) {
	now := time.Now()
	h := apitest.New(t, apitest.Options{Now: func() time.Time { return now }})
	pushHost(t, h, "web-1", now, 30)
	admin := h.SignIn(t, "a@example.com", auth.Admin)
	viewer := h.SignIn(t, "v@example.com", auth.Viewer)
	if code, _ := do(t, viewer, "POST", h.URL+"/api/v1/admin/read-tokens", "", map[string]string{"name": "coverage"}); code != http.StatusForbidden {
		t.Errorf("viewer made a read token: %d", code)
	}
	code, body := do(t, admin, "POST", h.URL+"/api/v1/admin/read-tokens", "", map[string]string{"name": "coverage"})
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	var made struct{ Token, ID string }
	json.Unmarshal([]byte(body), &made)
	if !strings.HasPrefix(made.Token, "wtr_") || made.ID == "" {
		t.Fatalf("made = %s", body)
	}
	for _, path := range []string{"/api/v1/fleet", "/api/v1/sources"} {
		code, body := bearerDo(t, "GET", h.URL+path, made.Token, nil)
		if code != 200 || !strings.Contains(body, "web-1") {
			t.Errorf("%s with a read token: %d %s", path, code, body)
		}
	}
	// Nothing else: not the alarms, not deployments, not pushing, not minting.
	for _, c := range []struct{ method, path string }{
		{"GET", "/api/v1/alarms"}, {"GET", "/api/v1/deployments"}, {"GET", "/api/v1/hosts/web-1"},
		{"POST", "/api/v1/push"}, {"POST", "/api/v1/mint"},
	} {
		if code, _ := bearerDo(t, c.method, h.URL+c.path, made.Token, map[string]any{"source": "web-1", "samples": []any{}}); code < 400 {
			t.Errorf("%s %s with a read token: %d, want refused", c.method, c.path, code)
		}
	}
	if code, _ := bearerDo(t, "GET", h.URL+"/api/v1/fleet", "wtr_nope", nil); code != http.StatusUnauthorized {
		t.Errorf("unknown read token: %d", code)
	}
	_, list := do(t, admin, "GET", h.URL+"/api/v1/admin/tokens", "", nil)
	if !strings.Contains(list, `"kind":"read"`) || !strings.Contains(list, `"source":"coverage"`) {
		t.Errorf("tokens = %s", list)
	}
	if code, _ := do(t, admin, "POST", h.URL+"/api/v1/admin/tokens/"+made.ID+"/revoke", "", nil); code != 200 {
		t.Fatalf("revoke: %d", code)
	}
	if code, _ := bearerDo(t, "GET", h.URL+"/api/v1/fleet", made.Token, nil); code != http.StatusUnauthorized {
		t.Errorf("revoked read token: %d, want 401", code)
	}
}

func TestECSTasksView(t *testing.T) {
	now := time.Now()
	h := apitest.New(t, apitest.Options{Now: func() time.Time { return now }})
	viewer := h.SignIn(t, "v@example.com", auth.Viewer)
	if _, body := do(t, viewer, "GET", h.URL+"/api/v1/ecs/tasks", "", nil); !strings.Contains(body, `"enabled":false`) {
		t.Errorf("without the import = %s", body)
	}
	h.API.ECSTasks = h.Auth.DB
	ms := now.UnixMilli()
	for _, row := range []struct {
		arn, cluster, status, stopCode string
		exit                           any
		tags                           string
	}{
		{"arn:t/a", "computers", "RUNNING", "", nil, `{"computer":"c-1"}`},
		{"arn:t/b", "computers", "PROVISIONING", "", nil, `{}`},
		{"arn:t/c", "computers", "STOPPED", "EssentialContainerExited", 1, `{}`},
		{"arn:t/d", "conformance", "STOPPED", "UserInitiated", 137, `{"purpose":"conformance"}`},
	} {
		var stopped any
		if row.status == "STOPPED" {
			stopped = ms
		}
		if _, err := h.Auth.DB.Exec(`INSERT INTO ecs_tasks (arn, cluster, task_id, family, last_status, desired_status, stop_code, exit_code, tags, stopped, updated)
			VALUES (?, ?, ?, 'computer:1', ?, ?, ?, ?, ?, ?, ?)`, row.arn, row.cluster, row.arn[len(row.arn)-1:], row.status, row.status, row.stopCode, row.exit, row.tags, stopped, ms); err != nil {
			t.Fatal(err)
		}
	}
	type view struct {
		Clusters []struct {
			Name                              string
			Running, Pending, Stopped, Failed int
		} `json:"clusters"`
		Tasks []struct {
			ID     string            `json:"id"`
			Failed bool              `json:"failed"`
			Tags   map[string]string `json:"tags"`
		} `json:"tasks"`
	}
	get := func(q string) view {
		t.Helper()
		code, body := do(t, viewer, "GET", h.URL+"/api/v1/ecs/tasks"+q, "", nil)
		if code != 200 {
			t.Fatalf("%s: %d %s", q, code, body)
		}
		var v view
		json.Unmarshal([]byte(body), &v)
		return v
	}
	v := get("")
	if len(v.Clusters) != 2 || v.Clusters[0].Name != "computers" || v.Clusters[0].Running != 1 || v.Clusters[0].Pending != 1 || v.Clusters[0].Failed != 1 ||
		v.Clusters[1].Stopped != 1 || v.Clusters[1].Failed != 0 || len(v.Tasks) != 4 {
		t.Errorf("all = %+v", v)
	}
	if v := get("?cluster=computers&state=running"); len(v.Tasks) != 2 || len(v.Clusters) != 1 {
		t.Errorf("computers running = %+v", v)
	}
	if v := get("?state=stopped"); len(v.Tasks) != 2 {
		t.Errorf("stopped = %+v", v)
	}
	if code, _ := do(t, viewer, "GET", h.URL+"/api/v1/ecs/tasks?state=gone", "", nil); code != http.StatusBadRequest {
		t.Errorf("bad state: %d", code)
	}
	// The tasks view takes a read token too.
	admin := h.SignIn(t, "a@example.com", auth.Admin)
	_, body := do(t, admin, "POST", h.URL+"/api/v1/admin/read-tokens", "", map[string]string{"name": "coverage"})
	var made struct{ Token string }
	json.Unmarshal([]byte(body), &made)
	if code, _ := bearerDo(t, "GET", h.URL+"/api/v1/ecs/tasks", made.Token, nil); code != 200 {
		t.Errorf("tasks with a read token: %d", code)
	}
}
