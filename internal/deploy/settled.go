package deploy

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/alarm"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/store"
)

// Store is what a deployment reads series from.
type Store interface {
	Query(ctx context.Context, mint, maxt int64, matchers ...*labels.Matcher) ([]store.Series, error)
	MetricNames(ctx context.Context, source string, mint, maxt int64) ([]string, error)
}

// Kinds of signal a baseline band is kept for.
const (
	SignalCPU     = "cpu"     // a host's busy CPU percent, from host.cpu.seconds
	SignalMemory  = "memory"  // a host's used memory percent
	SignalLatency = "latency" // a probe's duration in seconds
	SignalGauge   = "gauge"   // a pushed gauge, as it is
	SignalRate    = "rate"    // a pushed counter, per second
)

// floors are the least a band is widened by on each side, per kind of signal. Pushed metrics also get 5%
// of their middle value, since their units are unknown.
var floors = map[string]float64{SignalCPU: 5, SignalMemory: 5, SignalLatency: 0.1, SignalGauge: 1, SignalRate: 0.1}

const (
	// minBaselinePoints is the fewest samples a series needs in the baseline hour to get a band.
	minBaselinePoints = 6
	// maxBands bounds how many series one deployment watches.
	maxBands = 100
	// stale is how long a host or probe signal may go without a sample before it counts as not normal.
	stale = 2 * time.Minute
)

// Band is one in-scope series' normal range, from the hour before the deployment started.
type Band struct {
	Kind   string            `json:"kind"`
	Source string            `json:"source"`
	Metric string            `json:"metric,omitempty"`
	Labels map[string]string `json:"labels,omitempty"`
	P5     float64           `json:"p5"`
	P95    float64           `json:"p95"`
	Lo     float64           `json:"lo"`
	Hi     float64           `json:"hi"`
}

func (b Band) name() string {
	switch b.Kind {
	case SignalCPU:
		return "CPU busy % on " + b.Source
	case SignalMemory:
		return "memory used % on " + b.Source
	case SignalLatency:
		return "probe " + b.Labels["probe"] + " duration"
	}
	var ls []string
	for k, v := range b.Labels {
		ls = append(ls, k+"="+v)
	}
	slices.Sort(ls)
	name := b.Metric
	if len(ls) > 0 {
		name += "{" + strings.Join(ls, ",") + "}"
	}
	if b.Kind == SignalRate {
		name += " per second"
	}
	return name + " on " + b.Source
}

// quantile is the q-quantile of sorted values, interpolated between neighbours.
func quantile(sorted []float64, q float64) float64 {
	if len(sorted) == 0 {
		return math.NaN()
	}
	pos := q * float64(len(sorted)-1)
	i := int(pos)
	if i+1 >= len(sorted) {
		return sorted[len(sorted)-1]
	}
	return sorted[i] + (pos-float64(i))*(sorted[i+1]-sorted[i])
}

// newBand widens p5 to p95 by a quarter of its width plus the kind's floor on each side.
func newBand(kind string, pts []store.Point) (Band, bool) {
	if len(pts) < minBaselinePoints {
		return Band{}, false
	}
	vs := make([]float64, 0, len(pts))
	for _, p := range pts {
		if !math.IsNaN(p.V) && !math.IsInf(p.V, 0) {
			vs = append(vs, p.V)
		}
	}
	if len(vs) < minBaselinePoints {
		return Band{}, false
	}
	slices.Sort(vs)
	p5, p95 := quantile(vs, 0.05), quantile(vs, 0.95)
	floor := floors[kind]
	if kind == SignalGauge || kind == SignalRate {
		floor = math.Max(floor, 0.05*math.Abs(quantile(vs, 0.5)))
	}
	margin := 0.25*(p95-p5) + floor
	return Band{Kind: kind, P5: p5, P95: p95, Lo: p5 - margin, Hi: p95 + margin}, true
}

func eq(name, value string) *labels.Matcher {
	return labels.MustNewMatcher(labels.MatchEqual, name, value)
}

// signal reads one band's values over [from, to].
func (s *Service) signal(ctx context.Context, b Band, from, to time.Time) ([]store.Point, error) {
	mint, maxt := from.UnixMilli(), to.UnixMilli()
	switch b.Kind {
	case SignalCPU:
		series, err := s.Store.Query(ctx, mint, maxt, eq(store.NameLabel, "host.cpu.seconds"), eq("source", b.Source))
		return busyPercent(series), err
	case SignalMemory:
		used, err := s.Store.Query(ctx, mint, maxt, eq(store.NameLabel, "host.mem.used_bytes"), eq("source", b.Source))
		if err != nil {
			return nil, err
		}
		total, err := s.Store.Query(ctx, mint, maxt, eq(store.NameLabel, "host.mem.total_bytes"), eq("source", b.Source))
		return ratio(used, total), err
	}
	ms := []*labels.Matcher{eq(store.NameLabel, b.Metric), eq("source", b.Source)}
	for k, v := range b.Labels {
		ms = append(ms, eq(k, v))
	}
	series, err := s.Store.Query(ctx, mint, maxt, ms...)
	if err != nil {
		return nil, err
	}
	// The matchers also match series with more labels; the band's series is the one with exactly its own.
	var pts []store.Point
	for _, sr := range series {
		if len(ownLabels(sr.Labels)) == len(b.Labels) {
			pts = sr.Points
		}
	}
	if b.Kind == SignalRate {
		return rate(pts), nil
	}
	return pts, nil
}

// ownLabels are a series' labels without its metric name, kind and source.
func ownLabels(l labels.Labels) map[string]string {
	out := map[string]string{}
	l.Range(func(x labels.Label) {
		if x.Name != "source" && !strings.HasPrefix(x.Name, "__") {
			out[x.Name] = x.Value
		}
	})
	return out
}

// busyPercent turns per-mode CPU second counters into the busy percent between each pair of samples.
func busyPercent(series []store.Series) []store.Point {
	type sums struct{ total, idle float64 }
	at := map[int64]*sums{}
	for _, sr := range series {
		mode := sr.Labels.Get("mode")
		for _, p := range sr.Points {
			x := at[p.T]
			if x == nil {
				x = &sums{}
				at[p.T] = x
			}
			x.total += p.V
			if mode == "idle" || mode == "iowait" {
				x.idle += p.V
			}
		}
	}
	times := make([]int64, 0, len(at))
	for t := range at {
		times = append(times, t)
	}
	slices.Sort(times)
	var out []store.Point
	for i := 1; i < len(times); i++ {
		a, b := at[times[i-1]], at[times[i]]
		dt, di := b.total-a.total, b.idle-a.idle
		if dt > 0 && di >= 0 {
			out = append(out, store.Point{T: times[i], V: 100 * (1 - di/dt)})
		}
	}
	return out
}

func ratio(num, den []store.Series) []store.Point {
	totals := map[int64]float64{}
	for _, sr := range den {
		for _, p := range sr.Points {
			totals[p.T] += p.V
		}
	}
	var out []store.Point
	for _, sr := range num {
		for _, p := range sr.Points {
			if t := totals[p.T]; t > 0 {
				out = append(out, store.Point{T: p.T, V: 100 * p.V / t})
			}
		}
	}
	slices.SortFunc(out, func(a, b store.Point) int { return int(a.T - b.T) })
	return out
}

// rate is a counter's increase per second between samples; a fall is a restart and gives no value.
func rate(pts []store.Point) []store.Point {
	var out []store.Point
	for i := 1; i < len(pts); i++ {
		dt := float64(pts[i].T-pts[i-1].T) / 1000
		if d := pts[i].V - pts[i-1].V; d >= 0 && dt > 0 {
			out = append(out, store.Point{T: pts[i].T, V: d / dt})
		}
	}
	return out
}

func appMetric(name string) bool {
	for _, prefix := range []string{"host.", "container.", "watchtower.", "probe."} {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	return true
}

// baseline takes a band for each in-scope signal from the hour before at: CPU and memory for hosts, every
// pushed metric for apps, and each probe's duration.
func (s *Service) baseline(ctx context.Context, sc Scope, at time.Time) ([]Band, error) {
	from := at.Add(-BaselineSpan)
	var out []Band
	add := func(b Band, pts []store.Point) {
		if len(out) >= maxBands {
			return
		}
		nb, ok := newBand(b.Kind, pts)
		if !ok {
			return
		}
		nb.Source, nb.Metric, nb.Labels = b.Source, b.Metric, b.Labels
		out = append(out, nb)
	}
	for _, p := range sc.Probes {
		b := Band{Kind: SignalLatency, Source: alarm.ProbeSource, Metric: "probe.duration_seconds", Labels: map[string]string{"probe": p}}
		pts, err := s.signal(ctx, b, from, at)
		if err != nil {
			return nil, err
		}
		add(b, pts)
	}
	for _, src := range s.members(Scope{Sources: sc.Sources, Groups: sc.Groups}) {
		for _, kind := range []string{SignalCPU, SignalMemory} {
			b := Band{Kind: kind, Source: src}
			pts, err := s.signal(ctx, b, from, at)
			if err != nil {
				return nil, err
			}
			add(b, pts)
		}
		names, err := s.Store.MetricNames(ctx, src, from.UnixMilli(), at.UnixMilli())
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			if !appMetric(name) {
				continue
			}
			series, err := s.Store.Query(ctx, from.UnixMilli(), at.UnixMilli(), eq(store.NameLabel, name), eq("source", src))
			if err != nil {
				return nil, err
			}
			for _, sr := range series {
				b := Band{Kind: SignalGauge, Source: src, Metric: name, Labels: ownLabels(sr.Labels)}
				pts := sr.Points
				if sr.Labels.Get(store.KindLabel) == "counter" {
					b.Kind, pts = SignalRate, rate(pts)
				}
				add(b, pts)
			}
		}
	}
	return out, nil
}

// SettledAnswer is GET /api/v1/deployments/{id}/settled.
type SettledAnswer struct {
	Settled             bool     `json:"settled"`
	NormalForSeconds    int64    `json:"normal_for_seconds"`
	SettleWindowSeconds int      `json:"settle_window_seconds"`
	DeadlineMs          int64    `json:"deadline_ms"`
	State               string   `json:"state"`
	Reasons             []string `json:"reasons"`
}

// Settled says whether a deployment's target has behaved normally for its settle window: every baseline
// series inside its band, every probe up, and no alarm on the scope breaching, held ones included.
func (s *Service) Settled(ctx context.Context, id string) (SettledAnswer, error) {
	d, err := s.Get(id)
	if err != nil {
		return SettledAnswer{}, err
	}
	return s.settle(ctx, d)
}

// settle works out the answer and, the first time it is settled, records when normal began.
func (s *Service) settle(ctx context.Context, d Deployment) (SettledAnswer, error) {
	now := s.now()
	started := time.UnixMilli(d.StartedMs)
	window := time.Duration(d.SettleWindowSeconds) * time.Second
	ans := SettledAnswer{SettleWindowSeconds: d.SettleWindowSeconds, DeadlineMs: d.DeadlineMs, State: d.State, Reasons: []string{}}
	// normalSince is the start of the current run of normal behaviour, never before the deployment.
	normalSince := started
	bad := func(at time.Time) {
		if at.After(normalSince) || at.Equal(normalSince) {
			normalSince = at.Add(time.Millisecond)
		}
	}
	notNow := func(reason string) {
		ans.Reasons = append(ans.Reasons, reason)
		normalSince = now
	}
	for _, b := range d.baseline {
		pts, err := s.signal(ctx, b, started, now)
		if err != nil {
			return ans, err
		}
		var last *store.Point
		for i, p := range pts {
			if p.V < b.Lo || p.V > b.Hi {
				bad(time.UnixMilli(p.T))
			}
			last = &pts[i]
		}
		switch {
		case last != nil && (last.V < b.Lo || last.V > b.Hi):
			notNow(fmt.Sprintf("%s is %.4g, outside its normal %.4g to %.4g", b.name(), last.V, b.Lo, b.Hi))
		case (b.Kind == SignalCPU || b.Kind == SignalMemory || b.Kind == SignalLatency) && (last == nil || now.Sub(time.UnixMilli(last.T)) > stale):
			notNow("no recent data for " + b.name())
		}
	}
	for _, p := range d.Scope.Probes {
		series, err := s.Store.Query(ctx, started.UnixMilli(), now.UnixMilli(), eq(store.NameLabel, "probe.up"), eq("source", alarm.ProbeSource), eq("probe", p))
		if err != nil {
			return ans, err
		}
		var last *store.Point
		for _, sr := range series {
			for i, pt := range sr.Points {
				if pt.V == 0 {
					bad(time.UnixMilli(pt.T))
				}
				last = &sr.Points[i]
			}
		}
		switch {
		case last == nil || now.Sub(time.UnixMilli(last.T)) > stale:
			notNow("no recent result from probe " + p)
		case last.V == 0:
			notNow("probe " + p + " is failing")
		}
	}
	if s.Alarms != nil {
		if err := s.alarmsBreaching(d, started, bad, notNow); err != nil {
			return ans, err
		}
	}
	ans.NormalForSeconds = max(0, int64(now.Sub(normalSince)/time.Second))
	ans.Settled = len(ans.Reasons) == 0 && now.Sub(normalSince) >= window
	if !ans.Settled && len(ans.Reasons) == 0 {
		ans.Reasons = append(ans.Reasons, fmt.Sprintf("normal for %ds of the %ds settle window", ans.NormalForSeconds, d.SettleWindowSeconds))
	}
	if ans.Settled && d.SettledMs == nil {
		res, err := s.DB.Exec(`UPDATE deployments SET normal_since = ?, settled = ? WHERE id = ? AND settled IS NULL`,
			normalSince.UnixMilli(), now.UnixMilli(), d.ID)
		if err != nil {
			return ans, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			s.record(d, "settled", fmt.Sprintf("normal since %s", normalSince.UTC().Format(time.RFC3339)))
		}
	}
	return ans, nil
}

// alarmsBreaching marks the scope's pending and firing alarms as not normal now, and each alarm change since
// the start as a break in normal behaviour.
func (s *Service) alarmsBreaching(d Deployment, started time.Time, bad func(time.Time), notNow func(string)) error {
	groups := s.groups()
	rows, err := s.DB.Query(`SELECT rule, source, state FROM alarm_states WHERE state IN (?, ?) ORDER BY rule, source`, alarm.StatePending, alarm.StateFiring)
	if err != nil {
		return err
	}
	type breach struct{ rule, source, state string }
	var now []breach
	for rows.Next() {
		var b breach
		if err := rows.Scan(&b.rule, &b.source, &b.state); err != nil {
			rows.Close()
			return err
		}
		if d.Scope.Covers(b.source, groups) {
			now = append(now, b)
		}
	}
	rows.Close()
	for _, b := range now {
		notNow(fmt.Sprintf("alarm %s is %s on %s", b.rule, b.state, b.source))
	}
	rows, err = s.DB.Query(`SELECT at, source FROM alarm_history WHERE at >= ? AND rule != ?`, started.Unix(), alarm.OverrunRule)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var at int64
		var source string
		if err := rows.Scan(&at, &source); err != nil {
			return err
		}
		if d.Scope.Covers(source, groups) {
			bad(time.Unix(at, 0))
		}
	}
	return rows.Err()
}

func p90(vs []float64) float64 {
	slices.Sort(vs)
	return vs[int(math.Ceil(0.9*float64(len(vs))))-1]
}

func clamp(d, lo, hi time.Duration) time.Duration { return max(lo, min(hi, d)) }

// Learn works out a target's estimate and settle window from its finished deployments: 1.2 times the 90th
// percentile of their durations, between 3 and 60 minutes, and twice the 90th percentile of their times
// to normal, between 2 and 15 minutes. Until MinHistory have finished, the defaults stand.
func (s *Service) Learn(target string) (Learned, error) {
	l := Learned{EstimateSeconds: int(DefaultEstimate / time.Second), SettleWindowSeconds: int(DefaultSettleWindow / time.Second)}
	ds, err := s.query(`SELECT `+columns+` FROM deployments WHERE target = ? AND state IN (?, ?) AND ended IS NOT NULL ORDER BY started DESC LIMIT 50`,
		target, Done, Failed)
	if err != nil {
		return l, err
	}
	l.History = len(ds)
	if l.History < MinHistory {
		return l, nil
	}
	var took, normal []float64
	for _, d := range ds {
		took = append(took, float64(*d.DurationSeconds))
		if d.TimeToNormalSeconds != nil {
			normal = append(normal, float64(*d.TimeToNormalSeconds))
		}
	}
	l.EstimateSeconds = int(clamp(time.Duration(1.2*p90(took))*time.Second, MinEstimate, MaxEstimate) / time.Second)
	if len(normal) > 0 {
		l.SettleWindowSeconds = int(clamp(time.Duration(2*p90(normal))*time.Second, MinSettleWindow, MaxSettleWindow) / time.Second)
	}
	return l, nil
}
