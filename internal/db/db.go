// Package db handles database connectivity, migrations, and data access
// for the klistr bridge. It supports both SQLite (default, no external
// dependencies) and PostgreSQL (for larger deployments).
package db

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"

	_ "github.com/lib/pq"
	_ "modernc.org/sqlite"

	"github.com/klppl/klistr/internal/cache"
	"github.com/klppl/klistr/internal/kvkeys"
)

// objectCacheSize bounds the in-memory object-ID caches. ~50k entries is
// comfortably small in memory (~10 MB) while still hitting the cache for
// virtually all live AP traffic (recent posts, reactions, follows).
const objectCacheSize = 50_000

// actorKeyCacheSize bounds the pubkey → actor URL cache. A kind-3 contact list
// resolves every followed pubkey, so this should exceed a large follow list.
const actorKeyCacheSize = 20_000

// Store wraps a database connection and provides all data access methods.
type Store struct {
	db     *sql.DB
	driver string

	// Bounded LRUs to cap memory under long-running operation. Cache misses
	// fall through to the DB; eviction is invisible to correctness.
	objectsByAP    *cache.LRU[string, string] // ap_id → nostr_id
	objectsByNostr *cache.LRU[string, string] // nostr_id → ap_id
	// actorsByKey caches actor_keys lookups. Rows are insert-only (a derived
	// pubkey always maps to the same actor), so only hits are cached and
	// entries never need invalidating.
	actorsByKey *cache.LRU[string, string] // pubkey → ap_actor_url
}

// Open opens a database connection. The URL can be:
//   - A file path like "klistr.db" → SQLite
//   - "sqlite:///path/to/file.db" → SQLite
//   - "postgres://..." → PostgreSQL
func Open(databaseURL string) (*Store, error) {
	driver, dsn := detectDriver(databaseURL)
	if driver == "sqlite" {
		dsn = sqliteDSN(dsn)
	}

	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}

	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("ping db: %w", err)
	}

	if driver == "sqlite" {
		// WAL lets readers run alongside the single writer, so a small pool
		// is safe. The per-connection pragmas are set through the DSN (see
		// sqliteDSN) so every pooled connection gets them.
		db.SetMaxOpenConns(sqliteMaxConns)
		db.SetMaxIdleConns(sqliteMaxConns)

		slog.Info("sqlite database opened",
			"max_conns", sqliteMaxConns,
			"note", "switch to PostgreSQL for high-traffic deployments",
		)
	}

	return newStore(db, driver), nil
}

// newStore wraps an open database handle with the Store's caches.
func newStore(db *sql.DB, driver string) *Store {
	return &Store{
		db:             db,
		driver:         driver,
		objectsByAP:    cache.New[string, string](objectCacheSize),
		objectsByNostr: cache.New[string, string](objectCacheSize),
		actorsByKey:    cache.New[string, string](actorKeyCacheSize),
	}
}

// Migrate runs all pending database migrations.
func (s *Store) Migrate() error {
	slog.Info("running database migrations")

	if s.driver == "sqlite" {
		return s.migrateSQLite()
	}
	return s.migratePostgres()
}

// commonMigrations lists DDL statements shared between SQLite and PostgreSQL.
// Any new migration must be appended here; driver-specific error handling is
// applied by migrateSQLite / migratePostgres.
var commonMigrations = []string{
	`CREATE TABLE IF NOT EXISTS objects (
		ap_id    TEXT NOT NULL UNIQUE,
		nostr_id TEXT NOT NULL UNIQUE
	)`,
	`CREATE INDEX IF NOT EXISTS objects_nostr_id ON objects(nostr_id)`,
	`CREATE TABLE IF NOT EXISTS follows (
		follower_id TEXT NOT NULL,
		followed_id TEXT NOT NULL,
		UNIQUE(follower_id, followed_id)
	)`,
	`CREATE INDEX IF NOT EXISTS follows_follower ON follows(follower_id)`,
	`CREATE INDEX IF NOT EXISTS follows_followed ON follows(followed_id)`,
	`CREATE TABLE IF NOT EXISTS actor_keys (
		pubkey       TEXT NOT NULL PRIMARY KEY,
		ap_actor_url TEXT NOT NULL UNIQUE
	)`,
	`CREATE TABLE IF NOT EXISTS kv (
		key   TEXT PRIMARY KEY,
		value TEXT NOT NULL
	)`,
	// Indexes covering the LIKE-prefix filters used by Stats() and type-filtered
	// follower/following queries. Prefix scans are efficient once the column is indexed.
	// actor_inboxes caches each remote actor's delivery addresses so outbound
	// fan-out does not re-fetch every follower's actor document.
	`CREATE TABLE IF NOT EXISTS actor_inboxes (
		actor_url    TEXT NOT NULL PRIMARY KEY,
		inbox        TEXT NOT NULL,
		shared_inbox TEXT NOT NULL DEFAULT '',
		updated_at   TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS objects_ap_id ON objects(ap_id)`,
	`CREATE INDEX IF NOT EXISTS follows_follower_type ON follows(followed_id, follower_id)`,
	// Append-only admin audit log.  ts is an RFC3339Nano timestamp; ISO 8601
	// lexicographic ordering lets both SQLite and PostgreSQL sort by ts DESC.
	`CREATE TABLE IF NOT EXISTS audit_log (
		ts     TEXT NOT NULL,
		action TEXT NOT NULL,
		detail TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE INDEX IF NOT EXISTS audit_log_ts ON audit_log(ts)`,
	// Outbox queue for at-least-once delivery across all three protocols.
	// Fresh installs get all columns; existing DBs get any missing columns
	// patched by post-migration ALTER statements below.
	`CREATE TABLE IF NOT EXISTS outbox (
		id              INTEGER PRIMARY KEY,
		dest_type       TEXT NOT NULL,
		dest_url        TEXT NOT NULL,
		payload         TEXT NOT NULL,
		priority        INTEGER NOT NULL DEFAULT 1,
		status          TEXT NOT NULL DEFAULT 'pending',
		attempts        INTEGER NOT NULL DEFAULT 0,
		max_attempts    INTEGER NOT NULL DEFAULT 6,
		next_retry_at   TEXT NOT NULL,
		last_error      TEXT,
		created_at      TEXT NOT NULL,
		completed_at    TEXT,
		source_event_id TEXT,
		claimed_at      TEXT
	)`,
	`CREATE INDEX IF NOT EXISTS outbox_drain ON outbox(status, next_retry_at, priority)`,
	// outbox_claim matches the Claim() probe exactly: equality on (dest_type,
	// status), then ORDER BY priority, next_retry_at. Without dest_type in the
	// leading columns the planner falls back to scanning the entire overdue set
	// on every probe — which pins the CPU once a backlog builds up (e.g. a relay
	// going unreachable). This index turns each probe into a short index seek.
	`CREATE INDEX IF NOT EXISTS outbox_claim ON outbox(dest_type, status, priority, next_retry_at)`,
}

// postMigrations runs after commonMigrations and contains statements that may
// legitimately fail on a fresh DB (column already exists, etc.). Each entry
// lists error-substring matches that should be swallowed for idempotency.
// This is how schema changes land on existing deployments without breaking
// the "all-statements-must-succeed" guarantee of commonMigrations.
var postMigrations = []struct {
	sql        string
	ignoreSubs []string // case-insensitive substrings; if any matches the error, skip
}{
	// Backfill claimed_at column on outbox tables that pre-date its addition.
	// Both SQLite and PostgreSQL report a "duplicate"/"already exists" style
	// error when the column already exists — we swallow that.
	{
		sql:        `ALTER TABLE outbox ADD COLUMN claimed_at TEXT`,
		ignoreSubs: []string{"duplicate", "already exists"},
	},
	// Collapse any pre-existing duplicate rows so the partial unique index
	// below can be installed. Keeps the oldest row per
	// (dest_type, dest_url, source_event_id).
	{
		sql: `DELETE FROM outbox
			WHERE source_event_id IS NOT NULL AND source_event_id != ''
			AND id NOT IN (
				SELECT MIN(id) FROM outbox
				WHERE source_event_id IS NOT NULL AND source_event_id != ''
				GROUP BY dest_type, dest_url, source_event_id
			)`,
	},
	// Partial UNIQUE index for idempotent enqueue. Both SQLite (3.8+) and
	// PostgreSQL support the WHERE clause syntax. Background tasks without a
	// source_event_id are unaffected because the index is partial.
	{
		sql: `CREATE UNIQUE INDEX IF NOT EXISTS outbox_dedup
			ON outbox(dest_type, dest_url, source_event_id)
			WHERE source_event_id IS NOT NULL AND source_event_id != ''`,
		ignoreSubs: []string{"already exists"},
	},
	// outbox_drain is superseded by outbox_claim (which leads with dest_type and
	// orders correctly for the probe). Drop it so inserts don't pay to maintain a
	// redundant index. Safe on DBs where it never existed.
	{
		sql: `DROP INDEX IF EXISTS outbox_drain`,
	},
}

func (s *Store) migrateSQLite() error {
	for _, m := range commonMigrations {
		if _, err := s.db.Exec(m); err != nil {
			return fmt.Errorf("migration failed: %w\nSQL: %s", err, m)
		}
	}
	if err := s.runPostMigrations(); err != nil {
		return err
	}
	slog.Info("migrations complete")
	return nil
}

func (s *Store) migratePostgres() error {
	for _, m := range commonMigrations {
		if _, err := s.db.Exec(m); err != nil {
			// Ignore "already exists" errors on index creation for idempotency.
			if strings.Contains(err.Error(), "already exists") {
				continue
			}
			return fmt.Errorf("migration failed: %w", err)
		}
	}
	if err := s.runPostMigrations(); err != nil {
		return err
	}
	slog.Info("migrations complete")
	return nil
}

// runPostMigrations executes statements that may legitimately fail on a fresh
// DB (because they patch shape that's already there in the CREATE TABLE), and
// swallows the configured idempotency errors per entry. Used to backfill new
// columns and indexes onto existing deployments.
func (s *Store) runPostMigrations() error {
	for _, pm := range postMigrations {
		if _, err := s.db.Exec(pm.sql); err != nil {
			msg := strings.ToLower(err.Error())
			ignored := false
			for _, sub := range pm.ignoreSubs {
				if strings.Contains(msg, strings.ToLower(sub)) {
					ignored = true
					break
				}
			}
			if !ignored {
				return fmt.Errorf("post-migration failed: %w\nSQL: %s", err, pm.sql)
			}
		}
	}
	return nil
}

// Close closes the database connection.
func (s *Store) Close() error {
	return s.db.Close()
}

// Ping verifies the database is reachable. Returns nil on success.
func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

// ─── Objects ──────────────────────────────────────────────────────────────────

// GetAPIDForObject returns the ActivityPub ID for a Nostr event ID, if known.
func (s *Store) GetAPIDForObject(nostrID string) (string, bool) {
	if v, ok := s.objectsByNostr.Get(nostrID); ok {
		return v, true
	}
	var apID string
	err := s.db.QueryRow(s.rebind(`SELECT ap_id FROM objects WHERE nostr_id = ?`), nostrID).Scan(&apID)
	if err != nil {
		return "", false
	}
	s.objectsByNostr.Add(nostrID, apID)
	s.objectsByAP.Add(apID, nostrID)
	return apID, true
}

// GetNostrIDForObject returns the Nostr event ID for an ActivityPub object ID, if known.
func (s *Store) GetNostrIDForObject(apID string) (string, bool) {
	if v, ok := s.objectsByAP.Get(apID); ok {
		return v, true
	}
	var nostrID string
	err := s.db.QueryRow(s.rebind(`SELECT nostr_id FROM objects WHERE ap_id = ?`), apID).Scan(&nostrID)
	if err != nil {
		return "", false
	}
	s.objectsByNostr.Add(nostrID, apID)
	s.objectsByAP.Add(apID, nostrID)
	return nostrID, true
}

// DeleteObject removes an ActivityPub ↔ Nostr object ID mapping from the
// database and evicts both cache entries. Called when a Delete activity or a
// kind-5 deletion event is processed so that stale mappings cannot cause ghost
// re-deliveries or false-positive idempotency hits.
func (s *Store) DeleteObject(apID, nostrID string) error {
	q := s.rebind(`DELETE FROM objects WHERE ap_id = ? AND nostr_id = ?`)
	_, err := s.db.Exec(q, apID, nostrID)
	// Evict from both caches regardless of whether a DB row was found.
	s.objectsByAP.Remove(apID)
	s.objectsByNostr.Remove(nostrID)
	return err
}

// AddObject stores an ActivityPub ↔ Nostr object ID mapping.
func (s *Store) AddObject(apID, nostrID string) error {
	q := s.rebind(`INSERT INTO objects (ap_id, nostr_id) VALUES (?, ?) ON CONFLICT DO NOTHING`)
	_, err := s.db.Exec(q, apID, nostrID)
	if err == nil {
		s.objectsByNostr.Add(nostrID, apID)
		s.objectsByAP.Add(apID, nostrID)
	}
	return err
}

// ─── Follows ──────────────────────────────────────────────────────────────────

// AddFollow records that followerID follows followedID.
func (s *Store) AddFollow(followerID, followedID string) error {
	q := s.rebind(`INSERT INTO follows (follower_id, followed_id) VALUES (?, ?) ON CONFLICT DO NOTHING`)
	_, err := s.db.Exec(q, followerID, followedID)
	return err
}

// RemoveFollow removes a follow relationship.
func (s *Store) RemoveFollow(followerID, followedID string) error {
	q := s.rebind(`DELETE FROM follows WHERE follower_id = ? AND followed_id = ?`)
	_, err := s.db.Exec(q, followerID, followedID)
	return err
}

// GetFollowers returns all follower IDs for a given followed ID.
func (s *Store) GetFollowers(followedID string) ([]string, error) {
	rows, err := s.db.Query(s.rebind(`SELECT follower_id FROM follows WHERE followed_id = ?`), followedID)
	if err != nil {
		return nil, err
	}
	return scanStringRows(rows)
}

// GetAPFollowers returns only ActivityPub follower IDs (those starting with "http")
// for a given followed ID. Bluesky entries (prefixed "bsky:") are excluded.
func (s *Store) GetAPFollowers(followedID string) ([]string, error) {
	q := s.rebind(`SELECT follower_id FROM follows WHERE followed_id = ? AND follower_id LIKE 'http%'`)
	rows, err := s.db.Query(q, followedID)
	if err != nil {
		return nil, err
	}
	return scanStringRows(rows)
}

// GetBskyFollowers returns only Bluesky follower IDs (those starting with "bsky:")
// for a given followed ID.
func (s *Store) GetBskyFollowers(followedID string) ([]string, error) {
	q := s.rebind(`SELECT follower_id FROM follows WHERE followed_id = ? AND follower_id LIKE 'bsky:%'`)
	rows, err := s.db.Query(q, followedID)
	if err != nil {
		return nil, err
	}
	return scanStringRows(rows)
}

// GetFollowing returns all followed IDs for a given follower ID.
func (s *Store) GetFollowing(followerID string) ([]string, error) {
	rows, err := s.db.Query(s.rebind(`SELECT followed_id FROM follows WHERE follower_id = ?`), followerID)
	if err != nil {
		return nil, err
	}
	return scanStringRows(rows)
}

// GetAPFollowing returns only ActivityPub followed IDs (those starting with "http")
// for a given follower ID. Bluesky entries (prefixed "bsky:") are excluded.
func (s *Store) GetAPFollowing(followerID string) ([]string, error) {
	q := s.rebind(`SELECT followed_id FROM follows WHERE follower_id = ? AND followed_id LIKE 'http%'`)
	rows, err := s.db.Query(q, followerID)
	if err != nil {
		return nil, err
	}
	return scanStringRows(rows)
}

// GetBskyFollowing returns only Bluesky followed IDs (those starting with "bsky:")
// for a given follower ID.
func (s *Store) GetBskyFollowing(followerID string) ([]string, error) {
	q := s.rebind(`SELECT followed_id FROM follows WHERE follower_id = ? AND followed_id LIKE 'bsky:%'`)
	rows, err := s.db.Query(q, followerID)
	if err != nil {
		return nil, err
	}
	return scanStringRows(rows)
}

// ─── Actor keys ───────────────────────────────────────────────────────────────

// StoreActorKey persists a derived Nostr pubkey → AP actor URL mapping.
func (s *Store) StoreActorKey(pubkey, apActorURL string) error {
	q := s.rebind(`INSERT INTO actor_keys (pubkey, ap_actor_url) VALUES (?, ?) ON CONFLICT DO NOTHING`)
	_, err := s.db.Exec(q, pubkey, apActorURL)
	return err
}

// GetAllActorURLs returns every AP actor URL stored in actor_keys.
// Used by AccountResyncer to periodically re-fetch and refresh profile data.
func (s *Store) GetAllActorURLs() ([]string, error) {
	rows, err := s.db.Query(`SELECT ap_actor_url FROM actor_keys`)
	if err != nil {
		return nil, err
	}
	return scanStringRows(rows)
}

// GetActorForKey returns the AP actor URL for a derived Nostr pubkey, if known.
func (s *Store) GetActorForKey(pubkey string) (string, bool) {
	if v, ok := s.actorsByKey.Get(pubkey); ok {
		return v, true
	}
	var apActorURL string
	err := s.db.QueryRow(s.rebind(`SELECT ap_actor_url FROM actor_keys WHERE pubkey = ?`), pubkey).Scan(&apActorURL)
	if err != nil {
		return "", false
	}
	s.actorsByKey.Add(pubkey, apActorURL)
	return apActorURL, true
}

// ─── Actor inboxes ────────────────────────────────────────────────────────────

// ActorInbox is a remote AP actor's delivery addresses as last fetched.
type ActorInbox struct {
	Inbox       string
	SharedInbox string // empty when the actor's server has none
	UpdatedAt   time.Time
}

// actorInboxBatch bounds the number of placeholders in one IN (...) query.
const actorInboxBatch = 500

// GetActorInboxes returns the stored inboxes for the given actor URLs. Actors
// without a stored inbox are absent from the result.
func (s *Store) GetActorInboxes(actorURLs []string) (map[string]ActorInbox, error) {
	result := make(map[string]ActorInbox, len(actorURLs))
	for start := 0; start < len(actorURLs); start += actorInboxBatch {
		batch := actorURLs[start:min(start+actorInboxBatch, len(actorURLs))]
		args := make([]any, len(batch))
		for i, u := range batch {
			args[i] = u
		}
		q := `SELECT actor_url, inbox, shared_inbox, updated_at FROM actor_inboxes
			WHERE actor_url IN (?` + strings.Repeat(", ?", len(batch)-1) + `)`
		rows, err := s.db.Query(s.rebind(q), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var actorURL, updatedAt string
			var ai ActorInbox
			if err := rows.Scan(&actorURL, &ai.Inbox, &ai.SharedInbox, &updatedAt); err != nil {
				rows.Close()
				return nil, err
			}
			ai.UpdatedAt, _ = time.Parse(time.RFC3339, updatedAt)
			result[actorURL] = ai
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

// SetActorInbox stores (or replaces) an actor's inboxes, stamped with the
// current time.
func (s *Store) SetActorInbox(actorURL, inbox, sharedInbox string) error {
	_, err := s.db.Exec(s.rebind(`INSERT INTO actor_inboxes (actor_url, inbox, shared_inbox, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(actor_url) DO UPDATE SET
			inbox = excluded.inbox, shared_inbox = excluded.shared_inbox, updated_at = excluded.updated_at`),
		actorURL, inbox, sharedInbox, time.Now().UTC().Format(time.RFC3339))
	return err
}

// DeleteActorInbox removes the stored inboxes for one actor.
func (s *Store) DeleteActorInbox(actorURL string) error {
	_, err := s.db.Exec(s.rebind(`DELETE FROM actor_inboxes WHERE actor_url = ?`), actorURL)
	return err
}

// DeleteActorInboxesByURL removes every stored record that delivers to the
// given inbox URL (as a personal or shared inbox), so the affected actors are
// re-fetched on the next fan-out. Called when a delivery fails permanently.
func (s *Store) DeleteActorInboxesByURL(inboxURL string) (int64, error) {
	result, err := s.db.Exec(s.rebind(`DELETE FROM actor_inboxes WHERE inbox = ? OR shared_inbox = ?`),
		inboxURL, inboxURL)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// ─── Key-Value store ──────────────────────────────────────────────────────────

// SetKV upserts a key-value pair. Used for persistent state like polling cursors.
func (s *Store) SetKV(key, value string) error {
	q := s.rebind(`INSERT INTO kv (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`)
	_, err := s.db.Exec(q, key, value)
	return err
}

// GetKV retrieves a value by key. Returns ("", false) if not found.
func (s *Store) GetKV(key string) (string, bool) {
	var value string
	err := s.db.QueryRow(s.rebind(`SELECT value FROM kv WHERE key = ?`), key).Scan(&value)
	if err != nil {
		return "", false
	}
	return value, true
}

// GetKVPrefix returns every key-value pair whose key starts with prefix, in one
// query. Use it instead of a GetKV call per item when listing.
func (s *Store) GetKVPrefix(prefix string) (map[string]string, error) {
	// Escape LIKE wildcards: keys such as "bsky_follow_" contain underscores.
	pattern := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(prefix) + "%"
	rows, err := s.db.Query(s.rebind(`SELECT key, value FROM kv WHERE key LIKE ? ESCAPE '\'`), pattern)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		result[k] = v
	}
	return result, rows.Err()
}

// ─── Audit log ────────────────────────────────────────────────────────────────

// AuditLogEntry is one record in the admin audit log.
type AuditLogEntry struct {
	Timestamp string `json:"ts"`
	Action    string `json:"action"`
	Detail    string `json:"detail"`
}

// CleanupAuditLog deletes audit_log rows older than maxAge. Used by a daily
// goroutine in main.go to keep the table from growing without bound over
// multi-year deployments. Returns the number of rows removed.
func (s *Store) CleanupAuditLog(maxAge time.Duration) (int64, error) {
	cutoff := time.Now().UTC().Add(-maxAge).Format(time.RFC3339Nano)
	q := s.rebind(`DELETE FROM audit_log WHERE ts < ?`)
	result, err := s.db.Exec(q, cutoff)
	if err != nil {
		return 0, fmt.Errorf("audit log cleanup: %w", err)
	}
	return result.RowsAffected()
}

// WriteAuditLog appends a new entry to the audit log. It is a best-effort
// call — the caller should log but not propagate any error.
func (s *Store) WriteAuditLog(action, detail string) error {
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	q := s.rebind(`INSERT INTO audit_log (ts, action, detail) VALUES (?, ?, ?)`)
	_, err := s.db.Exec(q, ts, action, detail)
	return err
}

// GetAuditLog returns up to limit entries from the audit log, newest first.
func (s *Store) GetAuditLog(limit int) ([]AuditLogEntry, error) {
	q := s.rebind(`SELECT ts, action, detail FROM audit_log ORDER BY ts DESC LIMIT ?`)
	rows, err := s.db.Query(q, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []AuditLogEntry
	for rows.Next() {
		var e AuditLogEntry
		if err := rows.Scan(&e.Timestamp, &e.Action, &e.Detail); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// ─── Stats ────────────────────────────────────────────────────────────────────

// StoreStats holds aggregate counts returned by Stats.
type StoreStats struct {
	// Fediverse bridge
	FollowerCount    int // AP followers only (follower_id LIKE 'http%')
	ActorKeyCount    int
	FediverseObjects int // objects whose ap_id starts with http (AP URLs)
	// Bluesky bridge
	BskyFollowerCount int    // Bluesky followers (follower_id LIKE 'bsky:%')
	BskyObjects       int    // objects whose ap_id starts with at:// (AT Protocol URIs)
	BskyLastSeen      string // ISO 8601 timestamp of last processed notification; empty if none
	BskyLastPoll      string // ISO 8601 timestamp of last successful API poll; empty if never run
	// Combined
	TotalObjects int
	// Account resync
	LastResyncAt    string // ISO 8601 timestamp of last profile resync; empty if never run
	LastResyncCount string // e.g. "42/43" (ok/total) from last resync
}

// Stats returns aggregate counts for the given followed actor URL.
// The 9 original single-column queries are reduced to 2 batched SQL statements
// plus 3 KV lookups, using FILTER (ANSI SQL, supported by SQLite ≥ 3.30 and PostgreSQL).
func (s *Store) Stats(followedID string) (StoreStats, error) {
	var st StoreStats

	// ── Query 1: follower counts split by bridge type ──────────────────────────
	followersQ := s.rebind(`
			SELECT
				COUNT(*) FILTER (WHERE follower_id LIKE 'http%') AS ap_followers,
				COUNT(*) FILTER (WHERE follower_id LIKE 'bsky:%') AS bsky_followers
			FROM follows
			WHERE followed_id = ?`)
	if err := s.db.QueryRow(followersQ, followedID).Scan(&st.FollowerCount, &st.BskyFollowerCount); err != nil {
		return st, err
	}

	// ── Query 2: object and actor-key counts ──────────────────────────────────
	// CTE combines counts across two tables in a single roundtrip.
	const objectsQ = `
		WITH obj AS (
			SELECT
				COUNT(*) FILTER (WHERE ap_id LIKE 'http%')  AS fediverse_objects,
				COUNT(*) FILTER (WHERE ap_id LIKE 'at://%') AS bsky_objects,
				COUNT(*)                                     AS total_objects
			FROM objects
		), ak AS (
			SELECT COUNT(*) AS actor_key_count FROM actor_keys
		)
		SELECT fediverse_objects, bsky_objects, total_objects, actor_key_count
		FROM obj, ak`

	if err := s.db.QueryRow(objectsQ).Scan(
		&st.FediverseObjects, &st.BskyObjects, &st.TotalObjects, &st.ActorKeyCount,
	); err != nil {
		return st, err
	}

	// ── KV lookups: timestamps and resync metadata ─────────────────────────────
	st.BskyLastSeen, _ = s.GetKV(kvkeys.BskyLastSeenAt)
	st.BskyLastPoll, _ = s.GetKV(kvkeys.BskyLastPollAt)
	st.LastResyncAt, _ = s.GetKV(kvkeys.LastResyncAt)
	st.LastResyncCount, _ = s.GetKV(kvkeys.LastResyncCount)
	return st, nil
}

// ─── Helpers ──────────────────────────────────────────────────────────────────

// scanStringRows scans a single-string-column result set into a slice.
// It closes rows before returning.
func scanStringRows(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	var result []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		result = append(result, s)
	}
	return result, rows.Err()
}

// GetLocalObjectCount returns the number of locally-originated AP objects
// (i.e. ap_id values that begin with the given URL prefix).
func (s *Store) GetLocalObjectCount(prefix string) (int, error) {
	var n int
	err := s.db.QueryRow(
		s.rebind(`SELECT COUNT(*) FROM objects WHERE ap_id LIKE ?`),
		prefix+"%",
	).Scan(&n)
	return n, err
}

// GetRecentLocalObjects returns up to limit ap_id values whose ap_id starts with
// prefix. The order is unspecified but consistent within a single DB instance.
func (s *Store) GetRecentLocalObjects(prefix string, limit int) ([]string, error) {
	var q string
	if s.driver == "sqlite" {
		q = `SELECT ap_id FROM objects WHERE ap_id LIKE ? ORDER BY rowid DESC LIMIT ?`
	} else {
		q = `SELECT ap_id FROM objects WHERE ap_id LIKE $1 ORDER BY ap_id DESC LIMIT $2`
	}
	rows, err := s.db.Query(q, prefix+"%", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		result = append(result, id)
	}
	return result, rows.Err()
}

// DB returns the underlying *sql.DB for use by packages that need direct
// access (e.g. outbox queue). The caller must respect the Store's driver
// and connection constraints.
func (s *Store) DB() *sql.DB { return s.db }

// Driver returns "sqlite" or "postgres".
func (s *Store) Driver() string { return s.driver }

// rebind adapts a query written with ? placeholders to the Store's driver.
func (s *Store) rebind(q string) string { return Rebind(s.driver, q) }

// Rebind converts ? placeholders to PostgreSQL's $1, $2, … form when driver is
// "postgres" and returns q unchanged otherwise, so each query is written once.
// Question marks inside single-quoted SQL string literals are left alone.
func Rebind(driver, q string) string {
	if driver != "postgres" {
		return q
	}
	var b strings.Builder
	b.Grow(len(q) + 8)
	n := 0
	inString := false
	for i := 0; i < len(q); i++ {
		c := q[i]
		switch {
		case c == '\'':
			inString = !inString
			b.WriteByte(c)
		case c == '?' && !inString:
			n++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// sqliteMaxConns is the SQLite connection pool size.
const sqliteMaxConns = 4

// sqlitePragmas are applied to every new connection. busy_timeout,
// foreign_keys and synchronous are per-connection settings in SQLite, so
// running them once with db.Exec would configure only one pooled connection.
var sqlitePragmas = []string{
	"journal_mode(WAL)",
	"busy_timeout(5000)", // ms; retries writes instead of SQLITE_BUSY
	"foreign_keys(ON)",
	"synchronous(NORMAL)", // safe with WAL; faster than FULL
}

// sqliteDSN appends the connection pragmas to a SQLite path as _pragma query
// parameters, which modernc.org/sqlite runs on each connection it opens.
func sqliteDSN(path string) string {
	q := url.Values{}
	for _, p := range sqlitePragmas {
		q.Add("_pragma", p)
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return path + sep + q.Encode()
}

func detectDriver(u string) (driver, dsn string) {
	if strings.HasPrefix(u, "postgres://") || strings.HasPrefix(u, "postgresql://") {
		return "postgres", u
	}
	if strings.HasPrefix(u, "sqlite://") {
		return "sqlite", strings.TrimPrefix(u, "sqlite://")
	}
	// Treat bare paths as SQLite file paths.
	return "sqlite", u
}
