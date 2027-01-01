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
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/Tylores/egot/sep"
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
	// Add metadata before rebuilding legacy AUTOINCREMENT tables so the
	// column order matches both pre-migration layouts.
	var needsMetadata bool
	if err := tx.QueryRow(`SELECT count(*) > 0 AND sum(name='reading_type') = 0
 FROM pragma_table_info('mup_readings')`).Scan(&needsMetadata); err != nil {
		return err
	}
	if needsMetadata {
		if _, err := tx.Exec("ALTER TABLE mup_readings ADD COLUMN reading_type TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	if legacy {
		if _, err := tx.Exec(`ALTER TABLE mup_readings RENAME TO mup_readings_legacy;
			DROP INDEX IF EXISTS idx_mup_energy;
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
		has_reading_type INTEGER NOT NULL DEFAULT 0,
 reading_type TEXT NOT NULL DEFAULT ''
	);
	DROP INDEX IF EXISTS idx_mup_readings_mup_start;
	CREATE UNIQUE INDEX IF NOT EXISTS idx_mup_readings_unique ON mup_readings
		(owner_id, mup_id, mmr_mrid, start_time, duration, uom, flow_direction);
	CREATE INDEX IF NOT EXISTS idx_mup_energy ON mup_readings
		(owner_id, mup_id, start_time, duration, uom, flow_direction, multiplier, value) WHERE uom IN (0,38,72);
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
	if err != nil && err != sql.ErrNoRows {
		log.Printf("store: check %q: %v", key, err)
	}
	return err == nil
}

// Gob flattens pointers and omits zero fields. Preserve the distinction
// between absent SEP fields and explicit false/zero values with a JSON
// payload. The empty, gob-registered prototype carries the concrete type.
// Existing gob records and other store users continue to decode as before.
type sepRecord struct {
	Prototype any
	Data      []byte
}

func init() { gob.Register(sepRecord{}) }

// Dispatch and settlement touch these resources in large batches. Storing a
// type name and JSON directly avoids writing and decoding a complete gob
// type dictionary per device. A zero length is not a valid gob message.
// Keep the legacy decoder for existing databases and other resource types.
const compactSEP = "\x00SEP1:"

var operationalTypes = func() map[string]reflect.Type {
	types := make(map[string]reflect.Type)
	for _, v := range []any{
		sep.FlowReservationRequest{}, sep.FlowReservationResponse{}, sep.DERControl{},
		sep.LoadShedAvailability{}, sep.EndDeviceControl{}, sep.MirrorUsagePoint{},
		sep.CustomerAccount{}, sep.CustomerAgreement{}, sep.BillingPeriod{},
		sep.HistoricalReading{}, sep.Prepayment{}, sep.AccountBalance{}, sep.CreditRegister{},
	} {
		t := reflect.TypeOf(v)
		types[t.Name()] = t
	}
	return types
}()

func decodeValue(data []byte, dest *any) error {
	if bytes.HasPrefix(data, []byte(compactSEP)) {
		name, payload, ok := bytes.Cut(data[len(compactSEP):], []byte{':'})
		t := operationalTypes[string(name)]
		if !ok || t == nil {
			return fmt.Errorf("store: invalid SEP type")
		}
		v := reflect.New(t).Interface()
		if err := json.Unmarshal(payload, v); err != nil {
			return err
		}
		*dest = v
		return nil
	}
	if err := gob.NewDecoder(bytes.NewReader(data)).Decode(dest); err != nil {
		return err
	}
	if record, ok := (*dest).(sepRecord); ok {
		if err := json.Unmarshal(record.Data, record.Prototype); err != nil {
			return err
		}
		*dest = record.Prototype
	}
	return nil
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
		log.Printf("store: read %q: %v", key, err)
		return nil, false
	}

	var val any
	if err := decodeValue(buf, &val); err != nil {
		log.Printf("store: decode %q: %v", key, err)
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

	data, err := encodeValue(val)
	if err != nil {
		return err
	}
	_, err = s.writeDB.Exec(writeKV, key, data, ownerID)
	return err
}

const writeKV = "INSERT OR REPLACE INTO kv (key, val, owner_id) VALUES (?, ?, ?)"

func encodeValue(val any) ([]byte, error) {
	if t := reflect.TypeOf(val); t != nil && t.Kind() == reflect.Pointer && t.Elem().PkgPath() == reflect.TypeFor[sep.Resource]().PkgPath() {
		data, err := json.Marshal(val)
		if err != nil {
			return nil, fmt.Errorf("store: encode SEP: %w", err)
		}
		if name := t.Elem().Name(); operationalTypes[name] == t.Elem() {
			return append([]byte(compactSEP+name+":"), data...), nil
		}
		val = sepRecord{Prototype: reflect.New(t.Elem()).Interface(), Data: data}
	}
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(&val); err != nil {
		return nil, fmt.Errorf("store: gob encode: %w", err)
	}

	return buf.Bytes(), nil
}

// WriteBatch publishes a complete set of related resources in a single commit.
func (s *Store) WriteBatch(ctx context.Context, entries []Entry) error {
	if s.writeDB == nil {
		return fmt.Errorf("store: database not loaded")
	}
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, writeKV)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, e := range entries {
		data, err := encodeValue(e.Value)
		if err != nil {
			return err
		}
		if _, err = stmt.ExecContext(ctx, e.Key, data, e.OwnerID); err != nil {
			return fmt.Errorf("store: write %s: %w", e.Key, err)
		}
	}
	return tx.Commit()
}

// GetByPrefixWithError reads a single resource family in key order.
func (s *Store) GetByPrefixWithError(prefix string) ([]Entry, error) {
	return s.prefixEntries(prefix, nil)
}

func (s *Store) entries(query string, args ...any) ([]Entry, error) {
	var result []Entry
	err := s.visitEntries(context.Background(), func(e Entry) { result = append(result, e) }, query, args...)
	if err != nil {
		return nil, err
	}
	return result, nil
}

// VisitPrefix streams a resource family in key order. The callback holds
// a reader connection and must not re-enter the store.
func (s *Store) VisitPrefix(ctx context.Context, prefix string, visit func(Entry)) error {
	query, args := prefixQuery(prefix, nil)
	return s.visitEntries(ctx, visit, query, args...)
}

func (s *Store) visitEntries(ctx context.Context, visit func(Entry), query string, args ...any) error {
	if s.readDB == nil {
		return fmt.Errorf("store: database not loaded")
	}
	rows, err := s.readDB.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var entry Entry
		var data []byte
		if err := rows.Scan(&entry.Key, &entry.OwnerID, &data); err != nil {
			return err
		}
		if err := decodeValue(data, &entry.Value); err != nil {
			return fmt.Errorf("store: decode %q: %w", entry.Key, err)
		}
		visit(entry)
	}
	return rows.Err()
}

func logRead(entries []Entry, err error) []Entry {
	if err != nil {
		log.Printf("store: read entries: %v", err)
		return nil
	}
	return entries
}

// GetByOwner returns all values associated with ownerID.
func (s *Store) GetByOwner(ownerID string) []any {
	var values []any
	for _, e := range logRead(s.entries("SELECT key,owner_id,val FROM kv WHERE owner_id = ?", ownerID)) {
		values = append(values, e.Value)
	}
	return values
}

// GetAllEntries returns all decoded entries, logging read errors.
func (s *Store) GetAllEntries() []Entry { return logRead(s.GetAllEntriesWithError()) }

// GetAllEntriesWithError fails the entire scan on any SQL or decoding error.
func (s *Store) GetAllEntriesWithError() ([]Entry, error) {
	return s.entries("SELECT key,COALESCE(owner_id,''),val FROM kv ORDER BY key")
}

// prefixEnd returns the exclusive upper bound under SQLite BINARY collation.
// Empty and all-0xff prefixes have no finite upper bound.
func prefixEnd(prefix string) string {
	for i := len(prefix) - 1; i >= 0; i-- {
		if prefix[i] != 0xff {
			return prefix[:i] + string([]byte{prefix[i] + 1})
		}
	}
	return ""
}

func (s *Store) prefixEntries(prefix string, owner *string) ([]Entry, error) {
	query, args := prefixQuery(prefix, owner)
	return s.entries(query, args...)
}

func prefixQuery(prefix string, owner *string) (string, []any) {
	query := "SELECT key,COALESCE(owner_id,''),val FROM kv WHERE "
	var args []any
	if owner != nil {
		query += "owner_id = ? AND "
		args = append(args, *owner)
	}
	query += "key >= ?"
	args = append(args, prefix)
	if end := prefixEnd(prefix); end != "" {
		query += " AND key < ?"
		args = append(args, end)
	}
	return query + " ORDER BY key", args
}

// GetByPrefix returns entries with a literal, case-sensitive key prefix.
func (s *Store) GetByPrefix(prefix string) []Entry {
	return logRead(s.prefixEntries(prefix, nil))
}

// GetByOwnerAndPrefix returns matching entries for a single owner.
func (s *Store) GetByOwnerAndPrefix(ownerID, prefix string) []Entry {
	return logRead(s.GetByOwnerAndPrefixWithError(ownerID, prefix))
}

// GetByOwnerAndPrefixWithError propagates scan and decoding errors.
func (s *Store) GetByOwnerAndPrefixWithError(ownerID, prefix string) ([]Entry, error) {
	return s.prefixEntries(prefix, &ownerID)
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
		log.Printf("store: query keys: %v", err)
		return nil
	}
	defer rows.Close()

	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			log.Printf("store: scan key: %v", err)
			return nil
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		log.Printf("store: iterate keys: %v", err)
		return nil
	}
	return keys
}
