package tenant_test

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire"
)

// Two organizations each have a host check-1 that reports a name. Each sees its own, also after its rules
// change rebuilds its parts. The name is a label only: it changes no source, group or token, no one can
// push or enroll with it, and it never reaches the public status page, even one that lists every host.
func TestReportedNamesAreLabelsWithinAnOrganization(t *testing.T) {
	r := newRig(t, nil)
	alice := r.signIn("alice@example.com", auth.Admin)
	var made struct {
		ID int64 `json:"id"`
	}
	r.do(alice, "POST", "/api/v1/orgs", map[string]string{"name": "Acme"}, &made)
	acme, home := r.reg.Get(made.ID), r.reg.Home()

	enroll := func(a *auth.Service) string {
		key, _, err := a.CreateGroupKey("test", "checks", 1<<40)
		if err != nil {
			t.Fatal(err)
		}
		token, err := a.Enroll(key, "check-1")
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	homeToken, acmeToken := enroll(home.Auth), enroll(acme.Auth)
	report := func(token, source, name string) int {
		b, _ := json.Marshal(map[string]any{"source": source, "samples": []map[string]any{
			{"metric": wire.DisplayNameMetric, "labels": map[string]string{"name": name}, "value": 1}, {"metric": "app.value", "value": 1}}})
		req, _ := http.NewRequest("POST", r.srv.URL+"/api/v1/push", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return res.StatusCode
	}
	// Adding the name to a push must not stop the rest of it.
	for token, name := range map[string]string{homeToken: "Check Bertha", acmeToken: "Check Diana"} {
		if code := report(token, "check-1", name); code != 200 {
			t.Fatalf("report %s: %d", name, code)
		}
	}
	if code := report(homeToken, "Check Bertha", "x"); code != http.StatusForbidden {
		t.Errorf("a push as the name: %d, want 403", code)
	}

	type named struct{ Names, Reported, Hidden map[string]string }
	names := func(org int64) (out named) {
		t.Helper()
		if code := r.do(alice, "POST", "/api/v1/orgs/switch", map[string]int64{"id": org}, nil); code != 200 {
			t.Fatalf("switch to %d: %d", org, code)
		}
		if err := r.reg.Get(org).Names.Flush(); err != nil {
			t.Fatal(err)
		}
		if code := r.do(alice, "GET", "/api/v1/names", nil, &out); code != 200 {
			t.Fatalf("names: %d", code)
		}
		return out
	}
	want := func(org int64, name string) {
		t.Helper()
		got := names(org)
		if !maps.Equal(got.Reported, map[string]string{"check-1": name}) || len(got.Names) != 0 || len(got.Hidden) != 0 {
			t.Errorf("organization %d's names = %+v, want check-1 to report %s", org, got, name)
		}
	}
	want(1, "Check Bertha")
	want(made.ID, "Check Diana")

	r.do(alice, "PUT", "/api/v1/admin/status/page", map[string]any{"enabled": true, "slug": "acme", "title": "Acme"}, nil)
	if err := r.reg.Get(made.ID).Status.SetAuto(true, []string{"source", "group"}, nil); err != nil {
		t.Fatal(err)
	}
	public := func() string {
		t.Helper()
		var page json.RawMessage
		if code := r.do(nil, "GET", "/api/v1/status/acme", nil, &page); code != 200 {
			t.Fatalf("public page: %d", code)
		}
		return string(page)
	}
	if p := public(); !strings.Contains(p, "check-1") || strings.Contains(p, "Diana") {
		t.Errorf("the public page should list check-1 and not its reported name: %s", p)
	}

	if code := r.do(alice, "PUT", "/api/v1/admin/rules", map[string]string{"yaml": "rules:\n  - {name: silent, kind: absence, after: 5m}\n"}, nil); code != 200 {
		t.Fatalf("rules: %d", code)
	}
	want(made.ID, "Check Diana")
	if code := report(acmeToken, "check-1", "Check Gustav"); code != 200 {
		t.Fatalf("report after the rules changed: %d", code)
	}
	want(made.ID, "Check Gustav")
	want(1, "Check Bertha")
	if got := strings.Join(r.sources(alice), ","); got != "check-1" {
		t.Errorf("home sources = %s, want check-1 alone", got)
	}
	if groups, err := home.Auth.SourceGroups(); err != nil || !maps.Equal(groups, map[string]string{"check-1": "checks"}) {
		t.Errorf("groups = %v (%v)", groups, err)
	}

	// Only a name an admin gives reaches the public page.
	names(made.ID)
	if code := r.do(alice, "PUT", "/api/v1/admin/names", map[string]string{"key": "check-1", "name": "Build checks"}, nil); code != 200 {
		t.Fatalf("admin name: %d", code)
	}
	if p := public(); !strings.Contains(p, "Build checks") || strings.Contains(p, "Gustav") {
		t.Errorf("the public page should show the admin's name only: %s", p)
	}
}
