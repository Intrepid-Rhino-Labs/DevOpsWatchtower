// Package events keeps annotations, such as deploys and restarts, that the charts draw as markers.
package events

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

const schema = `
CREATE TABLE IF NOT EXISTS events (
	id INTEGER PRIMARY KEY,
	at INTEGER NOT NULL,
	source TEXT NOT NULL,
	title TEXT NOT NULL,
	text TEXT NOT NULL,
	created_by TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS events_source_at ON events (source, at);
`

type Event struct {
	ID        int64  `json:"id"`
	At        int64  `json:"at_ms"`
	Source    string `json:"source"`
	Title     string `json:"title"`
	Text      string `json:"text,omitempty"`
	CreatedBy string `json:"created_by"`
}

type Store struct{ DB *sql.DB }

func (s *Store) Init() error {
	_, err := s.DB.Exec(schema)
	return err
}

const maxTitle, maxText = 200, 2000

func (s *Store) Add(e Event) (int64, error) {
	e.Title = strings.TrimSpace(e.Title)
	if e.Title == "" || len(e.Title) > maxTitle || len(e.Text) > maxText || e.Source == "" {
		return 0, errors.New("an event needs a source and a title of at most 200 bytes, and text of at most 2000")
	}
	if e.At == 0 {
		e.At = time.Now().UnixMilli()
	}
	res, err := s.DB.Exec(`INSERT INTO events (at, source, title, text, created_by) VALUES (?, ?, ?, ?, ?)`, e.At, e.Source, e.Title, e.Text, e.CreatedBy)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// List returns a source's events in [from, to], oldest first, at most 500.
func (s *Store) List(source string, from, to int64) ([]Event, error) {
	rows, err := s.DB.Query(`SELECT id, at, source, title, text, created_by FROM events WHERE source = ? AND at BETWEEN ? AND ? ORDER BY at LIMIT 500`, source, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.ID, &e.At, &e.Source, &e.Title, &e.Text, &e.CreatedBy); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
