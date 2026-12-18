package live

import (
	"strings"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

func batch(t int64, cpuUser, cpuIdle, rx float64) *pb.Batch {
	s := func(metric string, v float64, kv ...string) *pb.Series {
		x := &pb.Series{Metric: metric, TimestampsMs: []int64{t}, Values: []float64{v}}
		for i := 0; i+1 < len(kv); i += 2 {
			x.Labels = append(x.Labels, &pb.Label{Name: kv[i], Value: kv[i+1]})
		}
		return x
	}
	return &pb.Batch{Series: []*pb.Series{
		s("host.cpu.seconds", cpuUser, "mode", "user"), s("host.cpu.seconds", cpuIdle, "mode", "idle"),
		s("host.mem.used_bytes", 300), s("host.mem.total_bytes", 1200), s("host.load.1", 0.5),
		s("host.net.rx_bytes", rx, "iface", "eth0"),
	}}
}

func TestPointsFromBatches(t *testing.T) {
	h := &Hub{}
	backlog, ch, cancel := h.Subscribe("a")
	defer cancel()
	if len(backlog) != 0 {
		t.Fatalf("backlog = %v", backlog)
	}
	h.Stored("a", []*pb.Batch{batch(1000, 10, 30, 5000)})
	first := <-ch
	if first.CPU != nil || first.Rx != nil || *first.Mem != 25 || *first.Load1 != 0.5 {
		t.Errorf("first point = %+v", first)
	}
	// One second later: 1 s user and 3 s idle of 4 cores, 2,000 bytes received.
	h.Stored("a", []*pb.Batch{batch(2000, 11, 33, 7000)})
	p := <-ch
	if *p.CPU != 25 || *p.Rx != 2000 {
		t.Errorf("cpu %v rx %v", *p.CPU, *p.Rx)
	}
	// A restarted source's counters go down: no rate rather than a negative one.
	h.Stored("a", []*pb.Batch{batch(3000, 1, 2, 100)})
	if p := <-ch; p.CPU != nil || p.Rx != nil {
		t.Errorf("after a reset: cpu %v rx %v", p.CPU, p.Rx)
	}
}

func TestRingKeepsTheWindowAndASlowViewerNeverBlocks(t *testing.T) {
	h := &Hub{}
	_, _, cancel := h.Subscribe("a") // never read
	defer cancel()
	done := make(chan struct{})
	go func() {
		for i := range RingSize + 100 {
			h.Stored("a", []*pb.Batch{batch(int64(i+1)*1000, float64(i), float64(3*i), float64(i*100))})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a viewer that never reads blocked the hub")
	}
	backlog, _, cancel2 := h.Subscribe("a")
	defer cancel2()
	if len(backlog) != RingSize || backlog[0].T != 101000 || backlog[RingSize-1].T != int64(RingSize+100)*1000 {
		t.Errorf("backlog %d points, %d to %d", len(backlog), backlog[0].T, backlog[len(backlog)-1].T)
	}
	if h.Viewers() != 2 {
		t.Errorf("viewers = %d", h.Viewers())
	}
}

func TestGoneSourcesAreForgottenAndViewedOnesKept(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h := &Hub{Now: func() time.Time { return now }}
	h.Stored("gone", []*pb.Batch{batch(now.UnixMilli(), 1, 1, 1)})
	h.Stored("viewed", []*pb.Batch{batch(now.UnixMilli(), 1, 1, 1)})
	_, _, cancel := h.Subscribe("viewed")
	now = now.Add(Window + sweepEvery)
	h.Stored("live", []*pb.Batch{batch(now.UnixMilli(), 1, 1, 1)})
	if h.Sources() != 2 {
		t.Fatalf("after Window: %d sources, want viewed and live", h.Sources())
	}
	if _, ok := h.sources["gone"]; ok {
		t.Errorf("a source silent for Window was kept")
	}
	// Its last viewer leaving keeps it for another Window, then it goes too.
	cancel()
	now = now.Add(Window + sweepEvery)
	h.Stored("live", []*pb.Batch{batch(now.UnixMilli(), 1, 1, 1)})
	if _, ok := h.sources["viewed"]; ok || h.Sources() != 1 {
		t.Errorf("sources after the viewer left: %v", h.sources)
	}
}

func TestOnlyRateCountersAreKeptBetweenBatches(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h := &Hub{Now: func() time.Time { return now }}
	for i := range 600 {
		b := batch(now.UnixMilli(), float64(i), float64(i), float64(i))
		// A busy host: a new process name and a new container interface every batch.
		b.Series = append(b.Series,
			&pb.Series{Metric: "host.process.rss_bytes", Labels: []*pb.Label{{Name: "name", Value: "p" + string(rune('a'+i%26)) + time.Duration(i).String()}}, TimestampsMs: []int64{now.UnixMilli()}, Values: []float64{1}},
			&pb.Series{Metric: "host.net.rx_bytes", Labels: []*pb.Label{{Name: "iface", Value: "veth" + time.Duration(i).String()}}, TimestampsMs: []int64{now.UnixMilli()}, Values: []float64{1}})
		h.Stored("busy", []*pb.Batch{b})
		now = now.Add(time.Second)
	}
	// cpu user and idle, eth0, and the veths of the last minute.
	if n := len(h.sources["busy"].last); n > 3+61 {
		t.Errorf("last holds %d series", n)
	}
	for k := range h.sources["busy"].last {
		if strings.HasPrefix(k, "host.process") {
			t.Errorf("kept %q", k)
		}
	}
}
