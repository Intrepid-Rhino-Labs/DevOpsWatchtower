// Package schema moves the SQLite database through numbered migrations, kept in PRAGMA user_version. The
// packages still create their first tables with CREATE TABLE IF NOT EXISTS; a migration changes or adds to
// what already exists, once.
package schema

import (
	"database/sql"
	"fmt"
)

// migrations[i] takes the database from version i to i+1. Never edit one that has shipped; add another.
var migrations = []string{
	// 1: who gets which mail, retired sources, deploy tokens and deployment windows.
	`
ALTER TABLE people ADD COLUMN notify_alarms INTEGER NOT NULL DEFAULT 0;
ALTER TABLE people ADD COLUMN notify_deploy_start INTEGER NOT NULL DEFAULT 0;
ALTER TABLE people ADD COLUMN notify_deploy_end INTEGER NOT NULL DEFAULT 0;
UPDATE people SET notify_alarms = 1 WHERE role = 'admin';
CREATE TABLE retired_sources (
	source TEXT PRIMARY KEY,
	at INTEGER NOT NULL,
	reason TEXT NOT NULL
);
CREATE TABLE deploy_tokens (
	id TEXT PRIMARY KEY,
	hash BLOB NOT NULL UNIQUE,
	name TEXT NOT NULL,
	created_by TEXT NOT NULL,
	created INTEGER NOT NULL,
	revoked INTEGER
);
CREATE TABLE deployments (
	id TEXT PRIMARY KEY,
	target TEXT NOT NULL,
	scope TEXT NOT NULL,
	state TEXT NOT NULL CHECK (state IN ('running', 'done', 'failed', 'expired')),
	estimate_seconds INTEGER NOT NULL,
	settle_window_seconds INTEGER NOT NULL,
	started INTEGER NOT NULL,
	deadline INTEGER NOT NULL,
	ended INTEGER,
	normal_since INTEGER,
	settled INTEGER,
	outcome TEXT,
	note TEXT NOT NULL DEFAULT '',
	caller TEXT NOT NULL DEFAULT '',
	description TEXT NOT NULL DEFAULT '',
	version TEXT NOT NULL DEFAULT '',
	created_by TEXT NOT NULL,
	baseline TEXT NOT NULL DEFAULT '[]'
);
CREATE INDEX deployments_target ON deployments (target, started);
CREATE UNIQUE INDEX deployments_one_running ON deployments (target) WHERE state = 'running';
CREATE TABLE deployment_events (
	id INTEGER PRIMARY KEY,
	deployment_id TEXT NOT NULL REFERENCES deployments(id),
	at INTEGER NOT NULL,
	kind TEXT NOT NULL,
	detail TEXT NOT NULL DEFAULT ''
);
CREATE TABLE held_alarms (
	deployment_id TEXT NOT NULL,
	rule TEXT NOT NULL,
	key TEXT NOT NULL,
	source TEXT NOT NULL,
	PRIMARY KEY (deployment_id, rule, key)
);
`,
	// 2: settings for a group of sources; on_demand marks hosts that start and stop as they are needed.
	`
CREATE TABLE group_settings (
	name TEXT PRIMARY KEY,
	on_demand INTEGER NOT NULL DEFAULT 0,
	updated_by TEXT NOT NULL,
	updated INTEGER NOT NULL
);
`,
	// 3: standalone ECS tasks the import has seen, and read-only API tokens.
	`
CREATE TABLE ecs_tasks (
	arn TEXT PRIMARY KEY,
	cluster TEXT NOT NULL,
	task_id TEXT NOT NULL,
	family TEXT NOT NULL DEFAULT '',
	launch_type TEXT NOT NULL DEFAULT '',
	cpu_units REAL,
	memory_mib REAL,
	created INTEGER,
	started INTEGER,
	stopped INTEGER,
	last_status TEXT NOT NULL DEFAULT '',
	desired_status TEXT NOT NULL DEFAULT '',
	stop_code TEXT NOT NULL DEFAULT '',
	stopped_reason TEXT NOT NULL DEFAULT '',
	exit_code INTEGER,
	tags TEXT NOT NULL DEFAULT '{}',
	updated INTEGER NOT NULL
);
CREATE INDEX ecs_tasks_cluster ON ecs_tasks (cluster, last_status);
CREATE TABLE read_tokens (
	id TEXT PRIMARY KEY,
	hash BLOB NOT NULL UNIQUE,
	name TEXT NOT NULL,
	created_by TEXT NOT NULL,
	created INTEGER NOT NULL,
	revoked INTEGER
);
`,
	// 4: an expiry on minted push tokens; what the task-mode agent reports, joined to each ECS task.
	`
ALTER TABLE machine_tokens ADD COLUMN expires INTEGER;
ALTER TABLE ecs_tasks ADD COLUMN source TEXT NOT NULL DEFAULT '';
ALTER TABLE ecs_tasks ADD COLUMN cpu_pct REAL;
ALTER TABLE ecs_tasks ADD COLUMN mem_bytes REAL;
ALTER TABLE ecs_tasks ADD COLUMN peak_cpu_pct REAL;
ALTER TABLE ecs_tasks ADD COLUMN peak_mem_bytes REAL;
`,
	// 5: organizations. The database the collector opens first holds the people, their sessions and links,
	// the organizations and who belongs to which, and the home organization's own tables (organization 1,
	// everything from before); every other organization has a database of its own with the same tables,
	// where only its own parts are used. Roles and mail choices move to the membership. rules_doc keeps an
	// organization's alarm rules when they are edited in the dashboard instead of read from a file.
	// Organization ids are never reused, since series carry them; deleted_orgs lists the deleted ones whose
	// series are still being removed.
	`
CREATE TABLE orgs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL,
	created INTEGER NOT NULL,
	created_by TEXT NOT NULL DEFAULT ''
);
INSERT INTO orgs (id, name, created, created_by) VALUES (1, 'Home', CAST(strftime('%s', 'now') AS INTEGER), 'migration');
CREATE TABLE members (
	org_id INTEGER NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
	person_id INTEGER NOT NULL REFERENCES people(id) ON DELETE CASCADE,
	role TEXT NOT NULL CHECK (role IN ('admin', 'viewer')),
	notify_alarms INTEGER NOT NULL DEFAULT 0,
	notify_deploy_start INTEGER NOT NULL DEFAULT 0,
	notify_deploy_end INTEGER NOT NULL DEFAULT 0,
	created INTEGER NOT NULL,
	PRIMARY KEY (org_id, person_id)
);
INSERT INTO members (org_id, person_id, role, notify_alarms, notify_deploy_start, notify_deploy_end, created)
	SELECT 1, id, role, notify_alarms, notify_deploy_start, notify_deploy_end, created FROM people;
CREATE INDEX members_person ON members (person_id);
ALTER TABLE people ADD COLUMN last_org INTEGER NOT NULL DEFAULT 1;
ALTER TABLE sessions ADD COLUMN org_id INTEGER NOT NULL DEFAULT 1;
ALTER TABLE email_links ADD COLUMN org_id INTEGER NOT NULL DEFAULT 1;
ALTER TABLE email_links ADD COLUMN org_name TEXT;
CREATE TABLE deleted_orgs (
	id INTEGER PRIMARY KEY,
	deleted INTEGER NOT NULL
);
CREATE TABLE rules_doc (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	yaml TEXT NOT NULL,
	updated_by TEXT NOT NULL,
	updated INTEGER NOT NULL
);
`,
	// 6: an organization's public status page: its components, incidents and planned maintenance with
	// their updates, and the people subscribed by email. status_slugs, in the first database, finds the
	// organization a page's address belongs to.
	`
CREATE TABLE status_page (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	enabled INTEGER NOT NULL DEFAULT 0,
	slug TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL DEFAULT '',
	description TEXT NOT NULL DEFAULT '',
	show_deployments INTEGER NOT NULL DEFAULT 1,
	updated INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE status_components (
	id INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	description TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL CHECK (kind IN ('probe', 'source', 'group', 'manual')),
	ref TEXT NOT NULL DEFAULT '',
	position INTEGER NOT NULL DEFAULT 0,
	override TEXT,
	created INTEGER NOT NULL
);
CREATE TABLE incidents (
	id INTEGER PRIMARY KEY,
	kind TEXT NOT NULL CHECK (kind IN ('incident', 'maintenance')),
	title TEXT NOT NULL,
	impact TEXT NOT NULL CHECK (impact IN ('none', 'minor', 'major', 'critical')),
	status TEXT NOT NULL,
	starts INTEGER NOT NULL,
	ends INTEGER,
	resolved INTEGER,
	created INTEGER NOT NULL,
	created_by TEXT NOT NULL
);
CREATE INDEX incidents_starts ON incidents (starts);
CREATE TABLE incident_components (
	incident_id INTEGER NOT NULL REFERENCES incidents(id) ON DELETE CASCADE,
	component_id INTEGER NOT NULL REFERENCES status_components(id) ON DELETE CASCADE,
	PRIMARY KEY (incident_id, component_id)
);
CREATE TABLE incident_updates (
	id INTEGER PRIMARY KEY,
	incident_id INTEGER NOT NULL REFERENCES incidents(id) ON DELETE CASCADE,
	at INTEGER NOT NULL,
	status TEXT NOT NULL,
	body TEXT NOT NULL,
	created_by TEXT NOT NULL
);
CREATE TABLE status_subscribers (
	id INTEGER PRIMARY KEY,
	email TEXT NOT NULL UNIQUE,
	token_hash BLOB NOT NULL UNIQUE,
	confirmed INTEGER NOT NULL DEFAULT 0,
	incidents INTEGER NOT NULL DEFAULT 1,
	maintenance INTEGER NOT NULL DEFAULT 1,
	deployments INTEGER NOT NULL DEFAULT 0,
	created INTEGER NOT NULL
);
CREATE TABLE status_keys (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	key BLOB NOT NULL
);
CREATE TABLE status_slugs (
	slug TEXT PRIMARY KEY,
	org_id INTEGER NOT NULL UNIQUE
);
`,
	// 7: agents asked from the dashboard to move to the release the collector offers.
	`
CREATE TABLE agent_updates (
	source TEXT PRIMARY KEY,
	requested INTEGER NOT NULL,
	requested_by TEXT NOT NULL
);
`,
	// 8: a status page that lists the fleet by itself: on, it keeps a component for everything of the
	// chosen kinds (uptime checks and ECS services, by default) not matched by an exclude pattern.
	`
ALTER TABLE status_page ADD COLUMN auto INTEGER NOT NULL DEFAULT 0;
ALTER TABLE status_page ADD COLUMN auto_kinds TEXT NOT NULL DEFAULT 'probe,service';
ALTER TABLE status_page ADD COLUMN exclude TEXT NOT NULL DEFAULT '';
ALTER TABLE status_components ADD COLUMN auto INTEGER NOT NULL DEFAULT 0;
`,
	// 9: names people give things in the fleet (a source, probe:<check>, group:<group>), shown in place of
	// their own on the fleet, their pages and the status page.
	`
CREATE TABLE display_names (
	key TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	updated INTEGER NOT NULL,
	updated_by TEXT NOT NULL
);
`,
	// 10: what a read token may read (sources, deployments, comma-separated) and the deployment targets it
	// is kept to (none: every target). Tokens from before read sources only, as they did.
	`
ALTER TABLE read_tokens ADD COLUMN scopes TEXT NOT NULL DEFAULT 'sources';
ALTER TABLE read_tokens ADD COLUMN targets TEXT NOT NULL DEFAULT '';
`,
	// 11: when the deploy tool said the new version is live (booted and checked), while its window stays
	// open to settle.
	`
ALTER TABLE deployments ADD COLUMN live INTEGER;
`,
	// 12: the name each server reports for itself, and when it last did (package names). It is apart from
	// display_names because the server chooses it, and those go on the public status page.
	`
CREATE TABLE reported_names (
	source TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	seen INTEGER NOT NULL
);
`,
	// 13: the source groups a read token is kept to, comma-separated (none: every group). Tokens from
	// before read every group, as they did.
	`
ALTER TABLE read_tokens ADD COLUMN groups TEXT NOT NULL DEFAULT '';
`,
	// 14: deploy hooks (package deploy): URLs a service registers to hear before its target is deployed, each
	// call a window made to them, and when a window was ready (every hook answered or timed out). Windows
	// from before had no hooks, so they read as ready from their start.
	`
CREATE TABLE deploy_hooks (
	id TEXT PRIMARY KEY,
	target TEXT NOT NULL,
	url TEXT NOT NULL,
	secret TEXT NOT NULL,
	timeout_seconds INTEGER NOT NULL,
	on_timeout TEXT NOT NULL,
	created INTEGER NOT NULL,
	created_by TEXT NOT NULL
);
CREATE INDEX deploy_hooks_target ON deploy_hooks (target);
CREATE TABLE deployment_hook_calls (
	deployment_id TEXT NOT NULL REFERENCES deployments(id),
	hook_id TEXT NOT NULL,
	url TEXT NOT NULL,
	timeout_seconds INTEGER NOT NULL,
	on_timeout TEXT NOT NULL,
	state TEXT NOT NULL,
	status INTEGER,
	detail TEXT NOT NULL DEFAULT '',
	took_ms INTEGER,
	PRIMARY KEY (deployment_id, hook_id)
);
ALTER TABLE deployments ADD COLUMN ready INTEGER;
ALTER TABLE deployments ADD COLUMN hooks_failed TEXT NOT NULL DEFAULT '';
UPDATE deployments SET ready = started;
`,
	// 15: accounts linked to an OpenID Connect provider (package sso): the provider's issuer and its subject
	// for the person, one link per person and provider. Only the people database uses it.
	`
CREATE TABLE sso_links (
	issuer TEXT NOT NULL,
	subject TEXT NOT NULL,
	person_id INTEGER NOT NULL REFERENCES people(id) ON DELETE CASCADE,
	email TEXT NOT NULL DEFAULT '',
	created INTEGER NOT NULL,
	last_used INTEGER,
	PRIMARY KEY (issuer, subject),
	UNIQUE (person_id, issuer)
);
`,
	// 16: what an admin has said about one source: must_stay marks a host that should never stop, so it is
	// never retired and its going missing is an alarm. And the EC2 instance each host said it is (package
	// ec2watch), with whether EC2 has ever shown that instance to this collector: only then does an instance
	// EC2 no longer knows count as terminated.
	`
CREATE TABLE source_settings (
	source TEXT PRIMARY KEY,
	must_stay INTEGER NOT NULL DEFAULT 0,
	updated_by TEXT NOT NULL,
	updated INTEGER NOT NULL
);
CREATE TABLE ec2_instances (
	source TEXT PRIMARY KEY,
	instance_id TEXT NOT NULL,
	seen INTEGER NOT NULL DEFAULT 0,
	state TEXT NOT NULL DEFAULT '',
	updated INTEGER NOT NULL
);
`,
	// 17: alarm email no mail server has taken yet (package alarm): the latest word on each alarm that each
	// address is still to be told, and when it was last tried (0: not yet).
	`
CREATE TABLE unsent_alarm_mail (
	email TEXT NOT NULL,
	rule TEXT NOT NULL,
	key TEXT NOT NULL,
	source TEXT NOT NULL,
	what TEXT NOT NULL,
	value REAL,
	text TEXT NOT NULL DEFAULT '',
	queued INTEGER NOT NULL,
	tried INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (email, rule, key)
);
`,
}

// Version is the version Migrate brings a database to.
func Version() int { return len(migrations) }

// Migrate runs every migration past the database's version, each in a transaction of its own with the
// new version, so a failed one leaves the database at the version before it.
func Migrate(db *sql.DB) error {
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	for i := v; i < len(migrations); i++ {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, i+1)); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
	}
	return nil
}
