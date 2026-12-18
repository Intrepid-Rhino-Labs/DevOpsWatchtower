package store

import (
	"context"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

var t0 = time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)

func openStore(t *testing.T, dir string) *Store {
	t.Helper()
	opts := DefaultOptions()
	opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	opts.Now = func() time.Time { return t0 }
	s, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// batch has one gauge "test.value" with the seq as its value, at t0 plus seq seconds.
func batch(seq uint64, at time.Time) *pb.Batch {
	return &pb.Batch{Seq: seq, Series: []*pb.Series{{
		Metric: "test.value", Labels: []*pb.Label{{Name: "k", Value: "v"}},
		TimestampsMs: []int64{at.UnixMilli()}, Values: []float64{float64(seq)},
	}}}
}

func push(source, stream string, batches ...*pb.Batch) *pb.PushRequest {
	return &pb.PushRequest{Source: source, Stream: stream, Batches: batches}
}

func ingest(t *testing.T, s *Store, req *pb.PushRequest) *pb.PushResponse {
	t.Helper()
	resp, err := s.Ingest(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func points(t *testing.T, s *Store, source string) []Point {
	t.Helper()
	series, err := s.Query(context.Background(), math.MinInt64, math.MaxInt64,
		labels.MustNewMatcher(labels.MatchEqual, NameLabel, "test.value"),
		labels.MustNewMatcher(labels.MatchEqual, "source", source))
	if err != nil {
		t.Fatal(err)
	}
	if len(series) == 0 {
		return nil
	}
	if len(series) != 1 {
		t.Fatalf("%d series for %s", len(series), source)
	}
	return series[0].Points
}

func at(seq uint64) time.Time { return t0.Add(time.Duration(seq) * time.Second) }

func TestIngestAckAndQuery(t *testing.T) {
	s := openStore(t, t.TempDir())
	defer s.Close()
	resp := ingest(t, s, push("a", "s1", batch(1, at(1)), batch(2, at(2)), batch(3, at(3))))
	if resp.AckedSeq != 3 || resp.SamplesStored != 3 || resp.DuplicateBatches != 0 {
		t.Fatalf("response = %v", resp)
	}
	got := points(t, s, "a")
	if len(got) != 3 || got[0] != (Point{at(1).UnixMilli(), 1}) || got[2] != (Point{at(3).UnixMilli(), 3}) {
		t.Errorf("points = %v", got)
	}
}

func TestResentBatchesAreSkipped(t *testing.T) {
	s := openStore(t, t.TempDir())
	defer s.Close()
	ingest(t, s, push("a", "s1", batch(1, at(1)), batch(2, at(2))))
	resp := ingest(t, s, push("a", "s1", batch(2, at(2)), batch(3, at(3))))
	if resp.AckedSeq != 3 || resp.DuplicateBatches != 1 || resp.SamplesStored != 1 {
		t.Fatalf("response = %v", resp)
	}
	resp = ingest(t, s, push("a", "s1", batch(1, at(1))))
	if resp.AckedSeq != 3 || resp.DuplicateBatches != 1 {
		t.Fatalf("all-duplicate response = %v", resp)
	}
	if got := points(t, s, "a"); len(got) != 3 {
		t.Errorf("points = %v", got)
	}
}

func TestGapFromDroppedBatchesIsAccepted(t *testing.T) {
	s := openStore(t, t.TempDir())
	defer s.Close()
	ingest(t, s, push("a", "s1", batch(1, at(1))))
	if resp := ingest(t, s, push("a", "s1", batch(7, at(7)))); resp.AckedSeq != 7 || resp.SamplesStored != 1 {
		t.Fatalf("response = %v", resp)
	}
}

func TestAckedSeqSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	ingest(t, s, push("a", "s1", batch(1, at(1)), batch(2, at(2))))
	ingest(t, s, push("b", "s9", batch(40, at(40))))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, dir)
	defer s.Close()
	if resp := ingest(t, s, push("a", "s1", batch(2, at(2)))); resp.DuplicateBatches != 1 || resp.AckedSeq != 2 {
		t.Fatalf("after reopen, a resend was not recognised: %v", resp)
	}
	if resp := ingest(t, s, push("b", "s9", batch(41, at(41)))); resp.AckedSeq != 41 {
		t.Fatalf("b after reopen = %v", resp)
	}
}

func TestNewStreamStartsOver(t *testing.T) {
	s := openStore(t, t.TempDir())
	defer s.Close()
	ingest(t, s, push("a", "s1", batch(50, at(50))))
	resp := ingest(t, s, push("a", "s2", batch(1, at(51))))
	if resp.AckedSeq != 1 || resp.Stream != "s2" || resp.SamplesStored != 1 {
		t.Fatalf("new stream response = %v", resp)
	}
}

func TestInvalidSeriesIsRefusedAloneAndItsBatchAcked(t *testing.T) {
	dir := t.TempDir()
	opts := DefaultOptions()
	opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	opts.Now = func() time.Time { return t0 }
	var live []*pb.Batch
	opts.OnStored = func(_ string, batches []*pb.Batch) { live = append(live, batches...) }
	s, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Batch 2 carries a good series and one with a label value past the limit, as a slow tick with a
	// long container image did: the good one must still be stored.
	mixed := batch(2, at(2))
	mixed.Series = append(mixed.Series, &pb.Series{Metric: "container.info",
		Labels:       []*pb.Label{{Name: "image", Value: strings.Repeat("x", wire.MaxLabelLength+1)}},
		TimestampsMs: []int64{at(2).UnixMilli()}, Values: []float64{1}})
	resp := ingest(t, s, push("a", "s1", batch(1, at(1)), mixed, batch(3, at(3))))
	if resp.AckedSeq != 3 || resp.InvalidBatches != 0 || resp.RefusedSeries != 1 || resp.SamplesStored != 3 || resp.SamplesRejected != 1 {
		t.Fatalf("response = %v", resp)
	}
	if got := points(t, s, "a"); len(got) != 3 {
		t.Errorf("points = %v", got)
	}
	if len(live) != 3 || len(live[1].Series) != 1 || live[1].Series[0].Metric != "test.value" || live[1].Seq != 2 {
		t.Errorf("the live view got %v", live)
	}
	if len(mixed.Series) != 2 {
		t.Errorf("the pushed batch was changed: %v", mixed)
	}
	// A batch of nothing but bad series at the end must still be acked, or the agent would send it forever.
	bad := batch(4, at(4))
	bad.Series[0].Labels[0].Name = "source"
	if resp := ingest(t, s, push("a", "s1", bad)); resp.AckedSeq != 4 || resp.RefusedSeries != 1 {
		t.Fatalf("trailing refused series: %v", resp)
	}
}

func TestReplayOlderThanOtherSources(t *testing.T) {
	s := openStore(t, t.TempDir())
	defer s.Close()
	// Source a is live; b reconnects with a sample 10 hours older, which is what a 24-hour buffer replays.
	ingest(t, s, push("a", "s1", batch(1, t0.Add(10*time.Hour))))
	resp := ingest(t, s, push("b", "s1", batch(1, t0)))
	if resp.SamplesStored != 1 || resp.SamplesRejected != 0 {
		t.Fatalf("old replay refused: %v", resp)
	}
	if got := points(t, s, "b"); len(got) != 1 {
		t.Errorf("b points = %v", got)
	}
}

func TestOutOfOrderWithinSeriesIsRejectedNotFatal(t *testing.T) {
	s := openStore(t, t.TempDir())
	defer s.Close()
	ingest(t, s, push("a", "s1", batch(1, at(10))))
	// Same timestamp, different value: the TSDB refuses it; the push still succeeds and acks.
	resp := ingest(t, s, push("a", "s1", batch(2, at(10))))
	if resp.AckedSeq != 2 || resp.SamplesRejected != 1 {
		t.Fatalf("response = %v", resp)
	}
}

func TestSamplesFromTheFutureAreRefused(t *testing.T) {
	s := openStore(t, t.TempDir())
	defer s.Close()
	// One agent's clock is two days ahead. Its samples are refused, and the others still store.
	resp := ingest(t, s, push("fast-clock", "s1", batch(1, t0.Add(48*time.Hour))))
	if resp.SamplesRejected != 1 || resp.SamplesStored != 0 || resp.AckedSeq != 1 {
		t.Fatalf("future push = %v", resp)
	}
	if resp := ingest(t, s, push("b", "s1", batch(1, t0))); resp.SamplesStored != 1 {
		t.Fatalf("a correct clock after it = %v", resp)
	}
	if resp := ingest(t, s, push("near", "s1", batch(1, t0.Add(MaxFuture-time.Second)))); resp.SamplesStored != 1 {
		t.Fatalf("within the allowance = %v", resp)
	}
}

func TestSecretLookingLabelsAreNotStored(t *testing.T) {
	s := openStore(t, t.TempDir())
	defer s.Close()
	b := batch(1, t0)
	b.Series = append(b.Series, &pb.Series{Metric: "app.requests", Labels: []*pb.Label{{Name: "auth", Value: "ghp_aaaaaaaaaaaaaaaaaaaaaaaa"}},
		TimestampsMs: []int64{t0.UnixMilli()}, Values: []float64{1}})
	resp := ingest(t, s, push("a", "s1", b))
	if resp.RefusedSeries != 1 || resp.SamplesStored != 1 || resp.SamplesRejected != 1 {
		t.Fatalf("response = %v", resp)
	}
	series, _ := s.Query(context.Background(), math.MinInt64, math.MaxInt64, labels.MustNewMatcher(labels.MatchEqual, NameLabel, "app.requests"))
	if len(series) != 0 {
		t.Errorf("the secret-looking series was stored")
	}
}

// walNotifier calls fn each time the TSDB has written a commit to its WAL. Commit notifies before it
// writes the commit's out-of-order samples to the WBL and before it returns, so fn sees what a kill at
// that point would leave on disk.
type walNotifier func()

func (n walNotifier) Notify() { n() }

// copyDir copies every file under src to dst while the store stays open.
func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if info.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestRestoredSeqNeverRunsAheadOfStoredSamples kills the store, by copying its data dir, at every point
// where a push's commit has reached the WAL. A push of samples six hours old takes the out-of-order path:
// the WAL gets them with the seq, and the WBL, which is all replay restores them from once blocks exist,
// gets them only after. After each copy is reopened, every batch at or below the restored seq must be
// readable, and resending the push, as an agent that never saw the ack does, must leave it stored.
func TestRestoredSeqNeverRunsAheadOfStoredSamples(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	defer s.Close()
	old := t0.Add(-6 * time.Hour)
	ingest(t, s, push("a", "s1", batch(1, old)))
	// The seq sample at t0 makes the head span 6 hours; compacting it leaves blocks, as the collector's
	// own compaction does, so replay drops WAL samples older than the newest block.
	if err := s.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(s.db.Blocks()) == 0 {
		t.Fatal("no blocks after compaction")
	}

	var copies []string
	s.db.SetWriteNotified(walNotifier(func() {
		c := t.TempDir()
		copyDir(t, dir, c)
		copies = append(copies, c)
	}))
	second := push("a", "s1", batch(2, old.Add(time.Second)))
	if resp := ingest(t, s, second); resp.AckedSeq != 2 || resp.SamplesStored != 1 {
		t.Fatalf("response = %v", resp)
	}
	s.db.SetWriteNotified(nil)
	if len(copies) == 0 {
		t.Fatal("the push's commit never notified")
	}

	for i, c := range copies {
		r := openStore(t, c)
		seq := uint64(0)
		for _, src := range r.Sources() {
			if src.Name == "a" {
				seq = src.AckedSeq
			}
		}
		t.Logf("copy %d of %d: restored seq %d", i+1, len(copies), seq)
		pts := map[int64]float64{}
		for _, p := range points(t, r, "a") {
			pts[p.T] = p.V
		}
		for k := uint64(1); k <= seq; k++ {
			ts := old.Add(time.Duration(k-1) * time.Second).UnixMilli()
			if v, ok := pts[ts]; !ok || v != float64(k) {
				t.Errorf("copy %d of %d: restored seq %d, but batch %d is not stored (points %v)", i+1, len(copies), seq, k, pts)
			}
		}
		ingest(t, r, second)
		if got := len(points(t, r, "a")); got != 2 {
			t.Errorf("copy %d of %d: restored seq %d; after the resend %d of 2 points are stored", i+1, len(copies), seq, got)
		}
		r.Close()
	}
}
