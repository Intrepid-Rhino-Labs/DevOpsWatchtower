package api

import (
	"math"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
)

func TestGridRateSkipsCounterResets(t *testing.T) {
	g := grid{start: time.UnixMilli(0), step: 10 * time.Second, n: 5}
	pts := []store.Point{{T: 9000, V: 100}, {T: 19000, V: 200}, {T: 29000, V: 50}, {T: 39000, V: 150}}
	got := g.rate(pts)
	want := []float64{math.NaN(), 10, math.NaN(), 10, math.NaN()}
	for i := range want {
		if math.IsNaN(want[i]) != math.IsNaN(got[i]) || (!math.IsNaN(want[i]) && got[i] != want[i]) {
			t.Fatalf("rate = %v, want %v", got, want)
		}
	}
}

func TestCPUPercentSplitsBusyIowaitSteal(t *testing.T) {
	g := grid{start: time.UnixMilli(0), step: 10 * time.Second, n: 2}
	mk := func(mode string, a, b float64) store.Series {
		return seriesWithMode(mode, []store.Point{{T: 5000, V: a}, {T: 15000, V: b}})
	}
	// Over 10 s: user 3, idle 5, iowait 1, steal 1 core-seconds.
	busy, iowait, steal := cpuPercent(g, []store.Series{mk("user", 0, 3), mk("idle", 0, 5), mk("iowait", 0, 1), mk("steal", 0, 1)})
	if busy[1] != 40 || iowait[1] != 10 || steal[1] != 10 {
		t.Errorf("busy %v iowait %v steal %v", busy[1], iowait[1], steal[1])
	}
}

func seriesWithMode(mode string, pts []store.Point) store.Series {
	return store.Series{Labels: labels.FromStrings("mode", mode), Points: pts}
}
