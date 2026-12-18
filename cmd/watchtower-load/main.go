// Command watchtower-load pushes synthetic series to a collector and reports the ingest rate.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/load"
)

func main() {
	url := flag.String("url", "http://127.0.0.1:7700", "collector base URL")
	prefix := flag.String("prefix", "load", "source name prefix")
	sources := flag.Int("sources", 20, "number of sources")
	series := flag.Int("series", 225, "series per source")
	ticks := flag.Int("ticks", 0, "ticks per source; 0 runs until --duration or a signal")
	batch := flag.Int("batch", 1, "ticks per push")
	realTime := flag.Bool("realtime", false, "pace ticks by wall time, --speed ticks a second")
	speed := flag.Float64("speed", 1, "ticks per second of wall time with --realtime")
	duration := flag.Duration("duration", 0, "stop after this long; 0 means no limit")
	startAgo := flag.Duration("start-ago", 0, "timestamp of the first tick, before now")
	groupKey := flag.String("group-key", os.Getenv("WATCHTOWER_GROUP_KEY"), "group key each source enrolls with (default: WATCHTOWER_GROUP_KEY)")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if *duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *duration)
		defer cancel()
	}
	res := load.Run(ctx, load.Config{
		URL: *url, Prefix: *prefix, Sources: *sources, SeriesPerSource: *series,
		Start: time.Now().Add(-*startAgo).Truncate(time.Second), Ticks: *ticks,
		BatchesPerPush: *batch, RealTime: *realTime, Speed: *speed, GroupKey: *groupKey,
	})
	secs := res.Elapsed.Seconds()
	fmt.Printf("series %d  samples %d  pushes %d  failures %d  elapsed %.1fs  rate %.0f samples/s\n",
		*sources**series, res.Samples, res.Pushes, res.Failures, secs, float64(res.Samples)/secs)
	if res.Failures > 0 {
		os.Exit(1)
	}
}
