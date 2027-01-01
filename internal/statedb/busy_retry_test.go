package statedb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

var fakeBusyErr = errors.New("database is locked (SQLITE_BUSY)")

func TestWithBusyRetry_SucceedsFirstTry(t *testing.T) {
	calls := 0
	err := withBusyRetry(func() error {
		calls++
		return nil
	})
	if err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
	if calls != 1 {
		t.Errorf("expected 1 call, got %d", calls)
	}
}

func TestWithBusyRetry_RetriesOnBusy(t *testing.T) {
	calls := 0
	err := withBusyRetry(func() error {
		calls++
		if calls < 3 {
			return fakeBusyErr
		}
		return nil
	})
	if err != nil {
		t.Fatalf("expected nil after retries, got %v", err)
	}
	if calls != 3 {
		t.Errorf("expected 3 calls, got %d", calls)
	}
}

func TestWithBusyRetry_DoesNotRetryNonBusy(t *testing.T) {
	other := errors.New("constraint failed: NOT NULL")
	calls := 0
	err := withBusyRetry(func() error {
		calls++
		return other
	})
	if !errors.Is(err, other) {
		t.Errorf("expected %v, got %v", other, err)
	}
	if calls != 1 {
		t.Errorf("expected 1 call (no retry on non-busy), got %d", calls)
	}
}

// shortBusyRetryBudget sets busyRetryBudget to d for the test.
func shortBusyRetryBudget(t *testing.T, d time.Duration) {
	t.Helper()
	old := busyRetryBudget
	busyRetryBudget = d
	t.Cleanup(func() { busyRetryBudget = old })
}

func TestWithBusyRetry_ExhaustsRetries(t *testing.T) {
	shortBusyRetryBudget(t, 100*time.Millisecond)
	before := BusyStats()
	calls := 0
	start := time.Now()
	err := withBusyRetry(func() error {
		calls++
		return fakeBusyErr
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("expected error after exhausted retries, got nil")
	}
	if !isSQLiteBusy(err) {
		t.Errorf("expected busy error, got %v", err)
	}
	if calls < 2 {
		t.Errorf("expected retries within the budget, got %d attempts", calls)
	}
	if elapsed < 100*time.Millisecond {
		t.Errorf("gave up after %v, before the %v budget", elapsed, 100*time.Millisecond)
	}
	after := BusyStats()
	if got := after.Busy - before.Busy; got != uint64(calls) {
		t.Errorf("Busy counter rose by %d, want %d (one per busy attempt)", got, calls)
	}
	if got := after.Contended - before.Contended; got != 1 {
		t.Errorf("Contended counter rose by %d, want 1", got)
	}
	if got := after.Exhausted - before.Exhausted; got != 1 {
		t.Errorf("Exhausted counter rose by %d, want 1", got)
	}
}

// TestWithBusyRetry_CountsResolvedContention: an operation that met BUSY
// twice and then succeeded counts two busy attempts and one contended
// operation, and no exhaustion.
func TestWithBusyRetry_CountsResolvedContention(t *testing.T) {
	before := BusyStats()
	calls := 0
	err := withBusyRetry(func() error {
		calls++
		if calls < 3 {
			return fakeBusyErr
		}
		return nil
	})
	if err != nil {
		t.Fatalf("expected nil after retries, got %v", err)
	}
	after := BusyStats()
	if got := after.Busy - before.Busy; got != 2 {
		t.Errorf("Busy counter rose by %d, want 2", got)
	}
	if got := after.Contended - before.Contended; got != 1 {
		t.Errorf("Contended counter rose by %d, want 1", got)
	}
	if got := after.Exhausted - before.Exhausted; got != 0 {
		t.Errorf("Exhausted counter rose by %d, want 0", got)
	}
}

// TestWithBusyRetry_NoContentionCountsNothing: a first-try success leaves
// the counters alone.
func TestWithBusyRetry_NoContentionCountsNothing(t *testing.T) {
	before := BusyStats()
	if err := withBusyRetry(func() error { return nil }); err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
	if after := BusyStats(); after != before {
		t.Errorf("counters moved without contention: before %+v, after %+v", before, after)
	}
}

// TestOpen_WriterBusyTimeout: every read-write connection waits 15 s for a
// peer's lock, set per connection through the DSN.
func TestOpen_WriterBusyTimeout(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	check := func(name string, s *StateDB) {
		t.Helper()
		ctx := context.Background()
		// Two pinned connections: the pragma must hold on a fresh pool
		// connection, not only on the one that opened the database.
		for i := 0; i < 2; i++ {
			conn, err := s.db.Conn(ctx)
			if err != nil {
				t.Fatalf("%s conn: %v", name, err)
			}
			defer conn.Close()
			var ms int
			if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&ms); err != nil {
				t.Fatalf("%s PRAGMA busy_timeout: %v", name, err)
			}
			if ms != 15000 {
				t.Errorf("%s connection %d busy_timeout = %d, want 15000", name, i, ms)
			}
		}
	}
	check("Open", db)
	existing, err := OpenExisting(dbPath)
	if err != nil {
		t.Fatalf("OpenExisting: %v", err)
	}
	t.Cleanup(func() { existing.Close() })
	check("OpenExisting", existing)
}

// TestWriteStatus_OutlastsLongPeerLock: a peer holding the write lock for
// 400 ms, longer than the old ~150 ms retry budget, no longer fails a writer
// whose SQLITE_BUSY comes back at once (busy_timeout=0 here stands in for the
// read-to-write upgrade, which skips SQLite's busy handler).
func TestWriteStatus_OutlastsLongPeerLock(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	db := openSingleConnDB(t, dbPath)
	if err := db.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if err := db.SaveInstance(&InstanceRow{
		ID: "inst-1", Title: "t", ProjectPath: "/tmp", GroupPath: "g",
		Tool: "shell", Status: "idle", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("SaveInstance: %v", err)
	}

	before := BusyStats()
	lockHeld := briefWriteLock(t, dbPath, 400*time.Millisecond)
	if err := db.WriteStatus("inst-1", "running", "shell"); err != nil {
		t.Fatalf("WriteStatus behind a 400 ms peer lock: %v", err)
	}
	<-lockHeld
	after := BusyStats()
	if after.Contended == before.Contended {
		t.Errorf("WriteStatus met the peer lock but Contended did not rise: %+v", after)
	}
	if after.Exhausted != before.Exhausted {
		t.Errorf("Exhausted rose by %d, want 0", after.Exhausted-before.Exhausted)
	}
}

// openSingleConnDB opens a StateDB configured with a single connection and
// busy_timeout=0 so SQLITE_BUSY surfaces immediately when another connection
// holds a write lock. This makes app-level retry behavior deterministic.
func openSingleConnDB(t *testing.T, dbPath string) *StateDB {
	t.Helper()
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	db.db.SetMaxOpenConns(1)
	if _, err := db.db.Exec("PRAGMA busy_timeout=0"); err != nil {
		t.Fatalf("set busy_timeout=0: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// briefWriteLock acquires a SQLite write lock on dbPath via BEGIN IMMEDIATE,
// holds it for d, then releases. Returns a channel closed after release.
func briefWriteLock(t *testing.T, dbPath string, d time.Duration) <-chan struct{} {
	t.Helper()
	holder, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("holder open: %v", err)
	}
	if _, err := holder.Exec("PRAGMA busy_timeout=5000"); err != nil {
		holder.Close()
		t.Fatalf("holder pragma: %v", err)
	}
	ctx := context.Background()
	conn, err := holder.Conn(ctx)
	if err != nil {
		holder.Close()
		t.Fatalf("holder conn: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		conn.Close()
		holder.Close()
		t.Fatalf("BEGIN IMMEDIATE: %v", err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(d)
		_, _ = conn.ExecContext(ctx, "ROLLBACK")
		_ = conn.Close()
		_ = holder.Close()
		close(released)
	}()
	return released
}

// TestWriteStatus_RetriesOnBusy proves WriteStatus tolerates a transient
// SQLITE_BUSY by waiting for the lock to release. Without app-level retry
// (the bug today: transition_daemon.go:149 calls WriteStatus and the helper
// has no retry), this fails immediately when busy_timeout is exhausted.
func TestWriteStatus_RetriesOnBusy(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	db := openSingleConnDB(t, dbPath)
	if err := db.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if err := db.SaveInstance(&InstanceRow{
		ID: "inst-1", Title: "t", ProjectPath: "/tmp", GroupPath: "g",
		Tool: "shell", Status: "idle", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("SaveInstance: %v", err)
	}

	lockHeld := briefWriteLock(t, dbPath, 80*time.Millisecond)
	if err := db.WriteStatus("inst-1", "running", "shell"); err != nil {
		t.Fatalf("WriteStatus under contention: %v", err)
	}
	<-lockHeld
}

// TestUpdateWatcherEventRoutedTo_RetriesOnBusy is the parity test against
// SaveWatcherEvent (which already retries). Pre-fix the asymmetry surfaces
// as transient errors during routing under conductor crash-restart cycles.
func TestUpdateWatcherEventRoutedTo_RetriesOnBusy(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	db := openSingleConnDB(t, dbPath)
	if err := db.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if err := db.SaveWatcher(&WatcherRow{
		ID: "w1", Name: "wt", Type: "webhook",
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("SaveWatcher: %v", err)
	}
	if _, err := db.SaveWatcherEvent("w1", "k1", "s", "subj", "", "", "", 100); err != nil {
		t.Fatalf("SaveWatcherEvent: %v", err)
	}

	lockHeld := briefWriteLock(t, dbPath, 80*time.Millisecond)
	if err := db.UpdateWatcherEventRoutedTo("w1", "k1", "conductor-x", "sess-1"); err != nil {
		t.Fatalf("UpdateWatcherEventRoutedTo under contention: %v", err)
	}
	<-lockHeld
}

// TestPruneWatcherEvents_RetriesOnBusy covers the same retry contract for
// the prune path. Prune is currently called as `_ = pruneWatcherEvents(...)`
// from SaveWatcherEvent so a swallowed BUSY would let the table grow.
func TestPruneWatcherEvents_RetriesOnBusy(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	db := openSingleConnDB(t, dbPath)
	if err := db.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if err := db.SaveWatcher(&WatcherRow{
		ID: "w1", Name: "wt", Type: "webhook",
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("SaveWatcher: %v", err)
	}
	for i := 0; i < 6; i++ {
		if _, err := db.SaveWatcherEvent("w1", fmt.Sprintf("k%d", i), "s", "sub", "", "", "", 1000); err != nil {
			t.Fatalf("seed event: %v", err)
		}
	}

	lockHeld := briefWriteLock(t, dbPath, 80*time.Millisecond)
	if err := db.pruneWatcherEvents("w1", 3); err != nil {
		t.Fatalf("pruneWatcherEvents under contention: %v", err)
	}
	<-lockHeld

	var n int
	if err := db.db.QueryRow("SELECT COUNT(*) FROM watcher_events WHERE watcher_id='w1'").Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 3 {
		t.Errorf("expected 3 rows after prune, got %d", n)
	}
}
