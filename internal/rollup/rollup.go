// Package rollup turns raw samples into minute and hour aggregates, each tier its own TSDB with its own
// retention.
//
// For every series and bucket a tier stores min, max, sum, count and last, as series with an `agg` label.
// Counters (marked by store.KindLabel) also get `increase`: the sum of rises inside the bucket and from
// the bucket before, where a fall counts as a restart from zero, so rates survive resets.
package rollup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb"
	"github.com/prometheus/prometheus/util/compression"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
)

// AggLabel names the aggregate a tier series holds.
const AggLabel = "agg"

// doneMetric records, in each tier, the end of the last bucket rolled up.
const doneMetric = "watchtower.rollup.done"

var aggs = []string{"min", "max", "sum", "count", "last"}

// Retention per tier and how long a minute stays open for late pushes.
const (
	MinuteRetention = 90 * 24 * time.Hour
	HourRetention   = 2 * 365 * 24 * time.Hour
	DefaultDelay    = 5 * time.Minute
	// HourBlock is the hour tier's first block length. A TSDB holds in memory every series written in its
	// last block and a half, so this bounds how many ended series the hour tier keeps: a fleet whose
	// containers and short-lived sources churn kept a day and a half of them at 24 hours, over 400,000
	// series. Longer would mean fewer, larger chunks on disk; 6 hours keeps six samples a chunk.
	HourBlock = 6 * time.Hour
)

// Tier is one rollup level.
type Tier struct {
	Name      string
	Step      time.Duration
	Retention time.Duration
	db        *tsdb.DB
	done      int64
}

// OpenTier opens a tier's TSDB. Blocks start at minBlock and are compacted up to maxBlock, so a tier
// holding years has a few dozen blocks rather than thousands.
func OpenTier(dir, name string, step, retention, minBlock, maxBlock time.Duration, logger *slog.Logger) (*Tier, error) {
	o := tsdb.DefaultOptions()
	o.RetentionDuration = retention.Milliseconds()
	o.MinBlockDuration = minBlock.Milliseconds()
	o.MaxBlockDuration = maxBlock.Milliseconds()
	o.WALCompression = compression.Snappy
	if logger == nil {
		logger = slog.Default()
	}
	db, err := tsdb.Open(dir, logger, nil, o, nil)
	if err != nil {
		return nil, fmt.Errorf("open %s tier: %w", name, err)
	}
	t := &Tier{Name: name, Step: step, Retention: retention, db: db}
	series, err := store.QueryDB(context.Background(), db, math.MinInt64, math.MaxInt64,
		labels.MustNewMatcher(labels.MatchEqual, store.NameLabel, doneMetric))
	if err != nil {
		db.Close()
		return nil, err
	}
	for _, s := range series {
		if n := len(s.Points); n > 0 {
			t.done = int64(s.Points[n-1].V)
		}
	}
	return t, nil
}

func (t *Tier) Close() error { return t.db.Close() }

// HeadSeries is the number of the tier's series in memory.
func (t *Tier) HeadSeries() uint64 { return t.db.Head().NumSeries() }

// Compact runs the tier's compaction and retention now.
func (t *Tier) Compact(ctx context.Context) error { return t.db.Compact(ctx) }

// Interval is the tier's step.
func (t *Tier) Interval() time.Duration { return t.Step }

// Done is the end, in unix ms, of the last bucket this tier has rolled up.
func (t *Tier) Done() int64 { return t.done }

// Query reads the home organization's rollups; Org gives another's.
func (t *Tier) Query(ctx context.Context, mint, maxt int64, matchers ...*labels.Matcher) ([]store.Series, error) {
	return store.QueryDB(ctx, t.db, mint, maxt, store.WithOrg("", matchers)...)
}

// Reader is one organization's part of a tier.
type Reader interface {
	Query(ctx context.Context, mint, maxt int64, matchers ...*labels.Matcher) ([]store.Series, error)
	Interval() time.Duration
	Done() int64
	Blocks() (int, int64)
}

type orgTier struct {
	*Tier
	org string
}

func (o orgTier) Query(ctx context.Context, mint, maxt int64, matchers ...*labels.Matcher) ([]store.Series, error) {
	return store.QueryDB(ctx, o.db, mint, maxt, store.WithOrg(o.org, matchers)...)
}

// DeleteOrg removes every series of an organization other than the home one.
func (t *Tier) DeleteOrg(ctx context.Context, org string) error {
	if org == "" {
		return errors.New("the home organization cannot be deleted")
	}
	return t.db.Delete(ctx, math.MinInt64, math.MaxInt64, labels.MustNewMatcher(labels.MatchEqual, store.OrgLabel, org))
}

// Org is one organization's part of the tier, by its org label value.
func (t *Tier) Org(org string) Reader {
	if org == "" {
		return t
	}
	return orgTier{t, org}
}

// Blocks is how many persisted blocks the tier has, and the oldest sample it still holds.
func (t *Tier) Blocks() (int, int64) {
	bs := t.db.Blocks()
	if len(bs) == 0 {
		return 0, t.db.Head().MinTime()
	}
	return len(bs), bs[0].Meta().MinTime
}

type bucket struct {
	min, max, sum, count, last float64
	inc                        float64
}

func newBucket() *bucket { return &bucket{min: math.Inf(1), max: math.Inf(-1)} }

func (b *bucket) add(v float64) {
	b.min, b.max = math.Min(b.min, v), math.Max(b.max, v)
	b.sum += v
	b.count++
	b.last = v
}

// write appends one series' buckets to the tier. Labels get the aggregate's name added.
func (t *Tier) write(app storage.Appender, base labels.Labels, counter bool, starts []int64, buckets []*bucket) error {
	names := aggs
	if counter {
		names = append(append([]string{}, aggs...), "increase")
	}
	for _, name := range names {
		lb := labels.NewBuilder(base)
		lb.Set(AggLabel, name)
		lset := lb.Labels()
		var ref storage.SeriesRef
		for i, b := range buckets {
			v := map[string]float64{"min": b.min, "max": b.max, "sum": b.sum, "count": b.count, "last": b.last, "increase": b.inc}[name]
			r, err := app.Append(ref, lset, starts[i], v)
			if err != nil {
				if errors.Is(err, storage.ErrOutOfOrderSample) || errors.Is(err, storage.ErrOutOfBounds) || errors.Is(err, storage.ErrDuplicateSampleForTimestamp) {
					continue
				}
				return err
			}
			ref = r
		}
	}
	return nil
}

func (t *Tier) markDone(app storage.Appender, end int64) error {
	_, err := app.Append(0, labels.FromStrings(store.NameLabel, doneMetric, "tier", t.Name), end, float64(end))
	if err != nil && !errors.Is(err, storage.ErrDuplicateSampleForTimestamp) && !errors.Is(err, storage.ErrOutOfOrderSample) {
		return err
	}
	t.done = end
	return nil
}

// Roller fills the minute tier from raw samples and the hour tier from the minute tier.
type Roller struct {
	Raw          *store.Store
	Minute, Hour *Tier
	// Delay is how long a minute stays open after it ends, for pushes that arrive late. Samples older than
	// that when they arrive reach the raw tier only.
	Delay time.Duration
	// Since, when set, is where a tier with nothing rolled up starts; otherwise the raw tier's 72 hours.
	Since  time.Time
	Now    func() time.Time
	Logger *slog.Logger
}

// Chunk is how much one scan of the source covers, which bounds the memory a catch-up run needs.
const chunk = time.Hour

func allSeries() *labels.Matcher {
	return labels.MustNewMatcher(labels.MatchRegexp, store.NameLabel, ".+")
}

// Run rolls up every closed bucket not yet done. On a tier's first run it starts at the source's
// retention, so a collector that has been running fills its tiers once.
func (r *Roller) Run(ctx context.Context) error {
	now := r.Now()
	minuteEnd := now.Add(-r.Delay).Truncate(r.Minute.Step).UnixMilli()
	if r.Minute.done == 0 {
		r.Minute.done = time.UnixMilli(minuteEnd).Add(-72 * time.Hour).Truncate(chunk).UnixMilli()
		if !r.Since.IsZero() {
			r.Minute.done = r.Since.Truncate(chunk).UnixMilli()
		}
	}
	for r.Minute.done < minuteEnd {
		end := min(r.Minute.done+chunk.Milliseconds(), minuteEnd)
		if err := r.rollRaw(ctx, r.Minute.done, end); err != nil {
			return err
		}
	}
	hourEnd := time.UnixMilli(r.Minute.done).Truncate(r.Hour.Step).UnixMilli()
	if r.Hour.done == 0 {
		r.Hour.done = time.UnixMilli(hourEnd).Add(-r.Minute.Retention).Truncate(r.Hour.Step).UnixMilli()
		if !r.Since.IsZero() {
			r.Hour.done = r.Since.Truncate(r.Hour.Step).UnixMilli()
		}
	}
	for r.Hour.done < hourEnd {
		end := min(r.Hour.done+24*time.Hour.Milliseconds(), hourEnd)
		if err := r.rollMinutes(ctx, r.Hour.done, end); err != nil {
			return err
		}
	}
	return nil
}

func isCounter(l labels.Labels) bool { return l.Get(store.KindLabel) == "counter" }

// rollRaw makes minute buckets for [from, to) from raw samples.
func (r *Roller) rollRaw(ctx context.Context, from, to int64) error {
	step := r.Minute.Step.Milliseconds()
	app := r.Minute.db.Appender(ctx)
	// A counter's first bucket needs the sample before it to know its increase.
	err := r.Raw.ScanAll(ctx, from-5*step, to-1, func(l labels.Labels, pts []store.Point) error {
		if l.Get(store.NameLabel) == store.SeqMetric {
			return nil
		}
		counter := isCounter(l)
		var starts []int64
		var buckets []*bucket
		prev, havePrev := 0.0, false
		for _, p := range pts {
			if p.T >= from {
				start := p.T - (p.T-from)%step
				if len(starts) == 0 || starts[len(starts)-1] != start {
					starts = append(starts, start)
					buckets = append(buckets, newBucket())
				}
				b := buckets[len(buckets)-1]
				b.add(p.V)
				if counter && havePrev {
					if p.V >= prev {
						b.inc += p.V - prev
					} else {
						b.inc += p.V
					}
				}
			}
			prev, havePrev = p.V, true
		}
		if len(buckets) == 0 {
			return nil
		}
		return r.Minute.write(app, l, counter, starts, buckets)
	}, allSeries())
	if err == nil {
		err = r.Minute.markDone(app, to)
	}
	if err != nil {
		return errors.Join(err, app.Rollback())
	}
	return app.Commit()
}

// rollMinutes makes hour buckets for [from, to) from the minute tier.
func (r *Roller) rollMinutes(ctx context.Context, from, to int64) error {
	step := r.Hour.Step.Milliseconds()
	type acc struct {
		base    labels.Labels
		counter bool
		buckets map[int64]*bucket
	}
	all := map[string]*acc{}
	err := store.ScanDB(ctx, r.Minute.db, from, to-1, func(l labels.Labels, pts []store.Point) error {
		name := l.Get(AggLabel)
		if name == "" {
			return nil
		}
		base := labels.NewBuilder(l).Del(AggLabel).Labels()
		key := base.String()
		a := all[key]
		if a == nil {
			a = &acc{base: base, counter: isCounter(base), buckets: map[int64]*bucket{}}
			all[key] = a
		}
		for _, p := range pts {
			start := p.T - (p.T-from)%step
			b := a.buckets[start]
			if b == nil {
				b = newBucket()
				b.last = math.NaN()
				a.buckets[start] = b
			}
			switch name {
			case "min":
				b.min = math.Min(b.min, p.V)
			case "max":
				b.max = math.Max(b.max, p.V)
			case "sum":
				b.sum += p.V
			case "count":
				b.count += p.V
			case "last":
				b.last = p.V // points come in time order, so the last one wins
			case "increase":
				b.inc += p.V
			}
		}
		return nil
	}, allSeries())
	if err != nil {
		return err
	}
	app := r.Hour.db.Appender(ctx)
	for _, a := range all {
		starts := make([]int64, 0, len(a.buckets))
		for s := range a.buckets {
			starts = append(starts, s)
		}
		slices.Sort(starts)
		buckets := make([]*bucket, len(starts))
		for i, s := range starts {
			buckets[i] = a.buckets[s]
		}
		if err := r.Hour.write(app, a.base, a.counter, starts, buckets); err != nil {
			return errors.Join(err, app.Rollback())
		}
	}
	if err := r.Hour.markDone(app, to); err != nil {
		return errors.Join(err, app.Rollback())
	}
	return app.Commit()
}

// Loop runs Run every interval until ctx ends, logging failures.
func (r *Roller) Loop(ctx context.Context, interval time.Duration) {
	for {
		if err := r.Run(ctx); err != nil && ctx.Err() == nil {
			r.Logger.Error("rollup", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}
