package api_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/api/apitest"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
)

type fleetPage struct {
	Sources []struct {
		Source string `json:"source"`
	} `json:"sources"`
	Retired []struct {
		Source string `json:"source"`
		Reason string `json:"reason"`
		Group  string `json:"group"`
	} `json:"retired"`
}

func TestGoodbyeRetiresUntilTheNextPush(t *testing.T) {
	now := time.Now()
	h := apitest.New(t, apitest.Options{})
	h.API.Now = func() time.Time { return now }
	c := client(h, t, "web-1")
	viewer := h.SignIn(t, "v@example.com", auth.Viewer)
	fleet := func() fleetPage {
		t.Helper()
		code, body := do(t, viewer, "GET", h.URL+"/api/v1/fleet", "", nil)
		var f fleetPage
		if code != 200 || json.Unmarshal([]byte(body), &f) != nil {
			t.Fatalf("fleet: %d %s", code, body)
		}
		return f
	}
	if _, err := c.Push(context.Background(), "web-1", "s", [][]byte{encodedBatch(t, 1, 1)}); err != nil {
		t.Fatal(err)
	}
	if f := fleet(); len(f.Sources) != 1 || len(f.Retired) != 0 {
		t.Fatalf("before goodbye: %+v", f)
	}
	// The goodbye carries the last batch, and both are stored.
	resp, err := c.PushGoodbye(context.Background(), "web-1", "s", [][]byte{encodedBatch(t, 2, 1)}, "shutdown")
	if err != nil || resp.AckedSeq != 2 {
		t.Fatalf("goodbye: %v, %v", resp, err)
	}
	if f := fleet(); len(f.Sources) != 0 || len(f.Retired) != 1 || f.Retired[0].Source != "web-1" || f.Retired[0].Reason != "shutdown" || f.Retired[0].Group != "test" {
		t.Fatalf("after goodbye: %+v", f)
	}
	if _, err := c.PushGoodbye(context.Background(), "web-1", "s", nil, "bored"); err == nil || !strings.Contains(err.Error(), "400") {
		t.Errorf("an unknown reason: %v", err)
	}
	// The source's next push brings it back, from the database too.
	if _, err := c.Push(context.Background(), "web-1", "s", [][]byte{encodedBatch(t, 3, 1)}); err != nil {
		t.Fatal(err)
	}
	if f := fleet(); len(f.Sources) != 1 || len(f.Retired) != 0 {
		t.Fatalf("after the next push: %+v", f)
	}
	var n int
	h.Auth.DB.QueryRow(`SELECT count(*) FROM retired_sources`).Scan(&n)
	if n != 0 {
		t.Errorf("%d rows still in retired_sources", n)
	}
	// A retired source is listed for 7 days, then hidden.
	if _, err := c.PushGoodbye(context.Background(), "web-1", "s", nil, "spot-interruption"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(6 * 24 * time.Hour)
	if f := fleet(); len(f.Retired) != 1 || f.Retired[0].Reason != "spot-interruption" {
		t.Errorf("6 days on: %+v", f)
	}
	now = now.Add(2 * 24 * time.Hour)
	if f := fleet(); len(f.Retired) != 0 || len(f.Sources) != 0 {
		t.Errorf("8 days on: %+v", f)
	}
}
