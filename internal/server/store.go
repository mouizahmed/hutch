package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/names"
	"github.com/mouizahmed/hutch/internal/rpc"
)

const schema = `
CREATE TABLE IF NOT EXISTS workers (
	id            TEXT PRIMARY KEY,
	name          TEXT NOT NULL,
	class         TEXT NOT NULL DEFAULT '',
	version       TEXT NOT NULL DEFAULT '',
	created       TIMESTAMP NOT NULL,
	last_seen     TIMESTAMP NOT NULL,
	lost_notified INTEGER NOT NULL DEFAULT 0,
	cpus          INTEGER NOT NULL DEFAULT 0,
	mem_mib       INTEGER NOT NULL DEFAULT 0,
	arch          TEXT NOT NULL DEFAULT '',
	disk_bytes    INTEGER NOT NULL DEFAULT 0,
	gone          INTEGER NOT NULL DEFAULT 0,
	draining      INTEGER NOT NULL DEFAULT 0,
	linked        INTEGER NOT NULL DEFAULT 0,
	ssh           TEXT NOT NULL DEFAULT ''
);
-- The worker link's CA (its key sealed) and the address workers dial.
CREATE TABLE IF NOT EXISTS link (
	id      INTEGER PRIMARY KEY CHECK (id = 1),
	ca_cert BLOB NOT NULL,
	ca_key  BLOB NOT NULL,
	address TEXT NOT NULL,
	term    INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS link_tokens (
	hash    TEXT PRIMARY KEY,
	expires TIMESTAMP NOT NULL,
	used    TIMESTAMP,
	ssh     TEXT NOT NULL DEFAULT ''
);
-- The next ownership number at each term (durable.ManifestName).
CREATE TABLE IF NOT EXISTS owners (
	term INTEGER PRIMARY KEY,
	n    INTEGER NOT NULL
);
-- Environments the lead no longer has, and boxes (removedKey): a copy it had no
-- intent for, reported however much later, comes back as -returned, and nothing
-- comes back into an environment that's gone.
CREATE TABLE IF NOT EXISTS removed_boxes (
	box TEXT PRIMARY KEY
);
CREATE TABLE IF NOT EXISTS boxes (
	id          TEXT PRIMARY KEY,
	worker_id   TEXT NOT NULL REFERENCES workers(id),
	state       TEXT NOT NULL,
	image       TEXT NOT NULL,
	vcpus       INTEGER NOT NULL,
	mem_mib     INTEGER NOT NULL,
	generation  INTEGER NOT NULL,
	class       TEXT NOT NULL,
	reach_ip    TEXT NOT NULL DEFAULT '',
	created     TIMESTAMP NOT NULL,
	updated     TIMESTAMP NOT NULL,
	rev         INTEGER NOT NULL DEFAULT 0, -- api.Box.Rev
	state_since TIMESTAMP,
	path        TEXT NOT NULL DEFAULT '',
	threads     TEXT NOT NULL DEFAULT '',
	uploaded    INTEGER NOT NULL DEFAULT 0
);
-- What the lead began and hasn't recorded as finished (intents.go).
CREATE TABLE IF NOT EXISTS intents (
	id        TEXT PRIMARY KEY,
	kind      TEXT NOT NULL,
	target    TEXT NOT NULL,
	worker_id TEXT NOT NULL,
	payload   TEXT NOT NULL,
	created   TIMESTAMP NOT NULL
);
-- What failed or was skipped when a box was set up (api.Box.Warnings).
CREATE TABLE IF NOT EXISTS box_warnings (
	box_id  TEXT NOT NULL,
	warning TEXT NOT NULL,
	PRIMARY KEY (box_id, warning)
);
CREATE TABLE IF NOT EXISTS environments (
	id             TEXT PRIMARY KEY, -- immutable, env_<12 hex>
	slug           TEXT NOT NULL UNIQUE,
	name           TEXT NOT NULL DEFAULT '',
	config_version INTEGER NOT NULL DEFAULT 1,
	isolated       INTEGER NOT NULL DEFAULT 0,
	profile        TEXT NOT NULL DEFAULT '',
	github         TEXT NOT NULL DEFAULT '',
	peaks          TEXT NOT NULL DEFAULT '',
	version_in_use INTEGER NOT NULL DEFAULT 0, -- the template version new boxes start from
	last_version   INTEGER NOT NULL DEFAULT 0, -- the highest number a version had, also a removed one
	created        TIMESTAMP NOT NULL,
	config_changed TEXT NOT NULL DEFAULT '{}'
);
CREATE TABLE IF NOT EXISTS environment_repos (
	environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
	seq            INTEGER NOT NULL,
	repo           TEXT NOT NULL, -- host/owner/name
	path           TEXT NOT NULL, -- '.' or a subdirectory of /workspace
	ref            TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (environment_id, path),
	UNIQUE (environment_id, seq)
);
-- Every save of an environment's recipe; the newest is the one builds use.
CREATE TABLE IF NOT EXISTS recipe_revisions (
	environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
	revision       INTEGER NOT NULL,
	note           TEXT NOT NULL,
	digest         TEXT NOT NULL, -- of all its files, as templates.recipe_digest
	files          TEXT NOT NULL, -- path to content digest, as JSON
	created        TIMESTAMP NOT NULL,
	PRIMARY KEY (environment_id, revision)
);
CREATE TABLE IF NOT EXISTS recipe_contents (
	environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
	digest         TEXT NOT NULL,
	content        BLOB NOT NULL,
	PRIMARY KEY (environment_id, digest)
);
CREATE TABLE IF NOT EXISTS templates (
	environment_id TEXT NOT NULL REFERENCES environments(id),
	version        INTEGER NOT NULL,
	commits        TEXT NOT NULL DEFAULT '{}', -- repository path to commit, as JSON
	recipe_digest  TEXT NOT NULL DEFAULT '',
	config_version INTEGER NOT NULL DEFAULT 0,
	box_id         TEXT NOT NULL,
	vcpus          INTEGER NOT NULL,
	mem_mib        INTEGER NOT NULL,
	created        TIMESTAMP NOT NULL,
	params         TEXT NOT NULL DEFAULT '',
	image          TEXT NOT NULL DEFAULT '',
	agents         TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (environment_id, version)
);
-- What the server knows about a box beyond the worker's report.
CREATE TABLE IF NOT EXISTS box_meta (
	box_id         TEXT PRIMARY KEY REFERENCES boxes(id) ON DELETE CASCADE,
	environment_id TEXT NOT NULL,
	kind           TEXT NOT NULL DEFAULT '',
	commits        TEXT NOT NULL DEFAULT '{}',
	recipe_digest  TEXT NOT NULL DEFAULT '',
	config_version INTEGER NOT NULL DEFAULT 0,
	verified       INTEGER NOT NULL DEFAULT 0,
	secrets        TEXT NOT NULL DEFAULT '',
	version        INTEGER NOT NULL DEFAULT 0,
	image          TEXT NOT NULL DEFAULT '',
	agents         TEXT NOT NULL DEFAULT '',
	uid            TEXT NOT NULL DEFAULT '',
	owner          TEXT NOT NULL DEFAULT '',
	isolated       INTEGER NOT NULL DEFAULT 0,
	shared         TEXT NOT NULL DEFAULT '',
	desktop        INTEGER NOT NULL DEFAULT 0,
	github         TEXT NOT NULL DEFAULT '' -- what was chosen for a box outside an environment (githubAccounts.choose)
);
-- The user layer: "config" and one "credentials/<adapter>[/mcp]" part per login.
CREATE TABLE IF NOT EXISTS user_layer (
	part    TEXT PRIMARY KEY,
	version INTEGER NOT NULL,
	content BLOB NOT NULL,
	updated TIMESTAMP NOT NULL
);
-- The logins each box was granted, for pushing refreshed credentials to it.
CREATE TABLE IF NOT EXISTS box_credentials (
	box_id      TEXT PRIMARY KEY REFERENCES boxes(id) ON DELETE CASCADE,
	credentials TEXT NOT NULL
);
-- The newest backup the lead knows each box store has in the bucket (by its
-- prefix), so a restore never goes below it when newer manifests were deleted.
CREATE TABLE IF NOT EXISTS box_anchor (
	prefix TEXT PRIMARY KEY,
	owner  TEXT NOT NULL,
	gen    INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS box_git (
	box_id TEXT PRIMARY KEY REFERENCES boxes(id) ON DELETE CASCADE,
	branch TEXT NOT NULL,
	base   TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS thread_finishes (
	box_id   TEXT NOT NULL REFERENCES boxes(id) ON DELETE CASCADE,
	n        INTEGER NOT NULL,
	verdict  TEXT NOT NULL,
	attempts INTEGER NOT NULL,
	PRIMARY KEY (box_id, n)
);
CREATE TABLE IF NOT EXISTS box_network (
	box_id  TEXT PRIMARY KEY REFERENCES boxes(id) ON DELETE CASCADE,
	egress  TEXT NOT NULL DEFAULT '',
	domains TEXT NOT NULL DEFAULT '[]',
	inbound TEXT NOT NULL DEFAULT 'proxy',
	allow   TEXT NOT NULL DEFAULT '[]' -- network.allow
);
-- What only a snapshot has: the box it was saved from, and the disk it takes.
CREATE TABLE IF NOT EXISTS snapshots (
	box_id     TEXT PRIMARY KEY REFERENCES boxes(id) ON DELETE CASCADE,
	source     TEXT NOT NULL,
	size_bytes INTEGER NOT NULL
);
-- When the lead removes a box that was created with a ttl.
CREATE TABLE IF NOT EXISTS box_expiry (
	box_id  TEXT PRIMARY KEY REFERENCES boxes(id) ON DELETE CASCADE,
	expires TIMESTAMP NOT NULL
);
-- Until when a box is, or was last, kept awake (api.KeptUntilOff for "on").
CREATE TABLE IF NOT EXISTS box_awake (
	box_id TEXT PRIMARY KEY REFERENCES boxes(id) ON DELETE CASCADE,
	until  TIMESTAMP NOT NULL
);
-- A template version built again for another machine class, as its own box.
CREATE TABLE IF NOT EXISTS template_builds (
	environment_id TEXT NOT NULL,
	version    INTEGER NOT NULL,
	class      TEXT NOT NULL,
	box_id     TEXT NOT NULL,
	PRIMARY KEY (environment_id, version, class)
);
-- Workers holding a template version besides the one in boxes (boxes.worker_id).
CREATE TABLE IF NOT EXISTS version_copies (
	box_id    TEXT NOT NULL,
	worker_id TEXT NOT NULL,
	disk_only INTEGER NOT NULL DEFAULT 0, -- it lacks the memory
	PRIMARY KEY (box_id, worker_id)
);
-- An environment's secret files, encrypted with the server's secrets key.
CREATE TABLE IF NOT EXISTS environment_secrets (
	environment_id TEXT PRIMARY KEY REFERENCES environments(id) ON DELETE CASCADE,
	digest     TEXT NOT NULL,
	content    BLOB NOT NULL,
	updated    TIMESTAMP NOT NULL
);
CREATE TABLE IF NOT EXISTS configs (
	name    TEXT PRIMARY KEY,
	version INTEGER NOT NULL,
	content TEXT NOT NULL,
	updated TIMESTAMP NOT NULL
);
CREATE TABLE IF NOT EXISTS events (
	id      INTEGER PRIMARY KEY,
	ts      TIMESTAMP NOT NULL,
	box_id  TEXT NOT NULL DEFAULT '',
	kind    TEXT NOT NULL,
	message TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS api_tokens (
	id          TEXT PRIMARY KEY,
	name        TEXT NOT NULL,
	hash        TEXT NOT NULL UNIQUE,
	scopes      TEXT NOT NULL DEFAULT '[]',
	boxes       TEXT NOT NULL DEFAULT '[]',
	environment TEXT NOT NULL DEFAULT '',
	profiles    TEXT NOT NULL DEFAULT '', -- credential profiles it may use, as JSON; '' is all, '[]' none
	created     TIMESTAMP NOT NULL,
	expires     TIMESTAMP,
	last_used   TIMESTAMP,
	session     INTEGER NOT NULL DEFAULT 0, -- 1 is a browser signed in to the console
	parent      TEXT NOT NULL DEFAULT '', -- the key a session was signed in with
	browser     TEXT NOT NULL DEFAULT '', -- a session's User-Agent
	address     TEXT NOT NULL DEFAULT ''
);
-- Webhook endpoints (webhooks.go): the secret sealed with the store's key,
-- and the last delivery attempt.
CREATE TABLE IF NOT EXISTS webhooks (
	id          TEXT PRIMARY KEY,
	url         TEXT NOT NULL,
	events      TEXT NOT NULL DEFAULT '[]',
	secret      BLOB NOT NULL,
	created     TIMESTAMP NOT NULL,
	last_at     TIMESTAMP,
	last_status INTEGER NOT NULL DEFAULT 0,
	last_error  TEXT NOT NULL DEFAULT ''
);
-- Revocable links to one box port (shares.go): the
-- link's key and each browser grant it made are kept only as SHA-256 hashes.
CREATE TABLE IF NOT EXISTS port_shares (
	id        TEXT PRIMARY KEY,
	box_id    TEXT NOT NULL REFERENCES boxes(id) ON DELETE CASCADE,
	port      INTEGER NOT NULL,
	hash      TEXT NOT NULL UNIQUE,
	created   TIMESTAMP NOT NULL,
	expires   TIMESTAMP NOT NULL,
	last_used TIMESTAMP
);
CREATE TABLE IF NOT EXISTS share_grants (
	hash     TEXT PRIMARY KEY,
	share_id TEXT NOT NULL REFERENCES port_shares(id) ON DELETE CASCADE,
	created  TIMESTAMP NOT NULL
);
CREATE TABLE IF NOT EXISTS preview_ports (
	box_id   TEXT NOT NULL REFERENCES boxes(id) ON DELETE CASCADE,
	box_port INTEGER NOT NULL,
	port     INTEGER NOT NULL UNIQUE,
	PRIMARY KEY (box_id, box_port)
);
CREATE TABLE IF NOT EXISTS preview_turn (
	id   INTEGER PRIMARY KEY CHECK (id = 1),
	port INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS preview_grants (
	hash    TEXT PRIMARY KEY,
	box_id  TEXT NOT NULL REFERENCES boxes(id) ON DELETE CASCADE,
	port    INTEGER NOT NULL,
	token   TEXT NOT NULL,
	login   TEXT NOT NULL,
	tags    TEXT NOT NULL,
	expires TIMESTAMP NOT NULL
);
-- A create or fork's idempotency key, per token and operation: the request's
-- fingerprint and the result to return to a repeat of it.
CREATE TABLE IF NOT EXISTS idempotency_keys (
	token       TEXT NOT NULL,
	op          TEXT NOT NULL,
	key         TEXT NOT NULL,
	fingerprint TEXT NOT NULL,
	result      TEXT NOT NULL,
	created     TIMESTAMP NOT NULL,
	PRIMARY KEY (token, op, key)
);
-- Long box operations (ops.go).
CREATE TABLE IF NOT EXISTS operations (
	id             TEXT PRIMARY KEY,
	kind           TEXT NOT NULL,
	box            TEXT NOT NULL DEFAULT '',
	state          TEXT NOT NULL,
	started        TIMESTAMP NOT NULL,
	ended          TIMESTAMP,
	error          TEXT NOT NULL DEFAULT '',
	result         TEXT NOT NULL DEFAULT '',
	environment_id TEXT NOT NULL DEFAULT '',
	output         BLOB,
	owner          TEXT NOT NULL DEFAULT ''
);
-- Headless agent runs (runs.go). What was asked and what came of it are sealed.
CREATE TABLE IF NOT EXISTS runs (
	id           TEXT PRIMARY KEY,
	box_id       TEXT NOT NULL,
	conversation TEXT NOT NULL,
	agent        TEXT NOT NULL,
	session_id   TEXT NOT NULL,
	state        TEXT NOT NULL,
	exit_code    INTEGER,
	error        TEXT NOT NULL DEFAULT '',
	truncated    INTEGER NOT NULL DEFAULT 0,
	started      TIMESTAMP NOT NULL,
	ended        TIMESTAMP,
	prompt       BLOB NOT NULL,
	attachments  BLOB NOT NULL,
	events       BLOB
);
-- The lead's embedded Tailscale node (tailnet.go): a row means it's on. The
-- auth key and the node's own state (its keys) are sealed with the store's
-- key; both move with the database in a handover, so the new lead is the same
-- node under the same name.
CREATE TABLE IF NOT EXISTS tailnet (
	id          INTEGER PRIMARY KEY CHECK (id = 1),
	hostname    TEXT NOT NULL,
	control_url TEXT NOT NULL DEFAULT '',
	auth_key    BLOB
);
CREATE TABLE IF NOT EXISTS tailnet_state (
	key   TEXT PRIMARY KEY,
	value BLOB NOT NULL
);
-- Web Push (push.go): the machine's VAPID private key, and each subscribed
-- device's subscription (endpoint and keys), both sealed with the store's key
-- so they move with the database in a handover.
CREATE TABLE IF NOT EXISTS push_vapid (
	id  INTEGER PRIMARY KEY CHECK (id = 1),
	key BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS push_devices (
	id         TEXT PRIMARY KEY,
	name       TEXT NOT NULL,
	service    TEXT NOT NULL,
	sub        BLOB NOT NULL,
	created    TIMESTAMP NOT NULL,
	last_at    TIMESTAMP,
	last_error TEXT NOT NULL DEFAULT ''
);
-- Set while the bucket takes no writes: since when, and whether the user was told.
CREATE TABLE IF NOT EXISTS bucket_down (
	id    INTEGER PRIMARY KEY CHECK (id = 1),
	since TIMESTAMP NOT NULL,
	told  INTEGER NOT NULL DEFAULT 0
);
-- The bucket cleanup: when one last finished, and why the latest run failed.
-- since is when this database was made.
CREATE TABLE IF NOT EXISTS gc (
	id       INTEGER PRIMARY KEY CHECK (id = 1),
	since    TIMESTAMP NOT NULL,
	finished TIMESTAMP,
	error    TEXT NOT NULL DEFAULT ''
);
INSERT OR IGNORE INTO gc (id, since) VALUES (1, CURRENT_TIMESTAMP);
-- What was backed up when the bucket was left: until each is uploaded again,
-- only the old bucket has a backup of it.
CREATE TABLE IF NOT EXISTS left_boxes (
	box_id TEXT PRIMARY KEY REFERENCES boxes(id) ON DELETE CASCADE
);
-- The ID of the bucket that box_anchor, boxes.uploaded and gc are about.
CREATE TABLE IF NOT EXISTS bucket (
	id  INTEGER PRIMARY KEY CHECK (id = 1),
	uid TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS events_box_id ON events(box_id, id DESC);
CREATE INDEX IF NOT EXISTS boxes_worker_id ON boxes(worker_id);
CREATE INDEX IF NOT EXISTS box_meta_environment_id ON box_meta(environment_id);
CREATE INDEX IF NOT EXISTS template_builds_box_id ON template_builds(box_id);
CREATE INDEX IF NOT EXISTS runs_box_id ON runs(box_id, started DESC);
CREATE INDEX IF NOT EXISTS port_shares_box_id ON port_shares(box_id);
CREATE INDEX IF NOT EXISTS share_grants_share_id ON share_grants(share_id);
`

const (
	maxEvents        = 10000
	eventPruneStride = 500
)

type store struct {
	writeDB *sql.DB
	// A read in WAL mode doesn't wait for a commit, nor see it until it ends:
	// what decides a write by what it reads must read from writeDB.
	readDB readPool
	path   string
	// userKey seals the user layer, so a copy of the database alone doesn't expose credentials.
	userKey durable.Key
	// onChange is called after every write, for events; onLogin after a login's
	// stored values change.
	onChange, onLogin func()
	// configGen counts writes to the config documents, so parsed settings are
	// read again only after one.
	configGen atomic.Int64
	// access is what accessWatch hands out.
	accessMu sync.Mutex
	access   chan struct{}
	// eventInserts counts inserts into events to trigger periodic pruning.
	eventInserts atomic.Int64
	// heartbeats counts the rows changed only to say a machine was seen.
	heartbeats atomic.Int64
}

type readPool struct{ db *sql.DB }

func (r readPool) Query(query string, args ...any) (*sql.Rows, error) {
	return r.db.Query(query, args...)
}

func (r readPool) QueryRow(query string, args ...any) *sql.Row {
	return r.db.QueryRow(query, args...)
}

const readConns = 4

// The writer is closed last: SQLite checkpoints the WAL as the last connection
// closes, which a read-only one can't.
func (s *store) close() error {
	return errors.Join(s.readDB.db.Close(), s.writeDB.Close())
}

// trimWAL empties a WAL longer than limit. SQLite starts it over by itself only
// at a moment when nothing reads. It gives up on a read that doesn't end soon.
func (s *store) trimWAL(limit int64) {
	if fi, err := os.Stat(s.path + "-wal"); err != nil || fi.Size() < limit {
		return
	}
	ctx := context.Background()
	c, err := s.writeDB.Conn(ctx)
	if err != nil {
		return
	}
	defer c.Close()
	defer c.ExecContext(ctx, `PRAGMA busy_timeout=5000`)
	var busy, frames, done int
	if _, err = c.ExecContext(ctx, `PRAGMA busy_timeout=1000`); err == nil {
		err = c.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &done)
	}
	if err != nil || busy != 0 {
		log.Printf("database: its WAL couldn't be trimmed (busy %d): %v", busy, err)
	}
}

func (s *store) exec(query string, args ...any) (sql.Result, error) {
	res, err := s.writeDB.Exec(query, args...)
	if err == nil {
		s.changed()
	}
	return res, err
}

func (s *store) inTx(write func(*sql.Tx) error) error {
	tx, err := s.writeDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := write(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// onDisk is for secrets that can't be had again by asking, and for removals and
// changes that take access away. Its commit syncs the WAL, and with it every commit before.
func (s *store) onDisk(write func(*sql.Tx) error) error {
	ctx := context.Background()
	// SQLite can't change the pragma inside a transaction, and it's the
	// connection's.
	c, err := s.writeDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err := c.ExecContext(ctx, `PRAGMA synchronous=FULL`); err != nil {
		return err
	}
	defer c.ExecContext(ctx, `PRAGMA synchronous=NORMAL`)
	tx, err := c.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := write(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *store) execOnDisk(query string, args ...any) (res sql.Result, err error) {
	err = s.onDisk(func(tx *sql.Tx) error {
		res, err = tx.Exec(query, args...)
		return err
	})
	if err == nil {
		s.changed()
	}
	return res, err
}

func secretPart(part string) bool {
	if p, ok := strings.CutPrefix(part, profilePrefix); ok {
		_, rest, _ := strings.Cut(p, "/")
		return !strings.HasPrefix(rest, "models/") && !strings.HasPrefix(rest, "default-provider/")
	}
	return strings.HasPrefix(part, credentialsPrefix) || part == githubPart || part == profilesPart ||
		strings.HasPrefix(part, keysPrefix) && !strings.HasSuffix(part, "/mcp-source")
}

func (s *store) layerTx(parts []string, write func(*sql.Tx) error) error {
	if slices.ContainsFunc(parts, secretPart) {
		return s.onDisk(write)
	}
	return s.inTx(write)
}

func (s *store) changed() {
	if s.onChange != nil {
		s.onChange()
	}
}

const invalidateSecrets = `UPDATE box_meta SET secrets = json_set(secrets, '$.files', NULL),
	config_version = MIN(config_version, MAX(1, COALESCE((SELECT config_version - 1 FROM environments WHERE id = environment_id), 1)))`

func openStore(path string, userKey durable.Key) (*store, error) {
	// synchronous=NORMAL can't damage a database in WAL mode; a power cut can
	// lose its last commits.
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	for _, event := range []string{"INSERT", "UPDATE"} {
		if _, err := db.Exec(`CREATE TRIGGER IF NOT EXISTS box_secrets_after_` + event + ` AFTER ` + event + ` ON boxes
			WHEN NEW.state IN ('asleep', 'archived') BEGIN ` + invalidateSecrets + `
			WHERE box_id = NEW.id AND NEW.generation <= json_extract(NULLIF(secrets, ''), '$.generation'); END`); err != nil {
			db.Close()
			return nil, err
		}
	}
	// A read-only connection can't recover a WAL: the writer is opened first.
	read, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		db.Close()
		return nil, err
	}
	read.SetMaxOpenConns(readConns)
	read.SetMaxIdleConns(readConns)
	st := &store{writeDB: db, readDB: readPool{read}, path: path, userKey: userKey}
	// The count of inserts starts over with each start, which may never reach it.
	st.pruneEvents(maxEvents)
	return st, nil
}

type gcRecord struct {
	since, finished time.Time
	error           string
}

func (s *store) lastGC() (gcRecord, error) {
	var r gcRecord
	var finished sql.NullTime
	err := s.readDB.QueryRow(`SELECT since, finished, error FROM gc`).Scan(&r.since, &finished, &r.error)
	r.finished = finished.Time
	return r, err
}

func (s *store) gcEnded(failed error) {
	query, arg := `UPDATE gc SET finished = ?, error = ''`, any(time.Now().UTC())
	if failed != nil {
		query, arg = `UPDATE gc SET error = ?`, failed.Error()
	}
	if _, err := s.exec(query, arg); err != nil {
		log.Printf("gc: record: %v", err)
	}
}

func (s *store) bucketID() (id string, err error) {
	err = s.readDB.QueryRow(`SELECT uid FROM bucket`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return id, err
}

func (s *store) hadBucket() (had bool) {
	_ = s.readDB.QueryRow(`SELECT EXISTS (SELECT 1 FROM bucket)`).Scan(&had)
	return had
}

// resetForBucket forgets what was recorded of another bucket: kept, it would
// refuse restores as rolled back, and call boxes backed up that aren't.
func (s *store) resetForBucket(id string, purges []string) error {
	return s.onDisk(func(tx *sql.Tx) error {
		for _, query := range []string{`DELETE FROM box_anchor`, `DELETE FROM bucket_down`,
			`INSERT OR IGNORE INTO left_boxes SELECT id FROM boxes LEFT JOIN box_meta ON box_id = id
				WHERE uploaded > 0 AND COALESCE(kind, '') != '` + string(api.BoxDefault) + `'`,
			`UPDATE boxes SET uploaded = 0`,
			`UPDATE gc SET since = CURRENT_TIMESTAMP, finished = NULL, error = ''`} {
			if _, err := tx.Exec(query); err != nil {
				return err
			}
		}
		for _, purge := range purges {
			if _, err := tx.Exec(`DELETE FROM intents WHERE id = ?`, purge); err != nil {
				return err
			}
		}
		_, err := tx.Exec(`INSERT INTO bucket (id, uid) VALUES (1, ?) ON CONFLICT(id) DO UPDATE SET uid = excluded.uid`, id)
		return err
	})
}

func (s *store) diskOnlyCopies(worker string, boxes []api.Box) error {
	for _, b := range boxes {
		if b.State != api.BoxAsleep {
			if _, err := s.exec(`UPDATE version_copies SET disk_only = 1 WHERE box_id = ? AND worker_id = ?`, b.ID, worker); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *store) copiesOn(worker string) ([]string, error) {
	return queryAll(s.readDB, `SELECT box_id FROM version_copies WHERE worker_id = ?1
		AND box_id NOT IN (SELECT id FROM boxes WHERE worker_id = ?1)`,
		func(rows *sql.Rows) (string, error) {
			var box string
			err := rows.Scan(&box)
			return box, err
		}, worker)
}

// adoptVersions gives each template version whose machine is gone to one with a
// copy of its disk and memory: only a version's own machine uploads it.
func (s *store) adoptVersions() (to []string, err error) {
	err = s.inTx(func(tx *sql.Tx) error {
		left, err := queryAll(tx, `SELECT c.box_id, c.worker_id FROM version_copies c
			JOIN workers w ON w.id = c.worker_id AND w.gone = 0
			JOIN boxes b ON b.id = c.box_id JOIN box_meta m ON m.box_id = b.id AND m.kind = ?
			JOIN workers had ON had.id = b.worker_id AND had.gone = 1
			WHERE c.disk_only = 0 ORDER BY w.last_seen DESC`,
			func(rows *sql.Rows) (c [2]string, err error) {
				return c, rows.Scan(&c[0], &c[1])
			}, api.BoxVersion)
		if err != nil {
			return err
		}
		taken := map[string]bool{}
		for _, c := range left {
			box, worker := c[0], c[1]
			if taken[box] {
				continue
			}
			taken[box], to = true, append(to, worker)
			if _, err := tx.Exec(`UPDATE boxes SET worker_id = ?, rev = 0 WHERE id = ?`, worker, box); err != nil {
				return err
			}
			if _, err := tx.Exec(`DELETE FROM version_copies WHERE box_id = ? AND worker_id = ?`, box, worker); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil && len(to) > 0 {
		s.changed()
	}
	return to, err
}

// changes counts the rows the server has changed since it started, but for
// machines being seen, which alone is no reason for a backup.
func (s *store) changes() (int64, error) {
	var n int64
	err := s.writeDB.QueryRow(`SELECT total_changes()`).Scan(&n)
	return n - s.heartbeats.Load(), err
}

// backups counts what's uploaded: boxes and snapshots, but not ones still being
// made, and template versions, each with all its builds. A box that was never
// saved has nothing in the bucket, whatever its numbers say.
func (s *store) backups() (*api.Backups, error) {
	var out api.Backups
	boxes, err := s.boxes()
	if err != nil {
		return nil, err
	}
	for _, b := range boxes {
		c := &out.Boxes
		switch {
		case b.Creating != "" || !b.Kind.Yours():
			continue
		case b.Kind == api.BoxSnapshot:
			c = &out.Snapshots
		}
		c.Total++
		if b.Generation > 0 && b.Uploaded >= b.Generation {
			c.BackedUp++
		}
	}
	err = s.readDB.QueryRow(`SELECT count(*), COALESCE(sum(ok), 0) FROM (
		SELECT min(COALESCE(uploaded > 0 AND uploaded >= generation, 0)) AS ok FROM (
			SELECT environment_id, version, box_id FROM templates
			UNION ALL SELECT environment_id, version, box_id FROM template_builds) v
		LEFT JOIN boxes ON boxes.id = v.box_id GROUP BY environment_id, version)`).Scan(&out.TemplateVersions.Total, &out.TemplateVersions.BackedUp)
	return &out, err
}

// stillInOld counts what only a bucket that was left has a backup of.
func (s *store) stillInOld() (n int, err error) {
	err = s.readDB.QueryRow(`SELECT count(*) FROM left_boxes JOIN boxes ON id = box_id WHERE uploaded = 0`).Scan(&n)
	return n, err
}

func keepOld(n int) string {
	return fmt.Sprintf("Still to upload since the bucket changed: %d. Keep the old bucket until then.", n)
}

// bucketDown is since when the bucket has taken no writes, zero while it does,
// and whether the user was told.
func (s *store) bucketDown() (since time.Time, told bool, err error) {
	err = s.readDB.QueryRow(`SELECT since, told FROM bucket_down`).Scan(&since, &told)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return since, told, err
}

func (s *store) setBucketDown(since time.Time, told bool) error {
	_, err := s.exec(`INSERT OR REPLACE INTO bucket_down (id, since, told) VALUES (1, ?, ?)`, since.UTC(), told)
	return err
}

func (s *store) clearBucketDown() error {
	_, err := s.exec(`DELETE FROM bucket_down`)
	return err
}

// copyTo writes a consistent copy of the database to path. It reads over a
// connection of its own.
func (s *store) copyTo(ctx context.Context, path string) error {
	db, err := sql.Open("sqlite", "file:"+s.path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.ExecContext(ctx, `VACUUM INTO ?`, path)
	return err
}

func hashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func (s *store) ensureWorker(id, name string) error {
	now := time.Now().UTC()
	_, err := s.exec(`INSERT INTO workers (id, name, created, last_seen) VALUES (?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET name = excluded.name, gone = 0`, id, name, now, now)
	return err
}

func (s *store) setWorkerSSHIfEmpty(id, ssh string) error {
	_, err := s.exec(`UPDATE workers SET ssh = ? WHERE id = ? AND ssh = ''`, ssh, id)
	return err
}

func (s *store) setDraining(id string, on bool) error {
	res, err := s.exec(`UPDATE workers SET draining = ? WHERE id = ?`, on, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("no worker %s", id)
	}
	return nil
}

func (s *store) setWorkerGone(id string) error {
	_, err := s.setWorkersGone("id = ?", id)
	return err
}

// setEmptyWorkerGone is setWorkerGone for a machine with nothing left on it but
// template versions the bucket has, and nothing begun there.
func (s *store) setEmptyWorkerGone(id string) (gone bool, err error) {
	return s.setWorkersGone(`id = ?1
		AND NOT EXISTS (SELECT 1 FROM boxes LEFT JOIN box_meta ON box_id = id WHERE worker_id = ?1 AND (COALESCE(kind, '') != ?2 OR uploaded < generation))
		AND NOT EXISTS (SELECT 1 FROM intents WHERE worker_id = ?1 AND kind NOT IN (?3, ?4, ?5))`, id, api.BoxVersion, intentRemove, intentPurge, intentCopy)
}

func (s *store) setWorkersGone(condition string, args ...any) (bool, error) {
	var removed []string
	err := s.onDisk(func(tx *sql.Tx) error {
		var err error
		removed, err = queryAll(tx, `UPDATE workers SET gone = 1 WHERE `+condition+` RETURNING id`,
			func(rows *sql.Rows) (string, error) {
				var id string
				err := rows.Scan(&id)
				return id, err
			}, args...)
		if err != nil {
			return err
		}
		for _, id := range removed {
			if _, err := tx.Exec(`DELETE FROM configs WHERE name = ?`, machineDoc(id)); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil && len(removed) > 0 {
		s.configGen.Add(1)
		s.changed()
		return true, nil
	}
	return false, err
}

func (s *store) workerSeen(id string, w api.Worker) error {
	_, err := s.exec(`UPDATE workers SET class = ?, version = ?, cpus = ?, mem_mib = ?, arch = ?, disk_bytes = ?, last_seen = ?, lost_notified = 0 WHERE id = ?`,
		w.Class, w.Version, w.CPUs, w.MemMiB, w.Arch, w.Disk.Total, time.Now().UTC(), id)
	return err
}

func (s *store) setLostNotified(id string) error {
	_, err := s.exec(`UPDATE workers SET lost_notified = 1 WHERE id = ?`, id)
	return err
}

func (s *store) unnotifiedLostWorkers() ([]api.Worker, error) {
	return queryAll(s.readDB, `SELECT id, name, last_seen FROM workers WHERE linked = 1 AND gone = 0 AND lost_notified = 0`,
		func(rows *sql.Rows) (api.Worker, error) {
			var w api.Worker
			err := rows.Scan(&w.ID, &w.Name, &w.LastSeen)
			return w, err
		})
}

// workerReported records that a machine was heard from, so that one gone while
// the lead was down shows as offline since then.
func (s *store) workerReported(tx *sql.Tx, id string) error {
	// Counted first: were changes ever read too high, a backup would take the
	// next change for one it has. Too low only costs a backup.
	s.heartbeats.Add(1)
	res, err := tx.Exec(`UPDATE workers SET last_seen = ? WHERE id = ?`, time.Now().UTC(), id)
	var n int64
	if err == nil {
		n, err = res.RowsAffected()
	}
	s.heartbeats.Add(n - 1)
	return err
}

// querier is what reads rows: readDB, or a transaction.
type querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

func queryAll[T any](db querier, query string, scan func(*sql.Rows) (T, error), args ...any) ([]T, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *store) workers() ([]api.Worker, error) {
	return s.workerRecords(true)
}

func (s *store) listedWorkers() ([]api.Worker, error) {
	return s.workerRecords(false)
}

func (s *store) workerRecords(includeGone bool) ([]api.Worker, error) {
	return queryAll(s.readDB, `SELECT id, name, class, version, last_seen, cpus, mem_mib, arch, disk_bytes, gone, draining, ssh
		FROM workers WHERE ? OR gone = 0 ORDER BY created`,
		func(rows *sql.Rows) (api.Worker, error) {
			var w api.Worker
			err := rows.Scan(&w.ID, &w.Name, &w.Class, &w.Version, &w.LastSeen, &w.CPUs, &w.MemMiB, &w.Arch, &w.Disk.Total, &w.Gone, &w.Draining, &w.SSH)
			return w, err
		}, includeGone)
}

// putBoxSQL is the one place that orders what machines say about a box: the
// machine that has it can't replace what it said later (api.Box.Rev). A report
// (?1) also never moves a box.
const putBoxSQL = `
	INSERT INTO boxes (id, worker_id, state, image, vcpus, mem_mib, generation, uploaded, class, reach_ip, created, updated, state_since, rev)
	VALUES (?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12, ?13, ?13, ?14)
	ON CONFLICT(id) DO UPDATE SET worker_id = excluded.worker_id, state = excluded.state, generation = excluded.generation,
		uploaded = excluded.uploaded, vcpus = excluded.vcpus, mem_mib = excluded.mem_mib,
		class = excluded.class, reach_ip = excluded.reach_ip, updated = excluded.updated, rev = excluded.rev,
		state_since = CASE WHEN boxes.state = excluded.state THEN boxes.state_since ELSE excluded.updated END
	WHERE CASE WHEN boxes.worker_id = excluded.worker_id THEN excluded.rev >= boxes.rev ELSE NOT ?1 END`

func putBoxArgs(report bool, b api.Box, worker string, now time.Time) []any {
	return []any{report, b.ID, worker, b.State, b.Image, b.VCPUs, b.MemMiB, b.Generation, b.Uploaded, b.Class, b.ReachIP, b.Created, now, b.Rev}
}

func (s *store) putBox(b api.Box) error {
	_, err := s.exec(putBoxSQL, putBoxArgs(false, b, b.Worker, time.Now().UTC())...)
	return err
}

type reportedBox struct {
	prev    api.Box // as the lead had it
	known   bool    // whether it had it
	applied bool    // whether it holds what the report says
}

func (s *store) putReport(worker string, boxes []api.BoxReport, sameGit map[string]bool) ([]reportedBox, error) {
	tx, err := s.writeDB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := s.workerReported(tx, worker); err != nil {
		return nil, err
	}
	out := make([]reportedBox, len(boxes))
	events := 0
	for i, br := range boxes {
		b := br.Box
		b.Worker = worker
		r := &out[i]
		r.prev, err = boxIn(tx, b.ID)
		r.known = err == nil
		// Not adopted: it may be on its way out, or in, and only what a machine has
		// as it connects says which (reconcile).
		if !r.known {
			continue
		}
		if r.applied, err = putReportedBox(tx, b); err != nil {
			return nil, err
		}
		if !r.applied {
			continue
		}
		if r.prev.State != b.State {
			if err := addEvent(tx, b.ID, "state", string(b.State)); err == nil {
				events++
			}
		}
		if g := br.Git; g != nil {
			if !sameGit[b.ID] {
				if err := setGitStatus(tx, b.ID, *g); err != nil {
					log.Printf("git status of %s: %v", b.ID, err)
				}
			}
			// Seen while a copy was being set up, it's still the source's.
			if g.Branch != "" && r.prev.Branch != "" && g.Branch != r.prev.Branch && b.Creating == "" {
				setBoxGit(tx, b.ID, g.Branch, r.prev.Base)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	for range events {
		s.maybePruneEvents()
	}
	s.changed()
	return out, nil
}

// putReportedBox records a box as its machine's report has it, unless the lead
// has something newer, which it says by returning false. One that says what the
// lead has already, as most do, writes nothing.
func putReportedBox(tx *sql.Tx, b api.Box) (bool, error) {
	var same bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM boxes WHERE id = ? AND worker_id = ? AND state = ? AND vcpus = ? AND mem_mib = ?
		AND generation = ? AND uploaded = ? AND class = ? AND reach_ip = ? AND rev = ?)`,
		b.ID, b.Worker, b.State, b.VCPUs, b.MemMiB, b.Generation, b.Uploaded, b.Class, b.ReachIP, b.Rev).Scan(&same); err != nil || same {
		return same, err
	}
	res, err := tx.Exec(putBoxSQL, putBoxArgs(true, b, b.Worker, time.Now().UTC())...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *store) setBoxAsleep(id string) error {
	now := time.Now().UTC()
	_, err := s.exec(`UPDATE boxes SET state = ?1, updated = ?2,
		state_since = CASE WHEN state = ?1 THEN state_since ELSE ?2 END WHERE id = ?3`, api.BoxAsleep, now, id)
	return err
}

// putBoxExpiring is putBox and setBoxExpiry in one write, so the box is never
// seen without the expiry it was made with.
func (s *store) putBoxExpiring(b api.Box, expires time.Time) error {
	tx, err := s.writeDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	if _, err := tx.Exec(putBoxSQL, putBoxArgs(false, b, b.Worker, now)...); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO box_expiry (box_id, expires) VALUES (?, ?)`, b.ID, expires.UTC()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.changed()
	return nil
}

// warningsJSON scans a box's warnings, leaving none as nil.
type warningsJSON struct{ to *[]string }

func (w warningsJSON) Scan(v any) error {
	s, _ := v.(string)
	if s == "[]" {
		return nil
	}
	return json.Unmarshal([]byte(s), w.to)
}

func (s *store) addWarning(id, warning string) error {
	_, err := s.exec(`INSERT OR IGNORE INTO box_warnings (box_id, warning) VALUES (?, ?)`, id, warning)
	return err
}

// copyWarnings gives box to what box from's disk was set up without, in place
// of any it had under that name before.
func (s *store) copyWarnings(from, to string) error {
	if _, err := s.exec(`DELETE FROM box_warnings WHERE box_id = ?`, to); err != nil {
		return err
	}
	_, err := s.exec(`INSERT INTO box_warnings (box_id, warning) SELECT ?, warning FROM box_warnings WHERE box_id = ? ORDER BY rowid`, to, from)
	return err
}

func (s *store) versionWorkers(box string) ([]string, error) {
	return queryAll(s.readDB, `SELECT worker_id FROM boxes WHERE id = ? UNION SELECT worker_id FROM version_copies WHERE box_id = ?`,
		func(rows *sql.Rows) (string, error) {
			var w string
			err := rows.Scan(&w)
			return w, err
		}, box, box)
}

// putCopy records that a version is about to be copied to a machine, unless it's gone.
func (s *store) putCopy(in intent) error {
	res, err := s.execOnDisk(`INSERT OR REPLACE INTO intents (id, kind, target, worker_id, payload, created)
		SELECT ?, ?, id, ?, ?, ? FROM boxes WHERE id = ?`, in.id, in.kind, in.worker, in.payload(), time.Now().UTC(), in.target)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return cmp.Or(err, rpc.Errorf(rpc.NotFound, "it was deleted meanwhile"))
	}
	return nil
}

// copied records the copy that in began, unless its version was deleted meanwhile.
func (s *store) copied(in intent) error {
	err := s.inTx(func(tx *sql.Tx) error {
		res, err := tx.Exec(`DELETE FROM intents WHERE id = ?`, in.id)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return cmp.Or(err, rpc.Errorf(rpc.NotFound, "it was deleted meanwhile"))
		}
		_, err = tx.Exec(`INSERT OR IGNORE INTO version_copies (box_id, worker_id) VALUES (?, ?)`, in.target, in.worker)
		return err
	})
	if err == nil {
		s.changed()
	}
	return err
}

func (s *store) statesSince() (map[string]time.Time, error) {
	rows, err := s.readDB.Query(`SELECT id, state_since, updated FROM boxes`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var id string
		var since sql.NullTime
		var updated time.Time
		if err := rows.Scan(&id, &since, &updated); err != nil {
			return nil, err
		}
		if since.Valid {
			out[id] = since.Time
		} else {
			out[id] = updated
		}
	}
	return out, rows.Err()
}

// deleteBox forgets a box, saying why in its events. What its machine and the
// bucket have of it stays.
func (s *store) deleteBox(id, why string) error {
	_, err := s.decide(func(tx *sql.Tx) ([]intent, error) { return nil, deleteBoxIn(tx, id, why) })
	s.accessChanged()
	return err
}

func deleteBoxIn(tx *sql.Tx, id, why string) error {
	if b, err := boxIn(tx, id); err == nil {
		if err := markRemoved(tx, removedKey(b.UID, id)); err != nil {
			return err
		}
	}
	for _, q := range []string{
		`DELETE FROM version_copies WHERE box_id = ?`,
		`DELETE FROM boxes WHERE id = ?`,
		`DELETE FROM intents WHERE target = ? AND kind NOT IN ('` + intentRemove + `', '` + intentPurge + `')`,
		`DELETE FROM box_warnings WHERE box_id = ?`,
		`DELETE FROM runs WHERE box_id = ?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	return addEvent(tx, id, api.BoxRm, why)
}

// removedKey is what a removed box is remembered by: its bucket ID, or for one
// stored nowhere its name.
func removedKey(uid, id string) string {
	if strings.HasPrefix(uid, "b-") {
		return uid
	}
	return id
}

func markRemoved(tx *sql.Tx, box string) error {
	_, err := tx.Exec(`INSERT INTO removed_boxes (box) VALUES (?) ON CONFLICT(box) DO NOTHING`, box)
	return err
}

// removed reports whether the lead had box b, as a machine has it, or its
// environment, and no longer does.
func (s *store) removed(b api.Box) bool {
	var n int
	s.writeDB.QueryRow(`SELECT count(*) FROM removed_boxes WHERE box IN (?, ?)`, removedKey(b.UID, b.ID), b.Environment).Scan(&n)
	return n > 0
}

const boxSelect = `SELECT id, worker_id, state, boxes.image, vcpus, mem_mib, generation, uploaded, class, reach_ip, created,
	COALESCE(m.environment_id, ''), COALESCE(m.kind, ''), COALESCE(g.branch, ''), COALESCE(g.base, ''), path, threads,
	COALESCE(m.uid, ''), COALESCE(m.owner, ''), x.expires, COALESCE(m.config_version, 0),
	CASE c.stage WHEN '` + intentCreate + `' THEN '` + api.CreatingSetup + `' WHEN '` + intentOnCreate + `' THEN '` + api.CreatingOnCreate + `' ELSE '' END,
	(SELECT json_group_array(warning) FROM (SELECT warning FROM box_warnings WHERE box_id = boxes.id ORDER BY rowid)), COALESCE(m.desktop, 0), COALESCE(m.github, ''),
	k.until, CASE WHEN k.until IS NOT NULL AND state IN ('` + string(api.BoxAsleep) + `', '` + string(api.BoxArchived) + `') THEN
		COALESCE((SELECT message FROM events WHERE box_id = boxes.id AND kind = 'force-slept' AND ts >= boxes.state_since ORDER BY id DESC LIMIT 1), '') ELSE '' END
	FROM boxes LEFT JOIN box_meta m ON m.box_id = boxes.id LEFT JOIN box_git g ON g.box_id = boxes.id
	LEFT JOIN box_expiry x ON x.box_id = boxes.id LEFT JOIN box_awake k ON k.box_id = boxes.id
	LEFT JOIN (SELECT target, worker_id AS maker, kind AS stage FROM intents WHERE kind IN ('` + intentCreate + `', '` + intentOnCreate + `')) c
		ON c.target = boxes.id AND c.maker = boxes.worker_id`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanBox(s rowScanner) (api.Box, error) {
	var b api.Box
	var expires, awake sql.NullTime
	err := s.Scan(&b.ID, &b.Worker, &b.State, &b.Image, &b.VCPUs, &b.MemMiB, &b.Generation, &b.Uploaded, &b.Class, &b.ReachIP, &b.Created, &b.Environment, &b.Kind, &b.Branch, &b.Base, &b.Path, threadsJSON{&b.Threads}, &b.UID, &b.Owner, &expires, &b.ConfigVersion, &b.Creating, warningsJSON{&b.Warnings}, &b.Desktop, &b.GitHub, &awake, &b.AsleepWhy)
	if b.KeepAwake = api.KeepAwake(awake.Time); b.KeepAwake == "" {
		b.AsleepWhy = ""
	}
	if expires.Valid {
		t := expires.Time.UTC()
		b.Expires = &t
	}
	return b, err
}

func (s *store) box(id string) (api.Box, error) {
	return boxIn(s.readDB, id)
}

func boxIn(q querier, id string) (api.Box, error) {
	b, err := scanBox(q.QueryRow(boxSelect+` WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return b, rpc.Errorf(rpc.NotFound, "no box %q", id)
	}
	return b, err
}

func (s *store) boxes() ([]api.Box, error) {
	return queryAll(s.readDB, boxSelect+` ORDER BY created`, func(rows *sql.Rows) (api.Box, error) {
		return scanBox(rows)
	})
}

// syncWorkerBoxes replaces what the server knows about a worker's boxes and
// template version copies with what it has of those the lead knows.
func (s *store) syncWorkerBoxes(workerID string, boxes []api.Box, copies []string) error {
	tx, err := s.writeDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	keep := map[string]bool{}
	for _, b := range boxes {
		keep[b.ID] = true
	}
	// A build whose publish isn't settled keeps its record: the version takes it. So
	// does a box being made, which may be newer than the machine's list.
	rows, err := tx.Query(`SELECT id FROM boxes WHERE worker_id = ? AND id NOT IN (SELECT target FROM intents WHERE kind IN (?, ?))`, workerID, intentPublish, intentCreate)
	if err != nil {
		return err
	}
	var gone []string
	for rows.Next() {
		var id string
		rows.Scan(&id)
		if !keep[id] {
			gone = append(gone, id)
		}
	}
	rows.Close()
	for _, id := range gone {
		if _, err := tx.Exec(`DELETE FROM boxes WHERE id = ?`, id); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DELETE FROM version_copies WHERE worker_id = ?`, workerID); err != nil {
		return err
	}
	for _, id := range copies {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO version_copies (box_id, worker_id) VALUES (?, ?)`, id, workerID); err != nil {
			return err
		}
	}
	if len(boxes) > 0 {
		now := time.Now().UTC()
		for _, b := range boxes {
			// One gone by now was deleted since the machine's list was looked at.
			if have, err := boxIn(tx, b.ID); rpc.KindOf(err) == rpc.NotFound {
				continue
			} else if err != nil {
				return err
			} else if have.Worker != workerID && durable.OwnerLess(b.Owner, have.Owner) {
				continue // and moved off
			}
			if _, err := tx.Exec(putBoxSQL, putBoxArgs(false, b, workerID, now)...); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.changed()
	return nil
}

func (s *store) event(boxID, kind, msg string) {
	if err := addEvent(s.writeDB, boxID, kind, msg); err == nil {
		s.changed()
		s.maybePruneEvents()
	}
}

func (s *store) sealCommand(boxID string, argv []string) string {
	return string(s.userKey.Seal("event/"+boxID, []byte(strings.Join(argv, " "))))
}

// execer is what changes rows: writeDB, or a transaction.
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func addEvent(x execer, boxID, kind, msg string) error {
	_, err := x.Exec(`INSERT INTO events (ts, box_id, kind, message) VALUES (?, ?, ?, ?)`, time.Now().UTC(), boxID, kind, msg)
	return err
}

func (s *store) maybePruneEvents() {
	if s.eventInserts.Add(1)%eventPruneStride != 0 {
		return
	}
	s.pruneEvents(maxEvents)
}

func (s *store) pruneEvents(keep int) {
	var cutoff int64
	if err := s.readDB.QueryRow(`SELECT id FROM events ORDER BY id DESC LIMIT 1 OFFSET ?`, keep).Scan(&cutoff); err != nil {
		return
	}
	_, _ = s.writeDB.Exec(`DELETE FROM events WHERE id <= ?`, cutoff)
}

func (s *store) setThreads(box string, threads []api.Thread) error {
	data, err := json.Marshal(threads)
	if err != nil {
		return err
	}
	_, err = s.exec(`UPDATE boxes SET threads = ? WHERE id = ? AND threads != ?`, string(data), box, string(data))
	return err
}

type threadsJSON struct{ t *[]api.Thread }

func (j threadsJSON) Scan(v any) error {
	var data []byte
	switch v := v.(type) {
	case string:
		data = []byte(v)
	case []byte:
		data = v
	}
	if len(data) == 0 {
		*j.t = nil
		return nil
	}
	return json.Unmarshal(data, j.t)
}

func (s *store) config(name string) (api.ConfigDoc, error) {
	return configIn(s.readDB, name)
}

func configIn(q querier, name string) (api.ConfigDoc, error) {
	d := api.ConfigDoc{Name: name}
	err := q.QueryRow(`SELECT version, content FROM configs WHERE name = ?`, name).Scan(&d.Version, &d.Content)
	if errors.Is(err, sql.ErrNoRows) {
		return d, nil
	}
	return d, err
}

// putConfig writes a document if it is still at base; otherwise it returns the
// current one and conflict.
func (s *store) putConfig(name string, base int64, content string) (api.ConfigDoc, bool, error) {
	cur, next := api.ConfigDoc{Name: name}, api.ConfigDoc{Name: name, Version: base + 1, Content: content}
	err := s.onDisk(func(tx *sql.Tx) error {
		if id, ok := strings.CutPrefix(name, "machine/"); ok {
			var gone bool
			if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM workers WHERE id = ? AND gone = 1)`, id).Scan(&gone); err != nil {
				return err
			}
			if gone {
				return rpc.Errorf(rpc.NotFound, "no machine %q", id)
			}
		}
		err := tx.QueryRow(`SELECT version, content FROM configs WHERE name = ?`, name).Scan(&cur.Version, &cur.Content)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if cur.Version != base {
			return nil
		}
		_, err = tx.Exec(`INSERT INTO configs (name, version, content, updated) VALUES (?, ?, ?, ?)
			ON CONFLICT(name) DO UPDATE SET version = excluded.version, content = excluded.content, updated = excluded.updated`,
			name, next.Version, content, time.Now().UTC())
		return err
	})
	if err != nil {
		return cur, false, err
	}
	if cur.Version != base {
		return cur, true, nil
	}
	s.configGen.Add(1)
	s.accessChanged()
	s.changed()
	return next, false, nil
}

type boxMeta struct {
	environment   string
	commits       map[string]string // the commit of each repository, by path
	recipeDigest  string
	configVersion int
	kind          api.BoxKind
	uid           string // the box's name in the bucket; set once
	verified      bool
	secrets       secretRecord // the secret files Hutch put on its disk
	secretState   secretState
	version       int    // the template version a box was forked from
	image         string // a template box's image: what it was built from, pinned
	isolated      bool   // its disk never held the operator's logins or user layer
	agents        string // a template box's agent set key: what it was installed with
	desktop       bool   // its disk has one (agents.Desktop)
	shared        string // the default template a box outside an environment shares chunks with
	github        string // what was chosen for a box outside an environment (githubAccounts.choose); setBoxGitHub changes it
}

// errEnvironmentGone refuses a box in an environment that was deleted. Its delete
// looks for boxes there, and creates (putCreate), in the transaction that marks it,
// so one of the two always sees the other.
var errEnvironmentGone = rpc.Errorf(rpc.NotFound, "its environment was deleted")

const environmentGone = `SELECT 1 FROM removed_boxes WHERE box = `

// putMeta is the only way a box comes to be in an environment.
func (s *store) putMeta(box string, m boxMeta) error {
	err := putMetaIn(s.writeDB, box, m)
	if err == nil {
		s.changed()
	}
	return err
}

func putMetaIn(x execer, box string, m boxMeta) error {
	secrets := secretState{Known: m.secrets, Files: m.secrets}
	switch {
	case m.secrets == nil && m.secretState.Known != nil:
		secrets.Known = m.secretState.Known // of a source whose disk is uncertain
	case m.secrets == nil:
		secrets = secretState{Known: secretRecord{}, Files: secretRecord{}}
	}
	res, err := x.Exec(`INSERT INTO box_meta (box_id, environment_id, kind, commits, recipe_digest, config_version, verified, secrets, version, uid, isolated, shared, desktop, github)
		SELECT ?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12, ?13, ?14 WHERE NOT EXISTS (`+environmentGone+`?2)
		ON CONFLICT(box_id) DO UPDATE SET environment_id = excluded.environment_id, kind = excluded.kind,
			commits = excluded.commits, recipe_digest = excluded.recipe_digest, config_version = excluded.config_version,
			verified = excluded.verified, version = excluded.version,
			isolated = excluded.isolated, desktop = MAX(box_meta.desktop, excluded.desktop),
			shared = CASE WHEN excluded.shared = '' THEN box_meta.shared ELSE excluded.shared END,
			uid = CASE WHEN box_meta.uid = '' THEN excluded.uid ELSE box_meta.uid END`,
		box, m.environment, m.kind, encodeCommits(m.commits), m.recipeDigest, m.configVersion, m.verified, secrets.encode(), m.version, m.uid, m.isolated, m.shared, m.desktop, m.github)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return cmp.Or(err, errEnvironmentGone)
	}
	return nil
}

// setBoxSecrets records the secret files of a box, which putMeta sets only for
// a box it first records.
func (s *store) setBoxSecrets(box string, r secretState, requireRunning bool) error {
	res, err := s.execOnDisk(`UPDATE box_meta SET secrets = ? WHERE box_id = ?
		AND (NOT ? OR EXISTS (SELECT 1 FROM boxes WHERE id = box_id AND state = 'running'))`, r.encode(), box, requireRunning)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(err, fmt.Errorf("%s stopped or has no record to keep its secret files in", box))
	}
	return nil
}

func (s *store) nextOwner(term int64) (string, error) {
	var n int64
	err := s.writeDB.QueryRow(`INSERT INTO owners (term, n) VALUES (?, 1)
		ON CONFLICT(term) DO UPDATE SET n = owners.n + 1 RETURNING n`, term).Scan(&n)
	if err != nil {
		return "", err
	}
	s.changed()
	return durable.Owner(term, n), nil
}

func (s *store) setOwner(box, owner string) error {
	_, err := s.exec(`UPDATE box_meta SET owner = ? WHERE box_id = ?`, owner, box)
	return err
}

// term is the current lead term: the link's, or 0 before there is one.
func (s *store) term() int64 {
	var t int64
	s.readDB.QueryRow(`SELECT term FROM link WHERE id = 1`).Scan(&t)
	return t
}

func (s *store) setImage(box, image string) error {
	_, err := s.exec(`UPDATE box_meta SET image = ? WHERE box_id = ?`, image, box)
	return err
}

func (s *store) setAgents(box, key string) error {
	_, err := s.exec(`UPDATE box_meta SET agents = ? WHERE box_id = ?`, key, box)
	return err
}

func (s *store) setDesktop(box string) error {
	_, err := s.exec(`UPDATE box_meta SET desktop = 1 WHERE box_id = ?`, box)
	return err
}

func (s *store) setBoxGitHub(box, choice string) error {
	_, err := s.execOnDisk(`UPDATE box_meta SET github = ? WHERE box_id = ?`, choice, box)
	return err
}

func (s *store) meta(box string) (boxMeta, error) {
	var m boxMeta
	var commits, secrets string
	err := s.readDB.QueryRow(`SELECT environment_id, kind, commits, recipe_digest, config_version, verified, secrets, image, agents, uid, version, isolated, shared, desktop, github FROM box_meta WHERE box_id = ?`, box).
		Scan(&m.environment, &m.kind, &commits, &m.recipeDigest, &m.configVersion, &m.verified, &secrets, &m.image, &m.agents, &m.uid, &m.version, &m.isolated, &m.shared, &m.desktop, &m.github)
	if errors.Is(err, sql.ErrNoRows) {
		return m, nil
	}
	if err == nil {
		err = json.Unmarshal([]byte(commits), &m.commits)
	}
	if err == nil && secrets != "" {
		err = json.Unmarshal([]byte(secrets), &m.secretState)
		m.secrets = m.secretState.Files
	}
	return m, err
}

// encodeCommits is a commit per repository path as the database keeps it.
func encodeCommits(c map[string]string) string {
	if len(c) == 0 {
		return "{}"
	}
	data, _ := json.Marshal(c)
	return string(data)
}

func (s *store) environment(id string) (api.Environment, error) {
	e, err := s.environmentWhere(`id = ?`, id)
	if errors.Is(err, sql.ErrNoRows) {
		err = rpc.Errorf(rpc.NotFound, "no environment %s on the machine: add it first", id)
	}
	return e, err
}

func (s *store) environmentBySlug(slug string) (api.Environment, error) {
	e, err := s.environmentWhere(`slug = ?`, slug)
	if errors.Is(err, sql.ErrNoRows) {
		err = rpc.Errorf(rpc.NotFound, "no environment %q on the machine: add it first", slug)
	}
	return e, err
}

func (s *store) environmentWhere(where, value string) (api.Environment, error) {
	var e api.Environment
	var peaks string
	err := s.readDB.QueryRow(`SELECT id, slug, name, config_version, isolated, peaks, profile, github FROM environments WHERE `+where, value).
		Scan(&e.ID, &e.Slug, &e.Name, &e.ConfigVersion, &e.Isolated, &peaks, &e.Profile, &e.GitHub)
	if err != nil {
		return api.Environment{}, err
	}
	if peaks != "" {
		e.Peaks = &api.Peaks{}
		if err := json.Unmarshal([]byte(peaks), e.Peaks); err != nil {
			return e, err
		}
	}
	e.Repos, err = queryAll(s.readDB, `SELECT repo, path, ref FROM environment_repos WHERE environment_id = ? ORDER BY seq`,
		func(rows *sql.Rows) (api.EnvironmentRepo, error) {
			var r api.EnvironmentRepo
			return r, rows.Scan(&r.Repo, &r.Path, &r.Ref)
		}, e.ID)
	if e.Repos == nil {
		e.Repos = []api.EnvironmentRepo{} // [] over the API, not null
	}
	return e, err
}

func (s *store) environmentsWithRoot(repo string) ([]string, error) {
	return queryAll(s.readDB, `SELECT environment_id FROM environment_repos WHERE path = ? AND repo = ? COLLATE NOCASE ORDER BY environment_id`,
		func(rows *sql.Rows) (string, error) {
			var id string
			return id, rows.Scan(&id)
		}, api.RootPath, repo)
}

// Categories of change to what an environment's boxes are set up with. Repos and
// recipe are on a box's disk: only a rebuild brings them to it.
const (
	changedRepos    = "repos"
	changedRecipe   = "recipe"
	changedSecrets  = "secrets"
	changedSettings = "settings"
)

func bumpConfig(tx *sql.Tx, environment string, categories ...string) error {
	set, args := "config_changed", []any{}
	for _, c := range categories {
		set += ", '$.' || ?, config_version + 1"
		args = append(args, c)
	}
	res, err := tx.Exec(`UPDATE environments SET config_changed = json_set(`+set+`), config_version = config_version + 1 WHERE id = ?`, append(args, environment)...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return rpc.Errorf(rpc.NotFound, "no environment %s on the machine: add it first", environment)
	}
	return nil
}

// configChanged is the config_version at which each category last changed.
func (s *store) configChanged(environment string) (map[string]int, error) {
	var data string
	if err := s.readDB.QueryRow(`SELECT config_changed FROM environments WHERE id = ?`, environment).Scan(&data); err != nil {
		return nil, err
	}
	out := map[string]int{}
	return out, json.Unmarshal([]byte(data), &out)
}

// configChangedFor is configChanged without the recipe when t has the current one.
func (s *store) configChangedFor(environment string, t api.Template) (map[string]int, error) {
	changed, err := s.configChanged(environment)
	if err != nil || t.Version == 0 {
		return changed, err
	}
	r, err := s.recipe(environment, 0)
	if r.digest == t.RecipeDigest {
		delete(changed, changedRecipe)
	}
	return changed, err
}

// editEnvironment runs edit in a transaction and counts the categories of
// change it reports, or does neither.
func (s *store) editEnvironment(environment string, edit func(*sql.Tx) ([]string, error)) error {
	return s.editEnvironmentIn(s.inTx, environment, edit)
}

func (s *store) editEnvironmentIn(in func(func(*sql.Tx) error) error, environment string, edit func(*sql.Tx) ([]string, error)) error {
	err := in(func(tx *sql.Tx) error {
		changed, err := edit(tx)
		if err != nil || len(changed) == 0 {
			return err
		}
		return bumpConfig(tx, environment, changed...)
	})
	if err == nil {
		s.changed()
	}
	return err
}

func (s *store) setEnvironmentRepos(id string, repos []api.EnvironmentRepo) error {
	return s.editEnvironment(id, func(tx *sql.Tx) ([]string, error) {
		if _, err := tx.Exec(`DELETE FROM environment_repos WHERE environment_id = ?`, id); err != nil {
			return nil, err
		}
		return []string{changedRepos}, insertEnvironmentRepos(tx, id, repos)
	})
}

func insertEnvironmentRepos(tx *sql.Tx, id string, repos []api.EnvironmentRepo) error {
	for i, r := range repos {
		if _, err := tx.Exec(`INSERT INTO environment_repos (environment_id, seq, repo, path, ref) VALUES (?, ?, ?, ?, ?)`, id, i, r.Repo, r.Path, r.Ref); err != nil {
			return err
		}
	}
	return nil
}

// repoUsers is the slugs of the environments that have each repository, by its
// lowercased ID, and the repositories that are one's root.
func (s *store) repoUsers() (users map[string][]string, roots map[string]bool, err error) {
	rows, err := s.readDB.Query(`SELECT lower(r.repo), e.slug, max(r.path = ?) FROM environment_repos r JOIN environments e ON e.id = r.environment_id
		GROUP BY lower(r.repo), e.slug ORDER BY e.slug`, api.RootPath)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	users, roots = map[string][]string{}, map[string]bool{}
	for rows.Next() {
		var repo, slug string
		var root bool
		if err := rows.Scan(&repo, &slug, &root); err != nil {
			return nil, nil, err
		}
		users[repo] = append(users[repo], slug)
		roots[repo] = roots[repo] || root
	}
	return users, roots, rows.Err()
}

// setEnvironmentProfile sets the credential profile an environment's boxes take; ""
// is the default profile.
func (s *store) setEnvironmentProfile(id, profile string) error {
	return s.setEnvironment(id, "profile", profile)
}

// setEnvironmentGitHub sets the GitHub account an environment's boxes use; "" is none.
func (s *store) setEnvironmentGitHub(id, login string) error {
	return s.setEnvironment(id, "github", login)
}

func (s *store) setEnvironment(id, column, value string) error {
	return s.editEnvironmentIn(s.onDisk, id, func(tx *sql.Tx) ([]string, error) {
		res, err := tx.Exec(`UPDATE environments SET `+column+` = ? WHERE id = ? AND `+column+` != ?`, value, id, value)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			return []string{changedSettings}, nil
		}
		var there int
		if err := tx.QueryRow(`SELECT count(*) FROM environments WHERE id = ?`, id).Scan(&there); err != nil {
			return nil, err
		}
		if there == 0 {
			return nil, rpc.Errorf(rpc.NotFound, "no environment %s on the machine: add it first", id)
		}
		return nil, nil
	})
}

// environmentAccounts is every environment's GitHub account, "" for none.
func (s *store) environmentAccounts() (map[string]string, error) {
	rows, err := s.readDB.Query(`SELECT id, github FROM environments`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, login string
		if err := rows.Scan(&id, &login); err != nil {
			return nil, err
		}
		out[id] = login
	}
	return out, rows.Err()
}

// renameProfile moves a profile's parts (put and del), the grants of its boxes,
// its environments and the API tokens limited to it to its new name, all or nothing.
func (s *store) renameProfile(from, to string, put map[string][]byte, del []string, grants map[string][]string) error {
	return s.moveLayerParts(put, del, func(tx *sql.Tx) error {
		for box, creds := range grants {
			data, _ := json.Marshal(creds)
			if _, err := tx.Exec(`UPDATE box_credentials SET credentials = ? WHERE box_id = ?`, string(data), box); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`UPDATE environments SET profile = ? WHERE profile = ?`, to, from); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE api_tokens SET profiles =
			(SELECT json_group_array(CASE value WHEN ?1 THEN ?2 ELSE value END) FROM json_each(profiles))
			WHERE instr(profiles, json_quote(?1))`, from, to)
		return err
	})
}

// removeProfile deletes a profile's parts and takes it off the API tokens
// limited to it, with the catalog that no longer has it, all or nothing. A
// token's list may end up empty, which allows no profile.
func (s *store) removeProfile(name string, catalog []byte, del []string) error {
	return s.moveLayerParts(map[string][]byte{profilesPart: catalog}, del, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE api_tokens SET profiles =
			(SELECT json_group_array(value) FROM json_each(profiles) WHERE value != ?1)
			WHERE instr(profiles, json_quote(?1))`, name)
		return err
	})
}

func (s *store) environmentsWithProfile(profile string) ([]string, error) {
	return queryAll(s.readDB, `SELECT id FROM environments WHERE profile = ?`, func(rows *sql.Rows) (string, error) {
		var id string
		return id, rows.Scan(&id)
	}, profile)
}

func (s *store) setPeaks(id string, p api.Peaks) error {
	data, _ := json.Marshal(p)
	_, err := s.exec(`UPDATE environments SET peaks = ? WHERE id = ?`, string(data), id)
	return err
}

// addEnvironment registers e under a new ID and the first free slug from
// e.Slug, e.Slug-2, ...
func (s *store) addEnvironment(e api.Environment, asked bool) (api.Environment, error) {
	if e.ID == "" { // tests name their own
		e.ID = "env_" + randomHex(6)
	}
	e.ConfigVersion = 1
	base := e.Slug
	tx, err := s.writeDB.Begin()
	if err != nil {
		return api.Environment{}, err
	}
	defer tx.Rollback()
	// A slug made up here passes over those whose box names are in use.
	used, err := takenSlugs(tx)
	if err != nil {
		return api.Environment{}, err
	}
	for n := 1; ; n++ {
		if n > 1 {
			e.Slug = names.Fit(base, fmt.Sprintf("-%d", n), maxSlug)
		}
		if box := used[e.Slug]; box != "" {
			if asked {
				return api.Environment{}, errSlugTaken(e.Slug, box)
			}
			continue
		}
		name := e.Name
		if name == "" {
			name = e.Slug
		}
		_, err = tx.Exec(`INSERT INTO environments (id, slug, name, config_version, isolated, created) VALUES (?, ?, ?, ?, ?, ?)`,
			e.ID, e.Slug, name, e.ConfigVersion, e.Isolated, time.Now().UTC())
		if err == nil {
			e.Name = name
			break
		}
		var se *sqlite.Error
		if !errors.As(err, &se) || se.Code() != sqlite3.SQLITE_CONSTRAINT_UNIQUE || n > 100 {
			return api.Environment{}, err
		}
	}
	if err := insertEnvironmentRepos(tx, e.ID, e.Repos); err != nil {
		return api.Environment{}, err
	}
	if err := tx.Commit(); err != nil {
		return api.Environment{}, err
	}
	s.changed()
	return e, nil
}

// resetConfigVersion makes a new environment's config, recipe included, its first.
func (s *store) resetConfigVersion(id string) error {
	_, err := s.exec(`UPDATE environments SET config_version = 1, config_changed = '{}' WHERE id = ?`, id)
	return err
}

// updateEnvironment writes the settings an edit of an environment can change,
// and counts a change of isolation. An isolated one has no
// GitHub account or credential profile.
func (s *store) updateEnvironment(e api.Environment) error {
	err := s.editEnvironment(e.ID, func(tx *sql.Tx) ([]string, error) {
		var slug, profile, github string
		var isolated bool
		if err := tx.QueryRow(`SELECT slug, isolated, profile, github FROM environments WHERE id = ?`, e.ID).Scan(&slug, &isolated, &profile, &github); err != nil {
			return nil, err
		}
		if slug != e.Slug {
			taken, err := takenSlugs(tx)
			if err != nil {
				return nil, err
			}
			if box := taken[e.Slug]; box != "" {
				return nil, errSlugTaken(e.Slug, box)
			}
		}
		var changed []string
		if isolated != e.Isolated {
			changed = append(changed, changedSettings)
		}
		if e.Isolated {
			profile, github = "", ""
		}
		_, err := tx.Exec(`UPDATE environments SET name = ?, slug = ?, isolated = ?, profile = ?, github = ? WHERE id = ?`,
			e.Name, e.Slug, e.Isolated, profile, github, e.ID)
		return changed, err
	})
	var se *sqlite.Error
	if errors.As(err, &se) && se.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE {
		return rpc.Errorf(rpc.Conflict, "the slug %q is taken", e.Slug)
	}
	return err
}

// recordVersion records that b is the version, or the version's build for another
// class, that in began to publish, with what was recorded of the build it was. An
// error of a kind says that it can't be, ever.
func (s *store) recordVersion(in intent, b api.Box) error {
	v := in.Publish
	built, err := s.meta(in.target)
	if err != nil {
		return err
	}
	_, err = s.decide(func(tx *sql.Tx) ([]intent, error) {
		if _, begun, err := publishOf(tx, in.target); err != nil || !begun {
			return nil, cmp.Or(err, rpc.Errorf(rpc.NotFound, "%s was deleted while it was being published", in.target))
		}
		var taken, version bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM boxes WHERE id = ?),
			EXISTS (SELECT 1 FROM templates WHERE environment_id = ? AND version = ?)`, v.Box, v.Environment, v.Version).Scan(&taken, &version); err != nil {
			return nil, err
		}
		if taken || version != (v.Class != "") {
			return nil, rpc.Errorf(rpc.Conflict, "template v%d was published or removed meanwhile", v.Version)
		}
		if _, err := tx.Exec(putBoxSQL, putBoxArgs(false, b, b.Worker, time.Now().UTC())...); err != nil {
			return nil, err
		}
		if err := putMetaIn(tx, v.Box, boxMeta{environment: v.Environment, kind: api.BoxVersion, commits: v.Commits, recipeDigest: v.RecipeDigest,
			configVersion: v.ConfigVersion, uid: in.UID, secrets: built.secrets, isolated: built.isolated, desktop: built.desktop}); err != nil {
			return nil, err
		}
		for _, q := range []string{
			`INSERT INTO box_credentials (box_id, credentials) SELECT ?, credentials FROM box_credentials WHERE box_id = ?`,
			`INSERT OR IGNORE INTO box_warnings (box_id, warning) SELECT ?, warning FROM box_warnings WHERE box_id = ? ORDER BY rowid`,
		} {
			if _, err := tx.Exec(q, v.Box, in.target); err != nil {
				return nil, err
			}
		}
		// A refresh takes its version's place only while that one is still in use.
		if v.Refreshes > 0 {
			var used bool
			if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM environments WHERE id = ? AND version_in_use = ?)`, v.Environment, v.Refreshes).Scan(&used); err != nil || !used {
				return nil, cmp.Or(err, errSuperseded)
			}
		}
		if v.Class != "" {
			err = addTemplateBuild(tx, v.Environment, v.Version, v.Class, v.Box)
		} else {
			t := v.Template
			t.VCPUs, t.MemMiB, t.Agents = b.VCPUs, b.MemMiB, v.Agents
			err = errors.Join(addTemplate(tx, t), setTemplateParams(tx, v.Environment, v.Version, v.Params))
		}
		if err != nil {
			return nil, err
		}
		return nil, deleteBoxIn(tx, in.target, "published as "+v.Box)
	})
	return err
}

func addTemplate(x execer, t api.Template) error {
	_, err := x.Exec(`INSERT INTO templates (environment_id, version, commits, recipe_digest, config_version, box_id, vcpus, mem_mib, created, image, agents) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.Environment, t.Version, encodeCommits(t.Commits), t.RecipeDigest, t.ConfigVersion, t.Box, t.VCPUs, t.MemMiB, t.Created, t.Image, t.Agents)
	if err != nil {
		return err
	}
	// A publish finished late, after a newer one, doesn't take over.
	_, err = x.Exec(`UPDATE environments SET version_in_use = ?1, last_version = ?1 WHERE id = ?2 AND last_version < ?1`, t.Version, t.Environment)
	return err
}

// versionInUse is the one of an environment's versions that new boxes start from,
// version 0 for none.
func versionInUse(versions []api.Template) api.Template {
	if i := slices.IndexFunc(versions, func(t api.Template) bool { return t.InUse }); i >= 0 {
		return versions[i]
	}
	return api.Template{}
}

func (s *store) templateInUse(environment string) (api.Template, error) {
	versions, err := s.templates(environment)
	return versionInUse(versions), err
}

// templates lists an environment's versions, newest first.
func (s *store) templates(environment string) ([]api.Template, error) {
	return queryAll(s.readDB, `SELECT version, commits, recipe_digest, config_version, box_id, vcpus, mem_mib, created, image, agents,
		(SELECT COALESCE(MAX(revision), 0) FROM recipe_revisions r WHERE r.environment_id = t.environment_id AND r.digest = t.recipe_digest AND r.created <= t.created),
		EXISTS (SELECT 1 FROM environments e WHERE e.id = t.environment_id AND e.version_in_use = t.version)
		FROM templates t WHERE environment_id = ? ORDER BY version DESC`,
		func(rows *sql.Rows) (api.Template, error) {
			t := api.Template{Environment: environment}
			var commits string
			err := rows.Scan(&t.Version, &commits, &t.RecipeDigest, &t.ConfigVersion, &t.Box, &t.VCPUs, &t.MemMiB, &t.Created, &t.Image, &t.Agents, &t.RecipeRevision, &t.InUse)
			if err == nil {
				err = json.Unmarshal([]byte(commits), &t.Commits)
			}
			return t, err
		}, environment)
}

type layerPart struct {
	version int64
	content []byte
	updated time.Time
}

func (s *store) layerPart(part string) (layerPart, error) {
	var p layerPart
	err := s.readDB.QueryRow(`SELECT version, content, updated FROM user_layer WHERE part = ?`, part).Scan(&p.version, &p.content, &p.updated)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	p.content, err = s.userKey.Open("user/"+part, p.content)
	return p, err
}

func prefixUpperBound(prefix string) (string, bool) {
	b := []byte(prefix)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xff {
			b[i]++
			return string(b[:i+1]), true
		}
	}
	return "", false
}

func (s *store) layerParts(prefix string) (map[string]layerPart, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if upper, ok := prefixUpperBound(prefix); ok {
		rows, err = s.readDB.Query(`SELECT part, version, content, updated FROM user_layer WHERE part >= ? AND part < ?`, prefix, upper)
	} else {
		rows, err = s.readDB.Query(`SELECT part, version, content, updated FROM user_layer WHERE part >= ?`, prefix)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]layerPart{}
	for rows.Next() {
		var name string
		var p layerPart
		if err := rows.Scan(&name, &p.version, &p.content, &p.updated); err != nil {
			return nil, err
		}
		if p.content, err = s.userKey.Open("user/"+name, p.content); err != nil {
			return nil, err
		}
		out[name] = p
	}
	return out, rows.Err()
}

// putLayerPart writes a part if it is still at base (base < 0: unconditionally).
func (s *store) putLayerPart(part string, base int64, content []byte) (int64, bool, error) {
	return s.putLayerPartWith(part, base, content, nil)
}

// putLayerPartWith is putLayerPart that also writes also's parts, unversioned,
// in the same transaction: a part stored in pieces stays whole.
func (s *store) putLayerPartWith(part string, base int64, content []byte, also map[string][]byte) (int64, bool, error) {
	var cur int64
	conflict := false
	err := s.layerTx(append(slices.Collect(maps.Keys(also)), part), func(tx *sql.Tx) error {
		err := tx.QueryRow(`SELECT version FROM user_layer WHERE part = ?`, part).Scan(&cur)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if base >= 0 && cur != base {
			conflict = true
			return nil
		}
		_, err = tx.Exec(`INSERT INTO user_layer (part, version, content, updated) VALUES (?, ?, ?, ?)
			ON CONFLICT(part) DO UPDATE SET version = excluded.version, content = excluded.content, updated = excluded.updated`,
			part, cur+1, s.userKey.Seal("user/"+part, content), time.Now().UTC())
		if err != nil {
			return err
		}
		for name, c := range also {
			if _, err = tx.Exec(`INSERT INTO user_layer (part, version, content, updated) VALUES (?, 1, ?, ?)
				ON CONFLICT(part) DO UPDATE SET version = user_layer.version + 1, content = excluded.content, updated = excluded.updated`,
				name, s.userKey.Seal("user/"+name, c), time.Now().UTC()); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, false, err
	}
	if conflict {
		return cur, true, nil
	}
	s.loginChanged(part)
	return cur + 1, false, nil
}

// loginChanged calls onLogin when part holds a login: refresh tokens rotate, so
// a backup from before the change would bring back a dead login.
func (s *store) loginChanged(parts ...string) {
	for _, p := range parts {
		if (strings.HasPrefix(p, credentialsPrefix) || strings.HasPrefix(p, keysPrefix) || strings.HasPrefix(p, profilePrefix) || p == githubPart) && s.onLogin != nil {
			s.onLogin()
			return
		}
	}
}

func (s *store) deleteLayerParts(parts []string) error {
	return s.moveLayerParts(nil, parts, nil)
}

// moveLayerParts writes and deletes parts, and makes any more changes, in one
// transaction.
func (s *store) moveLayerParts(put map[string][]byte, del []string, more func(*sql.Tx) error) error {
	names := append(slices.Collect(maps.Keys(put)), del...)
	now := time.Now().UTC()
	err := s.layerTx(names, func(tx *sql.Tx) error {
		for _, part := range del {
			if _, err := tx.Exec(`DELETE FROM user_layer WHERE part = ?`, part); err != nil {
				return err
			}
		}
		for part, content := range put {
			if _, err := tx.Exec(`INSERT INTO user_layer (part, version, content, updated) VALUES (?, 1, ?, ?)
				ON CONFLICT(part) DO UPDATE SET version = user_layer.version + 1, content = excluded.content, updated = excluded.updated`,
				part, s.userKey.Seal("user/"+part, content), now); err != nil {
				return err
			}
		}
		if more != nil {
			return more(tx)
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.changed()
	s.loginChanged(names...)
	return nil
}

func (s *store) deleteLayerPart(part string) error {
	if secretPart(part) {
		_, err := s.execOnDisk(`DELETE FROM user_layer WHERE part = ?`, part)
		return err
	}
	_, err := s.exec(`DELETE FROM user_layer WHERE part = ?`, part)
	return err
}

// putLayerParts commits related encrypted parts together. In particular, a
// refresh's credential files and proxy aliases must survive or roll back as one.
func (s *store) putLayerParts(parts map[string][]byte) error {
	names := slices.Collect(maps.Keys(parts))
	now := time.Now().UTC()
	err := s.layerTx(names, func(tx *sql.Tx) error {
		for part, content := range parts {
			if _, err := tx.Exec(`INSERT INTO user_layer (part, version, content, updated) VALUES (?, 1, ?, ?)
				ON CONFLICT(part) DO UPDATE SET version = user_layer.version + 1, content = excluded.content, updated = excluded.updated`,
				part, s.userKey.Seal("user/"+part, content), now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.loginChanged(names...)
	return nil
}

func (s *store) setBoxCredentials(box string, creds []string) error {
	return grantBox(s.exec, box, creds)
}

func (s *store) switchBoxCredentials(box string, creds []string) error {
	return grantBox(s.execOnDisk, box, creds)
}

func grantBox(exec func(string, ...any) (sql.Result, error), box string, creds []string) error {
	data, _ := json.Marshal(creds)
	_, err := exec(`INSERT INTO box_credentials (box_id, credentials) VALUES (?, ?)
		ON CONFLICT(box_id) DO UPDATE SET credentials = excluded.credentials`, box, string(data))
	return err
}

func (s *store) boxCredentials(box string) ([]string, error) {
	var data string
	err := s.readDB.QueryRow(`SELECT credentials FROM box_credentials WHERE box_id = ?`, box).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var creds []string
	return creds, json.Unmarshal([]byte(data), &creds)
}

func (s *store) allBoxCredentials() (map[string][]string, error) {
	rows, err := s.readDB.Query(`SELECT box_id, credentials FROM box_credentials`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var box, data string
		if err := rows.Scan(&box, &data); err != nil {
			return nil, err
		}
		var creds []string
		if err := json.Unmarshal([]byte(data), &creds); err != nil {
			return nil, err
		}
		out[box] = creds
	}
	return out, rows.Err()
}

func (s *store) setBoxPath(box, path string) error {
	_, err := s.exec(`UPDATE boxes SET path = ? WHERE id = ?`, path, box)
	return err
}

// setBoxGit records a box's branch, as checked out now, and the default branch it
// is compared with.
func (s *store) setBoxGit(box, branch, base string) error {
	err := setBoxGit(s.writeDB, box, branch, base)
	if err == nil {
		s.changed()
	}
	return err
}

func setBoxGit(x execer, box, branch, base string) error {
	branch, base = rpc.Printable(branch), rpc.Printable(base)
	_, err := x.Exec(`INSERT INTO box_git (box_id, branch, base) VALUES (?, ?, ?)
		ON CONFLICT(box_id) DO UPDATE SET branch = excluded.branch, base = excluded.base`, box, branch, base)
	return err
}

// setGitStatus keeps a box's last git report, leaving its branch and base.
func setGitStatus(x execer, box string, g guestproto.GitStatus) error {
	b, err := json.Marshal(g)
	if err != nil {
		return err
	}
	_, err = x.Exec(`INSERT INTO box_git (box_id, branch, base, status) VALUES (?, '', '', ?)
		ON CONFLICT(box_id) DO UPDATE SET status = excluded.status`, box, string(b))
	return err
}

func (s *store) gitStatuses() (map[string]guestproto.GitStatus, error) {
	rows, err := s.readDB.Query(`SELECT box_id, status FROM box_git WHERE status != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]guestproto.GitStatus{}
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		var g guestproto.GitStatus
		if json.Unmarshal([]byte(raw), &g) == nil {
			out[id] = g
		}
	}
	return out, rows.Err()
}

func (s *store) environmentSecrets(environment string) (digest string, content []byte, err error) {
	err = s.readDB.QueryRow(`SELECT digest, content FROM environment_secrets WHERE environment_id = ?`, environment).Scan(&digest, &content)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil
	}
	return digest, content, err
}

func (s *store) putEnvironmentSecrets(environment, digest string, content []byte) error {
	return s.editEnvironmentIn(s.onDisk, environment, func(tx *sql.Tx) ([]string, error) {
		var have string
		if err := tx.QueryRow(`SELECT digest FROM environment_secrets WHERE environment_id = ?`, environment).Scan(&have); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		var changed []string
		// None stored and none given is no change.
		if have != digest && (have != "" || digest != api.SecretsDigest(nil)) {
			changed = []string{changedSecrets}
		}
		_, err := tx.Exec(`INSERT INTO environment_secrets (environment_id, digest, content, updated) VALUES (?, ?, ?, ?)
			ON CONFLICT(environment_id) DO UPDATE SET digest = excluded.digest, content = excluded.content, updated = excluded.updated`,
			environment, digest, content, time.Now().UTC())
		return changed, err
	})
}

func (s *store) versionsInUse(environment string) (map[int][]string, error) {
	rows, err := s.readDB.Query(`SELECT box_id, version FROM box_meta WHERE environment_id = ? AND kind != ? AND version > 0 ORDER BY box_id`, environment, api.BoxVersion)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	versions := map[int][]string{}
	for rows.Next() {
		var id string
		var v int
		if err := rows.Scan(&id, &v); err != nil {
			return nil, err
		}
		versions[v] = append(versions[v], id)
	}
	return versions, rows.Err()
}

func deleteTemplateIn(tx *sql.Tx, environment string, version int) error {
	var made string
	if err := tx.QueryRow(`SELECT id FROM boxes JOIN template_builds ON box_id = id WHERE environment_id = ? AND version = ?`, environment, version).Scan(&made); err == nil {
		return rpc.Errorf(rpc.Conflict, "%s was built meanwhile: try again", made)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM template_builds WHERE environment_id = ? AND version = ?`, environment, version); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM templates WHERE environment_id = ? AND version = ?`, environment, version)
	return err
}

// setTemplateParams keeps how a version was built, to build it again for another class.
func setTemplateParams(x execer, environment string, version int, params string) error {
	_, err := x.Exec(`UPDATE templates SET params = ? WHERE environment_id = ? AND version = ?`, params, environment, version)
	return err
}

func (s *store) templateParams(environment string, version int) (string, error) {
	var p string
	err := s.readDB.QueryRow(`SELECT params FROM templates WHERE environment_id = ? AND version = ?`, environment, version).Scan(&p)
	if errors.Is(err, sql.ErrNoRows) {
		err = errVersionRemoved
	}
	return p, err
}

type templateBuild struct{ class, box string }

// templateBuilds lists a version's builds: the original and any for other classes.
func (s *store) templateBuilds(environment string, version int) ([]templateBuild, error) {
	return queryAll(s.readDB, `SELECT b.class, t.box_id FROM templates t JOIN boxes b ON b.id = t.box_id WHERE t.environment_id = ? AND t.version = ?
		UNION ALL SELECT class, box_id FROM template_builds WHERE environment_id = ? AND version = ?`,
		func(rows *sql.Rows) (templateBuild, error) {
			var b templateBuild
			err := rows.Scan(&b.class, &b.box)
			return b, err
		}, environment, version, environment, version)
}

func addTemplateBuild(x execer, environment string, version int, class, box string) error {
	_, err := x.Exec(`INSERT OR REPLACE INTO template_builds (environment_id, version, class, box_id) VALUES (?, ?, ?, ?)`, environment, version, class, box)
	return err
}

func (s *store) environments() ([]string, error) {
	return queryAll(s.readDB, `SELECT id FROM environments`, func(rows *sql.Rows) (string, error) {
		var id string
		err := rows.Scan(&id)
		return id, err
	})
}

// errBoxesChanged: a delete's list of an environment's boxes is out of date.
var errBoxesChanged = errors.New("its boxes changed meanwhile")

func deleteEnvironmentIn(tx *sql.Tx, id string) error {
	var boxes bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM box_meta WHERE environment_id = ?)`, id).Scan(&boxes); err != nil {
		return err
	} else if boxes {
		return errBoxesChanged
	}
	if err := markRemoved(tx, id); err != nil {
		return err
	}
	for _, q := range []string{
		`DELETE FROM template_builds WHERE environment_id = ?`,
		`DELETE FROM templates WHERE environment_id = ?`,
		`DELETE FROM operations WHERE environment_id = ? AND ended IS NOT NULL`,
		`DELETE FROM environments WHERE id = ?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	return nil
}

// boxNetwork is a box's own network policy; egress is empty when the box
// keeps the default.
func (s *store) boxNetwork(id string) (egress keys.EgressMode, domains []string, inbound api.InboundMode) {
	var domRaw string
	err := s.readDB.QueryRow(`SELECT egress, domains, inbound FROM box_network WHERE box_id = ?`, id).Scan(&egress, &domRaw, &inbound)
	if err != nil {
		return "", nil, api.InboundProxy
	}
	if domRaw != "" {
		_ = json.Unmarshal([]byte(domRaw), &domains)
	}
	if inbound == "" {
		inbound = api.InboundProxy
	}
	return egress, domains, inbound
}

func (s *store) setBoxNetwork(id string, egress keys.EgressMode, domains []string, inbound api.InboundMode) error {
	if domains == nil {
		domains = []string{}
	}
	domRaw, err := json.Marshal(domains)
	if err != nil {
		return err
	}
	if inbound == "" {
		inbound = api.InboundProxy
	}
	_, err = s.execOnDisk(
		`INSERT INTO box_network (box_id, egress, domains, inbound) VALUES (?, ?, ?, ?)
		ON CONFLICT(box_id) DO UPDATE SET egress = excluded.egress, domains = excluded.domains, inbound = excluded.inbound`,
		id, egress, string(domRaw), inbound,
	)
	return errors.Join(err, s.endIfLocked(id, inbound))
}

// endIfLocked ends box's preview grants when its inbound is locked, so that
// unlocking it doesn't bring them back.
func (s *store) endIfLocked(id string, inbound api.InboundMode) error {
	if inbound != api.InboundLocked {
		return nil
	}
	_, err := s.execOnDisk(`DELETE FROM preview_grants WHERE box_id = ?`, id)
	s.accessChanged()
	return err
}

func (s *store) boxAllow(id string) (allow []string) {
	var raw string
	if s.readDB.QueryRow(`SELECT allow FROM box_network WHERE box_id = ?`, id).Scan(&raw) == nil {
		_ = json.Unmarshal([]byte(raw), &allow)
	}
	return allow
}

// recordBoxNetwork records a box's whole policy: every box has one from when
// it's made, and the lead's is the one the box runs with.
func (s *store) recordBoxNetwork(id string, egress keys.EgressMode, domains, allow []string, inbound api.InboundMode) error {
	err := writeBoxNetwork(s.writeDB, "INSERT OR REPLACE", id, egress, domains, allow, inbound)
	if err == nil {
		s.changed()
	}
	return errors.Join(err, s.endIfLocked(id, inbound))
}

// adoptBoxNetwork records the policy a worker reports for a box the lead didn't
// make, leaving one already recorded.
func (s *store) adoptBoxNetwork(b api.Box) error {
	err := writeBoxNetwork(s.writeDB, "INSERT OR IGNORE", b.ID, cmp.Or(b.Egress, keys.EgressOpen), b.Domains, b.Allow, api.InboundProxy)
	if err == nil {
		s.changed()
	}
	return err
}

func writeBoxNetwork(x execer, insert, id string, egress keys.EgressMode, domains, allow []string, inbound api.InboundMode) error {
	domRaw, err := json.Marshal(append([]string{}, domains...))
	if err != nil {
		return err
	}
	allowRaw, err := json.Marshal(append([]string{}, allow...))
	if err != nil {
		return err
	}
	_, err = x.Exec(insert+` INTO box_network (box_id, egress, domains, inbound, allow) VALUES (?, ?, ?, ?, ?)`,
		id, egress, string(domRaw), cmp.Or(inbound, api.InboundProxy), string(allowRaw))
	return err
}

func (s *store) setBoxExpiry(id string, expires time.Time) error {
	_, err := s.exec(`INSERT OR REPLACE INTO box_expiry (box_id, expires) VALUES (?, ?)`, id, expires.UTC())
	return err
}

// changeBoxExpiry sets when the box is removed, or never with a zero expires. A
// time that has passed has claimed the box (removeExpired).
func (s *store) changeBoxExpiry(id string, expires time.Time) error {
	err := s.onDisk(func(tx *sql.Tx) error {
		b, err := boxIn(tx, id)
		if err != nil {
			return err
		}
		if b.Expires != nil && !time.Now().Before(*b.Expires) {
			return rpc.Errorf(rpc.Conflict, "%s was to be deleted at %s, which has passed: it's being deleted", id, b.Expires.Format(time.RFC3339))
		}
		if expires.IsZero() {
			_, err = tx.Exec(`DELETE FROM box_expiry WHERE box_id = ?`, id)
		} else {
			_, err = tx.Exec(`INSERT OR REPLACE INTO box_expiry (box_id, expires) VALUES (?, ?)`, id, expires.UTC())
		}
		return err
	})
	if err == nil {
		s.changed()
	}
	return err
}

func (s *store) setBoxAwake(id string, until time.Time) error {
	_, err := s.execOnDisk(`INSERT OR REPLACE INTO box_awake (box_id, until) VALUES (?, ?)`, id, until.UTC())
	if err == nil {
		s.changed()
	}
	return err
}

func (s *store) awake() (map[string]time.Time, error) {
	rows, err := s.readDB.Query(`SELECT box_id, until FROM box_awake`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var id string
		var until time.Time
		if err := rows.Scan(&id, &until); err != nil {
			return nil, err
		}
		out[id] = until.UTC()
	}
	return out, rows.Err()
}

// raiseAnchor records that the bucket has the backup (owner, gen) of the box
// store at prefix, unless a newer one is recorded.
func (s *store) raiseAnchor(prefix, owner string, gen int) (bool, error) {
	if gen <= 0 {
		return false, nil
	}
	tx, err := s.writeDB.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	have, hgen, ok, err := anchorIn(tx, prefix)
	if err != nil || ok && !durable.Newer(owner, gen, have, hgen) {
		return false, err
	}
	if _, err := tx.Exec(`INSERT INTO box_anchor (prefix, owner, gen) VALUES (?, ?, ?)
		ON CONFLICT(prefix) DO UPDATE SET owner = excluded.owner, gen = excluded.gen`, prefix, owner, gen); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	s.changed()
	return true, nil
}

// anchor is the newest backup recorded for the box store at prefix.
func (s *store) anchor(prefix string) (owner string, gen int, ok bool, err error) {
	return anchorIn(s.readDB, prefix)
}

func anchorIn(q querier, prefix string) (owner string, gen int, ok bool, err error) {
	err = q.QueryRow(`SELECT owner, gen FROM box_anchor WHERE prefix = ?`, prefix).Scan(&owner, &gen)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, nil
	}
	return owner, gen, err == nil, err
}

// dropAnchors forgets the backups recorded at prefix and under it: a removed
// box's, or a removed environment's.
func (s *store) dropAnchors(prefix string) error {
	_, err := s.exec(`DELETE FROM box_anchor WHERE prefix = ? OR substr(prefix, 1, ?) = ?`, prefix, len(prefix)+1, prefix+"/")
	return err
}

func (s *store) threadFinishes() (map[string]map[int]api.Finished, error) {
	rows, err := s.readDB.Query(`SELECT box_id, n, verdict, attempts FROM thread_finishes`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[int]api.Finished{}
	for rows.Next() {
		var box string
		var n int
		var f api.Finished
		if err := rows.Scan(&box, &n, &f.Verify, &f.Attempts); err != nil {
			return nil, err
		}
		if out[box] == nil {
			out[box] = map[int]api.Finished{}
		}
		out[box][n] = f
	}
	return out, rows.Err()
}

func (s *store) putFinish(box string, n int, f api.Finished) error {
	_, err := s.exec(`INSERT INTO thread_finishes (box_id, n, verdict, attempts) VALUES (?, ?, ?, ?)
		ON CONFLICT(box_id, n) DO UPDATE SET verdict = excluded.verdict, attempts = excluded.attempts`, box, n, f.Verify, f.Attempts)
	return err
}

func (s *store) deleteFinish(box string, n int) error {
	_, err := s.exec(`DELETE FROM thread_finishes WHERE box_id = ? AND n = ?`, box, n)
	return err
}
