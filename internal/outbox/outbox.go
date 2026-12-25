package outbox

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/klppl/klistr/internal/db"
)

// Status constants for outbox items.
const (
	StatusPending = "pending"
	StatusClaimed = "claimed"
	StatusDone    = "done"
	StatusDead    = "dead"
)

// Priority constants.
const (
	PriorityRealTime   = 0
	PriorityNormal     = 1
	PriorityBackground = 2
)

// tsLayout is the layout of every timestamp written to the outbox table. It is
// RFC 3339 with a fixed nine fractional digits: the columns are TEXT and SQL
// compares them as strings, which only orders them by time when they all have
// the same width. time.RFC3339Nano trims trailing zeros, so "…:15Z" would
// compare as later than "…:15.5Z". Values parse with time.RFC3339Nano.
const tsLayout = "2006-01-02T15:04:05.000000000Z07:00"

// Item represents a single outbox delivery task.
type Item struct {
	ID            int64
	DestType      string // "ap", "relay", "bsky"
	DestURL       string
	Payload       string
	Priority      int
	Status        string
	Attempts      int
	MaxAttempts   int
	NextRetryAt   time.Time
	LastError     string
	CreatedAt     time.Time
	CompletedAt   *time.Time
	SourceEventID string
}

// QueueStats holds aggregate counts for the admin UI.
type QueueStats struct {
	Pending int `json:"pending"`
	Claimed int `json:"claimed"`
	Done    int `json:"done"`
	Dead    int `json:"dead"`
}

// Queue manages the outbox table for at-least-once delivery.
type Queue struct {
	db     *sql.DB
	driver string
}

// NewQueue creates a new Queue backed by the given database.
func NewQueue(db *sql.DB, driver string) *Queue {
	return &Queue{db: db, driver: driver}
}

// rebind adapts a query written with ? placeholders to the queue's driver.
func (q *Queue) rebind(query string) string { return db.Rebind(q.driver, query) }

// Migrate creates the outbox table if it doesn't exist.
// This is also called from db.Store.Migrate via commonMigrations,
// but having it here lets tests create the table independently.
//
// Also installs a partial UNIQUE index on (dest_type, dest_url, source_event_id)
// that only applies when source_event_id is set. This makes Enqueue idempotent
// for the same source event: two concurrent Handle() calls that race the
// in-memory dedup check will both enqueue, but the second INSERT will hit ON
// CONFLICT and become a no-op — preventing the Bluesky double-post and AP
// double-deliver-to-same-inbox bugs. Background tasks without a source_event_id
// are unaffected because the index is partial.
func (q *Queue) Migrate() error {
	_, err := q.db.Exec(`CREATE TABLE IF NOT EXISTS outbox (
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
	)`)
	if err != nil {
		return err
	}
	// Existing deployments may pre-date the claimed_at column. Add it if absent.
	// IF NOT EXISTS works in SQLite ≥3.35 and PostgreSQL ≥9.6.
	if _, err := q.db.Exec(`ALTER TABLE outbox ADD COLUMN claimed_at TEXT`); err != nil {
		// Ignore "duplicate column" / "already exists" errors — driver-specific
		// codes vary, so match by substring rather than coupling to one driver.
		msg := err.Error()
		if !strings.Contains(msg, "duplicate") && !strings.Contains(msg, "already exists") {
			return fmt.Errorf("outbox migrate add claimed_at: %w", err)
		}
	}
	if _, err := q.db.Exec(`CREATE INDEX IF NOT EXISTS outbox_drain ON outbox(status, next_retry_at, priority)`); err != nil {
		return err
	}
	// outbox_claim matches the Claim() probe (dest_type, status equality +
	// priority, next_retry_at ordering) so a probe is a seek, not a scan of the
	// whole overdue backlog. See the matching migration in internal/db.
	if _, err := q.db.Exec(`CREATE INDEX IF NOT EXISTS outbox_claim ON outbox(dest_type, status, priority, next_retry_at)`); err != nil {
		return err
	}

	// Collapse any pre-existing duplicate rows so the unique index can be
	// created. Keep the oldest row per (dest_type, dest_url, source_event_id)
	// tuple — it's the canonical first enqueue.
	if _, err := q.db.Exec(`DELETE FROM outbox
		WHERE source_event_id IS NOT NULL AND source_event_id != ''
		AND id NOT IN (
			SELECT MIN(id) FROM outbox
			WHERE source_event_id IS NOT NULL AND source_event_id != ''
			GROUP BY dest_type, dest_url, source_event_id
		)`); err != nil {
		return fmt.Errorf("outbox dedup sweep: %w", err)
	}

	// Partial UNIQUE index — both SQLite and PostgreSQL support this syntax.
	_, err = q.db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS outbox_dedup
		ON outbox(dest_type, dest_url, source_event_id)
		WHERE source_event_id IS NOT NULL AND source_event_id != ''`)
	return err
}

// Enqueue adds an item to the outbox. Returns the row ID — or 0 if the insert
// was deduplicated by the partial UNIQUE(dest_type, dest_url, source_event_id)
// index because a row with the same source event for the same destination
// already exists. Callers can treat a (0, nil) result the same as a successful
// enqueue: the originally-enqueued row will be (or has already been) delivered.
func (q *Queue) Enqueue(item Item) (int64, error) {
	now := time.Now().UTC()
	if item.MaxAttempts == 0 {
		item.MaxAttempts = 6
	}
	if item.NextRetryAt.IsZero() {
		item.NextRetryAt = now
	}
	if item.CreatedAt.IsZero() {
		item.CreatedAt = now
	}

	// ON CONFLICT clause must repeat the partial index's WHERE predicate so
	// SQLite (and PostgreSQL) can match the right unique index.
	query := q.rebind(`INSERT INTO outbox (dest_type, dest_url, payload, priority, status, attempts, max_attempts, next_retry_at, created_at, source_event_id)
			VALUES (?, ?, ?, ?, 'pending', 0, ?, ?, ?, ?)
			ON CONFLICT(dest_type, dest_url, source_event_id)
				WHERE source_event_id IS NOT NULL AND source_event_id != ''
				DO NOTHING`)

	result, err := q.db.Exec(query,
		item.DestType,
		item.DestURL,
		item.Payload,
		item.Priority,
		item.MaxAttempts,
		item.NextRetryAt.Format(tsLayout),
		item.CreatedAt.Format(tsLayout),
		item.SourceEventID,
	)
	if err != nil {
		return 0, fmt.Errorf("outbox enqueue: %w", err)
	}
	// On conflict (no row inserted) LastInsertId is unreliable across drivers;
	// fall back to RowsAffected to distinguish insert vs no-op.
	if n, err := result.RowsAffected(); err == nil && n == 0 {
		return 0, nil
	}
	return result.LastInsertId()
}

// Claim atomically selects the highest-priority pending item for the given
// dest_type whose next_retry_at has passed, and marks it as claimed.
// Returns (item, true, nil) on success, (zero, false, nil) if nothing to claim.
//
// The idle path (most polls in steady state) is a single read-only SELECT, so
// idle workers never contend for the write lock. Only when a candidate exists
// do we issue the claiming UPDATE, which selects, marks and returns the row in
// one statement.
func (q *Queue) Claim(destType string) (Item, bool, error) {
	now := time.Now().UTC().Format(tsLayout)

	const candidate = `SELECT id FROM outbox
		WHERE status = 'pending' AND dest_type = ? AND next_retry_at <= ?
		ORDER BY priority, next_retry_at LIMIT 1`

	// ── Probe (read-only). The vast majority of polls end here with ErrNoRows. ──
	var probeID int64
	err := q.db.QueryRow(q.rebind(candidate), destType, now).Scan(&probeID)
	if err == sql.ErrNoRows {
		return Item{}, false, nil
	}
	if err != nil {
		return Item{}, false, fmt.Errorf("outbox claim probe: %w", err)
	}

	// ── A candidate exists. Claim it in a single statement. ──
	// SQLite runs the statement under its single write lock; PostgreSQL needs
	// SKIP LOCKED so concurrent workers pick different rows instead of waiting.
	// The status re-check guards the PostgreSQL case where the subquery ran
	// against a snapshot taken before a concurrent claim committed.
	sub := candidate
	if q.driver != "sqlite" {
		sub += ` FOR UPDATE SKIP LOCKED`
	}
	row := q.db.QueryRow(q.rebind(`UPDATE outbox SET status = 'claimed', claimed_at = ?
		WHERE status = 'pending' AND id = (`+sub+`)
		RETURNING `+itemColumns), now, destType, now)
	item, err := scanItem(row)
	if err == sql.ErrNoRows {
		// Another worker claimed it between our probe and the update.
		return Item{}, false, nil
	}
	if err != nil {
		return Item{}, false, fmt.Errorf("outbox claim: %w", err)
	}
	return item, true, nil
}

// Complete marks an item as done.
func (q *Queue) Complete(id int64) error {
	now := time.Now().UTC().Format(tsLayout)
	query := q.rebind(`UPDATE outbox SET status = 'done', completed_at = ? WHERE id = ?`)
	_, err := q.db.Exec(query, now, id)
	return err
}

// Fail records a delivery failure. If attempts reach max_attempts, the item
// is dead-lettered. Otherwise it goes back to pending with the next backoff delay.
func (q *Queue) Fail(id int64, errMsg string) error {
	// One statement, so no read-then-write: the retry time for every possible
	// new attempt count is passed in and the row picks its own.
	now := time.Now().UTC()
	var retryCase strings.Builder
	args := []any{errMsg}
	last := len(defaultSchedule) - 1
	for attempts := 1; attempts < last; attempts++ {
		fmt.Fprintf(&retryCase, " WHEN attempts + 1 = %d THEN ?", attempts)
		// +1 because the backoff schedule is indexed by the upcoming attempt.
		args = append(args, now.Add(DefaultBackoff(attempts+1)).Format(tsLayout))
	}
	args = append(args, now.Add(DefaultBackoff(last+1)).Format(tsLayout), id)

	result, err := q.db.Exec(q.rebind(`UPDATE outbox SET
			status = CASE WHEN attempts + 1 >= max_attempts THEN 'dead' ELSE 'pending' END,
			last_error = ?,
			next_retry_at = CASE WHEN attempts + 1 >= max_attempts THEN next_retry_at`+
		retryCase.String()+` ELSE ? END,
			attempts = attempts + 1
		WHERE id = ?`), args...)
	return expectOneRow(result, err, "fail", id)
}

// Reschedule puts a claimed item back to pending with a specific delay,
// without incrementing the attempt counter. Used for circuit-open fast-fail.
func (q *Queue) Reschedule(id int64, delay time.Duration) error {
	nextRetry := time.Now().UTC().Add(delay).Format(tsLayout)
	query := q.rebind(`UPDATE outbox SET status = 'pending', next_retry_at = ? WHERE id = ?`)
	_, err := q.db.Exec(query, nextRetry, id)
	return err
}

// Kill marks an item as dead immediately (permanent failure).
func (q *Queue) Kill(id int64, errMsg string) error {
	result, err := q.db.Exec(q.rebind(
		`UPDATE outbox SET status = 'dead', attempts = attempts + 1, last_error = ? WHERE id = ?`),
		errMsg, id)
	return expectOneRow(result, err, "kill", id)
}

// expectOneRow turns "no row updated" into an error for single-item updates.
func expectOneRow(result sql.Result, err error, op string, id int64) error {
	if err != nil {
		return fmt.Errorf("outbox %s: %w", op, err)
	}
	if n, err := result.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("outbox %s: item %d not found", op, id)
	}
	return nil
}

// itemColumns is the column list read by scanItem.
const itemColumns = `id, dest_type, dest_url, payload, priority, status, attempts, max_attempts,
	next_retry_at, COALESCE(last_error, ''), created_at, completed_at, COALESCE(source_event_id, '')`

// scanItem reads one row selected with itemColumns.
func scanItem(row interface{ Scan(dest ...any) error }) (Item, error) {
	var item Item
	var nextRetry, createdAt string
	var completedAt sql.NullString
	if err := row.Scan(
		&item.ID, &item.DestType, &item.DestURL, &item.Payload,
		&item.Priority, &item.Status, &item.Attempts, &item.MaxAttempts,
		&nextRetry, &item.LastError, &createdAt, &completedAt, &item.SourceEventID,
	); err != nil {
		return Item{}, err
	}
	item.NextRetryAt, _ = time.Parse(time.RFC3339Nano, nextRetry)
	item.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
	if completedAt.Valid {
		t, _ := time.Parse(time.RFC3339Nano, completedAt.String)
		item.CompletedAt = &t
	}
	return item, nil
}

// Get retrieves a single outbox item by ID.
func (q *Queue) Get(id int64) (Item, error) {
	item, err := scanItem(q.db.QueryRow(q.rebind(`SELECT `+itemColumns+` FROM outbox WHERE id = ?`), id))
	if err != nil {
		return Item{}, fmt.Errorf("outbox get: %w", err)
	}
	return item, nil
}

// Stats returns aggregate counts by status.
func (q *Queue) Stats() (QueueStats, error) {
	var stats QueueStats
	rows, err := q.db.Query(`SELECT status, COUNT(*) FROM outbox GROUP BY status`)
	if err != nil {
		return stats, err
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var count int
		if err := rows.Scan(&status, &count); err != nil {
			return stats, err
		}
		switch status {
		case StatusPending:
			stats.Pending = count
		case StatusClaimed:
			stats.Claimed = count
		case StatusDone:
			stats.Done = count
		case StatusDead:
			stats.Dead = count
		}
	}
	return stats, rows.Err()
}

// RetryDead resets a dead-lettered item back to pending with zero attempts.
func (q *Queue) RetryDead(id int64) error {
	now := time.Now().UTC().Format(tsLayout)
	query := q.rebind(`UPDATE outbox SET status = 'pending', attempts = 0, next_retry_at = ? WHERE id = ? AND status = 'dead'`)
	result, err := q.db.Exec(query, now, id)
	if err != nil {
		return err
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		return fmt.Errorf("item %d is not dead-lettered", id)
	}
	return nil
}

// RetryDeadForDest resets all dead-lettered items for the given destination
// URL back to pending with zero attempts. Returns the number of items reset.
func (q *Queue) RetryDeadForDest(destURL string) (int64, error) {
	now := time.Now().UTC().Format(tsLayout)
	query := q.rebind(`UPDATE outbox SET status = 'pending', attempts = 0, next_retry_at = ? WHERE dest_url = ? AND status = 'dead'`)
	result, err := q.db.Exec(query, now, destURL)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// ReapStale flips rows that have been status='claimed' for longer than maxAge
// back to 'pending' without incrementing attempts. This recovers items abandoned
// by crashed workers (process killed between Claim and Complete/Fail/Reschedule);
// the row would otherwise stay claimed forever. Returns the number of rows reaped.
func (q *Queue) ReapStale(maxAge time.Duration) (int64, error) {
	cutoff := time.Now().UTC().Add(-maxAge).Format(tsLayout)
	now := time.Now().UTC().Format(tsLayout)
	query := q.rebind(`UPDATE outbox SET status = 'pending', claimed_at = NULL, next_retry_at = ?
			WHERE status = 'claimed' AND claimed_at IS NOT NULL AND claimed_at < ?`)
	result, err := q.db.Exec(query, now, cutoff)
	if err != nil {
		return 0, fmt.Errorf("outbox reap stale: %w", err)
	}
	return result.RowsAffected()
}

// Cleanup removes old completed and dead items. Returns total rows removed.
func (q *Queue) Cleanup(doneTTL, deadTTL time.Duration) (int64, error) {
	doneCutoff := time.Now().UTC().Add(-doneTTL).Format(tsLayout)
	deadCutoff := time.Now().UTC().Add(-deadTTL).Format(tsLayout)

	var total int64

	q1 := q.rebind(`DELETE FROM outbox WHERE status = 'done' AND completed_at < ?`)
	result, err := q.db.Exec(q1, doneCutoff)
	if err != nil {
		return 0, err
	}
	n, _ := result.RowsAffected()
	total += n

	q2 := q.rebind(`DELETE FROM outbox WHERE status = 'dead' AND created_at < ?`)
	result, err = q.db.Exec(q2, deadCutoff)
	if err != nil {
		return total, err
	}
	n, _ = result.RowsAffected()
	total += n
	return total, nil
}

// DeadLetters returns all dead-lettered items, most recent first.
func (q *Queue) DeadLetters() ([]Item, error) {
	rows, err := q.db.Query(`SELECT ` + itemColumns + `
		FROM outbox WHERE status = 'dead' ORDER BY created_at DESC LIMIT 100`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []Item
	for rows.Next() {
		item, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// forceRetryNow is a test helper that sets next_retry_at to the past.
func (q *Queue) forceRetryNow(id int64) {
	past := time.Now().UTC().Add(-1 * time.Hour).Format(tsLayout)
	q.db.Exec(`UPDATE outbox SET next_retry_at = ? WHERE id = ?`, past, id)
}
