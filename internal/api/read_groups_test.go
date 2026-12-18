package api_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/alarm"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/api/apitest"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

// enrollIn puts source in group, as a host enrolling with that group's code would.
func enrollIn(t *testing.T, h *apitest.Harness, group, source string) {
	t.Helper()
	code, err := h.Auth.CreateEnrollmentCode("test", group)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Auth.Enroll(code, source); err != nil {
		t.Fatal(err)
	}
}

func TestReadTokenKeptToGroups(t *testing.T) {
	now := time.Now()
	h := apitest.New(t, apitest.Options{Now: func() time.Time { return now }})
	enrollIn(t, h, "hosts", "web-1")
	enrollIn(t, h, "other", "db-9")
	enrollIn(t, h, auth.ComputersGroup, "c-1")
	pushHost(t, h, "web-1", now, 30)
	pushHost(t, h, "db-9", now, 30)
	// c-1 is an ECS task's own agent.
	if _, err := h.Store.Ingest(context.Background(), &pb.PushRequest{Source: "c-1", Stream: "s", Batches: []*pb.Batch{{Seq: 1,
		Series: []*pb.Series{{Metric: "task.memory.used_bytes", TimestampsMs: []int64{now.UnixMilli()}, Values: []float64{1}}}}}}); err != nil {
		t.Fatal(err)
	}
	h.API.ECSTasks = h.Auth.DB

	rules, err := alarm.ParseRules([]byte("notify: [ops@example.com]\nrules:\n  - {name: silent, kind: absence, after: 1m, groups: [other]}\n"))
	if err != nil {
		t.Fatal(err)
	}
	e := &alarm.Engine{DB: h.Auth.DB, Store: h.Store, Rules: rules, Mail: h.Auth.Mail, Groups: h.Auth.SourceGroups,
		Audit: h.Auth.Audit, People: h.Auth.EveryonesMail, Now: time.Now, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if err := e.Init(); err != nil {
		t.Fatal(err)
	}
	h.API.Alarms = e
	for _, src := range []string{"web-1", "db-9", alarm.ProbeSource} {
		if _, err := h.Auth.DB.Exec(`INSERT INTO alarm_states (rule, key, source, state, since) VALUES ('silent', ?, ?, 'firing', 1)`, src, src); err != nil {
			t.Fatal(err)
		}
		if _, err := h.Auth.DB.Exec(`INSERT INTO alarm_history (at, rule, key, source, state) VALUES (1, 'silent', ?, ?, 'firing')`, src, src); err != nil {
			t.Fatal(err)
		}
	}
	admin := h.SignIn(t, "a@example.com", auth.Admin)
	for _, src := range []string{"web-1", "db-9", "*"} {
		silence := map[string]string{"rule": "silent", "source": src, "for": "2h", "reason": "quiet " + src}
		if code, body := do(t, admin, "POST", h.URL+"/api/v1/admin/silences", "", silence); code != 200 {
			t.Fatalf("silence: %d %s", code, body)
		}
	}

	// Making one: the groups are checked.
	many := make([]string, 51)
	for i := range many {
		many[i] = "g" + itoa(int64(i))
	}
	for _, bad := range []map[string]any{
		{"name": "x", "groups": []string{"Not A Group"}},
		{"name": "x", "groups": []string{auth.ComputersGroup}},
		{"name": "x", "groups": many},
	} {
		if code, body := do(t, admin, "POST", h.URL+"/api/v1/admin/read-tokens", "", bad); code != http.StatusBadRequest {
			t.Errorf("made %v: %d %s", bad["groups"], code, body)
		}
	}
	mint := func(body map[string]any) string {
		t.Helper()
		code, out := do(t, admin, "POST", h.URL+"/api/v1/admin/read-tokens", "", body)
		if code != 200 {
			t.Fatalf("%d %s", code, out)
		}
		var made struct{ Token string }
		json.Unmarshal([]byte(out), &made)
		return made.Token
	}
	all := []string{auth.ReadSources, auth.ReadHistory, auth.ReadAlarms}
	limited := mint(map[string]any{"name": "nest", "scopes": all, "groups": []string{"hosts"}})
	unlimited := mint(map[string]any{"name": "everything", "scopes": all})
	_, list := do(t, admin, "GET", h.URL+"/api/v1/admin/tokens", "", nil)
	if !strings.Contains(list, `"scopes":["sources","history","alarms"],"groups":["hosts"]`) {
		t.Errorf("tokens = %s", list)
	}
	log, _ := h.Auth.AuditLog(20)
	if !strings.Contains(log[1].Detail, "in groups hosts") {
		t.Errorf("audit = %+v", log[1])
	}

	read := func(token, path string) (int, string) { return bearerDo(t, "GET", h.URL+path, token, nil) }

	// Its own group's sources: history and alarms.
	for _, path := range []string{"/api/v1/hosts/web-1?range=15m", "/api/v1/hosts/web-1/containers", "/api/v1/hosts/web-1/metrics",
		"/api/v1/query?metric=host.load.1&source=web-1&start=1h"} {
		if code, body := read(limited, path); code != 200 {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
	if _, body := read(limited, "/api/v1/query?metric=host.load.1&source=web-1&start=1h"); !strings.Contains(body, `"source":"web-1"`) {
		t.Errorf("query = %s", body)
	}
	// Another group's, or no source named: refused.
	for _, c := range []struct {
		path string
		want int
	}{
		{"/api/v1/hosts/db-9?range=15m", http.StatusNotFound},
		{"/api/v1/hosts/db-9/containers", http.StatusNotFound},
		{"/api/v1/hosts/db-9/metrics", http.StatusNotFound},
		{"/api/v1/hosts/c-1", http.StatusNotFound},
		{"/api/v1/query?metric=host.load.1&source=db-9&start=1h", http.StatusNotFound},
		{"/api/v1/query?metric=host.load.1&start=1h", http.StatusBadRequest},
		{"/api/v1/query?metric=host.load.1&label.source=db-9&start=1h", http.StatusBadRequest},
		{"/api/v1/ecs/tasks", http.StatusForbidden},
	} {
		if code, body := read(limited, c.path); code != c.want {
			t.Errorf("%s with a limited token: %d %s, want %d", c.path, code, body, c.want)
		}
	}
	// A source named twice reads only what is both.
	if _, body := read(limited, "/api/v1/query?metric=host.load.1&source=web-1&label.source=db-9&start=1h"); strings.Contains(body, "db-9") {
		t.Errorf("query with label.source = %s", body)
	}
	for _, path := range []string{"/api/v1/fleet", "/api/v1/sources"} {
		code, body := read(limited, path)
		if code != 200 || !strings.Contains(body, `"web-1"`) || strings.Contains(body, "db-9") || strings.Contains(body, "c-1") ||
			strings.Contains(body, `"other"`) || strings.Contains(body, `"kind":"task"`) {
			t.Errorf("%s with a limited token: %d %s", path, code, body)
		}
	}
	code, body := read(limited, "/api/v1/alarms")
	if code != 200 || !strings.Contains(body, `"key":"web-1"`) || strings.Contains(body, "db-9") || strings.Contains(body, alarm.ProbeSource) ||
		strings.Contains(body, "recipients") || strings.Contains(body, "ops@example.com") || strings.Contains(body, "a@example.com") ||
		strings.Contains(body, `"source":"*"`) || !strings.Contains(body, `"rules":[]`) || !strings.Contains(body, "quiet web-1") {
		t.Errorf("alarms with a limited token: %d %s", code, body)
	}
	var got struct {
		Alarms, History, Silences []json.RawMessage
	}
	json.Unmarshal([]byte(body), &got)
	if len(got.Alarms) != 1 || len(got.History) != 1 || len(got.Silences) != 1 {
		t.Errorf("alarms with a limited token = %s", body)
	}

	// A token kept to no group reads as before, with alarms but not who gets them or who silenced.
	for _, path := range []string{"/api/v1/fleet", "/api/v1/sources", "/api/v1/query?metric=host.load.1&start=1h"} {
		if code, body := read(unlimited, path); code != 200 || !strings.Contains(body, "web-1") || !strings.Contains(body, "db-9") {
			t.Errorf("%s with an unlimited token: %d %s", path, code, body)
		}
	}
	for _, path := range []string{"/api/v1/hosts/db-9?range=15m", "/api/v1/ecs/tasks"} {
		if code, body := read(unlimited, path); code != 200 {
			t.Errorf("%s with an unlimited token: %d %s", path, code, body)
		}
	}
	code, body = read(unlimited, "/api/v1/alarms")
	if code != 200 || !strings.Contains(body, `"key":"db-9"`) || !strings.Contains(body, `"name":"silent"`) || !strings.Contains(body, `"source":"*"`) ||
		strings.Contains(body, "recipients") || strings.Contains(body, "@example.com") {
		t.Errorf("alarms with an unlimited token: %d %s", code, body)
	}
	// Without the alarms scope, no alarms.
	sources := mint(map[string]any{"name": "fleet", "scopes": []string{auth.ReadSources}, "groups": []string{"hosts"}})
	if code, _ := read(sources, "/api/v1/alarms"); code != http.StatusForbidden {
		t.Errorf("alarms with a sources token: %d, want 403", code)
	}

	// A signed-in person sees everything, recipients and who silenced included.
	viewer := h.SignIn(t, "v@example.com", auth.Viewer)
	code, body = do(t, viewer, "GET", h.URL+"/api/v1/alarms", "", nil)
	if code != 200 || !strings.Contains(body, `"recipients"`) || !strings.Contains(body, `"created_by":"a@example.com"`) || !strings.Contains(body, "db-9") {
		t.Errorf("alarms for a person: %d %s", code, body)
	}
	for _, path := range []string{"/api/v1/fleet", "/api/v1/query?metric=host.load.1&start=1h"} {
		if code, body := do(t, viewer, "GET", h.URL+path, "", nil); code != 200 || !strings.Contains(body, "web-1") || !strings.Contains(body, "db-9") {
			t.Errorf("%s for a person: %d %s", path, code, body)
		}
	}
	if _, body := do(t, viewer, "GET", h.URL+"/api/v1/fleet", "", nil); !strings.Contains(body, `"kind":"task"`) {
		t.Errorf("fleet for a person lost the task: %s", body)
	}
}
