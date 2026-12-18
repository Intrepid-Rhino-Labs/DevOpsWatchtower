package api

import (
	"context"
	"runtime"
	"sync/atomic"
	"time"
)

// IngestGate caps how many agent pushes the collector reads and stores at once, across every
// organization. Pushes are decoded before they wait for the store, so without a cap every agent replaying
// after an outage held its decoded push in memory at the same time.
type IngestGate struct {
	slots    chan struct{}
	inFlight atomic.Int64
	refused  atomic.Uint64
	// Wait is how long a push waits for a slot before it is answered 503; zero is IngestWait.
	Wait time.Duration
}

// IngestWait is how long a push waits for a slot by default. Agents back off and retry on a 503.
const IngestWait = 2 * time.Second

// NewIngestGate lets n pushes in at once; n below 1 is DefaultIngestSlots.
func NewIngestGate(n int) *IngestGate {
	if n < 1 {
		n = DefaultIngestSlots()
	}
	return &IngestGate{slots: make(chan struct{}, n)}
}

// DefaultIngestSlots is two pushes a CPU, at least four: storing takes one lock, so more at once only
// holds more decoded pushes in memory.
func DefaultIngestSlots() int { return max(4, 2*runtime.GOMAXPROCS(0)) }

// enter takes a slot, waiting up to Wait, and says whether it got one. leave gives it back.
func (g *IngestGate) enter(ctx context.Context) bool {
	wait := g.Wait
	if wait == 0 {
		wait = IngestWait
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case g.slots <- struct{}{}:
		g.inFlight.Add(1)
		return true
	case <-t.C:
	case <-ctx.Done():
	}
	g.refused.Add(1)
	return false
}

func (g *IngestGate) leave() {
	g.inFlight.Add(-1)
	<-g.slots
}

// InFlight is how many pushes hold a slot now; Refused how many were turned away since start.
func (g *IngestGate) InFlight() int64 { return g.inFlight.Load() }
func (g *IngestGate) Refused() uint64 { return g.refused.Load() }
