package agent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"google.golang.org/protobuf/proto"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/api/apitest"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/buffer"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/collect"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/push"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

// collector is a real store behind the real HTTP API, with a switch that makes it answer 503 as a
// stopped collector behind a proxy would, and a log of every batch seq it receives in arrival order.
type collector struct {
	h     *apitest.Harness
	url   string
	store *store.Store
	down  atomic.Bool
	// old makes it refuse the sleep goodbye with 400, as a collector before v0.24.0 does.
	old atomic.Bool

	mu         sync.Mutex
	arrived    []uint64
	maxPerPush int
}

func newCollector(t *testing.T, now func() time.Time) *collector {
	t.Helper()
	c := &collector{}
	h := apitest.New(t, apitest.Options{Now: now, Wrap: func(inner http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if c.down.Load() {
				http.Error(w, "stopped", http.StatusServiceUnavailable)
				return
			}
			body, _ := io.ReadAll(r.Body)
			req, err := wire.DecodePush(body)
			if err == nil && c.old.Load() && req.GoodbyeReason == wire.GoodbyeSleep {
				http.Error(w, "goodbye_reason must be shutdown or spot-interruption", http.StatusBadRequest)
				return
			}
			if err == nil {
				c.mu.Lock()
				c.maxPerPush = max(c.maxPerPush, len(req.Batches))
				for _, b := range req.Batches {
					c.arrived = append(c.arrived, b.Seq)
				}
				c.mu.Unlock()
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			inner.ServeHTTP(w, r)
		})
	}})
	c.h, c.store, c.url = h, h.Store, h.URL
	return c
}

// pusher returns a push client holding a token for source.
func (c *collector) pusher(t *testing.T, source string) *push.Client {
	p := push.NewClient(c.url)
	p.Token = c.h.Token(t, source)
	return p
}

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

// tickBatch is one collection: a single series whose value is the tick, stamped with the fake time.
func tickBatch(tick int, at time.Time) func(uint64) ([]byte, error) {
	return func(seq uint64) ([]byte, error) {
		return wire.MarshalBatch(&pb.Batch{Seq: seq, Series: []*pb.Series{{
			Metric: "test.tick", TimestampsMs: []int64{at.UnixMilli()}, Values: []float64{float64(tick)},
		}}})
	}
}

func storedTicks(t *testing.T, st *store.Store, source string) []store.Point {
	t.Helper()
	series, err := st.Query(context.Background(), math.MinInt64, math.MaxInt64,
		labels.MustNewMatcher(labels.MatchEqual, store.NameLabel, "test.tick"),
		labels.MustNewMatcher(labels.MatchEqual, "source", source))
	if err != nil || len(series) != 1 {
		t.Fatalf("query: %d series, %v", len(series), err)
	}
	return series[0].Points
}

type outage struct {
	before, during, after int
	buffer                buffer.Options
}

// runOutage drives one tick per simulated second: collect into the buffer, then one send attempt. The
// collector is up for the first ticks, down for the middle ones, then up again.
func runOutage(t *testing.T, o outage) (*collector, *buffer.Buffer, *fakeClock) {
	t.Helper()
	clock := &fakeClock{time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)}
	c := newCollector(t, clock.now)
	o.buffer.Now = clock.now
	buf, err := buffer.Open(t.TempDir(), o.buffer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { buf.Close() })
	sender := &Sender{Buffer: buf, Pusher: c.pusher(t, "host-a"), Source: "host-a"}

	total := o.before + o.during + o.after
	failures := 0
	for tick := range total {
		c.down.Store(tick >= o.before && tick < o.before+o.during)
		if _, err := buf.Append(tickBatch(tick, clock.t)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := sender.SendOnce(context.Background()); err != nil {
			failures++
		}
		clock.t = clock.t.Add(time.Second)
	}
	if failures != o.during {
		t.Errorf("%d failed sends, want one per tick of the outage (%d)", failures, o.during)
	}
	if st := buf.Stats(); st.Pending != 0 {
		t.Fatalf("%d batches still pending after %d ticks of recovery", st.Pending, o.after)
	}
	return c, buf, clock
}

func TestTenMinuteOutageDeliversEverySampleOnceInOrder(t *testing.T) {
	const before, during, after = 60, 600, 60
	c, buf, _ := runOutage(t, outage{before: before, during: during, after: after, buffer: buffer.DefaultOptions()})

	pts := storedTicks(t, c.store, "host-a")
	if len(pts) != before+during+after {
		t.Fatalf("stored %d samples, want %d", len(pts), before+during+after)
	}
	start := pts[0].T
	for i, p := range pts {
		if p.V != float64(i) || p.T != start+int64(i)*1000 {
			t.Fatalf("sample %d = %+v", i, p)
		}
	}
	// Every batch reached the collector once and in seq order, and replay went at most 50 batches a push.
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.arrived) != before+during+after || c.maxPerPush != ReplayBatches {
		t.Errorf("%d batches arrived, at most %d a push", len(c.arrived), c.maxPerPush)
	}
	for i := 1; i < len(c.arrived); i++ {
		if c.arrived[i] != c.arrived[i-1]+1 {
			t.Fatalf("batch %d arrived after %d", c.arrived[i], c.arrived[i-1])
		}
	}
	if st := buf.Stats(); st.Dropped != 0 {
		t.Errorf("dropped %d", st.Dropped)
	}
}

func TestOutagePastTheCapDropsOldestAndCountsThem(t *testing.T) {
	opts := buffer.DefaultOptions()
	opts.MaxBytes, opts.SegmentBytes = 16<<10, 2<<10
	c, buf, _ := runOutage(t, outage{before: 10, during: 600, after: 60, buffer: opts})

	dropped := buf.Stats().Dropped
	if dropped == 0 {
		t.Fatal("a 600-batch outage fitted a 16 KB buffer")
	}
	pts := storedTicks(t, c.store, "host-a")
	if uint64(len(pts))+dropped != 670 {
		t.Fatalf("stored %d + dropped %d != 670", len(pts), dropped)
	}
	// Ticks 0 to 9 arrived before the outage; the oldest of the outage are gone; the rest is whole.
	for i, p := range pts {
		want := float64(i)
		if i >= 10 {
			want = float64(i) + float64(dropped)
		}
		if p.V != want {
			t.Fatalf("sample %d holds tick %v, want %v", i, p.V, want)
		}
	}
}

func TestAgentRestartDuringOutageResendsWithoutDuplicates(t *testing.T) {
	clock := &fakeClock{time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)}
	c := newCollector(t, clock.now)
	dir := t.TempDir()
	opts := buffer.DefaultOptions()
	opts.Now = clock.now
	tick := 0
	run := func(ticks int, down bool) {
		buf, err := buffer.Open(dir, opts)
		if err != nil {
			t.Fatal(err)
		}
		defer buf.Close()
		sender := &Sender{Buffer: buf, Pusher: c.pusher(t, "host-a"), Source: "host-a"}
		c.down.Store(down)
		for range ticks {
			if _, err := buf.Append(tickBatch(tick, clock.t)); err != nil {
				t.Fatal(err)
			}
			sender.SendOnce(context.Background())
			tick++
			clock.t = clock.t.Add(time.Second)
		}
	}
	run(30, false)
	run(100, true)
	run(20, false)
	pts := storedTicks(t, c.store, "host-a")
	if len(pts) != 150 {
		t.Fatalf("stored %d, want 150", len(pts))
	}
	for i, p := range pts {
		if p.V != float64(i) {
			t.Fatalf("sample %d holds %v", i, p.V)
		}
	}
}

type rejectingPusher struct{}

func (rejectingPusher) Push(context.Context, string, string, [][]byte) (*pb.PushResponse, error) {
	return nil, push.ErrRejected
}

func TestRejectedBatchesAreDroppedNotRetried(t *testing.T) {
	buf, err := buffer.Open(t.TempDir(), buffer.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Close()
	for i := range 3 {
		buf.Append(tickBatch(i, time.Now()))
	}
	s := &Sender{Buffer: buf, Pusher: rejectingPusher{}, Source: "a"}
	if _, _, err := s.SendOnce(context.Background()); !errors.Is(err, push.ErrRejected) {
		t.Fatalf("err = %v", err)
	}
	if s.Rejected.Load() != 3 || buf.Stats().Pending != 0 {
		t.Errorf("rejected %d, pending %d", s.Rejected.Load(), buf.Stats().Pending)
	}
}

func TestBackoffDoublesWithJitterUpToMax(t *testing.T) {
	b := Backoff{Min: time.Second, Max: MaxBackoff}
	steps := []time.Duration{1, 2, 4, 8, 10, 10}
	for _, s := range steps {
		step := s * time.Second
		if d := b.Next(); d < step/2 || d > step {
			t.Fatalf("wait %v outside [%v, %v]", d, step/2, step)
		}
	}
	b.Reset()
	if d := b.Next(); d > time.Second {
		t.Errorf("after reset, wait %v", d)
	}
}

func TestToSeriesShortensLongLabelValues(t *testing.T) {
	image := "123456789012.dkr.ecr.us-east-1.amazonaws.com/check-runner:2026-11-28-abcdef1"
	series := ToSeries([]collect.Sample{{Metric: "container.info", Value: 1,
		Labels: []collect.Label{{Name: "container", Value: "runner"}, {Name: "image", Value: image}}}}, time.Now())
	b := &pb.Batch{Seq: 1, Series: series}
	if err := wire.ValidateBatch(b); err != nil {
		t.Fatalf("a long image still fails validation: %v", err)
	}
	if got := series[0].Labels; got[0].Value != "runner" || got[1].Value != wire.ShortenLabel(image) {
		t.Errorf("labels = %v", got)
	}
}

type refusingPusher struct{ resp *pb.PushResponse }

func (p refusingPusher) Push(_ context.Context, _, stream string, batches [][]byte) (*pb.PushResponse, error) {
	r := proto.Clone(p.resp).(*pb.PushResponse)
	r.Stream = stream
	var last pb.Batch
	if err := proto.Unmarshal(batches[len(batches)-1], &last); err != nil {
		return nil, err
	}
	r.AckedSeq = last.Seq
	return r, nil
}

func TestRefusedSeriesAreLoggedAtMostOncePerInterval(t *testing.T) {
	buf, err := buffer.Open(t.TempDir(), buffer.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Close()
	var log bytes.Buffer
	s := &Sender{Buffer: buf, Pusher: refusingPusher{&pb.PushResponse{RefusedSeries: 2}}, Source: "a",
		Logger: slog.New(slog.NewTextHandler(&log, nil))}
	for i := range 3 {
		buf.Append(tickBatch(i, time.Now()))
		if _, _, err := s.SendOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(log.String(), "collector refused"); n != 1 || !strings.Contains(log.String(), "refused_series=2") {
		t.Fatalf("log = %q", log.String())
	}
	// Past the interval, the next refusal warns again with every refusal since the last warning.
	s.refusedSaid = s.refusedSaid.Add(-RefusedEvery)
	buf.Append(tickBatch(3, time.Now()))
	if _, _, err := s.SendOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(log.String(), "collector refused"); n != 2 || !strings.Contains(log.String(), "refused_series=6") {
		t.Errorf("log = %q", log.String())
	}
}
