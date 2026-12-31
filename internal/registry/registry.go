// Package registry provides a shared device registry for authorizing
// LFDIs across all microservices.
package registry

import (
	"crypto/x509"
	"database/sql"
	"encoding/pem"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/sep"
)

// Registry manages authorized device identities.
type Registry struct {
	writeMu    sync.Mutex // orders DB changes and cache publication
	db, reader *sql.DB
	path       string
	ownsDB     bool

	mu     sync.RWMutex
	byLFDI map[string]string
	bySFDI map[string]string
}

// New creates a standalone registry.
func New(path string) *Registry { return &Registry{path: path, ownsDB: true} }

// NewWithDB shares the store writer and optionally its read pool for Load.
func NewWithDB(db *sql.DB, readers ...*sql.DB) *Registry {
	reader := db
	if len(readers) > 0 && readers[0] != nil {
		reader = readers[0]
	}
	return &Registry{db: db, reader: reader}
}

// Load builds a complete replacement cache, including any external bulk inserts.
func (r *Registry) Load() error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	db, reader := r.db, r.reader
	if db == nil {
		if !r.ownsDB {
			return fmt.Errorf("registry: missing database")
		}
		dsn, _, err := store.SQLiteDSNs(r.path)
		if err != nil {
			return err
		}
		db, err = sql.Open("sqlite", dsn)
		if err != nil {
			return err
		}
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		reader = db
		defer func() {
			if r.db == nil {
				db.Close()
			}
		}()
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS authorized_devices (
		lfdi TEXT PRIMARY KEY,
		sfdi TEXT,
		common_name TEXT,
		registered_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_authorized_sfdi ON authorized_devices(sfdi);`); err != nil {
		return fmt.Errorf("registry: schema: %w", err)
	}

	rows, err := reader.Query("SELECT lfdi, COALESCE(sfdi,'') FROM authorized_devices ORDER BY rowid")
	if err != nil {
		return err
	}
	defer rows.Close()
	forward, reverse := make(map[string]string), make(map[string]string)
	for rows.Next() {
		var lfdi, sfdi string
		if err := rows.Scan(&lfdi, &sfdi); err != nil {
			return err
		}
		forward[lfdi] = sfdi
		reverse[strings.TrimLeft(sfdi, "0")] = lfdi
	}
	if err := rows.Err(); err != nil {
		return err
	}
	r.db, r.reader = db, reader
	r.mu.Lock()
	r.byLFDI, r.bySFDI = forward, reverse
	r.mu.Unlock()
	return nil
}

// Close releases an owned database and clears local authorizations.
func (r *Registry) Close() error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	r.mu.Lock()
	r.byLFDI, r.bySFDI = nil, nil
	r.mu.Unlock()
	if r.ownsDB && r.db != nil {
		err := r.db.Close()
		r.db, r.reader = nil, nil
		return err
	}
	return nil
}

type device struct{ lfdi, sfdi, cn string }

const registerSQL = "INSERT OR REPLACE INTO authorized_devices (lfdi, sfdi, common_name) VALUES (?, ?, ?)"

// publish runs only after the database commits, with writeMu held.
func (r *Registry) publish(devices []device) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, d := range devices {
		if old, ok := r.byLFDI[d.lfdi]; ok {
			key := strings.TrimLeft(old, "0")
			if r.bySFDI[key] == d.lfdi {
				delete(r.bySFDI, key)
			}
		}
		r.byLFDI[d.lfdi] = d.sfdi
		r.bySFDI[strings.TrimLeft(d.sfdi, "0")] = d.lfdi
	}
}

// RegisterLFDI authorizes one identity after persisting it.
func (r *Registry) RegisterLFDI(lfdi, sfdi, cn string) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	if r.byLFDI == nil {
		return fmt.Errorf("registry: not loaded")
	}
	if _, err := r.db.Exec(registerSQL, lfdi, sfdi, cn); err != nil {
		return err
	}
	r.publish([]device{{lfdi, sfdi, cn}})
	return nil
}

// IsAuthorized checks membership without acquiring a SQLite connection.
func (r *Registry) IsAuthorized(lfdi string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.byLFDI[lfdi]
	return ok
}

// LookupLFDIBySFDI accepts both padded and unpadded numeric strings.
func (r *Registry) LookupLFDIBySFDI(sfdi string) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	lfdi, ok := r.bySFDI[strings.TrimLeft(sfdi, "0")]
	return lfdi, ok
}

// ListAuthorized returns a snapshot independent of later registrations.
func (r *Registry) ListAuthorized() map[string]string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return maps.Clone(r.byLFDI)
}

// PopulateFromCertDir validates the directory before taking the writer connection.
func (r *Registry) PopulateFromCertDir(dir string) error {
	var devices []device
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := strings.ToLower(entry.Name())
		if entry.IsDir() || !strings.HasSuffix(name, ".crt") || !strings.Contains(name, "client") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		block, _ := pem.Decode(data)
		if block == nil {
			return fmt.Errorf("registry: invalid PEM in %s", path)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return fmt.Errorf("registry: parse %s: %w", path, err)
		}
		lfdi := ComputeLFDI(cert.Raw)
		devices = append(devices, device{lfdi, ComputeSFDI(lfdi), cert.Subject.CommonName})
		return nil
	})
	if err != nil || len(devices) == 0 {
		return err
	}
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	if r.byLFDI == nil {
		return fmt.Errorf("registry: not loaded")
	}
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(registerSQL)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, d := range devices {
		if _, err := stmt.Exec(d.lfdi, d.sfdi, d.cn); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	r.publish(devices)
	return nil
}

// ComputeLFDI calculates the LFDI from a certificate's raw bytes.
// LFDI is the first 160 bits (20 bytes / 40 hex chars) of the SHA-256 hash.
func ComputeLFDI(certRaw []byte) string {
	return sep.ComputeLFDI(certRaw)
}

// ComputeSFDI calculates the canonical 12-digit zero-padded IEEE 2030.5 §6.3.3 SFDI string
// from an LFDI using sep.FormatSFDI.
func ComputeSFDI(lfdi string) string {
	sfdiStr, err := sep.FormatSFDI(lfdi)
	if err != nil {
		return ""
	}
	return sfdiStr
}
