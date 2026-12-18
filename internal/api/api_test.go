package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/api"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/api/apitest"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/push"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

var t0 = time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)

type counter struct{ http2, other atomic.Int64 }

func newHarness(t *testing.T) (*apitest.Harness, *counter) {
	t.Helper()
	c := &counter{}
	h := apitest.New(t, apitest.Options{
		Now: func() time.Time { return t0.Add(time.Hour) },
		Wrap: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.ProtoMajor == 2 {
					c.http2.Add(1)
				} else {
					c.other.Add(1)
				}
				next.ServeHTTP(w, r)
			})
		},
	})
	return h, c
}

type querySeries struct {
	Metric  string            `json:"metric"`
	Labels  map[string]string `json:"labels"`
	Points  [][2]float64      `json:"points"`
	Thinned bool              `json:"thinned"`
}

func client(h *apitest.Harness, t *testing.T, source string) *push.Client {
	c := push.NewClient(h.URL)
	c.Token = h.Token(t, source)
	return c
}

func encodedBatch(t *testing.T, seq uint64, n int) []byte {
	t.Helper()
	s := &pb.Series{Metric: "host.load.1", Labels: []*pb.Label{{Name: "k", Value: "v"}}}
	for i := range n {
		s.TimestampsMs = append(s.TimestampsMs, t0.Add(time.Duration(int(seq)*n+i)*time.Second).UnixMilli())
		s.Values = append(s.Values, float64(i))
	}
	data, err := wire.MarshalBatch(&pb.Batch{Seq: seq, Series: []*pb.Series{s}})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestPushOverHTTP2AndQuery(t *testing.T) {
	h, hits := newHarness(t)
	c := client(h, t, "host-a")
	for seq := uint64(1); seq <= 3; seq++ {
		resp, err := c.Push(context.Background(), "host-a", "s1", [][]byte{encodedBatch(t, seq, 1000)})
		if err != nil {
			t.Fatal(err)
		}
		if resp.AckedSeq != seq || resp.SamplesStored != 1000 {
			t.Fatalf("push %d: %v", seq, resp)
		}
	}
	if hits.http2.Load() != 3 || hits.other.Load() != 0 {
		t.Errorf("HTTP/2 requests %d, others %d", hits.http2.Load(), hits.other.Load())
	}

	start := strconv.FormatInt(t0.Unix(), 10)
	end := strconv.FormatInt(t0.Add(2*time.Hour).Unix(), 10)
	viewer := h.SignIn(t, "viewer@example.com", auth.Viewer)
	// t0 is further back than the raw retention, which on its own reads a rollup tier; this test reads raw.
	res, err := viewer.Get(h.URL + "/api/v1/query?metric=host.load.1&source=host-a&label.k=v&tier=raw&start=" + start + "&end=" + end)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var body struct {
		Series []querySeries `json:"series"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if len(body.Series) != 1 {
		t.Fatalf("series = %+v", body.Series)
	}
	got := body.Series[0]
	// 3,000 points thinned to at most 1,000 by keeping every third.
	if !got.Thinned || len(got.Points) != 1000 || got.Labels["source"] != "host-a" || got.Metric != "host.load.1" {
		t.Errorf("thinned=%v points=%d labels=%v", got.Thinned, len(got.Points), got.Labels)
	}
	if got.Points[1][0]-got.Points[0][0] != 3000 {
		t.Errorf("stride = %v ms, want 3000", got.Points[1][0]-got.Points[0][0])
	}
}

func TestIngestRefusesBadRequests(t *testing.T) {
	h, _ := newHarness(t)
	token := h.Token(t, "host-a")
	post := func(contentType, encoding string, body []byte) int {
		req, _ := http.NewRequest(http.MethodPost, h.URL+wire.IngestPath, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Content-Encoding", encoding)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if code := post("application/json", "", []byte("{}")); code != http.StatusUnsupportedMediaType {
		t.Errorf("json push: %d", code)
	}
	if code := post(wire.ContentType, wire.ContentEncoding, []byte("garbage")); code != http.StatusBadRequest {
		t.Errorf("garbage push: %d", code)
	}
	_, err := client(h, t, "host-x").Push(context.Background(), "", "s1", nil)
	if !errors.Is(err, push.ErrRejected) {
		t.Errorf("push without a source: %v, want ErrRejected", err)
	}
}

func TestSourcesListsAcks(t *testing.T) {
	h, _ := newHarness(t)
	if _, err := client(h, t, "host-b").Push(context.Background(), "host-b", "s7", [][]byte{encodedBatch(t, 4, 1)}); err != nil {
		t.Fatal(err)
	}
	res, err := h.SignIn(t, "v@example.com", auth.Viewer).Get(h.URL + "/api/v1/sources")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var body struct {
		Sources []store.Source `json:"sources"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if len(body.Sources) != 1 || body.Sources[0].Name != "host-b" || body.Sources[0].AckedSeq != 4 || body.Sources[0].Stream != "s7" {
		t.Errorf("sources = %+v", body.Sources)
	}
}

func TestIngestTurnsAwayPushesPastItsSlotsBeforeReadingThem(t *testing.T) {
	h, _ := newHarness(t)
	gate := api.NewIngestGate(1)
	gate.Wait = 50 * time.Millisecond
	h.API.Ingest = gate
	token := h.Token(t, "host-a")
	post := func(body io.Reader) (*http.Response, error) {
		req, _ := http.NewRequest(http.MethodPost, h.URL+wire.IngestPath, body)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", wire.ContentType)
		req.Header.Set("Content-Encoding", wire.ContentEncoding)
		return http.DefaultClient.Do(req)
	}
	// A push whose body is still arriving holds the one slot.
	slow, w := io.Pipe()
	held := make(chan *http.Response, 1)
	go func() {
		res, err := post(slow)
		if err != nil {
			t.Error(err)
		}
		held <- res
	}()
	deadline := time.Now().Add(5 * time.Second)
	for gate.InFlight() != 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if gate.InFlight() != 1 {
		t.Fatal("the slow push never took the slot")
	}
	res, err := post(bytes.NewReader(wire.EncodePush("host-a", "s1", [][]byte{encodedBatch(t, 1, 1)})))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusServiceUnavailable || res.Header.Get("Retry-After") == "" || gate.Refused() != 1 {
		t.Fatalf("a push past the slots: %d, Retry-After %q, refused %d", res.StatusCode, res.Header.Get("Retry-After"), gate.Refused())
	}
	// The push client treats it as a failure to retry, not a rejection to drop.
	if _, err := client(h, t, "host-a").Push(context.Background(), "host-a", "s1", [][]byte{encodedBatch(t, 1, 1)}); err == nil || errors.Is(err, push.ErrRejected) {
		t.Errorf("push client on 503: %v", err)
	}
	// Once the slow push finishes, the slot is free again.
	w.Write(wire.EncodePush("host-a", "s1", [][]byte{encodedBatch(t, 1, 1)}))
	w.Close()
	if res := <-held; res == nil || res.StatusCode != http.StatusOK {
		t.Fatalf("the slow push: %v", res)
	}
	if _, err := client(h, t, "host-a").Push(context.Background(), "host-a", "s1", [][]byte{encodedBatch(t, 2, 1)}); err != nil || gate.InFlight() != 0 {
		t.Errorf("after the slot came free: %v, in flight %d", err, gate.InFlight())
	}
}
