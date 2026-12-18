package api_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/alarm"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/api/apitest"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
)

func TestAlarmsPageAndSilences(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	rules, err := alarm.ParseRules([]byte("notify: [ops@example.com]\nrules:\n  - {name: silent, kind: absence, after: 1m}\n"))
	if err != nil {
		t.Fatal(err)
	}
	e := &alarm.Engine{DB: h.Auth.DB, Store: h.Store, Rules: rules, Mail: h.Auth.Mail, Groups: h.Auth.SourceGroups,
		Audit: h.Auth.Audit, People: h.Auth.EveryonesMail, Now: time.Now, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if err := e.Init(); err != nil {
		t.Fatal(err)
	}
	h.API.Alarms = e

	viewer := h.SignIn(t, "v@example.com", auth.Viewer)
	code, body := do(t, viewer, "GET", h.URL+"/api/v1/alarms", "", nil)
	if code != 200 || !strings.Contains(body, `"name":"silent"`) {
		t.Fatalf("alarms page: %d %s", code, body)
	}
	silence := map[string]string{"rule": "silent", "source": "web-1", "for": "2h", "reason": "moving racks"}
	if code, _ := do(t, viewer, "POST", h.URL+"/api/v1/admin/silences", "", silence); code != http.StatusForbidden {
		t.Errorf("a viewer silenced: %d", code)
	}
	admin := h.SignIn(t, "a@example.com", auth.Admin)
	code, body = do(t, admin, "POST", h.URL+"/api/v1/admin/silences", "", silence)
	if code != 200 {
		t.Fatalf("silence: %d %s", code, body)
	}
	var created struct {
		ID int64 `json:"id"`
	}
	json.Unmarshal([]byte(body), &created)
	if code, _ := do(t, admin, "POST", h.URL+"/api/v1/admin/silences", "", map[string]string{"rule": "silent", "source": "x", "for": "-1h", "reason": "r"}); code != http.StatusBadRequest {
		t.Errorf("a silence ending in the past: %d", code)
	}
	_, body = do(t, viewer, "GET", h.URL+"/api/v1/alarms", "", nil)
	if !strings.Contains(body, `"reason":"moving racks"`) {
		t.Errorf("silence not listed: %s", body)
	}
	if code, _ := do(t, admin, "POST", h.URL+"/api/v1/admin/silences/"+itoa(created.ID)+"/end", "", nil); code != 200 {
		t.Errorf("end silence: %d", code)
	}
	log, _ := h.Auth.AuditLog(10)
	if len(log) < 2 || log[0].Action != "end silence" || log[1].Action != "silence" {
		t.Errorf("audit = %+v", log)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestMyEmailChoicesAndWhoGetsMail(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	rules, err := alarm.ParseRules([]byte("notify: [ops@example.com, {email: release@example.com, deploy_start: true}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	h.API.Alarms = &alarm.Engine{DB: h.Auth.DB, Store: h.Store, Rules: rules, Mail: h.Auth.Mail, People: h.Auth.EveryonesMail, Now: time.Now}
	if err := h.API.Alarms.Init(); err != nil {
		t.Fatal(err)
	}
	viewer := h.SignIn(t, "v@example.com", auth.Viewer)
	h.SignIn(t, "a@example.com", auth.Admin)
	if code, body := do(t, viewer, "GET", h.URL+"/api/v1/me/notifications", "", nil); code != 200 || body != `{"alarms":false,"deploy_start":false,"deploy_end":false}`+"\n" {
		t.Fatalf("viewer's choices: %d %s", code, body)
	}
	if code, body := do(t, viewer, "PUT", h.URL+"/api/v1/me/notifications", "", map[string]bool{"deploy_end": true}); code != 200 || !strings.Contains(body, `"deploy_end":true`) {
		t.Fatalf("set: %d %s", code, body)
	}
	if code, _ := do(t, browser(), "PUT", h.URL+"/api/v1/me/notifications", h.URL, map[string]bool{"alarms": true}); code != http.StatusUnauthorized {
		t.Errorf("signed out: %d", code)
	}
	if code, _ := do(t, &http.Client{Jar: viewer.Jar}, "PUT", h.URL+"/api/v1/me/notifications", "https://evil.example", map[string]bool{"alarms": true}); code != http.StatusForbidden {
		t.Errorf("cross-origin: %d", code)
	}
	_, body := do(t, viewer, "GET", h.URL+"/api/v1/alarms", "", nil)
	var page struct {
		Recipients map[string][]alarm.Recipient `json:"recipients"`
	}
	if err := json.Unmarshal([]byte(body), &page); err != nil {
		t.Fatal(err)
	}
	want := map[string][]alarm.Recipient{
		"alarms":       {{Email: "a@example.com", From: alarm.FromPerson}, {Email: "ops@example.com", From: alarm.FromRules}},
		"deploy_start": {{Email: "release@example.com", From: alarm.FromRules}},
		"deploy_end":   {{Email: "v@example.com", From: alarm.FromPerson}},
	}
	if !reflect.DeepEqual(page.Recipients, want) {
		t.Errorf("recipients = %+v", page.Recipients)
	}
}
