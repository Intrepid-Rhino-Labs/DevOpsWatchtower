package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/buffer"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/collect"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
	"github.com/prometheus/prometheus/model/labels"
)

// A buffer that takes five intervals to write each batch, as a slow disk's sync did on CI, must not slow
// collection: every tick is still collected on time, and every batch still reaches the collector.
func TestSlowBufferDoesNotSkipTicks(t *testing.T) {
	c := newCollector(t, nil)
	buf, err := buffer.Open(t.TempDir(), buffer.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { buf.Close() })
	host := &collect.Host{Root: "../collect/testdata/vm", PageSize: 4096, Now: time.Now,
		Statfs: func(string) (collect.FSStat, error) {
			return collect.FSStat{}, errors.New("no filesystems in the fixture")
		}}
	interval := 20 * time.Millisecond
	a := &Agent{Host: host, Buffer: buf, Interval: interval, SlowEvery: 10,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Sender: &Sender{Buffer: buf, Pusher: c.pusher(t, "host-a"), Source: "host-a"},
		appendBatch: func(build func(uint64) ([]byte, error)) (uint64, error) {
			time.Sleep(5 * interval)
			return buf.Append(build)
		}}
	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()
	if err := a.Run(ctx); err != nil {
		t.Fatal(err)
	}

	st := buf.Stats()
	if st.Pending != 0 || st.Dropped != 0 {
		t.Fatalf("pending %d, dropped %d after the stop", st.Pending, st.Dropped)
	}
	series, err := c.store.Query(context.Background(), math.MinInt64, math.MaxInt64,
		labels.MustNewMatcher(labels.MatchEqual, store.NameLabel, "watchtower.agent.buffer_bytes"),
		labels.MustNewMatcher(labels.MatchEqual, "source", "host-a"))
	if err != nil || len(series) != 1 {
		t.Fatalf("query: %d series, %v", len(series), err)
	}
	pts := series[0].Points
	// 800 ms at 20 ms is 40 ticks; with the 100 ms write on the tick, it was 8.
	if uint64(len(pts)) != st.NextSeq-1 || len(pts) < 30 {
		t.Fatalf("stored %d samples of %d batches; want every batch, and at least 30", len(pts), st.NextSeq-1)
	}
	for i := 1; i < len(pts); i++ {
		if gap := time.Duration(pts[i].T-pts[i-1].T) * time.Millisecond; gap > 3*interval {
			t.Fatalf("a %v gap between samples %d and %d: ticks were skipped", gap, i-1, i)
		}
	}
}
