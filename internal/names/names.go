// Package names keeps the names servers report for themselves. Whoever can push as a server chooses its
// name, and some servers run code nobody has reviewed, so a name is only ever a label to show beside the
// source. Nothing is looked up, allowed, grouped or matched by it. These names are kept apart from the
// ones admins give (display_names), which the public status page shows.
package names

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
)

const (
	// FlushEvery is how often reports are saved. A report only goes into memory, since it comes while the
	// store takes in a push, so a server that keeps changing its name costs one write each time.
	FlushEvery = 5 * time.Second
	// KeepFor is how long a name is kept after its server last reported it.
	KeepFor = 30 * 24 * time.Hour
	// seenEvery is how often an unchanged name's last report is saved.
	seenEvery = time.Hour
)

// Reported is one organization's names from its servers.
type Reported struct {
	DB *sql.DB
	// Groups maps each enrolled source to its group.
	Groups func() (map[string]string, error)
	// Sources lists the sources the organization has data from.
	Sources func() []string
	Now     func() time.Time
	Logger  *slog.Logger

	mu      sync.Mutex
	pending map[string]string
	cleaned time.Time
}

// Report takes the newest name a source reported, "" for none. Flush saves it.
func (r *Reported) Report(source, name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pending == nil {
		r.pending = map[string]string{}
	}
	r.pending[source] = name
}

// Run saves reports every FlushEvery until ctx ends, and once more then.
func (r *Reported) Run(ctx context.Context) {
	tick := time.NewTicker(FlushEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			r.flush()
			return
		case <-tick.C:
			r.flush()
		}
	}
}

func (r *Reported) flush() {
	if err := r.Flush(); err != nil {
		r.Logger.Error("save reported names", "err", err)
	}
}

// Flush saves the reports since the last one, from host agents only: an app's or a short-lived task's is
// dropped. Once an hour it also deletes names past KeepFor. After a failure the reports are kept for the
// next try, unless a newer one came.
func (r *Reported) Flush() error {
	now := r.Now()
	r.mu.Lock()
	reports := r.pending
	r.pending = nil
	clean := now.Sub(r.cleaned) >= time.Hour
	r.mu.Unlock()
	if len(reports) > 0 {
		if err := r.save(reports, now); err != nil {
			r.mu.Lock()
			for source, name := range r.pending {
				reports[source] = name
			}
			r.pending = reports
			r.mu.Unlock()
			return err
		}
	}
	if !clean {
		return nil
	}
	if _, err := r.DB.Exec(`DELETE FROM reported_names WHERE seen < ?`, now.Add(-KeepFor).Unix()); err != nil {
		return err
	}
	r.mu.Lock()
	r.cleaned = now
	r.mu.Unlock()
	return nil
}

func (r *Reported) save(reports map[string]string, now time.Time) error {
	groups, err := r.Groups()
	if err != nil {
		return err
	}
	for source, name := range reports {
		if g, enrolled := groups[source]; !enrolled || g == auth.AppsGroup || g == auth.ComputersGroup {
			continue
		}
		var old string
		var seen int64
		err := r.DB.QueryRow(`SELECT name, seen FROM reported_names WHERE source = ?`, source).Scan(&old, &seen)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if name == "" {
				continue
			}
		case err != nil:
			return err
		case name == "":
			if _, err := r.DB.Exec(`DELETE FROM reported_names WHERE source = ?`, source); err != nil {
				return err
			}
			continue
		case name == old && now.Sub(time.Unix(seen, 0)) < seenEvery:
			continue
		}
		if _, err := r.DB.Exec(`INSERT INTO reported_names (source, name, seen) VALUES (?, ?, ?)
			ON CONFLICT(source) DO UPDATE SET name = excluded.name, seen = excluded.seen`, source, name, now.Unix()); err != nil {
			return err
		}
	}
	return nil
}

// Names is what to show: each source's reported name, and for each name not shown, because it would pass
// the server off as another, the source that already goes by it.
func (r *Reported) Names() (shown, hidden map[string]string, err error) {
	reported, err := r.pairs(`SELECT source, name FROM reported_names WHERE seen >= ?`, r.Now().Add(-KeepFor).Unix())
	if err != nil {
		return nil, nil, err
	}
	shown, hidden = map[string]string{}, map[string]string{}
	if len(reported) == 0 {
		return shown, hidden, nil
	}
	admin, err := r.pairs(`SELECT key, name FROM display_names`)
	if err != nil {
		return nil, nil, err
	}
	offline, err := r.pairs(`SELECT source, reason FROM retired_sources`)
	if err != nil {
		return nil, nil, err
	}
	groups, err := r.Groups()
	if err != nil {
		return nil, nil, err
	}
	// What each name in use belongs to, lower-cased: every source's own name, with an ECS service's as
	// pages show it, and the names admins gave.
	owners := map[string][]string{}
	own := func(name, key string) {
		name = strings.ToLower(name)
		if !slices.Contains(owners[name], key) {
			owners[name] = append(owners[name], key)
		}
	}
	sources := r.Sources()
	for source := range groups {
		sources = append(sources, source)
	}
	for source := range offline {
		sources = append(sources, source)
	}
	for _, source := range sources {
		own(source, source)
		own(strings.TrimPrefix(source, "ecs-service:"), source)
	}
	for key, name := range admin {
		own(name, key)
	}
	for source, name := range reported {
		others := slices.DeleteFunc(slices.Clone(owners[strings.ToLower(name)]), func(key string) bool { return key == source })
		if len(others) > 0 {
			hidden[source] = slices.Min(others)
		} else {
			shown[source] = name
		}
	}
	return shown, hidden, nil
}

// Of is the reported name to show for a source, or "".
func (r *Reported) Of(source string) string {
	shown, _, err := r.Names()
	if err != nil {
		r.Logger.Error("reported names", "err", err)
		return ""
	}
	return shown[source]
}

// pairs reads a query's two text columns as a map.
func (r *Reported) pairs(query string, args ...any) (map[string]string, error) {
	rows, err := r.DB.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}
