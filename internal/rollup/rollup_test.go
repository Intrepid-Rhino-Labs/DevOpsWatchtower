package rollup

import (
	"context"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

type rig struct {
	dir          string
	raw          *store.Store
	minute, hour *Tier
	roller       *Roller
	clock        *clock
	seq          uint64
}

func newRig(t *testing.T, start time.Time) *rig {
	t.Helper()
	dir := t.TempDir()
	c := &clock{start}
	so := store.DefaultOptions()
	so.Logger, so.Now = quiet, c.now
	raw, err := store.Open(filepath.Join(dir, "raw"), so)
	if err != nil {
		t.Fatal(err)
	}
	minute, err := OpenTier(filepath.Join(dir, "minute"), "minute", time.Minute, 90*24*time.Hour, 2*time.Hour, 24*time.Hour, quiet)
	if err != nil {
		t.Fatal(err)
	}
	hour, err := OpenTier(filepath.Join(dir, "hour"), "hour", time.Hour, 2*365*24*time.Hour, HourBlock, 31*24*time.Hour, quiet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close(); minute.Close(); hour.Close() })
	return &rig{dir: dir, raw: raw, minute: minute, hour: hour, clock: c,
		roller: &Roller{Raw: raw, Minute: minute, Hour: hour, Delay: 5 * time.Minute, Now: c.now, Logger: quiet}}
}

type tick struct {
	at   time.Time
	g, c float64
}

// push stores ticks of a gauge "g" and a counter "c" for source "h", with the clock at the last tick.
func (r *rig) push(t *testing.T, ticks ...tick) {
	t.Helper()
	req := &pb.PushRequest{Source: "h", Stream: "s"}
	for _, k := range ticks {
		r.seq++
		ts := k.at.UnixMilli()
		req.Batches = append(req.Batches, &pb.Batch{Seq: r.seq, Series: []*pb.Series{
			{Metric: "g", TimestampsMs: []int64{ts}, Values: []float64{k.g}},
			{Metric: "c", Kind: pb.Kind_KIND_COUNTER, TimestampsMs: []int64{ts}, Values: []float64{k.c}},
		}})
	}
	r.clock.t = ticks[len(ticks)-1].at
	resp, err := r.raw.Ingest(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.SamplesRejected > 0 {
		t.Fatalf("%d samples refused", resp.SamplesRejected)
	}
}

func agg(t *testing.T, tier *Tier, metric, name string, from, to time.Time) []store.Point {
	t.Helper()
	series, err := tier.Query(context.Background(), from.UnixMilli(), to.UnixMilli()-1,
		labels.MustNewMatcher(labels.MatchEqual, store.NameLabel, metric), labels.MustNewMatcher(labels.MatchEqual, AggLabel, name))
	if err != nil {
		t.Fatal(err)
	}
	if len(series) != 1 {
		t.Fatalf("%s %s: %d series", metric, name, len(series))
	}
	return series[0].Points
}

func TestMinuteAndHourAggregates(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r := newRig(t, start)
	// 3 hours at 10 s. The gauge climbs 0, 1, 2... The counter rises by 5 a tick and restarts from 0 at
	// 01:00:00.
	c := 0.0
	for i := range 3 * 360 {
		at := start.Add(time.Duration(i) * 10 * time.Second)
		if at.Equal(start.Add(time.Hour)) {
			c = 0
		} else if i > 0 {
			c += 5
		}
		r.push(t, tick{at, float64(i), c})
	}
	r.clock.t = start.Add(3*time.Hour + 6*time.Minute)
	if err := r.roller.Run(context.Background()); err != nil {
		t.Fatal(err)
	}

	m0, m1 := start, start.Add(time.Minute)
	if got := agg(t, r.minute, "g", "count", m0, m1); len(got) != 1 || got[0].V != 6 {
		t.Fatalf("first minute count = %v", got)
	}
	for name, want := range map[string]float64{"min": 0, "max": 5, "sum": 15, "last": 5} {
		if got := agg(t, r.minute, "g", name, m0, m1); got[0].V != want || got[0].T != m0.UnixMilli() {
			t.Errorf("first minute %s = %v, want %v", name, got, want)
		}
	}
	if got := agg(t, r.minute, "c", "increase", m0, m1); got[0].V != 25 {
		t.Errorf("first minute increase = %v, want 25 (five rises of 5)", got[0].V)
	}
	// The minute after the restart: a fall to 0, then 5 rises of 5, so the increase is 25, not negative.
	reset := start.Add(time.Hour)
	if got := agg(t, r.minute, "c", "increase", reset, reset.Add(time.Minute)); got[0].V != 25 {
		t.Errorf("increase across the restart = %v, want 25", got[0].V)
	}
	// Minutes straddling a minute boundary still count the rise across it.
	if got := agg(t, r.minute, "c", "increase", m1, m1.Add(time.Minute)); got[0].V != 30 {
		t.Errorf("second minute increase = %v, want 30 (from the last sample of the minute before)", got[0].V)
	}
	if got := agg(t, r.minute, "g", "count", start, start.Add(3*time.Hour)); len(got) != 180 {
		t.Errorf("%d minute buckets, want 180", len(got))
	}

	h := agg(t, r.hour, "g", "sum", start, start.Add(3*time.Hour))
	if len(h) != 3 || h[0].V != float64(359*360/2) {
		t.Errorf("hour sums = %v, want 3 with the first %v", h, 359*360/2)
	}
	if got := agg(t, r.hour, "g", "count", start, start.Add(time.Hour)); got[0].V != 360 {
		t.Errorf("hour count = %v", got[0].V)
	}
	if got := agg(t, r.hour, "c", "increase", start, start.Add(time.Hour)); got[0].V != 359*5 {
		t.Errorf("hour increase = %v, want %v", got[0].V, 359*5)
	}
	if got := agg(t, r.hour, "g", "max", start.Add(2*time.Hour), start.Add(3*time.Hour)); got[0].V != 1079 {
		t.Errorf("third hour max = %v", got[0].V)
	}
	// A gauge has no increase series.
	series, _ := r.minute.Query(context.Background(), math.MinInt64, math.MaxInt64,
		labels.MustNewMatcher(labels.MatchEqual, store.NameLabel, "g"), labels.MustNewMatcher(labels.MatchEqual, AggLabel, "increase"))
	if len(series) != 0 {
		t.Error("a gauge got an increase series")
	}
}

func TestOpenMinuteWaitsForTheDelay(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r := newRig(t, start)
	for i := range 30 {
		r.push(t, tick{start.Add(time.Duration(i) * 10 * time.Second), 1, float64(i)})
	}
	r.clock.t = start.Add(5*time.Minute + 30*time.Second)
	if err := r.roller.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if done := time.UnixMilli(r.minute.Done()); !done.Equal(start) {
		t.Errorf("rolled up to %v, want only up to %v while the first minute is inside the 5 minute delay", done, start)
	}
}

func TestDoneSurvivesReopen(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	m, err := OpenTier(dir, "minute", time.Minute, time.Hour, 2*time.Hour, 2*time.Hour, quiet)
	if err != nil {
		t.Fatal(err)
	}
	app := m.db.Appender(context.Background())
	m.markDone(app, start.UnixMilli())
	app.Commit()
	m.Close()
	m, err = OpenTier(dir, "minute", time.Minute, time.Hour, 2*time.Hour, 2*time.Hour, quiet)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if m.Done() != start.UnixMilli() {
		t.Errorf("done after reopen = %v", m.Done())
	}
}

// TestTwoYearsOfRetention drives two simulated years at one sample a minute, rolling up after each day,
// and checks each tier keeps what its retention says and no more.
func TestTwoYearsOfRetention(t *testing.T) {
	if os.Getenv("WATCHTOWER_LONG") != "1" {
		t.Skip("simulates two years; set WATCHTOWER_LONG=1")
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r := newRig(t, start)
	const days = 730
	c := 0.0
	ctx := context.Background()
	for d := range days {
		for h := range 24 {
			ticks := make([]tick, 60)
			for m := range ticks {
				c++
				ticks[m] = tick{start.Add(time.Duration(d)*24*time.Hour + time.Duration(h*60+m)*time.Minute), float64(m), c}
			}
			r.push(t, ticks...)
		}
		// Five minutes after the day: its last minute has just closed and nothing of the next day is due.
		r.clock.t = start.Add(time.Duration(d+1)*24*time.Hour + 5*time.Minute)
		if err := r.roller.Run(ctx); err != nil {
			t.Fatal(err)
		}
		for _, compact := range []func(context.Context) error{r.raw.Compact, r.minute.Compact, r.hour.Compact} {
			if err := compact(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	end := start.Add(days * 24 * time.Hour)
	day := 24 * time.Hour
	oldest := func(name string, q func(context.Context, int64, int64, ...*labels.Matcher) ([]store.Series, error), extra ...*labels.Matcher) time.Time {
		ms := append([]*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, store.NameLabel, "g")}, extra...)
		series, err := q(context.Background(), math.MinInt64, math.MaxInt64, ms...)
		if err != nil || len(series) == 0 || len(series[0].Points) == 0 {
			t.Fatalf("%s: no data (%v)", name, err)
		}
		return time.UnixMilli(series[0].Points[0].T)
	}
	rawOldest := oldest("raw", r.raw.Query)
	minOldest := oldest("minute", r.minute.Query, labels.MustNewMatcher(labels.MatchEqual, AggLabel, "count"))
	hourOldest := oldest("hour", r.hour.Query, labels.MustNewMatcher(labels.MatchEqual, AggLabel, "count"))
	t.Logf("oldest kept: raw %v, minute %v, hour %v (end %v)", rawOldest, minOldest, hourOldest, end)
	rb, _ := r.minute.Blocks()
	hb, _ := r.hour.Blocks()
	t.Logf("blocks: minute %d, hour %d", rb, hb)

	// Retention drops whole blocks, so each tier keeps between its retention and its retention plus one
	// largest block.
	check := func(name string, got time.Time, retention, block time.Duration) {
		age := end.Sub(got)
		if age > retention+block || age < retention-block {
			t.Errorf("%s keeps %v of history, want %v give or take %v", name, age, retention, block)
		}
	}
	check("raw", rawOldest, 72*time.Hour, day)
	check("minute", minOldest, 90*day, 2*day)
	if age := end.Sub(hourOldest); age < 729*day {
		t.Errorf("hour tier keeps only %v, want the full 2 years", age)
	}
	// The hour tier's counter increases add up to every rise in the last year it holds.
	from := end.Add(-365 * day)
	var sum float64
	for _, p := range agg(t, r.hour, "c", "increase", from, end) {
		sum += p.V
	}
	if sum != 365*1440 {
		t.Errorf("a year of hourly increases sums to %v, want %v", sum, 365*1440)
	}
}

// Another organization's series roll up with its org label, and only its view of a tier reads them.
func TestRollupsKeepOrganizationsApart(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r := newRig(t, start)
	var batches []*pb.Batch
	for i := 0; i < 360; i++ {
		ts := start.Add(time.Duration(i) * 10 * time.Second).UnixMilli()
		batches = append(batches, &pb.Batch{Seq: uint64(i + 1), Series: []*pb.Series{{Metric: "g", TimestampsMs: []int64{ts}, Values: []float64{7}}}})
	}
	r.clock.t = start.Add(time.Hour)
	if _, err := r.raw.Org("7").Ingest(context.Background(), &pb.PushRequest{Source: "h", Stream: "s", Batches: batches}); err != nil {
		t.Fatal(err)
	}
	r.clock.t = start.Add(2 * time.Hour)
	if err := r.roller.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	g := labels.MustNewMatcher(labels.MatchEqual, store.NameLabel, "g")
	if s, _ := r.minute.Org("7").Query(context.Background(), start.UnixMilli(), start.Add(time.Hour).UnixMilli(), g); len(s) == 0 || s[0].Labels.Get(store.OrgLabel) != "7" {
		t.Errorf("org 7's minutes = %+v", s)
	}
	if s, _ := r.minute.Query(context.Background(), start.UnixMilli(), start.Add(time.Hour).UnixMilli(), g); len(s) != 0 {
		t.Errorf("the home organization reads org 7's minutes: %+v", s)
	}
}

// TestHourTierForgetsEndedSeries checks the hour tier keeps in memory only the series of its last few
// hours: a container or source that ended leaves memory once the hours after it reach a block, where
// at 24 hour blocks it stayed up to a day and a half.
func TestHourTierForgetsEndedSeries(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	hour, err := OpenTier(t.TempDir(), "hour", time.Hour, 2*365*24*time.Hour, HourBlock, 31*24*time.Hour, quiet)
	if err != nil {
		t.Fatal(err)
	}
	defer hour.Close()
	ctx := context.Background()
	write := func(name string, h int) {
		t.Helper()
		app := hour.db.Appender(ctx)
		b := newBucket()
		b.add(1)
		if err := hour.write(app, labels.FromStrings(store.NameLabel, name), false, []int64{start.Add(time.Duration(h) * time.Hour).UnixMilli()}, []*bucket{b}); err != nil {
			t.Fatal(err)
		}
		if err := app.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	for h := range 3 {
		write("container.cpu", h) // a container that ran for the first three hours
	}
	for h := range 12 {
		write("host.cpu", h)
	}
	if err := hour.Compact(ctx); err != nil {
		t.Fatal(err)
	}
	// host.cpu's five aggregates are left; the ended container's five are in a block, not in memory.
	if n := hour.HeadSeries(); n != uint64(len(aggs)) {
		t.Errorf("hour tier holds %d series in memory after 12 hours, want %d", n, len(aggs))
	}
}
