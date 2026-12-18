package api_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/api/apitest"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/push"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

type event struct {
	name string
	data string
}

// readEvents reads server-sent events from a response into a channel until the stream ends.
func readEvents(res *http.Response) <-chan event {
	out := make(chan event, 64)
	go func() {
		defer close(out)
		sc := bufio.NewScanner(res.Body)
		var e event
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				e.name = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				e.data = strings.TrimPrefix(line, "data: ")
			case line == "" && e.name != "":
				out <- e
				e = event{}
			}
		}
	}()
	return out
}

func liveBatch(t *testing.T, seq uint64, at time.Time, user float64) []byte {
	t.Helper()
	ts := at.UnixMilli()
	data, err := wire.MarshalBatch(&pb.Batch{Seq: seq, Series: []*pb.Series{
		{Metric: "host.cpu.seconds", Labels: []*pb.Label{{Name: "mode", Value: "user"}}, TimestampsMs: []int64{ts}, Values: []float64{user}},
		{Metric: "host.cpu.seconds", Labels: []*pb.Label{{Name: "mode", Value: "idle"}}, TimestampsMs: []int64{ts}, Values: []float64{3 * user}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestLiveStreamSendsBacklogThenEachPush(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	// Longer than the 500 ms a point may take, so only a flush per event, not the heartbeat's, delivers it.
	h.API.Heartbeat = 2 * time.Second
	c := push.NewClient(h.URL)
	c.Token = h.Token(t, "web-1")
	now := time.Now()
	for i := range 3 {
		if _, err := c.Push(context.Background(), "web-1", "s", [][]byte{liveBatch(t, uint64(i+1), now.Add(time.Duration(i)*time.Second), float64(i))}); err != nil {
			t.Fatal(err)
		}
	}

	if code, _ := do(t, browser(), "GET", h.URL+"/api/v1/live/web-1", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("live without a session: %d", code)
	}
	viewer := h.SignIn(t, "v@example.com", auth.Viewer)
	res, err := viewer.Get(h.URL + "/api/v1/live/web-1")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if ct := res.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	events := readEvents(res)
	first := <-events
	var backlog []map[string]any
	json.Unmarshal([]byte(first.data), &backlog)
	if first.name != "backlog" || len(backlog) != 3 || backlog[2]["cpu"] != 25.0 {
		t.Fatalf("first event %s: %s", first.name, first.data)
	}

	start := time.Now()
	if _, err := c.Push(context.Background(), "web-1", "s", [][]byte{liveBatch(t, 4, now.Add(3*time.Second), 3)}); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-events:
		if e.name != "point" || !strings.Contains(e.data, `"cpu":25`) {
			t.Fatalf("event %s: %s", e.name, e.data)
		}
		t.Logf("push to event: %v", time.Since(start))
	case <-time.After(500 * time.Millisecond):
		t.Fatal("no point within 500 ms of the push")
	}

	// Signing out ends the stream at the next heartbeat.
	if code, _ := do(t, viewer, "POST", h.URL+"/api/v1/auth/signout", "", nil); code != 200 {
		t.Fatal("sign out failed")
	}
	deadline := time.After(4 * time.Second)
	for {
		select {
		case e, ok := <-events:
			if !ok || e.name == "signedout" {
				return
			}
		case <-deadline:
			t.Fatal("stream still open 4 s after sign-out")
		}
	}
}
