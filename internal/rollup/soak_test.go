package rollup

import (
	"context"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

func dirSize(dir string) int64 {
	var n int64
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}

// TestSoakDiskBudget pushes 4,500 series (20 sources of 225, a third of them counters) for
// WATCHTOWER_SOAK_HOURS simulated hours at WATCHTOWER_SOAK_STEP, with values that wander like real host
// metrics, rolls up every simulated hour, and reports each tier's size on disk.
func TestSoakDiskBudget(t *testing.T) {
	hours, _ := strconv.Atoi(os.Getenv("WATCHTOWER_SOAK_HOURS"))
	if hours == 0 {
		t.Skip("set WATCHTOWER_SOAK_HOURS to run the disk soak")
	}
	step := 10 * time.Second
	if v := os.Getenv("WATCHTOWER_SOAK_STEP"); v != "" {
		step, _ = time.ParseDuration(v)
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r := newRig(t, start)
	const sources, perSource = 20, 225
	rng := rand.New(rand.NewPCG(1, 2))
	values := make([]float64, sources*perSource)
	labels := make([][]*pb.Label, perSource)
	for i := range labels {
		labels[i] = []*pb.Label{{Name: "series", Value: fmt.Sprintf("s%03d", i)}}
	}
	seqs := make([]uint64, sources)
	ctx := context.Background()
	began := time.Now()
	ticksPerHour := int(time.Hour / step)
	for h := range hours {
		for k := 0; k < ticksPerHour; k += 30 {
			for src := range sources {
				req := &pb.PushRequest{Source: fmt.Sprintf("host-%02d", src), Stream: "s"}
				for j := k; j < min(k+30, ticksPerHour); j++ {
					at := start.Add(time.Duration(h)*time.Hour + time.Duration(j)*step).UnixMilli()
					seqs[src]++
					b := &pb.Batch{Seq: seqs[src]}
					for i := range perSource {
						idx := src*perSource + i
						kind := pb.Kind_KIND_GAUGE
						if i%3 == 0 {
							kind = pb.Kind_KIND_COUNTER
							values[idx] += float64(rng.IntN(5000))
						} else {
							values[idx] = max(0, values[idx]+rng.NormFloat64()*3)
						}
						b.Series = append(b.Series, &pb.Series{Metric: "soak.value", Labels: labels[i], Kind: kind,
							TimestampsMs: []int64{at}, Values: []float64{float64(int64(values[idx]*100)) / 100}})
					}
					req.Batches = append(req.Batches, b)
				}
				r.clock.t = time.UnixMilli(req.Batches[len(req.Batches)-1].Series[0].TimestampsMs[0])
				if _, err := r.raw.Ingest(ctx, req); err != nil {
					t.Fatal(err)
				}
			}
		}
		r.clock.t = start.Add(time.Duration(h+1)*time.Hour + 5*time.Minute)
		if err := r.roller.Run(ctx); err != nil {
			t.Fatal(err)
		}
		for _, compact := range []func(context.Context) error{r.raw.Compact, r.minute.Compact, r.hour.Compact} {
			if err := compact(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	samples := float64(hours*ticksPerHour) * sources * perSource
	raw, minute, hour := dirSize(filepath.Join(r.dir, "raw")), dirSize(filepath.Join(r.dir, "minute")), dirSize(filepath.Join(r.dir, "hour"))
	t.Logf("%d simulated hours at %v, %.0f raw samples, %v wall", hours, step, samples, time.Since(began).Round(time.Second))
	t.Logf("on disk: raw %.1f MB, minute %.1f MB, hour %.1f MB", float64(raw)/1e6, float64(minute)/1e6, float64(hour)/1e6)
}
