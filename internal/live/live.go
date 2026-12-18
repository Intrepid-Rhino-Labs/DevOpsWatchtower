// Package live keeps the last few minutes of each source's headline numbers in memory and streams new
// ones to viewers of the live page as the collector stores them.
package live

import (
	"strings"
	"sync"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

// Window is how much the live page shows and the hub keeps, at one point a batch.
const Window = 5 * time.Minute

// RingSize holds Window at one batch a second.
const RingSize = 300

// Point is one batch reduced to the live page's numbers. A rate is nil until a source has sent two
// batches, and after a counter goes down.
type Point struct {
	T        int64    `json:"t"`        // sample time, unix ms, from the agent's clock
	Received int64    `json:"received"` // when the collector stored it, unix ms
	CPU      *float64 `json:"cpu"`      // busy percent
	Mem      *float64 `json:"mem"`      // used percent
	Load1    *float64 `json:"load1"`
	Rx       *float64 `json:"rx"` // bytes a second, all interfaces
	Tx       *float64 `json:"tx"`
	Read     *float64 `json:"read"` // bytes a second, all disks
	Write    *float64 `json:"write"`
}

type sample struct {
	t int64
	v float64
}

type source struct {
	// last holds the previous sample of each counter the live page turns into a rate, and only those.
	last map[string]sample
	ring []Point
	subs map[chan Point]struct{}
	// seen is when the source last sent a batch or a viewer subscribed, by the hub's clock.
	seen time.Time
}

// rateCounters are the counters reduce needs a previous sample of. Nothing else is kept between batches:
// a source sends hundreds of series, and on a busy host the names of processes and containers change all
// the time, so keeping every series it ever sent grew without end.
var rateCounters = map[string]bool{
	"host.cpu.seconds": true, "host.net.rx_bytes": true, "host.net.tx_bytes": true,
	"host.disk.read_bytes": true, "host.disk.written_bytes": true,
}

// staleAfter is how long a counter's previous sample is kept without a newer one: an interface or disk
// that went away (a container's veth, say) is forgotten after it.
const staleAfter = time.Minute

// sweepEvery is how often Stored looks for sources to forget: those with no batch and no viewer for Window.
const sweepEvery = time.Minute

type Hub struct {
	Now func() time.Time

	mu      sync.Mutex
	sources map[string]*source
	dropped uint64
	swept   time.Time
}

func (h *Hub) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

// sweep forgets sources that sent nothing and had no viewer for Window. A fleet whose hosts and tasks come
// and go (each new one a new source) otherwise kept every one it had ever seen. Called with h.mu held.
func (h *Hub) sweep(now time.Time) {
	if now.Sub(h.swept) < sweepEvery {
		return
	}
	h.swept = now
	for name, src := range h.sources {
		if len(src.subs) == 0 && now.Sub(src.seen) > Window {
			delete(h.sources, name)
		}
	}
}

// Sources is the number of sources the hub holds.
func (h *Hub) Sources() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.sources)
}

func key(s *pb.Series) string {
	var b strings.Builder
	b.WriteString(s.Metric)
	for _, l := range s.Labels {
		b.WriteByte(' ')
		b.WriteString(l.Name)
		b.WriteByte('=')
		b.WriteString(l.Value)
	}
	return b.String()
}

// Stored takes the batches the store just committed for a source. It never blocks: a viewer whose
// channel is full misses that point.
func (h *Hub) Stored(name string, batches []*pb.Batch) {
	now := h.now()
	received := now.UnixMilli()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sweep(now)
	src := h.source(name)
	src.seen = now
	for _, b := range batches {
		p, ok := src.reduce(b)
		if !ok {
			continue
		}
		p.Received = received
		if len(src.ring) == RingSize {
			copy(src.ring, src.ring[1:])
			src.ring = src.ring[:RingSize-1]
		}
		src.ring = append(src.ring, p)
		for ch := range src.subs {
			select {
			case ch <- p:
			default:
				h.dropped++
			}
		}
	}
}

func (src *source) reduce(b *pb.Batch) (Point, bool) {
	var p Point
	var cpuTotal, cpuIdle float64
	var haveCPU bool
	var memUsed, memTotal float64
	sums := map[string]float64{}
	haveRate := map[string]bool{}
	for _, s := range b.Series {
		if len(s.TimestampsMs) == 0 {
			continue
		}
		t, v := s.TimestampsMs[len(s.TimestampsMs)-1], s.Values[len(s.Values)-1]
		p.T = max(p.T, t)
		if !rateCounters[s.Metric] {
			switch s.Metric {
			case "host.mem.used_bytes":
				memUsed = v
			case "host.mem.total_bytes":
				memTotal = v
			case "host.load.1":
				p.Load1 = ptr(v)
			}
			continue
		}
		k := key(s)
		prev, seen := src.last[k]
		src.last[k] = sample{t, v}
		delta, dt := v-prev.v, float64(t-prev.t)/1000
		counterOK := seen && dt > 0 && delta >= 0
		switch s.Metric {
		case "host.cpu.seconds":
			if counterOK {
				haveCPU = true
				cpuTotal += delta
				if mode := labelValue(s, "mode"); mode == "idle" || mode == "iowait" {
					cpuIdle += delta
				}
			}
		case "host.net.rx_bytes", "host.net.tx_bytes", "host.disk.read_bytes", "host.disk.written_bytes":
			if counterOK {
				sums[s.Metric] += delta / dt
				haveRate[s.Metric] = true
			}
		}
	}
	if p.T == 0 {
		return p, false
	}
	for k, prev := range src.last {
		if p.T-prev.t > staleAfter.Milliseconds() {
			delete(src.last, k)
		}
	}
	if haveCPU && cpuTotal > 0 {
		p.CPU = ptr(100 * (cpuTotal - cpuIdle) / cpuTotal)
	}
	if memTotal > 0 {
		p.Mem = ptr(100 * memUsed / memTotal)
	}
	rate := func(m string) *float64 {
		if haveRate[m] {
			return ptr(sums[m])
		}
		return nil
	}
	p.Rx, p.Tx = rate("host.net.rx_bytes"), rate("host.net.tx_bytes")
	p.Read, p.Write = rate("host.disk.read_bytes"), rate("host.disk.written_bytes")
	return p, true
}

func labelValue(s *pb.Series, name string) string {
	for _, l := range s.Labels {
		if l.Name == name {
			return l.Value
		}
	}
	return ""
}

func ptr(v float64) *float64 { return &v }

// Subscribe returns what the hub holds for a source and a channel of the points after it. cancel must be
// called when the viewer leaves.
func (h *Hub) Subscribe(name string) (backlog []Point, points <-chan Point, cancel func()) {
	ch := make(chan Point, 64)
	h.mu.Lock()
	defer h.mu.Unlock()
	src := h.source(name)
	src.seen = h.now()
	backlog = append([]Point(nil), src.ring...)
	src.subs[ch] = struct{}{}
	return backlog, ch, func() {
		h.mu.Lock()
		delete(src.subs, ch)
		src.seen = h.now() // kept for Window after its last viewer leaves, like after its last batch
		h.mu.Unlock()
	}
}

// source returns the named source, made if it is new. Called with h.mu held.
func (h *Hub) source(name string) *source {
	if h.sources == nil {
		h.sources = map[string]*source{}
	}
	src := h.sources[name]
	if src == nil {
		src = &source{last: map[string]sample{}, subs: map[chan Point]struct{}{}}
		h.sources[name] = src
	}
	return src
}

// Viewers is the number of open subscriptions across sources.
func (h *Hub) Viewers() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, s := range h.sources {
		n += len(s.subs)
	}
	return n
}
