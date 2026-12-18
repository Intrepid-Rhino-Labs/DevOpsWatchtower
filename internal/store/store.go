// Package store keeps time series in an embedded Prometheus TSDB and tracks each source's acked sequence.
package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/util/compression"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

// SeqMetric is the series the collector writes, in a commit after each push's samples, to record the
// highest seq it stored per stream. Reading it back on start restores the acks after a crash.
const SeqMetric = "watchtower.ingest.seq"

// NameLabel holds the metric name in the TSDB.
const NameLabel = "__name__"

// KindLabel marks counters, so rollups store their increase rather than averaging them. Gauges carry no
// kind label. Labels starting with "__" are internal and not shown in query answers.
const KindLabel = "__kind__"

// OrgLabel marks a series as an organization's other than the home one (organization 1), whose series carry
// no org label, as everything stored before organizations did. Pushes cannot set it: labels starting with
// "__" are refused.
const OrgLabel = "__org__"

type Options struct {
	Retention time.Duration
	// OutOfOrderWindow must cover the agent's buffer age: a source that was cut off replays samples
	// older than what other sources have already pushed, and the TSDB refuses those as out of bounds
	// without an out-of-order window.
	OutOfOrderWindow time.Duration
	Logger           *slog.Logger
	Now              func() time.Time
	// OnStored, when set, is called after each commit with the batches it stored, for the live view. It
	// runs while the store is locked, so it must not block.
	OnStored func(source string, batches []*pb.Batch)
	// OnStoredOrg is OnStored for every other organization's pushes.
	OnStoredOrg func(org, source string, batches []*pb.Batch)
	// OnName, when set, is called after each commit that carried a name its source reports for itself ("" for
	// none), with the newest one; org is "" for the home organization. It runs under the store's lock.
	OnName func(org, source, name string)
}

func DefaultOptions() Options {
	return Options{Retention: 72 * time.Hour, OutOfOrderWindow: 25 * time.Hour, Logger: slog.Default(), Now: time.Now}
}

type streamState struct {
	stream string
	seq    uint64
	lastTs int64
}

// streamKey names a source within its organization; org is "" for the home organization.
type streamKey struct{ org, source string }

// Store is the TSDB of raw samples for every organization. Its own methods read and write the home
// organization's series only; Org gives a view of another's. Nothing but the rollups reads across them.
type Store struct {
	db  *tsdb.DB
	now func() time.Time

	mu          sync.Mutex
	streams     map[streamKey]*streamState
	onStored    func(string, []*pb.Batch)
	onStoredOrg func(string, string, []*pb.Batch)
	onName      func(string, string, string)
}

func Open(dir string, opts Options) (*Store, error) {
	o := tsdb.DefaultOptions()
	o.RetentionDuration = opts.Retention.Milliseconds()
	o.OutOfOrderTimeWindow = opts.OutOfOrderWindow.Milliseconds()
	o.WALCompression = compression.Snappy
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	db, err := tsdb.Open(dir, logger, nil, o, nil)
	if err != nil {
		return nil, fmt.Errorf("open tsdb: %w", err)
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	s := &Store{db: db, now: now, streams: map[streamKey]*streamState{}, onStored: opts.OnStored, onStoredOrg: opts.OnStoredOrg, onName: opts.OnName}
	if err := s.loadSeqs(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// loadSeqs restores each source's stream and acked seq from the last SeqMetric sample per stream. A
// source's current stream is the one written most recently.
func (s *Store) loadSeqs() error {
	q, err := s.db.Querier(math.MinInt64, math.MaxInt64)
	if err != nil {
		return err
	}
	defer q.Close()
	set := q.Select(context.Background(), false, nil, labels.MustNewMatcher(labels.MatchEqual, NameLabel, SeqMetric))
	for set.Next() {
		series := set.At()
		key := streamKey{series.Labels().Get(OrgLabel), series.Labels().Get("source")}
		stream := series.Labels().Get("stream")
		it := series.Iterator(nil)
		var ts int64
		var v float64
		found := false
		for it.Next() == chunkenc.ValFloat {
			ts, v = it.At()
			found = true
		}
		if err := it.Err(); err != nil {
			return err
		}
		if !found {
			continue
		}
		if cur, ok := s.streams[key]; !ok || ts > cur.lastTs {
			s.streams[key] = &streamState{stream: stream, seq: uint64(v), lastTs: ts}
		}
	}
	return set.Err()
}

// MaxFuture is how far ahead of the collector's clock a sample may be. The TSDB keeps one head for all
// sources, so a single agent with a clock days ahead would otherwise push the head forward and make every
// other source's samples, and the collector's own seq records, too old to store.
const MaxFuture = 10 * time.Minute

// refusedLabel says whether any label value looks like a secret, so the series is never stored.
func refusedLabel(s *pb.Series) bool {
	for _, l := range s.Labels {
		if wire.Scrub(l.Value) != "" {
			return true
		}
	}
	return false
}

// ErrStorage marks failures of the store itself, which the agent should retry, as opposed to a bad push.
var ErrStorage = errors.New("storage failed")

// Ingest stores a push. Batches at or below the stream's acked seq are duplicates from a resend and are
// skipped; a gap above it is allowed, since an agent at its buffer cap drops its oldest batches. The
// response is sent only after two Commits: the push's samples to the WAL and WBL, then its new seq.
func (s *Store) Ingest(ctx context.Context, req *pb.PushRequest) (*pb.PushResponse, error) {
	return s.ingest(ctx, "", req)
}

func (s *Store) ingest(ctx context.Context, org string, req *pb.PushRequest) (*pb.PushResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	key := streamKey{org, req.Source}
	st := s.streams[key]
	if st == nil || st.stream != req.Stream {
		st = &streamState{stream: req.Stream}
	}
	resp := &pb.PushResponse{Stream: req.Stream}
	app := s.db.Appender(ctx)
	newSeq := st.seq
	var b labels.ScratchBuilder
	var stored []*pb.Batch
	var named *string // the newest name reported in these batches
	latest := s.now().Add(MaxFuture).UnixMilli()

	for _, batch := range req.Batches {
		if batch.Seq <= newSeq {
			resp.DuplicateBatches++
			continue
		}
		var kept []*pb.Series // nil until a series is refused; from then, the batch's series that stay
		for i, series := range batch.Series {
			// One series past a limit (a label value too long, say) is refused alone: refusing its whole
			// batch would also lose every other series collected with it.
			refused := wire.ValidateSeries(series) != nil || refusedLabel(series)
			isName := !refused && series.Metric == wire.DisplayNameMetric
			if isName {
				// A reported name is kept by OnName, never as a metric, where each new one would be a series.
				if name, ok := wire.ReportedName(series); ok {
					named = &name
					resp.SamplesStored += uint32(len(series.TimestampsMs))
				} else {
					refused = true
				}
			}
			if refused || isName {
				if kept == nil {
					kept = append(make([]*pb.Series, 0, len(batch.Series)), batch.Series[:i]...)
				}
				if refused {
					resp.RefusedSeries++
					resp.SamplesRejected += uint32(len(series.TimestampsMs))
				}
				continue
			}
			if kept != nil {
				kept = append(kept, series)
			}
			b.Reset()
			b.Add(NameLabel, series.Metric)
			b.Add("source", req.Source)
			if org != "" {
				b.Add(OrgLabel, org)
			}
			if series.Kind == pb.Kind_KIND_COUNTER {
				b.Add(KindLabel, "counter")
			}
			for _, l := range series.Labels {
				b.Add(l.Name, l.Value)
			}
			b.Sort()
			lset := b.Labels()
			var ref storage.SeriesRef
			for i, ts := range series.TimestampsMs {
				if ts > latest {
					resp.SamplesRejected++
					continue
				}
				r, err := app.Append(ref, lset, ts, series.Values[i])
				switch {
				case err == nil:
					ref = r
					resp.SamplesStored++
				case errors.Is(err, storage.ErrOutOfOrderSample), errors.Is(err, storage.ErrOutOfBounds),
					errors.Is(err, storage.ErrTooOldSample), errors.Is(err, storage.ErrDuplicateSampleForTimestamp):
					resp.SamplesRejected++
				default:
					return nil, errors.Join(ErrStorage, err, app.Rollback())
				}
			}
		}
		newSeq = batch.Seq
		if kept != nil {
			// The live view sees only what was stored, never a refused series.
			batch = &pb.Batch{Seq: batch.Seq, Series: kept}
		}
		stored = append(stored, batch)
	}

	if newSeq == st.seq && st.lastTs != 0 {
		if err := app.Rollback(); err != nil {
			return nil, errors.Join(ErrStorage, err)
		}
		resp.AckedSeq = st.seq
		return resp, nil
	}
	if err := app.Commit(); err != nil {
		return nil, errors.Join(ErrStorage, err)
	}
	// The seq goes in a commit of its own, after the samples' Commit has returned. Commit writes the WAL
	// first and the out-of-order samples to the WBL after it; with the seq in the same commit, a kill
	// between the two restored a seq whose samples replay could not, and the agent then dropped batches
	// it was never acked for. A kill between the two commits now leaves the samples stored and the seq
	// behind them, so the agent resends batches the store already has, which are stored again as the
	// same samples.
	seqTs := max(s.now().UnixMilli(), st.lastTs+1)
	seqLabels := labels.FromStrings(NameLabel, SeqMetric, "source", req.Source, "stream", req.Stream)
	if org != "" {
		seqLabels = labels.FromStrings(NameLabel, SeqMetric, OrgLabel, org, "source", req.Source, "stream", req.Stream)
	}
	seqApp := s.db.Appender(ctx)
	if _, err := seqApp.Append(0, seqLabels, seqTs, float64(newSeq)); err != nil {
		return nil, errors.Join(ErrStorage, err, seqApp.Rollback())
	}
	if err := seqApp.Commit(); err != nil {
		return nil, errors.Join(ErrStorage, err)
	}
	st.seq, st.lastTs = newSeq, seqTs
	s.streams[key] = st
	resp.AckedSeq = newSeq
	if named != nil && s.onName != nil {
		s.onName(org, req.Source, *named)
	}
	if len(stored) > 0 {
		if org == "" && s.onStored != nil {
			s.onStored(req.Source, stored)
		} else if org != "" && s.onStoredOrg != nil {
			s.onStoredOrg(org, req.Source, stored)
		}
	}
	return resp, nil
}

// Source is what the collector knows of one agent.
type Source struct {
	Name     string `json:"name"`
	Stream   string `json:"stream"`
	AckedSeq uint64 `json:"acked_seq"`
	LastPush int64  `json:"last_push_ms"`
}

func (s *Store) Sources() []Source { return s.sources("") }

func (s *Store) sources(org string) []Source {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Source, 0, len(s.streams))
	for k, st := range s.streams {
		if k.org == org {
			out = append(out, Source{Name: k.source, Stream: st.stream, AckedSeq: st.seq, LastPush: st.lastTs})
		}
	}
	return out
}

// SourceCounts is how many sources each organization has, by its org label value ("" for the home one).
func (s *Store) SourceCounts() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int{}
	for k := range s.streams {
		out[k.org]++
	}
	return out
}

// Forget drops an organization's sources from memory, after its series are deleted.
func (s *Store) Forget(org string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.streams {
		if k.org == org {
			delete(s.streams, k)
		}
	}
}

// DeleteOrg removes every series of an organization other than the home one.
func (s *Store) DeleteOrg(ctx context.Context, org string) error {
	if org == "" {
		return errors.New("the home organization cannot be deleted")
	}
	if err := s.db.Delete(ctx, math.MinInt64, math.MaxInt64, labels.MustNewMatcher(labels.MatchEqual, OrgLabel, org)); err != nil {
		return err
	}
	s.Forget(org)
	return nil
}

// Point is one sample.
type Point struct {
	T int64
	V float64
}

type Series struct {
	Labels labels.Labels
	Points []Point
}

// Query returns every series matching all matchers with samples in [mint, maxt], in label order.
func (s *Store) Query(ctx context.Context, mint, maxt int64, matchers ...*labels.Matcher) ([]Series, error) {
	return QueryDB(ctx, s.db, mint, maxt, WithOrg("", matchers)...)
}

// Scan calls fn for each matching series in turn, so a caller can walk many series without holding them
// all.
func (s *Store) Scan(ctx context.Context, mint, maxt int64, fn func(labels.Labels, []Point) error, matchers ...*labels.Matcher) error {
	return ScanDB(ctx, s.db, mint, maxt, fn, WithOrg("", matchers)...)
}

// ScanAll is Scan across every organization, for the rollups, which keep each series' labels.
func (s *Store) ScanAll(ctx context.Context, mint, maxt int64, fn func(labels.Labels, []Point) error, matchers ...*labels.Matcher) error {
	return ScanDB(ctx, s.db, mint, maxt, fn, matchers...)
}

// WithOrg adds the matcher that keeps a query to one organization's series, in a new slice. An empty org
// matches the series with no org label, the home organization's.
func WithOrg(org string, matchers []*labels.Matcher) []*labels.Matcher {
	out := make([]*labels.Matcher, 0, len(matchers)+1)
	for _, m := range matchers {
		if m.Name != OrgLabel {
			out = append(out, m)
		}
	}
	return append(out, labels.MustNewMatcher(labels.MatchEqual, OrgLabel, org))
}

// QueryDB is Query for any TSDB, such as a rollup tier.
func QueryDB(ctx context.Context, db *tsdb.DB, mint, maxt int64, matchers ...*labels.Matcher) ([]Series, error) {
	var out []Series
	err := ScanDB(ctx, db, mint, maxt, func(l labels.Labels, pts []Point) error {
		out = append(out, Series{Labels: l, Points: pts})
		return nil
	}, matchers...)
	return out, err
}

func ScanDB(ctx context.Context, db *tsdb.DB, mint, maxt int64, fn func(labels.Labels, []Point) error, matchers ...*labels.Matcher) error {
	q, err := db.Querier(mint, maxt)
	if err != nil {
		return err
	}
	defer q.Close()
	set := q.Select(ctx, true, nil, matchers...)
	var it chunkenc.Iterator
	for set.Next() {
		series := set.At()
		it = series.Iterator(it)
		var pts []Point
		for it.Next() == chunkenc.ValFloat {
			t, v := it.At()
			pts = append(pts, Point{t, v})
		}
		if err := it.Err(); err != nil {
			return err
		}
		if len(pts) == 0 {
			continue // deleted: the TSDB keeps the series with a tombstone until its block is compacted
		}
		if err := fn(series.Labels(), pts); err != nil {
			return err
		}
	}
	return set.Err()
}

// Compact runs the TSDB's compaction and retention now instead of waiting for its background loop, which
// paces itself by the wall clock. Tests that move a fake clock through days call it.
func (s *Store) Compact(ctx context.Context) error { return s.db.Compact(ctx) }

// MetricNames lists the metrics a source has samples for in [mint, maxt].
func (s *Store) MetricNames(ctx context.Context, source string, mint, maxt int64) ([]string, error) {
	return s.metricNames(ctx, "", source, mint, maxt)
}

func (s *Store) metricNames(ctx context.Context, org, source string, mint, maxt int64) ([]string, error) {
	q, err := s.db.Querier(mint, maxt)
	if err != nil {
		return nil, err
	}
	defer q.Close()
	names, _, err := q.LabelValues(ctx, NameLabel, nil, WithOrg(org, []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "source", source)})...)
	return names, err
}

// HeadSeries is the number of series in memory.
func (s *Store) HeadSeries() uint64 { return s.db.Head().NumSeries() }

// Tenant is one organization's part of the store: what the API, the alarm engine, the probes and the
// deployments read and write. The Store itself is the home organization's; Org gives any other's.
type Tenant interface {
	Ingest(ctx context.Context, req *pb.PushRequest) (*pb.PushResponse, error)
	Sources() []Source
	Query(ctx context.Context, mint, maxt int64, matchers ...*labels.Matcher) ([]Series, error)
	Scan(ctx context.Context, mint, maxt int64, fn func(labels.Labels, []Point) error, matchers ...*labels.Matcher) error
	MetricNames(ctx context.Context, source string, mint, maxt int64) ([]string, error)
	HeadSeries() uint64
	// SeriesCount is how many of the organization's series are in memory.
	SeriesCount() int
}

// View is an organization's part of the store. Every read adds the organization's matcher and every push
// its label, so one organization's code cannot reach another's series.
type View struct {
	s   *Store
	org string
}

// Org is the view of one organization's series: OrgValue of its id. The home organization's is the Store.
func (s *Store) Org(org string) Tenant {
	if org == "" {
		return s
	}
	return &View{s: s, org: org}
}

func (v *View) Ingest(ctx context.Context, req *pb.PushRequest) (*pb.PushResponse, error) {
	return v.s.ingest(ctx, v.org, req)
}

func (v *View) Sources() []Source { return v.s.sources(v.org) }

func (v *View) Query(ctx context.Context, mint, maxt int64, matchers ...*labels.Matcher) ([]Series, error) {
	return QueryDB(ctx, v.s.db, mint, maxt, WithOrg(v.org, matchers)...)
}

func (v *View) Scan(ctx context.Context, mint, maxt int64, fn func(labels.Labels, []Point) error, matchers ...*labels.Matcher) error {
	return ScanDB(ctx, v.s.db, mint, maxt, fn, WithOrg(v.org, matchers)...)
}

func (v *View) MetricNames(ctx context.Context, source string, mint, maxt int64) ([]string, error) {
	return v.s.metricNames(ctx, v.org, source, mint, maxt)
}

// HeadSeries is the whole store's, for the collector's own numbers.
func (v *View) HeadSeries() uint64 { return v.s.HeadSeries() }

func (v *View) SeriesCount() int { return v.s.seriesCount(v.org) }

// SeriesCount is the home organization's series in memory, which is all of them less the others'.
func (s *Store) SeriesCount() int {
	n := int(s.HeadSeries())
	for org := range s.SourceCounts() {
		if org != "" {
			n -= s.seriesCount(org)
		}
	}
	return n
}

func (s *Store) seriesCount(org string) int {
	ir, err := s.db.Head().Index()
	if err != nil {
		return 0
	}
	defer ir.Close()
	p, err := ir.Postings(context.Background(), OrgLabel, org)
	if err != nil {
		return 0
	}
	n := 0
	for p.Next() {
		n++
	}
	return n
}

// OrgValue is an organization id's org label value: "" for the home organization (1).
func OrgValue(id int64) string {
	if id == 1 {
		return ""
	}
	return strconv.FormatInt(id, 10)
}
