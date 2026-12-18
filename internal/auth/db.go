// Package auth holds people, sessions, passkeys and machine tokens in SQLite.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"fmt"

	_ "modernc.org/sqlite"

	migrations "github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/schema"
)

const schema = `
CREATE TABLE IF NOT EXISTS people (
	id INTEGER PRIMARY KEY,
	email TEXT NOT NULL UNIQUE,
	role TEXT NOT NULL CHECK (role IN ('admin', 'viewer')),
	handle BLOB NOT NULL UNIQUE,
	created INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS passkeys (
	id BLOB PRIMARY KEY,
	person_id INTEGER NOT NULL REFERENCES people(id) ON DELETE CASCADE,
	credential TEXT NOT NULL,
	created INTEGER NOT NULL,
	last_used INTEGER
);
CREATE TABLE IF NOT EXISTS sessions (
	hash BLOB PRIMARY KEY,
	person_id INTEGER NOT NULL REFERENCES people(id) ON DELETE CASCADE,
	created INTEGER NOT NULL,
	expires INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS email_links (
	hash BLOB PRIMARY KEY,
	email TEXT NOT NULL,
	purpose TEXT NOT NULL CHECK (purpose IN ('invite', 'signin')),
	role TEXT,
	created_by TEXT NOT NULL,
	expires INTEGER NOT NULL,
	used INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS machine_tokens (
	hash BLOB PRIMARY KEY,
	id TEXT NOT NULL UNIQUE,
	kind TEXT NOT NULL CHECK (kind IN ('source', 'minter')),
	source TEXT NOT NULL,
	grp TEXT NOT NULL,
	created_by TEXT NOT NULL,
	created INTEGER NOT NULL,
	revoked INTEGER
);
CREATE TABLE IF NOT EXISTS enrollment_codes (
	hash BLOB PRIMARY KEY,
	grp TEXT NOT NULL,
	created_by TEXT NOT NULL,
	expires INTEGER NOT NULL,
	used INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS group_keys (
	hash BLOB PRIMARY KEY,
	id TEXT NOT NULL UNIQUE,
	grp TEXT NOT NULL,
	created_by TEXT NOT NULL,
	created INTEGER NOT NULL,
	expires INTEGER NOT NULL,
	revoked INTEGER
);
CREATE TABLE IF NOT EXISTS audit (
	id INTEGER PRIMARY KEY,
	at INTEGER NOT NULL,
	actor TEXT NOT NULL,
	action TEXT NOT NULL,
	detail TEXT NOT NULL
);
`

// OpenDB opens or creates the SQLite file and its tables, then runs the schema migrations on top of them.
// WAL mode lets `watchtower admin` run beside the collector.
func OpenDB(path string) (*sql.DB, error) {
	// _txlock=immediate: a transaction takes the write lock when it begins. Begun deferred, one that reads
	// and then writes fails with SQLITE_BUSY_SNAPSHOT (517) when another writer commits in between, which
	// the busy timeout cannot wait out; taken at the start, it waits its turn instead.
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("auth schema: %w", err)
	}
	if err := migrations.Migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// secret returns a new random value with a prefix that says what it is, and the SHA-256 kept in place of it.
func secret(prefix string) (string, []byte) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	s := prefix + base64.RawURLEncoding.EncodeToString(b[:])
	return s, hash(s)
}

func hash(s string) []byte {
	h := sha256.Sum256([]byte(s))
	return h[:]
}

func shortID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}
