package schema

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

// A database as v0.2 left it: people with no mail choices, and no version.
const v0 = `
CREATE TABLE people (
	id INTEGER PRIMARY KEY,
	email TEXT NOT NULL UNIQUE,
	role TEXT NOT NULL CHECK (role IN ('admin', 'viewer')),
	handle BLOB NOT NULL UNIQUE,
	created INTEGER NOT NULL
);
CREATE TABLE machine_tokens (
	hash BLOB PRIMARY KEY,
	id TEXT NOT NULL UNIQUE,
	kind TEXT NOT NULL CHECK (kind IN ('source', 'minter')),
	source TEXT NOT NULL,
	grp TEXT NOT NULL,
	created_by TEXT NOT NULL,
	created INTEGER NOT NULL,
	revoked INTEGER
);
CREATE TABLE sessions (
	hash BLOB PRIMARY KEY,
	person_id INTEGER NOT NULL REFERENCES people(id) ON DELETE CASCADE,
	created INTEGER NOT NULL,
	expires INTEGER NOT NULL
);
CREATE TABLE email_links (
	hash BLOB PRIMARY KEY,
	email TEXT NOT NULL,
	purpose TEXT NOT NULL CHECK (purpose IN ('invite', 'signin')),
	role TEXT,
	created_by TEXT NOT NULL,
	expires INTEGER NOT NULL,
	used INTEGER NOT NULL DEFAULT 0
);
INSERT INTO people (email, role, handle, created) VALUES ('a@example.com', 'admin', x'01', 1), ('v@example.com', 'viewer', x'02', 1);
`

func open(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "auth.db")+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(v0); err != nil {
		t.Fatal(err)
	}
	return db
}

func choices(t *testing.T, db *sql.DB, email string) [3]int {
	t.Helper()
	var c [3]int
	if err := db.QueryRow(`SELECT notify_alarms, notify_deploy_start, notify_deploy_end FROM people WHERE email = ?`, email).Scan(&c[0], &c[1], &c[2]); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestMigrationOneSetsMailDefaultsAndAddsTables(t *testing.T) {
	db := open(t)
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	var v int
	db.QueryRow(`PRAGMA user_version`).Scan(&v)
	if v != Version() {
		t.Fatalf("version %d, want %d", v, Version())
	}
	if c := choices(t, db, "a@example.com"); c != [3]int{1, 0, 0} {
		t.Errorf("admin choices %v, want alarms only", c)
	}
	if c := choices(t, db, "v@example.com"); c != [3]int{0, 0, 0} {
		t.Errorf("viewer choices %v, want none", c)
	}
	if _, err := db.Exec(`SELECT expires FROM machine_tokens LIMIT 1`); err != nil {
		t.Errorf("machine_tokens.expires: %v", err)
	}
	for _, table := range []string{"retired_sources", "deploy_tokens", "deployments", "deployment_events", "held_alarms", "group_settings", "ecs_tasks", "read_tokens"} {
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&n); err != nil || n != 1 {
			t.Errorf("table %s: %d, %v", table, n, err)
		}
	}
}

func TestMigratingTwiceChangesNothing(t *testing.T) {
	db := open(t)
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	// A choice made after the first run must survive the second.
	db.Exec(`UPDATE people SET notify_alarms = 0 WHERE email = 'a@example.com'`)
	if err := Migrate(db); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if c := choices(t, db, "a@example.com"); c != [3]int{0, 0, 0} {
		t.Errorf("admin choices %v after a second run, want the turned-off alarms kept", c)
	}
}

// Migration 5 puts everyone in the home organization with the role and mail choices they had.
func TestMigrationFiveMakesTheHomeOrganization(t *testing.T) {
	db := open(t)
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	var name string
	if err := db.QueryRow(`SELECT name FROM orgs WHERE id = 1`).Scan(&name); err != nil || name != "Home" {
		t.Errorf("org 1 = %q, %v", name, err)
	}
	rows, err := db.Query(`SELECT p.email, m.role, m.notify_alarms FROM members m JOIN people p ON p.id = m.person_id WHERE m.org_id = 1 ORDER BY p.email`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var email, role string
		var alarms int
		rows.Scan(&email, &role, &alarms)
		got = append(got, fmt.Sprintf("%s %s %d", email, role, alarms))
	}
	if want := []string{"a@example.com admin 1", "v@example.com viewer 0"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("members = %v, want %v", got, want)
	}
	for _, q := range []string{`SELECT org_id FROM sessions`, `SELECT org_id, org_name FROM email_links`, `SELECT last_org FROM people`, `SELECT yaml FROM rules_doc`} {
		if _, err := db.Exec(q); err != nil {
			t.Errorf("%s: %v", q, err)
		}
	}
}

// Migration 13 adds the groups a read token is kept to, and keeps every token before it as it was: its
// scopes and targets, and no group limit.
func TestMigrationThirteenKeepsReadTokens(t *testing.T) {
	db := open(t)
	for i := range 12 {
		if _, err := db.Exec(migrations[i]); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	if _, err := db.Exec(`PRAGMA user_version = 12`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO read_tokens (id, hash, name, created_by, created, scopes, targets) VALUES
		('r1', x'01', 'computers', 'a', 1, 'deployments', 'agents-api'), ('r2', x'02', 'coverage', 'a', 2, 'sources,history', '')`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query(`SELECT id, scopes, targets, groups FROM read_tokens ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var id, scopes, targets, groups string
		if err := rows.Scan(&id, &scopes, &targets, &groups); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%s|%s|%s|%s", id, scopes, targets, groups))
	}
	if want := []string{"r1|deployments|agents-api|", "r2|sources,history||"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("read tokens after migration 13 = %v, want %v", got, want)
	}
}
