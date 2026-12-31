// Package store provides a high-performance persistent key/value store
// backed by SQLite (CGO-free via modernc.org/sqlite).
//
// Concrete types stored as any must be registered by the caller with
// gob.Register before calling Get or Set.
package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/gob"
	"errors"
	"fmt"
	"net/url"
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

// Store is a thread-safe key/value and MUP reading store backed by
// SQLite (CGO-free via modernc.org/sqlite).
//
// File-backed databases use a dedicated single writer connection (MaxOpenConns=1)
// alongside a concurrent read pool under WAL mode so thousands of concurrent
// mTLS DER clients never contend on SQLite write locks or trigger SQLITE_BUSY.
type Store struct {
	lifecycleMu sync.Mutex // serializes Load and Close
	loaded      bool
	writeDB     *sql.DB
	readDB      *sql.DB
	path        string

	// Buffered write-coalescing pipeline for mup_readings.
	mupLifecycleMu sync.RWMutex
	mupStopped     bool
	mupCh          chan mupWriteItem
	mupSenders     sync.WaitGroup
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

// ReadDB returns the reader pool, or the single connection for in-memory databases.
func (s *Store) ReadDB() *sql.DB { return s.readDB }

// SQLiteDSNs builds the connection strings shared by the store and standalone
// registry. An empty reader DSN means reads must use the writer connection.
func SQLiteDSNs(path string) (string, string, error) {
	var u *url.URL
	var err error
	switch {
	case path == ":memory:" || strings.HasPrefix(path, ":memory:?"):
		u, err = url.Parse("file:" + path)
	case strings.HasPrefix(path, "file:"):
		u, err = url.Parse(path)
	default:
		abs, err := filepath.Abs(path)
		if err != nil {
			return "", "", err
		}
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			return "", "", err
		}
		u = &url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}
	}
	if err != nil {
		return "", "", err
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", "", err
	}
	memory := u.Opaque == ":memory:" || u.Path == ":memory:" || q.Get("mode") == "memory"
	// Retain caller pragmas except those managed by the connection pools.
	synchronous := "synchronous(NORMAL)"
	writerCache := "cache_size(-64000)"
	pragmas := q["_pragma"]
	q.Del("_pragma")
	for _, pragma := range pragmas {
		name, _, _ := strings.Cut(strings.ToLower(pragma), "(")
		name, _, _ = strings.Cut(name, "=")
		switch strings.TrimSpace(name) {
		case "cache_size":
			writerCache = pragma
		case "synchronous":
			synchronous = pragma
		case "journal_mode", "busy_timeout", "query_only":
			// These settings are fixed by the store.
		default:
			q.Add("_pragma", pragma)
		}
	}
	q.Add("_pragma", "busy_timeout(10000)")
	q.Del("_txlock")
	reader := ""
	if !memory {
		readQ := url.Values{}
		for k, values := range q {
			readQ[k] = append([]string(nil), values...)
		}
		readQ.Add("_pragma", "query_only(ON)")
		readQ.Add("_pragma", "cache_size(-8000)")
		u.RawQuery = readQ.Encode()
		reader = u.String()
		q.Add("_pragma", "journal_mode(WAL)")
	}
	q.Add("_pragma", synchronous)
	q.Add("_pragma", writerCache)
	q.Set("_txlock", "immediate")
	u.RawQuery = q.Encode()
	return u.String(), reader, nil
}

func initSchema(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Rebuild the previous AUTOINCREMENT table once. Replaying in ID order
	// retains the most recent value for each interval before enforcing uniqueness.
	var legacy bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table'
		AND name='mup_readings' AND instr(upper(sql),'AUTOINCREMENT')>0)`).Scan(&legacy); err != nil {
		return err
	}
	if legacy {
		if _, err := tx.Exec(`ALTER TABLE mup_readings RENAME TO mup_readings_legacy;
			DROP INDEX IF EXISTS idx_mup_readings_owner;
			DROP INDEX IF EXISTS idx_mup_readings_unique;`); err != nil {
			return err
		}
	}
	schema := `CREATE TABLE IF NOT EXISTS kv (
		key TEXT PRIMARY KEY,
		val BLOB,
		owner_id TEXT
	);
	CREATE INDEX IF NOT EXISTS idx_owner_key ON kv(owner_id, key);
	DROP INDEX IF EXISTS idx_owner;
	CREATE TABLE IF NOT EXISTS mup_readings (
		id INTEGER PRIMARY KEY,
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
	DROP INDEX IF EXISTS idx_mup_readings_mup_start;
	CREATE UNIQUE INDEX IF NOT EXISTS idx_mup_readings_unique ON mup_readings
		(owner_id, mup_id, mmr_mrid, start_time, duration, uom, flow_direction);
	CREATE INDEX IF NOT EXISTS idx_mup_readings_owner ON mup_readings(owner_id, mup_id, start_time);`

	if _, err := tx.Exec(schema); err != nil {
		return err
	}
	if legacy {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO mup_readings SELECT * FROM mup_readings_legacy ORDER BY id;
			DROP TABLE mup_readings_legacy;`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Load opens SQLite and starts one MUP writer per store.
func (s *Store) Load() error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.loaded {
		return nil
	}
	writeDSN, readDSN, err := SQLiteDSNs(s.path)
	if err != nil {
		return fmt.Errorf("store: SQLite DSN: %w", err)
	}
	writer, err := sql.Open("sqlite", writeDSN)
	if err != nil {
		return err
	}
	writer.SetMaxOpenConns(1)
	writer.SetMaxIdleConns(1)
	if err := initSchema(writer); err != nil {
		writer.Close()
		return fmt.Errorf("store: schema: %w", err)
	}
	reader := writer
	if readDSN != "" {
		reader, err = sql.Open("sqlite", readDSN)
		if err != nil {
			writer.Close()
			return err
		}
		reader.SetMaxOpenConns(25)
		reader.SetMaxIdleConns(8)
		reader.SetConnMaxLifetime(time.Hour)
		if err := reader.Ping(); err != nil {
			reader.Close()
			writer.Close()
			return fmt.Errorf("store: reader: %w", err)
		}
	}
	s.writeDB, s.readDB = writer, reader
	s.startMUPWriter()
	s.loaded = true
	return nil
}

// Close drains accepted writes before checkpointing and closing SQLite.
func (s *Store) Close() error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if !s.loaded {
		return nil
	}
	s.stopMUPWriter()
	s.loaded = false
	var err error
	if s.readDB != s.writeDB {
		err = s.readDB.Close()
		var busy, frames, checkpointed int
		checkpointErr := s.writeDB.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &checkpointed)
		if busy != 0 {
			checkpointErr = fmt.Errorf("store: WAL checkpoint busy (%d of %d frames)", checkpointed, frames)
		}
		err = errors.Join(err, checkpointErr)
	}
	return errors.Join(err, s.writeDB.Close())
}

// Save waits for previously queued writes.
func (s *Store) Save() error { return s.FlushMUPReadings(context.Background()) }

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
	return s.enqueueMUP(context.Background(), mupWriteItem{op: mupClear})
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
