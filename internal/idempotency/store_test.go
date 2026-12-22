package idempotency

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func openTemp(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "idem.db"), 30)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestMissingKey(t *testing.T) {
	s := openTemp(t)
	_, found, err := s.Get("pj:1")
	if err != nil {
		t.Fatal(err)
	}
	if found {
		t.Fatal("missing key must report found=false")
	}
}

func TestPendingThenTerminalReplay(t *testing.T) {
	s := openTemp(t)
	if err := s.SavePending("pj:1", "cups-7", ""); err != nil {
		t.Fatal(err)
	}
	rec, found, _ := s.Get("pj:1")
	if !found || rec.Terminal || rec.CUPSJobID != "cups-7" {
		t.Fatalf("pending record wrong: %+v found=%v", rec, found)
	}
	if err := s.SaveTerminal("pj:1", `{"status":"printed"}`); err != nil {
		t.Fatal(err)
	}
	rec, found, _ = s.Get("pj:1")
	if !found || !rec.Terminal || rec.ResponseJSON != `{"status":"printed"}` {
		t.Fatalf("terminal record wrong: %+v", rec)
	}
}

// #22: a row whose created_at is not parseable RFC3339 must be treated as
// expired/corrupt — Get must report found=false, not return an un-expiring record.
func TestGetUnparsableCreatedAtTreatedAsAbsent(t *testing.T) {
	s := openTemp(t)
	if err := s.SavePending("pj:bad", "cups-9", ""); err != nil {
		t.Fatal(err)
	}
	// Corrupt the created_at to a non-RFC3339 value.
	if _, err := s.db.Exec(
		`UPDATE idempotency SET created_at = 'not-a-timestamp' WHERE key = 'pj:bad'`,
	); err != nil {
		t.Fatal(err)
	}
	rec, found, err := s.Get("pj:bad")
	if err != nil {
		t.Fatalf("Get returned error: %v", err)
	}
	if found {
		t.Fatalf("record with unparseable created_at must report found=false, got %+v", rec)
	}
}

// #12/#19: concurrent SavePending from many goroutines must not surface
// "database is locked" (SQLITE_BUSY). SetMaxOpenConns(1) serializes writers.
func TestConcurrentSavePendingNoLockError(t *testing.T) {
	s := openTemp(t)
	const writers = 16
	const perWriter = 50
	var wg sync.WaitGroup
	errCh := make(chan error, writers*perWriter)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				key := fmt.Sprintf("pj:%d-%d", w, i)
				if err := s.SavePending(key, fmt.Sprintf("cups-%d-%d", w, i), ""); err != nil {
					errCh <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent SavePending failed (database is locked?): %v", err)
	}
}

func TestCleanupRemovesExpired(t *testing.T) {
	s := openTemp(t)
	s.SaveTerminal("old", `{}`)
	// Backdate the row beyond TTL.
	if _, err := s.db.Exec(`UPDATE idempotency SET created_at = ? WHERE key = 'old'`,
		time.Now().Add(-40*24*time.Hour).UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	s.SaveTerminal("fresh", `{}`)
	n, err := s.Cleanup(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("cleaned %d rows, want 1", n)
	}
	if _, found, _ := s.Get("fresh"); !found {
		t.Error("fresh row must survive cleanup")
	}
}

func TestFaultMarkerRoundtrip(t *testing.T) {
	s := openTemp(t)
	if err := s.SavePending("k-fault", "7", "PRINTER_OUT_OF_PAPER"); err != nil {
		t.Fatal(err)
	}
	r, found, err := s.Get("k-fault")
	if err != nil || !found {
		t.Fatalf("Get: %v found=%v", err, found)
	}
	if r.Fault != "PRINTER_OUT_OF_PAPER" || r.CUPSJobID != "7" {
		t.Errorf("rekord = %+v", r)
	}
	// Upsert nadpisuje fault (np. eskalacja "" -> fault przy resume).
	if err := s.SavePending("k-fault", "7", ""); err != nil {
		t.Fatal(err)
	}
	r, _, _ = s.Get("k-fault")
	if r.Fault != "" {
		t.Errorf("fault po nadpisaniu = %q, want \"\"", r.Fault)
	}
}

// Migracja: baza utworzona STARYM schematem (sprzed kolumny fault — taka leży
// na produkcyjnej VM) musi się otworzyć i obsłużyć fault bez utraty danych.
func TestOpenMigratesOldSchema(t *testing.T) {
	path := t.TempDir() + "/old.db"
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		CREATE TABLE idempotency (
			key          TEXT PRIMARY KEY,
			response_json TEXT NOT NULL DEFAULT '',
			cups_job_id  TEXT NOT NULL DEFAULT '',
			terminal     INTEGER NOT NULL DEFAULT 0,
			created_at   TEXT NOT NULL
		);
		INSERT INTO idempotency(key, cups_job_id, terminal, created_at)
		VALUES('stary', '9', 0, '` + time.Now().UTC().Format(time.RFC3339) + `');
	`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	s, err := Open(path, 30)
	if err != nil {
		t.Fatalf("Open na starym schemacie: %v", err)
	}
	defer s.Close()
	r, found, err := s.Get("stary")
	if err != nil || !found {
		t.Fatalf("Get po migracji: %v found=%v", err, found)
	}
	if r.CUPSJobID != "9" || r.Fault != "" {
		t.Errorf("rekord po migracji = %+v", r)
	}
	// Idempotencja migracji: ponowne Open nie może się wywalić.
	s2, err := Open(path, 30)
	if err != nil {
		t.Fatalf("drugie Open: %v", err)
	}
	_ = s2.Close()
}

// Klucz użyty ponownie po TTL to świeży druk, ale jego nowy rekord musi chronić
// przed duplikatem tak samo jak pierwszy (stary created_at czynił go od razu wygasłym).
func TestReusedKeyAfterTTLIsProtectedAgain(t *testing.T) {
	s := openTemp(t)
	if err := s.SaveTerminal("k", `{"old":1}`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE idempotency SET created_at = '2020-01-01T00:00:00Z'`); err != nil {
		t.Fatal(err)
	}
	if _, found, err := s.Get("k"); found || err != nil {
		t.Fatalf("wygasły: found=%v err=%v", found, err)
	}
	if err := s.SavePending("k", "9", ""); err != nil {
		t.Fatal(err)
	}
	rec, found, err := s.Get("k")
	if err != nil || !found || rec.Terminal || rec.CUPSJobID != "9" || rec.ResponseJSON != "" {
		t.Errorf("po ponownym użyciu: %+v found=%v err=%v, want świeży pending job 9", rec, found, err)
	}
}

func TestCheckWritable(t *testing.T) {
	s := openTemp(t)
	if err := s.CheckWritable(); err != nil {
		t.Fatalf("zdrowa baza: %v", err)
	}
	s.db.SetMaxOpenConns(1)
	if _, err := s.db.Exec(`PRAGMA query_only = 1`); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckWritable(); err == nil {
		t.Error("baza tylko do odczytu: want błąd")
	}
}
