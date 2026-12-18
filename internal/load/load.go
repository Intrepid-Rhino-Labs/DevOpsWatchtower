// Package load pushes synthetic series to a collector, to measure it and to check what it keeps.
package load

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/push"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

// Metric is the one metric name load writes; each series has a "series" label.
const Metric = "load.value"

type Config struct {
	URL             string
	Prefix          string // sources are named Prefix000, Prefix001, ...
	Sources         int
	SeriesPerSource int
	// Start is the timestamp of tick 0; tick n is Start plus n seconds.
	Start time.Time
	// Ticks per source; 0 means until ctx ends.
	Ticks int
	// BatchesPerPush is how many ticks go in one request.
	BatchesPerPush int
	// RealTime paces each source at Speed ticks per second of wall time (Speed 0 counts as 1). Otherwise
	// ticks go as fast as the collector acks them, with timestamps one simulated second apart.
	RealTime bool
	Speed    float64
	// StopOnError ends a source at its first failed push instead of retrying.
	StopOnError bool
	// GroupKey enrolls each source for its own push token.
	GroupKey string
}

// Value is what series s of any source holds at tick n, so a reader can check every sample.
func Value(series, tick int) float64 { return float64(tick*1000 + series) }

// SourceName is the name of source i.
func (c Config) SourceName(i int) string { return fmt.Sprintf("%s%03d", c.Prefix, i) }

type Result struct {
	// Acked is the highest acked seq per source; seq n holds tick n-1.
	Acked   map[string]uint64
	Samples int64
	// Rejected counts samples the collector refused in pushes it acked (SamplesRejected), which a check
	// of every acked tick must not count on.
	Rejected int64
	Pushes   int64
	Failures int64
	Elapsed  time.Duration
}

func Run(ctx context.Context, cfg Config) Result {
	if cfg.BatchesPerPush < 1 {
		cfg.BatchesPerPush = 1
	}
	speed := cfg.Speed
	if speed <= 0 {
		speed = 1
	}
	var samples, rejected, pushes, failures atomic.Int64
	acked := make([]uint64, cfg.Sources)
	var wg sync.WaitGroup
	begin := time.Now()
	for i := range cfg.Sources {
		wg.Go(func() {
			client := push.NewClient(cfg.URL)
			source := cfg.SourceName(i)
			token, err := push.Enroll(ctx, cfg.URL, "", cfg.GroupKey, source)
			if err != nil {
				failures.Add(1)
				return
			}
			client.Token = token
			labelsBySeries := make([][]*pb.Label, cfg.SeriesPerSource)
			for s := range labelsBySeries {
				labelsBySeries[s] = []*pb.Label{{Name: "series", Value: fmt.Sprintf("s%04d", s)}}
			}
			tick := 0
			next := time.Now()
			for ctx.Err() == nil && (cfg.Ticks == 0 || tick < cfg.Ticks) {
				var batches [][]byte
				for len(batches) < cfg.BatchesPerPush && (cfg.Ticks == 0 || tick < cfg.Ticks) {
					b := &pb.Batch{Seq: uint64(tick + 1)}
					ts := cfg.Start.Add(time.Duration(tick) * time.Second).UnixMilli()
					for s := range cfg.SeriesPerSource {
						b.Series = append(b.Series, &pb.Series{
							Metric: Metric, Labels: labelsBySeries[s],
							TimestampsMs: []int64{ts}, Values: []float64{Value(s, tick)},
						})
					}
					data, err := wire.MarshalBatch(b)
					if err != nil {
						panic(err)
					}
					batches = append(batches, data)
					tick++
				}
				if cfg.RealTime {
					next = next.Add(time.Duration(float64(len(batches)) * float64(time.Second) / speed))
					select {
					case <-time.After(time.Until(next)):
					case <-ctx.Done():
						return
					}
				}
				for {
					resp, err := client.Push(ctx, source, "load", batches)
					pushes.Add(1)
					if err == nil {
						acked[i] = resp.AckedSeq
						samples.Add(int64(resp.SamplesStored))
						rejected.Add(int64(resp.SamplesRejected))
						break
					}
					failures.Add(1)
					if cfg.StopOnError || ctx.Err() != nil {
						return
					}
					time.Sleep(200 * time.Millisecond)
				}
			}
		})
	}
	wg.Wait()
	res := Result{Acked: map[string]uint64{}, Samples: samples.Load(), Rejected: rejected.Load(), Pushes: pushes.Load(), Failures: failures.Load(), Elapsed: time.Since(begin)}
	for i, a := range acked {
		res.Acked[cfg.SourceName(i)] = a
	}
	return res
}
