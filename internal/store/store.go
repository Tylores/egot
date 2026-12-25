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
	"time"

	_ "modernc.org/sqlite"
)

// Entry represents a stored key/value record along with its owner metadata.
type Entry struct {
	Key     string
	OwnerID string
	Value   any
}

// Store is a thread-safe key/value store backed by SQLite.
type Store struct {
	db   *sql.DB
	path string
}

// New creates a new Store whose persistence file is at path.
func New(path string) *Store {
	return &Store{
		path: path,
	}
}

// DB returns the underlying *sql.DB connection pool so other components
// (such as the device registry) can share a single unified SQLite database.
func (s *Store) DB() *sql.DB {
	return s.db
}

// Load opens the SQLite database and ensures the schema exists.
func (s *Store) Load() error {
	dsn := s.path
	if s.path != ":memory:" && !strings.HasPrefix(s.path, "file:") {
		if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
			return fmt.Errorf("store: mkdir: %w", err)
		}
		dsn = fmt.Sprintf(
			"file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=cache_size(-64000)&_pragma=busy_timeout(5000)",
			s.path,
		)
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("store: open: %w", err)
	}

	// Configure connection pooling before running pragmas/schema.
	// SQLite in-memory databases are per-connection unless limited to 1 open conn.
	if s.path == ":memory:" {
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
	} else {
		db.SetMaxOpenConns(25)
		db.SetMaxIdleConns(5)
		db.SetConnMaxLifetime(time.Hour)
	}

	// Enable WAL mode and other performance pragmas
	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA cache_size=-64000;", // 64MB cache
		"PRAGMA busy_timeout=5000;",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			db.Close()
			return fmt.Errorf("store: pragma %s: %w", p, err)
		}
	}

	schema := `CREATE TABLE IF NOT EXISTS kv (
		key TEXT PRIMARY KEY,
		val BLOB,
		owner_id TEXT
	);
	CREATE INDEX IF NOT EXISTS idx_owner ON kv(owner_id);`

	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return fmt.Errorf("store: schema: %w", err)
	}

	s.db = db
	return nil
}

// Close closes the underlying database.
func (s *Store) Close() error {
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

// Save is now a no-op as SQLite persists changes immediately.
// Kept for backward compatibility with existing handlers.
func (s *Store) Save() error {
	return nil
}

// Get returns the value for key and whether it was found.
func (s *Store) Get(key string) (any, bool) {
	if s.db == nil {
		return nil, false
	}

	var buf []byte
	err := s.db.QueryRow("SELECT val FROM kv WHERE key = ?", key).Scan(&buf)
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
	if s.db == nil {
		return fmt.Errorf("store: database not loaded")
	}

	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(&val); err != nil {
		return fmt.Errorf("store: gob encode: %w", err)
	}

	_, err := s.db.Exec("INSERT OR REPLACE INTO kv (key, val, owner_id) VALUES (?, ?, ?)", key, buf.Bytes(), ownerID)
	if err != nil {
		return fmt.Errorf("store: database execute: %w", err)
	}
	return nil
}

// GetByOwner returns all values associated with a specific ownerID.
func (s *Store) GetByOwner(ownerID string) []any {
	if s.db == nil {
		return nil
	}

	rows, err := s.db.Query("SELECT val FROM kv WHERE owner_id = ?", ownerID)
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
	if s.db == nil {
		return nil
	}

	rows, err := s.db.Query("SELECT key, owner_id, val FROM kv ORDER BY key")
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
	if s.db == nil {
		return nil
	}

	rows, err := s.db.Query("SELECT key, owner_id, val FROM kv WHERE key LIKE ? ORDER BY key", prefix+"%")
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
	if s.db == nil {
		return nil
	}

	rows, err := s.db.Query("SELECT key, owner_id, val FROM kv WHERE owner_id = ? AND key LIKE ? ORDER BY key", ownerID, prefix+"%")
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
	if s.db == nil {
		return
	}
	_, _ = s.db.Exec("DELETE FROM kv WHERE key = ?", key)
}

// Clear removes all operational key/value rows from the kv table while
// preserving sibling tables on the shared SQLite database (such as
// authorized_devices).
func (s *Store) Clear() error {
	if s.db == nil {
		return fmt.Errorf("store: database not loaded")
	}
	if _, err := s.db.Exec("DELETE FROM kv"); err != nil {
		return fmt.Errorf("store: clear kv: %w", err)
	}
	return nil
}

// Keys returns all keys currently in the store.
func (s *Store) Keys() []string {
	if s.db == nil {
		return nil
	}

	rows, err := s.db.Query("SELECT key FROM kv")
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
