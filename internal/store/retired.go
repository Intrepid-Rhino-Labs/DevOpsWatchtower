package store

import (
	"database/sql"
	"maps"
	"sync"
	"time"
)

// Retirement is a source that said goodbye: it stopped on purpose, so its silence is not an outage.
type Retirement struct {
	Source string `json:"source"`
	At     int64  `json:"at_ms"`
	Reason string `json:"reason"`
}

// Reasons a source is retired for that are not its own goodbye (package wire has those).
const (
	// RetiredTerminated is EC2 saying the host's instance is terminated (package ec2watch).
	RetiredTerminated = "terminated"
	// RetiredRemoved is an admin taking a host that is down off the fleet.
	RetiredRemoved = "removed"
	// RetiredReplaced is a deploy tool, or watchtower admin retire, saying the host was replaced.
	RetiredReplaced = "replaced"
)

// Retired keeps the retired_sources table, with a copy in memory so the push path reads no database.
type Retired struct {
	db    *sql.DB
	mu    sync.Mutex
	cache map[string]Retirement
}

// OpenRetired reads the retired sources from db, whose table migration 1 makes.
func OpenRetired(db *sql.DB) (*Retired, error) {
	rows, err := db.Query(`SELECT source, at, reason FROM retired_sources`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	r := &Retired{db: db, cache: map[string]Retirement{}}
	for rows.Next() {
		var x Retirement
		if err := rows.Scan(&x.Source, &x.At, &x.Reason); err != nil {
			return nil, err
		}
		r.cache[x.Source] = x
	}
	return r, rows.Err()
}

// Retire records a goodbye from source. A source already retired keeps the time of its first goodbye, since
// an agent warned of a spot interruption says goodbye on every push until it stops.
func (r *Retired) Retire(source, reason string, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	x, ok := r.cache[source]
	if ok && x.Reason == reason {
		return nil
	}
	if !ok {
		x = Retirement{Source: source, At: at.UnixMilli()}
	}
	x.Reason = reason
	if _, err := r.db.Exec(`INSERT INTO retired_sources (source, at, reason) VALUES (?, ?, ?)
		ON CONFLICT(source) DO UPDATE SET reason = excluded.reason`, x.Source, x.At, x.Reason); err != nil {
		return err
	}
	r.cache[source] = x
	return nil
}

// Return brings a retired source back, on its first push without a goodbye. It touches the database only
// for a source that is retired.
func (r *Retired) Return(source string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.cache[source]; !ok {
		return nil
	}
	if _, err := r.db.Exec(`DELETE FROM retired_sources WHERE source = ?`, source); err != nil {
		return err
	}
	delete(r.cache, source)
	return nil
}

// All returns every retired source by name.
func (r *Retired) All() map[string]Retirement {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.cache)
}
