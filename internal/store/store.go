// Package store provides a high-performance persistent key/value store
// backed by SQLite (CGO-free via modernc.org/sqlite).
//
// Concrete types stored as any must be registered by the caller with
// gob.Register before calling Get or Set.
package store

import (
	"bytes"
	"database/sql"
	"encoding/gob"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// Entry represents a stored key/value record along with its owner metadata.
type Entry struct {
	Key     string
	OwnerID string
	Value   any
}

// Store is a thread-safe key/value and append-only MUP reading store backed by
// SQLite (CGO-free via modernc.org/sqlite).
//
// File-backed databases use a dedicated single writer connection (MaxOpenConns=1)
// alongside a concurrent read pool under WAL mode so thousands of concurrent
// mTLS DER clients never contend on SQLite write locks or trigger SQLITE_BUSY.
type Store struct {
	writeDB *sql.DB
	readDB  *sql.DB
	path    string

	// Buffered write-coalescing pipeline for append-only mup_readings.
	mupLifecycleMu sync.RWMutex
	mupStopped     bool
	mupCh          chan mupWriteItem
	mupWG          sync.WaitGroup
}

// New creates a new Store whose persistence file is at path.
func New(path string) *Store {
	return &Store{
		path: path,
	}
}

// DB returns the underlying writer *sql.DB connection so sibling components
// (such as the device registry) can share a single unified SQLite database
// without competing for SQLite write locks.
func (s *Store) DB() *sql.DB {
	return s.writeDB
}

// Load opens the SQLite database, ensures schemas exist, and starts the
// background write-coalescing flusher for mup_readings.
func (s *Store) Load() error {
	isMemory := s.path == ":memory:" || strings.Contains(s.path, ":memory:")
	writeDSN := s.path
	readDSN := s.path

	if !isMemory && !strings.HasPrefix(s.path, "file:") {
		if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
			return fmt.Errorf("store: mkdir: %w", err)
		}
		writeDSN = fmt.Sprintf(
			"file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=cache_size(-64000)&_pragma=busy_timeout(10000)",
			s.path,
		)
		readDSN = fmt.Sprintf(
			"file:%s?_pragma=journal_mode(WAL)&_pragma=query_only(ON)&_pragma=cache_size(-64000)&_pragma=busy_timeout(10000)",
			s.path,
		)
	}

	writeDB, err := sql.Open("sqlite", writeDSN)
	if err != nil {
		return fmt.Errorf("store: open writer: %w", err)
	}
	// Strictly serialize all SQLite writes through a single connection so
	// concurrent goroutines queue in Go rather than hitting SQLITE_BUSY.
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)
	writeDB.SetConnMaxLifetime(0)

	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA cache_size=-64000;",
		"PRAGMA busy_timeout=10000;",
	}
	for _, p := range pragmas {
		if _, err := writeDB.Exec(p); err != nil {
			writeDB.Close()
			return fmt.Errorf("store: pragma %s: %w", p, err)
		}
	}

	schema := `CREATE TABLE IF NOT EXISTS kv (
		key TEXT PRIMARY KEY,
		val BLOB,
		owner_id TEXT
	);
	CREATE INDEX IF NOT EXISTS idx_owner ON kv(owner_id);
	CREATE TABLE IF NOT EXISTS mup_readings (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		owner_id TEXT NOT NULL,
		mup_id TEXT NOT NULL,
		mmr_mrid TEXT NOT NULL,
		reading_set_mrid TEXT NOT NULL DEFAULT '',
		start_time INTEGER NOT NULL,
		duration INTEGER NOT NULL,
		value INTEGER NOT NULL,
		uom INTEGER NOT NULL DEFAULT 0,
		flow_direction INTEGER NOT NULL DEFAULT 0,
		multiplier INTEGER NOT NULL DEFAULT 0,
		local_id TEXT NOT NULL DEFAULT '',
		description TEXT NOT NULL DEFAULT '',
		has_reading_type INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS idx_mup_readings_mup_start ON mup_readings(mup_id, start_time);
	CREATE INDEX IF NOT EXISTS idx_mup_readings_owner ON mup_readings(owner_id, mup_id, start_time);`

	if _, err := writeDB.Exec(schema); err != nil {
		writeDB.Close()
		return fmt.Errorf("store: schema: %w", err)
	}

	readDB := writeDB
	if !isMemory {
		rdb, err := sql.Open("sqlite", readDSN)
		if err != nil {
			writeDB.Close()
			return fmt.Errorf("store: open reader: %w", err)
		}
		rdb.SetMaxOpenConns(25)
		rdb.SetMaxIdleConns(8)
		rdb.SetConnMaxLifetime(time.Hour)
		if _, err := rdb.Exec("PRAGMA busy_timeout=10000;"); err != nil {
			rdb.Close()
			writeDB.Close()
			return fmt.Errorf("store: reader pragma: %w", err)
		}
		readDB = rdb
	}

	s.writeDB = writeDB
	s.readDB = readDB
	s.startMUPWriter()
	return nil
}

// Close flushes pending batched MUP readings, stops the background writer,
// and closes the underlying SQLite connections.
func (s *Store) Close() error {
	s.stopMUPWriter()

	var firstErr error
	if s.readDB != nil && s.readDB != s.writeDB {
		if err := s.readDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.writeDB != nil {
		if err := s.writeDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Save flushes any buffered MUP readings so all state is durable on disk.
func (s *Store) Save() error {
	return s.FlushMUPReadings()
}

// HasKey reports whether key exists in the kv table without decoding its blob.
func (s *Store) HasKey(key string) bool {
	if s.readDB == nil {
		return false
	}
	var exists int
	err := s.readDB.QueryRow("SELECT 1 FROM kv WHERE key = ? LIMIT 1", key).Scan(&exists)
	return err == nil
}

// Get returns the value for key and whether it was found.
func (s *Store) Get(key string) (any, bool) {
	if s.readDB == nil {
		return nil, false
	}

	var buf []byte
	err := s.readDB.QueryRow("SELECT val FROM kv WHERE key = ?", key).Scan(&buf)
	if err == sql.ErrNoRows {
		return nil, false
	}
	if err != nil {
		return nil, false
	}

	var val any
	if err := gob.NewDecoder(bytes.NewReader(buf)).Decode(&val); err != nil {
		return nil, false
	}

	return val, true
}

// Set stores val under key, replacing any existing value.
func (s *Store) Set(key string, val any) error {
	return s.SetWithOwner(key, val, "")
}

// SetWithOwner stores val under key with an associated ownerID for secondary indexing.
func (s *Store) SetWithOwner(key string, val any, ownerID string) error {
	if s.writeDB == nil {
		return fmt.Errorf("store: database not loaded")
	}

	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(&val); err != nil {
		return fmt.Errorf("store: gob encode: %w", err)
	}

	_, err := s.writeDB.Exec("INSERT OR REPLACE INTO kv (key, val, owner_id) VALUES (?, ?, ?)", key, buf.Bytes(), ownerID)
	if err != nil {
		return fmt.Errorf("store: database execute: %w", err)
	}
	return nil
}

// GetByOwner returns all values associated with a specific ownerID.
func (s *Store) GetByOwner(ownerID string) []any {
	if s.readDB == nil {
		return nil
	}

	rows, err := s.readDB.Query("SELECT val FROM kv WHERE owner_id = ?", ownerID)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var results []any
	for rows.Next() {
		var buf []byte
		if err := rows.Scan(&buf); err != nil {
			continue
		}
		var val any
		if err := gob.NewDecoder(bytes.NewReader(buf)).Decode(&val); err == nil {
			results = append(results, val)
		}
	}
	if err := rows.Err(); err != nil {
		return nil
	}
	return results
}

// GetAllEntries returns all decoded entries (key, owner_id, value) currently in the store.
func (s *Store) GetAllEntries() []Entry {
	if s.readDB == nil {
		return nil
	}

	rows, err := s.readDB.Query("SELECT key, owner_id, val FROM kv ORDER BY key")
	if err != nil {
		return nil
	}
	defer rows.Close()

	var entries []Entry
	for rows.Next() {
		var key, ownerID string
		var buf []byte
		if err := rows.Scan(&key, &ownerID, &buf); err != nil {
			continue
		}
		var val any
		if err := gob.NewDecoder(bytes.NewReader(buf)).Decode(&val); err == nil {
			entries = append(entries, Entry{
				Key:     key,
				OwnerID: ownerID,
				Value:   val,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return nil
	}
	return entries
}

// GetByPrefix returns all decoded entries whose key starts with prefix.
func (s *Store) GetByPrefix(prefix string) []Entry {
	if s.readDB == nil {
		return nil
	}

	rows, err := s.readDB.Query("SELECT key, owner_id, val FROM kv WHERE key LIKE ? ORDER BY key", prefix+"%")
	if err != nil {
		return nil
	}
	defer rows.Close()

	var entries []Entry
	for rows.Next() {
		var key, ownerID string
		var buf []byte
		if err := rows.Scan(&key, &ownerID, &buf); err != nil {
			continue
		}
		var val any
		if err := gob.NewDecoder(bytes.NewReader(buf)).Decode(&val); err == nil {
			entries = append(entries, Entry{
				Key:     key,
				OwnerID: ownerID,
				Value:   val,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return nil
	}
	return entries
}

// GetByOwnerAndPrefix returns all decoded entries matching ownerID and key prefix.
func (s *Store) GetByOwnerAndPrefix(ownerID, prefix string) []Entry {
	if s.readDB == nil {
		return nil
	}

	rows, err := s.readDB.Query("SELECT key, owner_id, val FROM kv WHERE owner_id = ? AND key LIKE ? ORDER BY key", ownerID, prefix+"%")
	if err != nil {
		return nil
	}
	defer rows.Close()

	var entries []Entry
	for rows.Next() {
		var key, owner string
		var buf []byte
		if err := rows.Scan(&key, &owner, &buf); err != nil {
			continue
		}
		var val any
		if err := gob.NewDecoder(bytes.NewReader(buf)).Decode(&val); err == nil {
			entries = append(entries, Entry{
				Key:     key,
				OwnerID: owner,
				Value:   val,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return nil
	}
	return entries
}

// Delete removes key from the store.
func (s *Store) Delete(key string) {
	if s.writeDB == nil {
		return
	}
	_, _ = s.writeDB.Exec("DELETE FROM kv WHERE key = ?", key)
}

// Clear removes all operational rows from kv and mup_readings while
// preserving sibling tables on the shared SQLite database (such as
// authorized_devices).
func (s *Store) Clear() error {
	if s.writeDB == nil {
		return fmt.Errorf("store: database not loaded")
	}
	if err := s.FlushMUPReadings(); err != nil {
		return fmt.Errorf("store: flush mup_readings before clear: %w", err)
	}
	if _, err := s.writeDB.Exec("DELETE FROM kv"); err != nil {
		return fmt.Errorf("store: clear kv: %w", err)
	}
	if _, err := s.writeDB.Exec("DELETE FROM mup_readings"); err != nil {
		return fmt.Errorf("store: clear mup_readings: %w", err)
	}
	return nil
}

// Keys returns all keys currently in the store.
func (s *Store) Keys() []string {
	if s.readDB == nil {
		return nil
	}

	rows, err := s.readDB.Query("SELECT key FROM kv")
	if err != nil {
		return nil
	}
	defer rows.Close()

	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err == nil {
			keys = append(keys, key)
		}
	}
	if err := rows.Err(); err != nil {
		return nil
	}
	return keys
}
