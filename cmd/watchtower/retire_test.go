package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/api/apitest"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/push"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

func TestAdminRetireReachesTheRunningCollector(t *testing.T) {
	now := time.Now()
	h := apitest.New(t, apitest.Options{})
	h.API.Now = func() time.Time { return now }
	c := push.NewClient(h.URL)
	c.Token = h.Token(t, "old-1")
	batch, err := wire.MarshalBatch(&pb.Batch{Seq: 1, Series: []*pb.Series{{Metric: "host.load.1", TimestampsMs: []int64{now.UnixMilli()}, Values: []float64{1}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Push(context.Background(), "old-1", "s", [][]byte{batch}); err != nil {
		t.Fatal(err)
	}

	if _, err := retire(h.Auth, "old-2", "replaced", false); err == nil || !strings.Contains(err.Error(), "no such source") {
		t.Errorf("an unknown source: %v", err)
	}
	if _, err := retire(h.Auth, "old-1", "replaced", false); err == nil || !strings.Contains(err.Error(), "still reporting") {
		t.Errorf("a reporting host without --force: %v", err)
	}
	if got := h.API.Retired.All(); len(got) != 0 {
		t.Fatalf("retired by a refused command: %v", got)
	}
	out, err := retire(h.Auth, "old-1", "replaced", true)
	if err != nil || out != "old-1 retired (replaced)" {
		t.Fatalf("retire --force: %q, %v", out, err)
	}
	if got := h.API.Retired.All(); got["old-1"].Reason != "replaced" {
		t.Errorf("the collector's retired sources = %v", got)
	}
	if out, err := retire(h.Auth, "old-1", "removed", false); err != nil || out != "old-1 was already retired (replaced)" {
		t.Errorf("a second retire: %q, %v", out, err)
	}

	// The token each call was made with is revoked.
	tokens, err := h.Auth.Tokens()
	if err != nil {
		t.Fatal(err)
	}
	for _, tok := range tokens {
		if tok.Kind == "deploy" && !tok.Revoked {
			t.Errorf("a deploy token is still live: %+v", tok)
		}
	}

	h.Server.Close()
	if _, err := retire(h.Auth, "old-1", "replaced", false); err == nil || !strings.Contains(err.Error(), "did not answer") {
		t.Errorf("with no collector running: %v", err)
	}
}
