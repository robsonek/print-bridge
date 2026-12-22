// Package idempotency persists print-job idempotency keys to SQLite, enabling
// resume-by-key: a retried request replays a terminal result or resumes polling
// of an in-flight CUPS job instead of resubmitting.
package idempotency

import (
	"database/sql"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type Record struct {
	Key          string
	ResponseJSON string
	CUPSJobID    string
	Terminal     bool
	// Fault: kod apierr faultu sprzętowego zapisany przy pending ("" = brak).
	// Resume-po-faulcie nie może zwrócić "printed" — fizyczny wynik jest
	// nieobserwowalny (format bywa odrzucany przy recovery medium).
	Fault     string
	CreatedAt time.Time
}

type Store struct {
	db  *sql.DB
	ttl time.Duration
}

func Open(path string, ttlDays int) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	// SQLite tolerates only one writer at a time. database/sql defaults to an
	// unbounded pool, so concurrent HTTP handlers and the cleanupLoop DELETE can
	// land on separate connections and race -> SQLITE_BUSY ("database is locked").
	// Pin the pool to a single connection to serialize all writes in-process.
	db.SetMaxOpenConns(1)
	// WAL improves concurrent read/write tolerance for the agent's single writer.
	if _, err := db.Exec(`PRAGMA journal_mode=WAL;`); err != nil {
		return nil, err
	}
	// busy_timeout: wait up to 5s for the writer lock instead of failing
	// immediately with SQLITE_BUSY (modernc.org/sqlite applies no default).
	// Belt-and-suspenders alongside SetMaxOpenConns(1) — also covers any
	// out-of-process access to the same DB file.
	if _, err := db.Exec(`PRAGMA busy_timeout=5000;`); err != nil {
		return nil, err
	}
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS idempotency (
			key          TEXT PRIMARY KEY,
			response_json TEXT NOT NULL DEFAULT '',
			cups_job_id  TEXT NOT NULL DEFAULT '',
			terminal     INTEGER NOT NULL DEFAULT 0,
			created_at   TEXT NOT NULL
		);
		CREATE INDEX IF NOT EXISTS idx_idem_created ON idempotency(created_at);
	`); err != nil {
		return nil, err
	}
	// Migracja istniejących baz (kolumna dodana w v0.4.x): duplikat kolumny to
	// jedyny oczekiwany błąd i oznacza "już zmigrowane".
	if _, err := db.Exec(`ALTER TABLE idempotency ADD COLUMN fault TEXT NOT NULL DEFAULT ''`); err != nil &&
		!strings.Contains(err.Error(), "duplicate column") {
		return nil, err
	}
	return &Store{db: db, ttl: time.Duration(ttlDays) * 24 * time.Hour}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Get returns the record for key. Records older than TTL (or with a corrupt
// created_at) are deleted and reported absent: zostawiony wiersz oddałby stary
// created_at nowemu drukowi z tym kluczem, a retry po nim drukowałby duplikat.
func (s *Store) Get(key string) (Record, bool, error) {
	var (
		r       Record
		term    int
		created string
	)
	err := s.db.QueryRow(
		`SELECT key, response_json, cups_job_id, terminal, fault, created_at FROM idempotency WHERE key = ?`, key,
	).Scan(&r.Key, &r.ResponseJSON, &r.CUPSJobID, &term, &r.Fault, &created)
	if err == sql.ErrNoRows {
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, err
	}
	r.Terminal = term == 1
	t, perr := time.Parse(time.RFC3339, created)
	if perr != nil {
		// created_at is corrupt / not RFC3339. Fail CLOSED: treat the row as
		// expired/invalid so a malformed record cannot become an un-expiring,
		// unremovable entry (it would otherwise skip the TTL gate forever).
		return Record{}, false, s.remove(key)
	}
	r.CreatedAt = t
	if time.Since(t) > s.ttl {
		return Record{}, false, s.remove(key)
	}
	return r, true, nil
}

// CheckWritable wykonuje prawdziwy zapis (wstaw i usuń w jednej transakcji). Pełny
// dysk albo baza tylko do odczytu wychodzą przed drukiem, a nie po nim.
func (s *Store) CheckWritable() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() // po Commit bez skutku
	const probe = "\x00writable-probe"
	if _, err := tx.Exec(`INSERT OR REPLACE INTO idempotency(key, created_at) VALUES(?, '')`, probe); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM idempotency WHERE key = ?`, probe); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) remove(key string) error {
	_, err := s.db.Exec(`DELETE FROM idempotency WHERE key = ?`, key)
	return err
}

func (s *Store) SavePending(key, cupsJobID, fault string) error {
	_, err := s.db.Exec(`
		INSERT INTO idempotency(key, cups_job_id, terminal, fault, created_at)
		VALUES(?, ?, 0, ?, ?)
		ON CONFLICT(key) DO UPDATE SET cups_job_id = excluded.cups_job_id, fault = excluded.fault`,
		key, cupsJobID, fault, time.Now().UTC().Format(time.RFC3339))
	return err
}

func (s *Store) SaveTerminal(key, responseJSON string) error {
	_, err := s.db.Exec(`
		INSERT INTO idempotency(key, response_json, terminal, created_at)
		VALUES(?, ?, 1, ?)
		ON CONFLICT(key) DO UPDATE SET response_json = excluded.response_json, terminal = 1`,
		key, responseJSON, time.Now().UTC().Format(time.RFC3339))
	return err
}

// Cleanup deletes rows older than TTL relative to now. Returns rows removed.
func (s *Store) Cleanup(now time.Time) (int64, error) {
	cutoff := now.Add(-s.ttl).UTC().Format(time.RFC3339)
	res, err := s.db.Exec(`DELETE FROM idempotency WHERE created_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
