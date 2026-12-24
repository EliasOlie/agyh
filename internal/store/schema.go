package store

import (
	"context"
	"database/sql"
	"fmt"
)

// The full-text table is keyed by the session's rowid (sessions.rid), so
// replacing or deleting a session's text is a rowid lookup. Filtering an FTS5
// table by an UNINDEXED column is a full scan, which made indexing quadratic.
//
// rid is an INTEGER PRIMARY KEY on purpose: an implicit rowid may be
// renumbered by VACUUM, which would silently detach the full-text rows.
const schema = `
CREATE TABLE IF NOT EXISTS sessions (
	rid        INTEGER PRIMARY KEY,
	agent      TEXT NOT NULL,
	id         TEXT NOT NULL,
	title      TEXT NOT NULL DEFAULT '',
	preview    TEXT NOT NULL DEFAULT '',
	workspace  TEXT NOT NULL DEFAULT '',
	started_at INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL DEFAULT 0,
	messages   INTEGER NOT NULL DEFAULT 0,
	status     TEXT NOT NULL DEFAULT '',
	parent     TEXT NOT NULL DEFAULT '',
	path       TEXT NOT NULL DEFAULT '',
	mtime      INTEGER NOT NULL DEFAULT 0,
	origin     TEXT NOT NULL DEFAULT '',
	UNIQUE (agent, id)
);
CREATE INDEX IF NOT EXISTS sessions_updated ON sessions(updated_at DESC);
CREATE INDEX IF NOT EXISTS sessions_path ON sessions(path);
CREATE VIRTUAL TABLE IF NOT EXISTS sessions_fts USING fts5(
	title, workspace, body,
	tokenize = 'unicode61 remove_diacritics 2',
	prefix = '2 3 4'
);
CREATE TABLE IF NOT EXISTS projects (
	name        TEXT PRIMARY KEY,
	description TEXT NOT NULL DEFAULT '',
	created_at  INTEGER NOT NULL,
	color       TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS project_sessions (
	project  TEXT NOT NULL REFERENCES projects(name) ON DELETE CASCADE ON UPDATE CASCADE,
	agent    TEXT NOT NULL,
	id       TEXT NOT NULL,
	note     TEXT NOT NULL DEFAULT '',
	added_at INTEGER NOT NULL,
	PRIMARY KEY (project, agent, id)
);
CREATE INDEX IF NOT EXISTS project_sessions_session ON project_sessions(agent, id);
-- Tombstones remember deletions, so the vault (which merges by union) can't
-- bring a deleted project or a removed membership back. Newest change wins:
-- a tombstone removes what was created before it; recreating clears it.
CREATE TABLE IF NOT EXISTS project_tombstones (
	name       TEXT PRIMARY KEY,
	deleted_at INTEGER NOT NULL,
	synced     INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS membership_tombstones (
	project    TEXT NOT NULL,
	agent      TEXT NOT NULL,
	id         TEXT NOT NULL,
	removed_at INTEGER NOT NULL,
	synced     INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (project, agent, id)
);
CREATE TABLE IF NOT EXISTS pending_projects (
	agent     TEXT NOT NULL,
	workspace TEXT NOT NULL,
	project   TEXT NOT NULL REFERENCES projects(name) ON DELETE CASCADE ON UPDATE CASCADE,
	since     INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS telegram_msg_sessions (
	msg_id      INTEGER PRIMARY KEY,
	session_ref TEXT NOT NULL,
	created_at  INTEGER NOT NULL
);
-- Prompts you sent with /new or agyh new: they run headlessly, but you started them.
CREATE TABLE IF NOT EXISTS own_prompts (
	agent TEXT NOT NULL,
	hash  TEXT NOT NULL,
	PRIMARY KEY (agent, hash)
);
-- Phone messages waiting for a busy session on this machine.
CREATE TABLE IF NOT EXISTS followups (
	id         INTEGER PRIMARY KEY,
	agent      TEXT NOT NULL,
	session    TEXT NOT NULL,
	prompt     TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS telegram_sent_files (
	msg_id    INTEGER PRIMARY KEY,
	kind      TEXT NOT NULL DEFAULT 'file',
	sent_at   INTEGER NOT NULL,
	delete_at INTEGER NOT NULL DEFAULT 0
);
`

// schemaVersion bumps when the index layout changes. Projects are user data
// and always survive.
//
//   - v1 → v2: FTS gained a prefix index. Derived tables are dropped and the
//     next sync refills them from the agents.
//   - v2 → v3: FTS rows are keyed by sessions.rid. Migrated in place, text
//     included, because sessions restored from the vault ("archive:" paths)
//     are not re-read by a sync and would otherwise vanish from search.
const schemaVersion = 3

func migrate(db *sql.DB) error {
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	if v >= schemaVersion {
		return nil
	}
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var stmts []string
	if v == 2 && tableExists(ctx, tx, "sessions") {
		stmts = []string{
			// Free the index names (they follow a renamed table), then move the old tables aside.
			`DROP INDEX IF EXISTS sessions_updated`,
			`DROP INDEX IF EXISTS sessions_path`,
			`ALTER TABLE sessions RENAME TO sessions_v2`,
			`ALTER TABLE sessions_fts RENAME TO sessions_fts_v2`,
			schema,
			`INSERT INTO sessions (agent, id, title, preview, workspace, started_at, updated_at, messages, status, parent, path, mtime)
				SELECT agent, id, title, preview, workspace, started_at, updated_at, messages, status, parent, path, mtime
				FROM sessions_v2`,
			`INSERT INTO sessions_fts (rowid, title, workspace, body)
				SELECT s.rid, f.title, f.workspace, f.body
				FROM sessions_fts_v2 f JOIN sessions s ON s.agent = f.agent AND s.id = f.id`,
			`DROP TABLE sessions_fts_v2`,
			`DROP TABLE sessions_v2`,
		}
	} else {
		stmts = []string{`DROP TABLE IF EXISTS sessions_fts`, `DROP TABLE IF EXISTS sessions`}
	}
	stmts = append(stmts, fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion))
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func tableExists(ctx context.Context, tx *sql.Tx, name string) bool {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n)
	return err == nil && n > 0
}

// addColumns brings tables created by older versions up to date with
// additive changes (no rebuild, user data untouched).
func addColumns(db *sql.DB) error {
	if ok, err := hasColumn(db, "projects", "color"); err != nil {
		return err
	} else if !ok {
		if _, err := db.Exec(`ALTER TABLE projects ADD COLUMN color TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if ok, err := hasColumn(db, "sessions", "origin"); err != nil || ok {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, stmt := range []string{
		`ALTER TABLE sessions ADD COLUMN origin TEXT NOT NULL DEFAULT ''`,
		// The next sync reads every session again and fills it in.
		`UPDATE sessions SET mtime = 0`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func hasColumn(db *sql.DB, table, column string) (bool, error) {
	var n int
	err := db.QueryRow(`SELECT count(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&n)
	return n > 0, err
}
