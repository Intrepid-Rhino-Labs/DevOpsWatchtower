package names

import (
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"maps"
	"path/filepath"
	"testing"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
)

type rig struct {
	*Reported
	t      *testing.T
	now    time.Time
	groups map[string]string
	live   []string
	path   string
}

func newRig(t *testing.T) *rig {
	r := &rig{t: t, now: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC), path: filepath.Join(t.TempDir(), "auth.db"),
		groups: map[string]string{"check-1": "checks", "check-2": "checks", "web-1": "hosts", "app": auth.AppsGroup, "task": auth.ComputersGroup}}
	r.open()
	return r
}

// open starts afresh on the same database, as a restarted collector does.
func (r *rig) open() {
	r.t.Helper()
	db, err := auth.OpenDB(r.path)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { db.Close() })
	r.Reported = &Reported{DB: db, Groups: func() (map[string]string, error) { return r.groups, nil },
		Sources: func() []string { return append([]string(nil), r.live...) }, Now: func() time.Time { return r.now }, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func (r *rig) report(source, name string) {
	r.t.Helper()
	r.Report(source, name)
	if err := r.Flush(); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) exec(q string, args ...any) {
	r.t.Helper()
	if _, err := r.DB.Exec(q, args...); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) want(shown, hidden map[string]string) {
	r.t.Helper()
	s, h, err := r.Names()
	if err != nil {
		r.t.Fatal(err)
	}
	if !maps.Equal(s, shown) || !maps.Equal(h, hidden) {
		r.t.Fatalf("shown %v, hidden %v; want %v and %v", s, h, shown, hidden)
	}
}

type m = map[string]string

func TestNamesLastThroughARestartAndDaysOff(t *testing.T) {
	r := newRig(t)
	r.report("check-1", "Check Bertha")
	r.now = r.now.Add(10 * 24 * time.Hour)
	r.open()
	r.want(m{"check-1": "Check Bertha"}, m{})
	if got := r.Of("check-1"); got != "Check Bertha" {
		t.Errorf("Of = %q", got)
	}
	r.report("check-1", "Check Diana")
	r.want(m{"check-1": "Check Diana"}, m{})
	r.report("check-1", "")
	r.want(m{}, m{})
}

func TestNamesGoThirtyDaysAfterTheirLastReport(t *testing.T) {
	r := newRig(t)
	r.report("check-1", "Check Bertha")
	r.report("check-2", "Check Diana")
	r.now = r.now.Add(20 * 24 * time.Hour)
	r.report("check-2", "Check Diana") // unchanged, but reported
	r.now = r.now.Add(11 * 24 * time.Hour)
	r.want(m{"check-2": "Check Diana"}, m{})
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	var left int
	r.DB.QueryRow(`SELECT count(*) FROM reported_names`).Scan(&left)
	if left != 1 {
		t.Errorf("%d names left, want 1", left)
	}
}

func TestOnlyHostAgentsHaveNames(t *testing.T) {
	r := newRig(t)
	for _, source := range []string{"app", "task", "never-enrolled"} {
		r.report(source, "Check Bertha")
	}
	r.want(m{}, m{})
}

func TestServersMayShareAName(t *testing.T) {
	r := newRig(t)
	r.report("check-1", "Check Bertha")
	r.report("check-2", "Check Bertha")
	r.want(m{"check-1": "Check Bertha", "check-2": "Check Bertha"}, m{})
}

// A server must not pass itself off as another, whatever the case, and whether that one is running,
// enrolled but quiet, or offline.
func TestANameAnotherGoesByIsHidden(t *testing.T) {
	r := newRig(t)
	r.live = []string{"db-live", "ecs-service:prod.api"}
	r.exec(`INSERT INTO retired_sources (source, at, reason) VALUES ('db-gone', 1, 'shutdown')`)
	r.exec(`INSERT INTO display_names (key, name, updated, updated_by) VALUES ('web-1', 'Production Web', 1, 'a'), ('check-1', 'My Own', 1, 'a'), ('probe:site', 'The Site', 1, 'a')`)
	for name, owner := range map[string]string{
		"WEB-1": "web-1", "db-live": "db-live", "DB-Gone": "db-gone", "production web": "web-1", "prod.api": "ecs-service:prod.api", "the site": "probe:site",
	} {
		r.report("check-1", name)
		r.want(m{}, m{"check-1": owner})
		if got := r.Of("check-1"); got != "" {
			t.Errorf("Of shows %q, which belongs to %s", got, owner)
		}
	}
	// Its own source and the name an admin gave it are its own.
	r.report("check-1", "Check-1")
	r.want(m{"check-1": "Check-1"}, m{})
	r.report("check-1", "my own")
	r.want(m{"check-1": "my own"}, m{})
}

// Reports come while the store takes in a push, so they only go into memory, and a server that keeps
// changing its name costs one write a flush. A failed flush keeps them, unless newer ones came.
func TestReportsAreSavedByFlushAndKeptWhenItFails(t *testing.T) {
	r := newRig(t)
	r.DB.SetMaxOpenConns(1)
	for _, name := range []string{"One", "Two", "Three"} {
		r.Report("check-1", name)
	}
	r.Report("check-2", "Check Diana")
	r.want(m{}, m{})
	r.Groups = func() (map[string]string, error) { r.Report("check-1", "Four"); return nil, errors.New("down") }
	if r.Flush() == nil {
		t.Fatal("no error")
	}
	r.Groups = func() (map[string]string, error) { return r.groups, nil }
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	r.want(m{"check-1": "Four", "check-2": "Check Diana"}, m{})
}

func TestAnUnchangedNameIsWrittenAtMostHourly(t *testing.T) {
	r := newRig(t)
	seen := func() (s int64) {
		if err := r.DB.QueryRow(`SELECT seen FROM reported_names WHERE source = 'check-1'`).Scan(&s); err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		return s
	}
	r.report("check-1", "Check Bertha")
	first := seen()
	r.now = r.now.Add(10 * time.Minute)
	r.report("check-1", "Check Bertha")
	if seen() != first {
		t.Error("an unchanged name was written again after 10 minutes")
	}
	r.now = r.now.Add(time.Hour)
	r.report("check-1", "Check Bertha")
	if seen() == first {
		t.Error("an hour on, the last report was not saved")
	}
}
