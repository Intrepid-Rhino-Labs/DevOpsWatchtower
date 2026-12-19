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

func TestAMustStayHostStaysListedAndADownHostCanBeRemoved(t *testing.T) {
	now := time.Now()
	h := apitest.New(t, apitest.Options{})
	h.API.Now = func() time.Time { return now }
	admin, viewer := h.SignIn(t, "a@example.com", auth.Admin), h.SignIn(t, "v@example.com", auth.Viewer)
	type page struct {
		Sources []struct {
			Source   string `json:"source"`
			Status   string `json:"status"`
			MustStay bool   `json:"must_stay"`
			Gone     *struct {
				Reason string `json:"reason"`
			} `json:"gone"`
		} `json:"sources"`
		Retired []struct {
			Source string `json:"source"`
			Reason string `json:"reason"`
		} `json:"retired"`
	}
	fleet := func() page {
		t.Helper()
		code, body := do(t, viewer, "GET", h.URL+"/api/v1/fleet", "", nil)
		var f page
		if code != 200 || json.Unmarshal([]byte(body), &f) != nil {
			t.Fatalf("fleet: %d %s", code, body)
		}
		return f
	}
	db, web := client(h, t, "db-1"), client(h, t, "web-1")
	if _, err := db.Push(context.Background(), "db-1", "s", [][]byte{encodedBatch(t, 1, 1)}); err != nil {
		t.Fatal(err)
	}
	if _, err := web.Push(context.Background(), "web-1", "s", [][]byte{encodedBatch(t, 1, 1)}); err != nil {
		t.Fatal(err)
	}

	// Only an admin marks a host, and only one that exists.
	if code, _ := do(t, viewer, "PUT", h.URL+"/api/v1/admin/sources/db-1", "", map[string]bool{"must_stay": true}); code != http.StatusForbidden {
		t.Errorf("a viewer marking a host: %d", code)
	}
	if code, _ := do(t, admin, "PUT", h.URL+"/api/v1/admin/sources/nope", "", map[string]bool{"must_stay": true}); code != http.StatusNotFound {
		t.Errorf("marking a source that never pushed: %d", code)
	}
	if code, _ := do(t, admin, "PUT", h.URL+"/api/v1/admin/sources/db-1", "", map[string]string{"x": "y"}); code != http.StatusBadRequest {
		t.Errorf("a body without must_stay: %d", code)
	}
	if code, body := do(t, admin, "PUT", h.URL+"/api/v1/admin/sources/db-1", "", map[string]bool{"must_stay": true}); code != 200 {
		t.Fatalf("marking db-1: %d %s", code, body)
	}

	// Its goodbye does not take it off the fleet: it stays listed, down, with why.
	if _, err := db.PushGoodbye(context.Background(), "db-1", "s", nil, "shutdown"); err != nil {
		t.Fatal(err)
	}
	f := fleet()
	if len(f.Retired) != 0 || len(f.Sources) != 2 {
		t.Fatalf("after a must-stay host's goodbye: %+v", f)
	}
	for _, s := range f.Sources {
		if s.Source == "db-1" && (!s.MustStay || s.Status != "down" || s.Gone == nil || s.Gone.Reason != "shutdown") {
			t.Errorf("db-1 = %+v, want must stay, down, gone for shutdown", s)
		}
		if s.Source == "web-1" && (s.MustStay || s.Gone != nil) {
			t.Errorf("web-1 = %+v", s)
		}
	}

	// A host that is reporting can't be removed, nor a must-stay one; a host that is down can, by an admin.
	if code, body := do(t, admin, "POST", h.URL+"/api/v1/admin/sources/web-1/remove", "", nil); code != http.StatusConflict || !strings.Contains(body, "still reporting") {
		t.Errorf("removing a reporting host: %d %s", code, body)
	}
	now = now.Add(10 * time.Minute)
	if code, body := do(t, admin, "POST", h.URL+"/api/v1/admin/sources/db-1/remove", "", nil); code != http.StatusConflict || !strings.Contains(body, "must stay up") {
		t.Errorf("removing a must-stay host: %d %s", code, body)
	}
	if code, _ := do(t, viewer, "POST", h.URL+"/api/v1/admin/sources/web-1/remove", "", nil); code != http.StatusForbidden {
		t.Errorf("a viewer removing a host: %d", code)
	}
	if code, body := do(t, admin, "POST", h.URL+"/api/v1/admin/sources/web-1/remove", "", nil); code != 200 {
		t.Fatalf("removing web-1: %d %s", code, body)
	}
	if f := fleet(); len(f.Retired) != 1 || f.Retired[0].Source != "web-1" || f.Retired[0].Reason != "removed" {
		t.Errorf("after removing web-1: %+v", f)
	}
	// Its next push brings it back.
	if _, err := web.Push(context.Background(), "web-1", "s", [][]byte{encodedBatch(t, 2, 1)}); err != nil {
		t.Fatal(err)
	}
	if f := fleet(); len(f.Retired) != 0 {
		t.Errorf("after web-1 pushed again: %+v", f)
	}
	// Unmarked, db-1's goodbye counts again.
	do(t, admin, "PUT", h.URL+"/api/v1/admin/sources/db-1", "", map[string]bool{"must_stay": false})
	if f := fleet(); len(f.Retired) != 1 || f.Retired[0].Source != "db-1" {
		t.Errorf("after unmarking db-1: %+v", f)
	}
}
