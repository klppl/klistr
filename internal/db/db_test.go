package db

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

// openMemStore opens an in-memory SQLite store for testing. MaxOpenConns(1)
// is required because ":memory:" creates a separate DB per connection.
func openMemStore(t *testing.T) *Store {
	t.Helper()
	conn, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	conn.SetMaxOpenConns(1)
	t.Cleanup(func() { conn.Close() })
	return newStore(conn, "sqlite")
}

func TestMigrate_FreshDB(t *testing.T) {
	s := openMemStore(t)
	if err := s.Migrate(); err != nil {
		t.Fatalf("first migrate failed: %v", err)
	}
	// Idempotency: second migrate must not error.
	if err := s.Migrate(); err != nil {
		t.Fatalf("second migrate failed (not idempotent): %v", err)
	}
}

// TestMigrate_OldOutboxSchema_GetsClaimedAtAndDedupIndex simulates a
// pre-existing deployment whose outbox table predates the claimed_at column
// and the partial unique dedup index — exactly the production state that
// triggered: "no such column: claimed_at" and "ON CONFLICT clause does not
// match any PRIMARY KEY or UNIQUE constraint". Migrate must upgrade them.
func TestMigrate_OldOutboxSchema_GetsClaimedAtAndDedupIndex(t *testing.T) {
	s := openMemStore(t)

	// Plant the old schema first: no claimed_at, no outbox_dedup index.
	if _, err := s.db.Exec(`CREATE TABLE outbox (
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
		source_event_id TEXT
	)`); err != nil {
		t.Fatal(err)
	}

	// Run migrations. Must succeed and add the missing pieces.
	if err := s.Migrate(); err != nil {
		t.Fatalf("migrate on legacy schema failed: %v", err)
	}

	// 1. claimed_at column must now exist (the reaper depends on it).
	var dummy any
	if err := s.db.QueryRow(`SELECT claimed_at FROM outbox LIMIT 1`).Scan(&dummy); err != nil && err != sql.ErrNoRows {
		t.Errorf("claimed_at column missing after Migrate: %v", err)
	}

	// 2. Partial unique index must now exist (the dedup INSERT...ON CONFLICT
	//    needs it). Verify by inserting one row twice with same
	//    (dest_type, dest_url, source_event_id) and confirming the second
	//    insert is a no-op via ON CONFLICT.
	if _, err := s.db.Exec(`INSERT INTO outbox (dest_type, dest_url, payload, next_retry_at, created_at, source_event_id)
		VALUES ('ap', 'https://x/inbox', '{}', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', 'evt-1')`); err != nil {
		t.Fatalf("first insert failed: %v", err)
	}
	// This second insert is the production query shape from outbox.Enqueue.
	res, err := s.db.Exec(`INSERT INTO outbox (dest_type, dest_url, payload, next_retry_at, created_at, source_event_id)
		VALUES ('ap', 'https://x/inbox', '{"dup":true}', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', 'evt-1')
		ON CONFLICT(dest_type, dest_url, source_event_id)
		WHERE source_event_id IS NOT NULL AND source_event_id != ''
		DO NOTHING`)
	if err != nil {
		t.Fatalf("ON CONFLICT INSERT failed — partial unique index missing: %v", err)
	}
	rows, _ := res.RowsAffected()
	if rows != 0 {
		t.Errorf("duplicate insert should be deduped (0 rows), got %d rows", rows)
	}
}

// TestMigrate_PreExistingDuplicates simulates the unlucky case where the
// legacy DB already contains rows that would violate the new partial unique
// index. The pre-clean DELETE in postMigrations must collapse them so the
// index can be installed; without that step, CREATE UNIQUE INDEX would fail
// and crash startup.
func TestMigrate_PreExistingDuplicates(t *testing.T) {
	s := openMemStore(t)

	if _, err := s.db.Exec(`CREATE TABLE outbox (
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
		source_event_id TEXT
	)`); err != nil {
		t.Fatal(err)
	}

	// Two duplicate rows for the same (dest_type, dest_url, source_event_id).
	for i := 0; i < 2; i++ {
		if _, err := s.db.Exec(`INSERT INTO outbox (dest_type, dest_url, payload, next_retry_at, created_at, source_event_id)
			VALUES ('ap', 'https://x/inbox', '{}', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', 'evt-1')`); err != nil {
			t.Fatal(err)
		}
	}

	if err := s.Migrate(); err != nil {
		t.Fatalf("migrate must collapse duplicates and install index: %v", err)
	}

	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE source_event_id = 'evt-1'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Errorf("expected 1 row after dedup sweep, got %d", count)
	}
}

// TestOpen_PragmasOnEveryConnection holds every pooled connection open at once
// and checks the per-connection pragmas on each, guarding against them being
// applied to only the first connection.
func TestOpen_PragmasOnEveryConnection(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	ctx := context.Background()
	for i := 0; i < sqliteMaxConns; i++ {
		conn, err := s.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		var busy, fk, sync int
		var journal string
		if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busy); err != nil {
			t.Fatal(err)
		}
		if err := conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil {
			t.Fatal(err)
		}
		if err := conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&sync); err != nil {
			t.Fatal(err)
		}
		if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journal); err != nil {
			t.Fatal(err)
		}
		if busy != 5000 || fk != 1 || sync != 1 || journal != "wal" {
			t.Errorf("conn %d: busy_timeout=%d foreign_keys=%d synchronous=%d journal_mode=%s; want 5000 1 1 wal",
				i, busy, fk, sync, journal)
		}
	}
}

func TestRebind(t *testing.T) {
	const q = `UPDATE t SET a = ?, b = 'what?' WHERE c = ? AND d LIKE 'http%'`
	if got := Rebind("sqlite", q); got != q {
		t.Errorf("sqlite: query changed: %s", got)
	}
	const want = `UPDATE t SET a = $1, b = 'what?' WHERE c = $2 AND d LIKE 'http%'`
	if got := Rebind("postgres", q); got != want {
		t.Errorf("postgres:\n got %s\nwant %s", got, want)
	}
}

func TestActorInboxes(t *testing.T) {
	s := openMemStore(t)
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}

	// More actors than one IN batch, to exercise the batching.
	var urls []string
	for i := 0; i < actorInboxBatch+25; i++ {
		u := fmt.Sprintf("https://example.com/users/u%d", i)
		urls = append(urls, u)
		if err := s.SetActorInbox(u, u+"/inbox", "https://example.com/inbox"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetActorInbox("https://solo.example/users/a", "https://solo.example/a/inbox", ""); err != nil {
		t.Fatal(err)
	}
	// Upsert replaces.
	if err := s.SetActorInbox(urls[0], "https://example.com/new-inbox", "https://example.com/inbox"); err != nil {
		t.Fatal(err)
	}

	got, err := s.GetActorInboxes(append(urls, "https://solo.example/users/a", "https://unknown.example/users/x"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(urls)+1 {
		t.Fatalf("got %d records, want %d", len(got), len(urls)+1)
	}
	if got[urls[0]].Inbox != "https://example.com/new-inbox" {
		t.Errorf("upsert did not replace inbox: %+v", got[urls[0]])
	}
	if got[urls[1]].UpdatedAt.IsZero() {
		t.Error("UpdatedAt not parsed")
	}
	if empty, err := s.GetActorInboxes(nil); err != nil || len(empty) != 0 {
		t.Errorf("empty lookup = %v, %v", empty, err)
	}

	if n, err := s.DeleteActorInboxesByURL("https://example.com/inbox"); err != nil || int(n) != len(urls) {
		t.Errorf("DeleteActorInboxesByURL removed %d (err %v), want %d", n, err, len(urls))
	}
	if err := s.DeleteActorInbox("https://solo.example/users/a"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetActorInboxes([]string{urls[3], "https://solo.example/users/a"}); len(got) != 0 {
		t.Errorf("records remain after delete: %v", got)
	}
}

func TestGetActorForKey_CachesHitsOnly(t *testing.T) {
	s := openMemStore(t)
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	// A miss must not be cached: the mapping can be stored later.
	if _, ok := s.GetActorForKey("pk1"); ok {
		t.Fatal("unexpected hit")
	}
	if err := s.StoreActorKey("pk1", "https://example.com/users/a"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ { // second read is served from the cache
		if got, ok := s.GetActorForKey("pk1"); !ok || got != "https://example.com/users/a" {
			t.Fatalf("read %d: got %q, %v", i, got, ok)
		}
	}
}

func TestGetKVPrefix(t *testing.T) {
	s := openMemStore(t)
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"bsky_follow_did:a":        "rkey-a",
		"bsky_follow_did:b":        "rkey-b",
		"bsky_follow_handle_did:a": "a.example",
		"bskyXfollowXdid:c":        "underscore must not act as a wildcard",
		"other":                    "x",
	} {
		if err := s.SetKV(k, v); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.GetKVPrefix("bsky_follow_")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"bsky_follow_did:a":        "rkey-a",
		"bsky_follow_did:b":        "rkey-b",
		"bsky_follow_handle_did:a": "a.example",
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}
