// Package agent ties collection, the disk buffer and the push client together.
package agent

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/buffer"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/collect"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/push"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

// ReplayBatches is how many buffered batches go in one push. One push a second makes replay at most 50
// times real time.
const ReplayBatches = 50

type Pusher interface {
	Push(ctx context.Context, source, stream string, batches [][]byte) (*pb.PushResponse, error)
}

// GoodbyePusher is a Pusher that can mark a push as the source's goodbye.
type GoodbyePusher interface {
	PushGoodbye(ctx context.Context, source, stream string, batches [][]byte, reason string) (*pb.PushResponse, error)
}

var (
	_ Pusher        = (*push.Client)(nil)
	_ GoodbyePusher = (*push.Client)(nil)
)

// Sender moves batches from the buffer to the collector, oldest first.
type Sender struct {
	Buffer *buffer.Buffer
	Pusher Pusher
	Source string
	// Rejected counts batches the collector refused as malformed. They are acked locally and dropped,
	// since resending cannot help.
	Rejected atomic.Uint64
	// Logger, when set, hears when the collector refuses part of a push it accepted: a whole batch (from a
	// collector before per-series checks) or single series. At most one warning per RefusedEvery.
	Logger *slog.Logger

	goodbye     atomic.Pointer[string]
	refusedMu   sync.Mutex
	refused     refusedCounts
	refusedSaid time.Time
}

// RefusedEvery is the least time between warnings about refused batches and series, so a series that is
// refused every push does not fill the log.
const RefusedEvery = 10 * time.Minute

type refusedCounts struct{ batches, series uint64 }

// noteRefused adds what the collector refused from one push, and warns with the totals since the last
// warning when RefusedEvery has passed since it.
func (s *Sender) noteRefused(resp *pb.PushResponse, now time.Time) {
	if s.Logger == nil || (resp.InvalidBatches == 0 && resp.RefusedSeries == 0) {
		return
	}
	s.refusedMu.Lock()
	defer s.refusedMu.Unlock()
	s.refused.batches += uint64(resp.InvalidBatches)
	s.refused.series += uint64(resp.RefusedSeries)
	if !s.refusedSaid.IsZero() && now.Sub(s.refusedSaid) < RefusedEvery {
		return
	}
	s.Logger.Warn("collector refused part of what was sent; run watchtower-agent --print to see the series",
		"invalid_batches", s.refused.batches, "refused_series", s.refused.series)
	s.refused, s.refusedSaid = refusedCounts{}, now
}

func (s *Sender) push(ctx context.Context, batches [][]byte) (*pb.PushResponse, error) {
	if reason := s.GoodbyeReason(); reason != "" {
		if g, ok := s.Pusher.(GoodbyePusher); ok {
			return g.PushGoodbye(ctx, s.Source, s.Buffer.Stream(), batches, reason)
		}
	}
	return s.Pusher.Push(ctx, s.Source, s.Buffer.Stream(), batches)
}

// GoodbyeReason is the reason this sender said goodbye for, or empty.
func (s *Sender) GoodbyeReason() string {
	if r := s.goodbye.Load(); r != nil {
		return *r
	}
	return ""
}

// Goodbye tells the collector the source is stopping on purpose, so it retires the source instead of
// alarming on its silence. Every push after it carries the goodbye too, so an agent that keeps reporting
// after a spot interruption notice stays retired.
func (s *Sender) Goodbye(ctx context.Context, reason string) error {
	s.goodbye.Store(&reason)
	_, err := s.push(ctx, nil)
	return err
}

// GoodbyeFirst says goodbye for the first of reasons the collector accepts, and keeps that one for the
// pushes after it. A collector older than a reason refuses it as malformed; trying each with no batches
// first means no buffered batch is sent with a reason that would get it refused.
func (s *Sender) GoodbyeFirst(ctx context.Context, reasons ...string) (string, error) {
	var errs []error
	for _, reason := range reasons {
		g, ok := s.Pusher.(GoodbyePusher)
		if !ok {
			return "", errors.New("this pusher cannot say goodbye")
		}
		_, err := g.PushGoodbye(ctx, s.Source, s.Buffer.Stream(), nil, reason)
		if err == nil {
			s.goodbye.Store(&reason)
			return reason, nil
		}
		errs = append(errs, err)
		if !errors.Is(err, push.ErrRejected) {
			break // the collector is unreachable; another reason would fare no better
		}
	}
	return "", errors.Join(errs...)
}

// Hello takes back a goodbye: the pushes after it bring the source back at the collector.
func (s *Sender) Hello() { s.goodbye.Store(nil) }

// SendOnce pushes up to ReplayBatches pending batches. It reports how many it sent and whether more wait.
func (s *Sender) SendOnce(ctx context.Context) (int, bool, error) {
	recs, err := s.Buffer.Pending(ReplayBatches + 1)
	if err != nil || len(recs) == 0 {
		return 0, false, err
	}
	more := len(recs) > ReplayBatches
	recs = recs[:min(len(recs), ReplayBatches)]
	batches := make([][]byte, len(recs))
	for i, r := range recs {
		batches[i] = r.Data
	}
	last := recs[len(recs)-1].Seq
	resp, err := s.push(ctx, batches)
	if errors.Is(err, push.ErrRejected) {
		s.Rejected.Add(uint64(len(recs)))
		return len(recs), more, errors.Join(err, s.Buffer.Ack(last))
	}
	if err != nil {
		return 0, true, err
	}
	if resp.Stream != s.Buffer.Stream() {
		return 0, true, errors.New("collector answered for another stream")
	}
	s.noteRefused(resp, time.Now())
	return len(recs), more, s.Buffer.Ack(resp.AckedSeq)
}

// MaxBackoff is the longest wait between failed pushes, so an agent finds a restarted collector within
// about 10 seconds.
const MaxBackoff = 10 * time.Second

// Backoff doubles from Min to Max, each wait drawn between half and all of the current step.
type Backoff struct {
	Min, Max time.Duration
	step     time.Duration
}

func (b *Backoff) Next() time.Duration {
	if b.step == 0 {
		b.step = b.Min
	} else {
		b.step = min(2*b.step, b.Max)
	}
	return b.step/2 + rand.N(b.step/2+1)
}

func (b *Backoff) Reset() { b.step = 0 }

// Agent collects every Interval into the buffer, and sends from it.
type Agent struct {
	Host     *collect.Host
	Buffer   *buffer.Buffer
	Sender   *Sender
	Interval time.Duration
	// Containers, when set, adds Docker containers' state and cgroup counters.
	Containers *collect.Containers
	// Name, when set, reports the server's name from a file.
	Name *NameFile
	// SlowEvery is how many intervals pass between the slow groups (filesystems, processes).
	SlowEvery int
	// Spot, when set, watches for an EC2 spot interruption notice and says goodbye when one comes.
	Spot *Spot
	// Task, when set, makes this an agent inside an ECS task: it reads the task's use from the task
	// metadata endpoint instead of a host's /proc and /sys.
	Task   *collect.TaskStats
	Logger *slog.Logger
	// BatteryInterval, when set, is the time between collections while the machine runs on battery, as
	// its host.battery.on_battery sample says.
	BatteryInterval time.Duration
	onBattery       atomic.Bool
	// MaxRSS, when set, stops the agent once its resident size passes it, for its service manager to start
	// afresh: launchd, unlike systemd, has no memory cap of its own.
	MaxRSS     float64
	overMemory atomic.Bool
	// appendBatch writes one batch to the buffer: Buffer.Append, unless a test slows it down.
	appendBatch func(build func(seq uint64) ([]byte, error)) (uint64, error)
}

// writeQueue is how many collected batches may wait for the buffer: a minute at the default interval.
// Past that, collection waits for room rather than holding more in memory.
const writeQueue = 600

// ErrOverMemory is Run's error when the agent stopped for passing MaxRSS.
var ErrOverMemory = errors.New("the agent's resident size passed its limit")

// interval is the time between collections now.
func (a *Agent) interval() time.Duration {
	if a.BatteryInterval > 0 && a.onBattery.Load() {
		return a.BatteryInterval
	}
	return a.Interval
}

// Sleep runs before the machine sleeps: it sends what is buffered and says goodbye for sleep, or for
// shutdown to a collector too old to know sleep, so a closed lid raises no alarm. It takes at most 5 s
// of the 30 macOS allows.
func (a *Agent) Sleep(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, _, err := a.Sender.SendOnce(ctx); err != nil {
		a.Logger.Warn("send before sleep", "err", err)
	}
	reason, err := a.Sender.GoodbyeFirst(ctx, wire.GoodbyeSleep, wire.GoodbyeShutdown)
	if err != nil {
		a.Logger.Warn("goodbye before sleep", "err", err)
		return
	}
	a.Logger.Info("going to sleep", "goodbye", reason)
}

// Wake runs when the machine wakes: the next push brings the source back.
func (a *Agent) Wake() {
	a.Sender.Hello()
	a.Logger.Info("awake")
}

func (a *Agent) nameSamples(at time.Time) []collect.Sample {
	if a.Name == nil {
		return nil
	}
	return a.Name.Samples(at)
}

// Batch collects once and encodes the result as a batch with the given seq.
func (a *Agent) Batch(tick int, at time.Time) func(seq uint64) ([]byte, error) {
	if a.Task != nil {
		return a.taskBatch(at)
	}
	samples, err := a.Host.Fast()
	if err != nil {
		a.Logger.Warn("collect", "err", err)
	}
	if a.BatteryInterval > 0 {
		on := false
		for _, s := range samples {
			if s.Metric == "host.battery.on_battery" {
				on = s.Value == 1
			}
		}
		a.onBattery.Store(on)
	}
	if tick%a.SlowEvery == 0 {
		slow, err := a.Host.Slow()
		if err != nil {
			a.Logger.Warn("collect", "err", err)
		}
		samples = append(samples, slow...)
	}
	if a.Containers != nil {
		if tick%a.SlowEvery == 0 {
			cs, err := a.Containers.Slow()
			if err != nil {
				a.Logger.Warn("docker", "err", err)
			}
			samples = append(samples, cs...)
		}
		cf, err := a.Containers.Fast()
		if err != nil {
			a.Logger.Warn("containers", "err", err)
		}
		samples = append(samples, cf...)
	}
	if tick%(600*a.SlowEvery) == 0 {
		samples = append(samples, a.Host.Inventory()...)
	}
	samples = append(samples, a.nameSamples(at)...)
	self := a.Host.Self()
	for _, s := range self {
		if s.Metric == "watchtower.agent.rss_bytes" && a.MaxRSS > 0 && s.Value > a.MaxRSS {
			a.overMemory.Store(true)
		}
	}
	samples = append(samples, self...)
	st := a.Buffer.Snapshot()
	samples = append(samples,
		collect.Sample{Metric: "watchtower.agent.dropped_batches", Kind: collect.Counter, Value: float64(st.Dropped)},
		collect.Sample{Metric: "watchtower.agent.rejected_batches", Kind: collect.Counter, Value: float64(a.Sender.Rejected.Load())},
		collect.Sample{Metric: "watchtower.agent.buffer_bytes", Kind: collect.Gauge, Value: float64(st.Bytes)},
		collect.Sample{Metric: "watchtower.agent.pending_batches", Kind: collect.Gauge, Value: float64(st.Pending)},
	)
	series := ToSeries(samples, at)
	return func(seq uint64) ([]byte, error) {
		return wire.MarshalBatch(&pb.Batch{Seq: seq, Series: series})
	}
}

// taskBatch reads the task's use once, with the agent's own footprint and buffer.
func (a *Agent) taskBatch(at time.Time) func(seq uint64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	samples, err := a.Task.Collect(ctx)
	if err != nil {
		a.Logger.Warn("task metadata", "err", err)
	}
	samples = append(samples, a.Host.Self()...)
	st := a.Buffer.Snapshot()
	samples = append(samples,
		collect.Sample{Metric: "watchtower.agent.dropped_batches", Kind: collect.Counter, Value: float64(st.Dropped)},
		collect.Sample{Metric: "watchtower.agent.rejected_batches", Kind: collect.Counter, Value: float64(a.Sender.Rejected.Load())},
		collect.Sample{Metric: "watchtower.agent.buffer_bytes", Kind: collect.Gauge, Value: float64(st.Bytes)},
	)
	series := ToSeries(samples, at)
	return func(seq uint64) ([]byte, error) {
		return wire.MarshalBatch(&pb.Batch{Seq: seq, Series: series})
	}
}

// ToSeries turns samples taken at one time into wire series.
func ToSeries(samples []collect.Sample, at time.Time) []*pb.Series {
	ts := at.UnixMilli()
	out := make([]*pb.Series, len(samples))
	for i, s := range samples {
		labels := make([]*pb.Label, len(s.Labels))
		for j, l := range s.Labels {
			// A value past the collector's limit would cost the series; shortened, it still says what it is.
			labels[j] = &pb.Label{Name: l.Name, Value: wire.ShortenLabel(l.Value)}
		}
		kind := pb.Kind_KIND_GAUGE
		if s.Kind == collect.Counter {
			kind = pb.Kind_KIND_COUNTER
		}
		out[i] = &pb.Series{Metric: s.Metric, Labels: labels, Kind: kind, TimestampsMs: []int64{ts}, Values: []float64{s.Value}}
	}
	return out
}

// Run collects and sends until ctx ends, then makes one last attempt to send what is buffered.
func (a *Agent) Run(ctx context.Context) error {
	ctx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	var stopErr error
	kick := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.sendLoop(ctx, kick)
	}()

	if a.Spot != nil {
		go a.Spot.Watch(ctx, func() {
			a.Logger.Warn("spot interruption notice; saying goodbye and reporting until stopped")
			say, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if err := a.Sender.Goodbye(say, wire.GoodbyeSpot); err != nil {
				a.Logger.Warn("goodbye", "err", err)
			}
		})
	}

	// Collection keeps its pace whatever the disk does: each tick's batch goes to a writer, which appends and
	// syncs it to the buffer. A sync slower than an interval delays the batches behind it, not the samples:
	// with collection and the sync in one loop, a slow disk made the ticker drop ticks, and those samples were
	// never taken.
	appendBatch := a.appendBatch
	if appendBatch == nil {
		appendBatch = a.Buffer.Append
	}
	queue := make(chan func(uint64) ([]byte, error), writeQueue)
	written := make(chan struct{})
	go func() {
		defer close(written)
		for build := range queue {
			if _, err := appendBatch(build); err != nil {
				a.Logger.Error("buffer", "err", err)
			}
			select {
			case kick <- struct{}{}:
			default:
			}
		}
	}()

	every := a.Interval
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	tick := 0
	for {
		queue <- a.Batch(tick, time.Now())
		tick++
		if a.overMemory.Load() && stopErr == nil {
			a.Logger.Error("stopping: resident size past the limit, for the service manager to restart", "max_rss_bytes", a.MaxRSS)
			stopErr = ErrOverMemory
			cancelRun()
		}
		if want := a.interval(); want != every {
			every = want
			ticker.Reset(every)
			a.Logger.Info("collecting at a new interval", "every", every, "on_battery", a.onBattery.Load())
		}
		select {
		case <-ctx.Done():
			// Every collected batch is in the buffer before the last send.
			close(queue)
			<-written
			<-done
			final, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, _, err := a.Sender.SendOnce(final); err != nil {
				a.Logger.Warn("final send", "err", err)
			}
			if stopErr != nil {
				// Restarted in seconds: no goodbye, so the fleet never shows it stopped.
				return stopErr
			}
			// A spot interruption's goodbye keeps its reason through the stop it warned of.
			reason := a.Sender.GoodbyeReason()
			if reason == "" {
				reason = wire.GoodbyeShutdown
			}
			bye, cancelBye := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancelBye()
			if err := a.Sender.Goodbye(bye, reason); err != nil {
				a.Logger.Warn("goodbye", "err", err)
			}
			st := a.Buffer.Stats()
			a.Logger.Info("stopped", "last_seq", st.NextSeq-1, "acked", st.Acked, "pending", st.Pending, "dropped", st.Dropped)
			return nil
		case <-ticker.C:
		}
	}
}

func (a *Agent) sendLoop(ctx context.Context, kick <-chan struct{}) {
	backoff := Backoff{Min: time.Second, Max: MaxBackoff}
	for {
		_, more, err := a.Sender.SendOnce(ctx)
		wait := time.Duration(0)
		switch {
		case err != nil && !errors.Is(err, push.ErrRejected):
			wait = backoff.Next()
			a.Logger.Warn("send", "err", err, "retry_in", wait.Round(time.Millisecond))
		case more:
			backoff.Reset()
			wait = time.Second
		default:
			backoff.Reset()
		}
		if wait == 0 {
			select {
			case <-ctx.Done():
				return
			case <-kick:
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
