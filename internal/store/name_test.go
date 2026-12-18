package store

import (
	"context"
	"io"
	"log/slog"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

func nameSeries(name string) *pb.Series {
	s := &pb.Series{Metric: wire.DisplayNameMetric, TimestampsMs: []int64{t0.UnixMilli()}, Values: []float64{0}}
	if name != "" {
		s.Values[0], s.Labels = 1, []*pb.Label{{Name: "name", Value: name}}
	}
	return s
}

// A reported name goes to OnName and is never a metric; what came with it is stored as ever, and a bad
// one is refused alone and says nothing.
func TestReportedNamesGoToOnNameAndAreNeverStored(t *testing.T) {
	var got []string
	var live int
	opts := DefaultOptions()
	opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	opts.Now = func() time.Time { return t0 }
	opts.OnName = func(org, source, name string) { got = append(got, org+"/"+source+"/"+name) }
	opts.OnStored = func(_ string, batches []*pb.Batch) {
		for _, b := range batches {
			for _, s := range b.Series {
				if s.Metric == wire.DisplayNameMetric {
					live++
				}
			}
		}
	}
	s, err := Open(t.TempDir(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	with := func(seq uint64, names ...string) *pb.Batch {
		b := batch(seq, at(seq))
		for _, n := range names {
			b.Series = append([]*pb.Series{nameSeries(n)}, b.Series...)
		}
		return b
	}

	first := push("check-1", "s", with(1, "Check Bertha"), with(2, "Check Diana"))
	if resp := ingest(t, s, first); resp.AckedSeq != 2 || resp.RefusedSeries != 0 || resp.SamplesRejected != 0 {
		t.Errorf("response = %v", resp)
	}
	ingest(t, s, first) // a resend must not bring an old name back
	ingest(t, s, push("check-1", "s", with(3)))
	ingest(t, s, push("check-1", "s", with(4, "")))
	for seq, bad := range []string{"a\nb", "wtt_abc", "<b>"} {
		if resp := ingest(t, s, push("check-1", "s", with(uint64(5+seq), bad))); resp.RefusedSeries != 1 || resp.SamplesStored != 1 {
			t.Errorf("%q: response = %v, want it refused alone", bad, resp)
		}
	}
	ingest(t, s, push("check-1", "s", &pb.Batch{Seq: 8, Series: []*pb.Series{nameSeries("Alone")}}))
	if _, err := s.Org("2").Ingest(context.Background(), push("check-1", "o", with(1, "Theirs"))); err != nil {
		t.Fatal(err)
	}
	if want := []string{"/check-1/Check Diana", "/check-1/", "/check-1/Alone", "2/check-1/Theirs"}; !slices.Equal(got, want) {
		t.Errorf("OnName got %q, want %q", got, want)
	}
	if n := len(points(t, s, "check-1")); n != 7 {
		t.Errorf("%d points stored beside the names, want 7", n)
	}
	for org, v := range map[string]Tenant{"home": s, "2": s.Org("2")} {
		metrics, err := v.MetricNames(context.Background(), "check-1", math.MinInt64, math.MaxInt64)
		if err != nil || slices.Contains(metrics, wire.DisplayNameMetric) {
			t.Errorf("%s stores %v (%v)", org, metrics, err)
		}
	}
	if live != 0 {
		t.Errorf("the live view got %d names", live)
	}
}
