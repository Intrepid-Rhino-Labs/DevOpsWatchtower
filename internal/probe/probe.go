// Package probe runs the collector's own checks of the services it watches, HTTP and Postgres, and stores
// the results as series under the source "watchtower", where probe alarm rules read them.
package probe

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/alarm"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

// Defaults when a probe leaves them out.
const (
	DefaultHTTPEvery   = 30 * time.Second
	DefaultHTTPTimeout = 10 * time.Second
	DefaultSQLEvery    = 60 * time.Second
)

// Ingester is the part of the store probes write to.
type Ingester interface {
	Ingest(ctx context.Context, req *pb.PushRequest) (*pb.PushResponse, error)
}

type Runner struct {
	Store  Ingester
	Rules  *alarm.Rules
	Client *http.Client
	Now    func() time.Time
	Logger *slog.Logger

	mu  sync.Mutex
	seq uint64
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func gauge(metric string, v float64, at time.Time, kv ...string) *pb.Series {
	s := &pb.Series{Metric: metric, TimestampsMs: []int64{at.UnixMilli()}, Values: []float64{v}}
	for i := 0; i+1 < len(kv); i += 2 {
		s.Labels = append(s.Labels, &pb.Label{Name: kv[i], Value: kv[i+1]})
	}
	return s
}

func (r *Runner) store(ctx context.Context, stream string, series []*pb.Series) error {
	r.mu.Lock()
	r.seq = max(uint64(r.now().UnixNano()), r.seq+1)
	seq := r.seq
	r.mu.Unlock()
	_, err := r.Store.Ingest(ctx, &pb.PushRequest{Source: alarm.ProbeSource, Stream: stream, Batches: []*pb.Batch{{Seq: seq, Series: series}}})
	return err
}

// HTTP fetches the probe's URL once and stores probe.up, probe.status and probe.duration_seconds.
func (r *Runner) HTTP(ctx context.Context, p alarm.HTTPProbe) error {
	timeout := time.Duration(p.Timeout)
	if timeout <= 0 {
		timeout = DefaultHTTPTimeout
	}
	want := p.ExpectStatus
	if want == 0 {
		want = http.StatusOK
	}
	start := r.now()
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	up, status := 0.0, 0
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, p.URL, nil)
	if err == nil {
		client := r.Client
		if client == nil {
			client = http.DefaultClient
		}
		var res *http.Response
		if res, err = client.Do(req); err == nil {
			io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
			res.Body.Close()
			status = res.StatusCode
			if status == want {
				up = 1
			}
		}
	}
	took := r.now().Sub(start).Seconds()
	if serr := r.store(ctx, "probe-http", []*pb.Series{
		gauge("probe.up", up, start, "probe", p.Name),
		gauge("probe.status", float64(status), start, "probe", p.Name),
		gauge("probe.duration_seconds", took, start, "probe", p.Name),
	}); serr != nil {
		return serr
	}
	if up == 0 {
		return fmt.Errorf("probe %s: status %d, err %v", p.Name, status, err)
	}
	return nil
}

// SQL connects to Postgres with the DSN from the probe's environment variable and stores connection
// count, database size and each replication slot's lag behind the current WAL position.
func (r *Runner) SQL(ctx context.Context, p alarm.SQLProbe) error {
	start := r.now()
	series, err := r.sqlReadings(ctx, p, start)
	up := 1.0
	if err != nil {
		up = 0
	}
	series = append(series,
		gauge("probe.up", up, start, "probe", p.Name),
		gauge("probe.duration_seconds", r.now().Sub(start).Seconds(), start, "probe", p.Name))
	if serr := r.store(ctx, "probe-sql", series); serr != nil {
		return serr
	}
	return err
}

func (r *Runner) sqlReadings(ctx context.Context, p alarm.SQLProbe, at time.Time) ([]*pb.Series, error) {
	dsn := os.Getenv(p.DSNEnv)
	if dsn == "" {
		return nil, fmt.Errorf("probe %s: %s is not set", p.Name, p.DSNEnv)
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var conns, size float64
	if err := db.QueryRowContext(cctx, `SELECT count(*) FROM pg_stat_activity`).Scan(&conns); err != nil {
		return nil, err
	}
	if err := db.QueryRowContext(cctx, `SELECT pg_database_size(current_database())`).Scan(&size); err != nil {
		return nil, err
	}
	out := []*pb.Series{
		gauge("pg.connections", conns, at, "probe", p.Name),
		gauge("pg.database_bytes", size, at, "probe", p.Name),
	}
	rows, err := db.QueryContext(cctx, `SELECT slot_name, coalesce(pg_wal_lsn_diff(pg_current_wal_lsn(), confirmed_flush_lsn), 0)::float8 FROM pg_replication_slots`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var slot string
		var lag float64
		if err := rows.Scan(&slot, &lag); err != nil {
			return out, err
		}
		out = append(out, gauge("pg.slot_lag_bytes", lag, at, "probe", p.Name, "slot", slot))
	}
	return out, rows.Err()
}

// Run starts one loop per probe and returns when ctx ends.
func (r *Runner) Run(ctx context.Context) {
	var wg sync.WaitGroup
	loop := func(every time.Duration, once func(context.Context) error) {
		wg.Go(func() {
			for {
				if err := once(ctx); err != nil && ctx.Err() == nil && !errors.Is(err, context.Canceled) {
					r.Logger.Warn("probe", "err", err)
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(every):
				}
			}
		})
	}
	for _, p := range r.Rules.Probes.HTTP {
		every := time.Duration(p.Every)
		if every <= 0 {
			every = DefaultHTTPEvery
		}
		loop(every, func(ctx context.Context) error { return r.HTTP(ctx, p) })
	}
	for _, p := range r.Rules.Probes.SQL {
		every := time.Duration(p.Every)
		if every <= 0 {
			every = DefaultSQLEvery
		}
		loop(every, func(ctx context.Context) error { return r.SQL(ctx, p) })
	}
	wg.Wait()
}
