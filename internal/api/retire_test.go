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
)

func TestADeployToolRetiresAHostItReplaced(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	h := apitest.New(t, apitest.Options{Now: clock})
	h.API.Now = clock
	rules, err := alarm.ParseRules([]byte("notify: [ops@example.com]\nrules:\n  - {name: host-silent, kind: absence, after: 5m}\n"))
	if err != nil {
		t.Fatal(err)
	}
	e := &alarm.Engine{DB: h.Auth.DB, Store: h.Store, Rules: rules, Mail: h.Auth.Mail, Groups: h.Auth.SourceGroups, Retired: h.API.Retired.All,
		Audit: h.Auth.Audit, People: h.Auth.EveryonesMail, Now: clock, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if err := e.Init(); err != nil {
		t.Fatal(err)
	}
	firing := func() []string {
		t.Helper()
		if err := e.Evaluate(context.Background()); err != nil {
			t.Fatal(err)
		}
		alarms, err := e.Current()
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, a := range alarms {
			if a.State == alarm.StateFiring {
				out = append(out, a.Source)
			}
		}
		return out
	}
	viewer, admin := h.SignIn(t, "v@example.com", auth.Viewer), h.SignIn(t, "a@example.com", auth.Admin)
	retired := func() map[string]string {
		t.Helper()
		code, body := do(t, viewer, "GET", h.URL+"/api/v1/fleet", "", nil)
		var f fleetPage
		if code != 200 || json.Unmarshal([]byte(body), &f) != nil {
			t.Fatalf("fleet: %d %s", code, body)
		}
		out := map[string]string{}
		for _, r := range f.Retired {
			out[r.Source] = r.Reason
		}
		return out
	}
	deployTok, _, err := h.Auth.CreateDeployToken("test", "release")
	if err != nil {
		t.Fatal(err)
	}
	retire := func(c *http.Client, token, source string, body any) (int, string) {
		t.Helper()
		if token != "" {
			return bearerDo(t, "POST", h.URL+"/api/v1/sources/"+source+"/retire", token, body)
		}
		return do(t, c, "POST", h.URL+"/api/v1/sources/"+source+"/retire", "", body)
	}

	// old-1 is replaced and stops without a goodbye; new-1 takes its place and reports.
	old, fresh := client(h, t, "old-1"), client(h, t, "new-1")
	if _, err := old.Push(context.Background(), "old-1", "s", [][]byte{encodedBatch(t, 1, 1)}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(10 * time.Minute)
	if _, err := fresh.Push(context.Background(), "new-1", "s", [][]byte{encodedBatch(t, 1, 1)}); err != nil {
		t.Fatal(err)
	}
	if got := firing(); len(got) != 1 || got[0] != "old-1" {
		t.Fatalf("firing = %v, want old-1", got)
	}
	mails := len(h.SMTP.Messages())
	if mails == 0 {
		t.Fatal("no email for old-1's alarm")
	}

	// Only a deploy token or an admin retires a source.
	for what, try := range map[string]struct {
		c     *http.Client
		token string
		want  int
	}{
		"no credential":       {http.DefaultClient, "", http.StatusUnauthorized},
		"a viewer":            {viewer, "", http.StatusForbidden},
		"a host's push token": {nil, fresh.Token, http.StatusUnauthorized},
		"a read token":        {nil, readToken(t, h, "sources", "deployments"), http.StatusForbidden},
	} {
		if code, body := retire(try.c, try.token, "old-1", nil); code != try.want {
			t.Errorf("%s retiring old-1: %d %s, want %d", what, code, body, try.want)
		}
	}
	if got := retired(); len(got) != 0 {
		t.Fatalf("retired by a caller without the right: %v", got)
	}

	// Not a source that never pushed, not one still reporting unless forced, and only for a known reason.
	if code, body := retire(nil, deployTok, "old-2", nil); code != http.StatusNotFound || !strings.Contains(body, "no such source") {
		t.Errorf("retiring an unknown source: %d %s", code, body)
	}
	if code, body := retire(nil, deployTok, "new-1", nil); code != http.StatusConflict || !strings.Contains(body, "still reporting") {
		t.Errorf("retiring a reporting host: %d %s", code, body)
	}
	if code, body := retire(nil, deployTok, "old-1", map[string]string{"reason": "bored"}); code != http.StatusBadRequest {
		t.Errorf("an unknown reason: %d %s", code, body)
	}
	if got := retired(); len(got) != 0 {
		t.Fatalf("retired by a refused call: %v", got)
	}

	// The release retires old-1: it is listed as replaced, and its alarm ends with no email, as for a goodbye.
	code, body := retire(nil, deployTok, "old-1", nil)
	if code != 200 || field(t, body, "reason") != "replaced" || field(t, body, "already") != false {
		t.Fatalf("retiring old-1: %d %s", code, body)
	}
	at := field(t, body, "at_ms")
	if got := retired(); len(got) != 1 || got["old-1"] != "replaced" {
		t.Fatalf("retired = %v, want old-1 replaced", got)
	}
	if got := firing(); len(got) != 0 {
		t.Errorf("firing after the retirement = %v", got)
	}
	if got := len(h.SMTP.Messages()); got != mails {
		t.Errorf("%d emails after the retirement, want the %d from before", got, mails)
	}
	if history, _ := e.History(1); len(history) != 1 || history[0].State != "retired" || history[0].Source != "old-1" {
		t.Errorf("history = %+v, want old-1 retired", history)
	}
	if log, _ := h.Auth.AuditLog(1); len(log) != 1 || log[0].Action != "source retired" || !strings.Contains(log[0].Actor, "release") {
		t.Errorf("audit = %+v", log)
	}

	// Again, by anyone who may: a success that changes nothing.
	now = now.Add(time.Minute)
	code, body = retire(admin, "", "old-1", map[string]string{"reason": "removed"})
	if code != 200 || field(t, body, "reason") != "replaced" || field(t, body, "already") != true || field(t, body, "at_ms") != at {
		t.Errorf("retiring old-1 again: %d %s", code, body)
	}

	// With force, a host stopped a moment ago; here it was a mistake, and its next push brings it back.
	if code, body := retire(nil, deployTok, "new-1", map[string]any{"force": true, "reason": "removed"}); code != 200 || field(t, body, "reason") != "removed" {
		t.Fatalf("retiring new-1 with force: %d %s", code, body)
	}
	if _, err := fresh.Push(context.Background(), "new-1", "s", [][]byte{encodedBatch(t, 2, 1)}); err != nil {
		t.Fatal(err)
	}
	if got := retired(); len(got) != 1 || got["old-1"] != "replaced" {
		t.Errorf("retired after new-1 pushed again = %v, want old-1 only", got)
	}
	// So does old-1's, and its silence alarms again.
	if _, err := old.Push(context.Background(), "old-1", "s", [][]byte{encodedBatch(t, 2, 1)}); err != nil {
		t.Fatal(err)
	}
	if got := retired(); len(got) != 0 {
		t.Errorf("retired after old-1 pushed again = %v", got)
	}
	now = now.Add(10 * time.Minute)
	if got := firing(); len(got) != 2 {
		t.Errorf("firing 10 minutes after both went silent = %v, want both", got)
	}
}

func TestAMustStayHostIsNotRetiredByADeployTool(t *testing.T) {
	now := time.Now()
	h := apitest.New(t, apitest.Options{})
	h.API.Now = func() time.Time { return now }
	token, _, err := h.Auth.CreateDeployToken("test", "release")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client(h, t, "db-1").Push(context.Background(), "db-1", "s", [][]byte{encodedBatch(t, 1, 1)}); err != nil {
		t.Fatal(err)
	}
	if err := h.Auth.SetMustStay("test", "db-1", true); err != nil {
		t.Fatal(err)
	}
	now = now.Add(10 * time.Minute)
	code, body := bearerDo(t, "POST", h.URL+"/api/v1/sources/db-1/retire", token, map[string]bool{"force": true})
	if code != http.StatusConflict || !strings.Contains(body, "must stay up") {
		t.Errorf("retiring a must-stay host: %d %s", code, body)
	}
	if got := h.API.Retired.All(); len(got) != 0 {
		t.Errorf("retired = %v", got)
	}
}
