// Package registry provides a shared device registry for authorizing
// LFDIs across all microservices.
package registry

import (
	"crypto/x509"
	"database/sql"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Tylores/egot/sep"
	_ "modernc.org/sqlite"
)

// Registry manages authorized device identities.
type Registry struct {
	db     *sql.DB
	path   string
	ownsDB bool
}

// New creates a new Registry using the specified database path.
func New(path string) *Registry {
	return &Registry{path: path, ownsDB: true}
}

// NewWithDB creates a Registry backed by an existing shared SQLite *sql.DB connection.
// Calling Close on a Registry created with NewWithDB does not close the shared DB.
func NewWithDB(db *sql.DB) *Registry {
	return &Registry{db: db, ownsDB: false}
}

// Load opens the registry database (unless a shared *sql.DB was supplied via NewWithDB)
// and ensures the schema exists.
func (r *Registry) Load() error {
	db := r.db
	if db == nil {
		dsn := r.path
		if r.path != ":memory:" && !strings.HasPrefix(r.path, "file:") {
			if err := os.MkdirAll(filepath.Dir(r.path), 0o755); err != nil {
				return fmt.Errorf("registry: mkdir: %w", err)
			}
			dsn = fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)", r.path)
		}

		var err error
		db, err = sql.Open("sqlite", dsn)
		if err != nil {
			return fmt.Errorf("registry: open: %w", err)
		}
		if r.path == ":memory:" {
			db.SetMaxOpenConns(1)
		}
		pragmas := []string{
			"PRAGMA journal_mode=WAL;",
			"PRAGMA synchronous=NORMAL;",
			"PRAGMA busy_timeout=5000;",
		}
		for _, p := range pragmas {
			if _, err := db.Exec(p); err != nil {
				db.Close()
				return fmt.Errorf("registry: pragma %s: %w", p, err)
			}
		}
		r.db = db
	}

	schema := `CREATE TABLE IF NOT EXISTS authorized_devices (
		lfdi TEXT PRIMARY KEY,
		sfdi TEXT,
		common_name TEXT,
		registered_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);`

	if _, err := db.Exec(schema); err != nil {
		if r.ownsDB {
			db.Close()
			r.db = nil
		}
		return fmt.Errorf("registry: schema: %w", err)
	}

	return nil
}

// Close closes the registry database if it is owned by this Registry.
func (r *Registry) Close() error {
	if r.db != nil && r.ownsDB {
		return r.db.Close()
	}
	return nil
}

// RegisterLFDI adds an LFDI to the authorized devices list.
func (r *Registry) RegisterLFDI(lfdi, sfdi, cn string) error {
	if r.db == nil {
		return fmt.Errorf("registry: not loaded")
	}
	_, err := r.db.Exec("INSERT OR REPLACE INTO authorized_devices (lfdi, sfdi, common_name) VALUES (?, ?, ?)", lfdi, sfdi, cn)
	return err
}

// IsAuthorized checks if an LFDI is in the registry.
func (r *Registry) IsAuthorized(lfdi string) bool {
	if r.db == nil {
		return false
	}
	var exists bool
	err := r.db.QueryRow("SELECT EXISTS(SELECT 1 FROM authorized_devices WHERE lfdi = ?)", lfdi).Scan(&exists)
	if err != nil {
		return false
	}
	return exists
}

// LookupLFDIBySFDI resolves an authorized device's LFDI from its SFDI string
// (accepting either zero-padded 12-digit or unpadded numeric strings).
func (r *Registry) LookupLFDIBySFDI(sfdi string) (string, bool) {
	if r.db == nil {
		return "", false
	}
	var lfdi string
	err := r.db.QueryRow(
		"SELECT lfdi FROM authorized_devices WHERE sfdi = ? OR LTRIM(sfdi, '0') = LTRIM(?, '0') LIMIT 1",
		sfdi, sfdi,
	).Scan(&lfdi)
	if err != nil {
		return "", false
	}
	return lfdi, true
}

// ListAuthorized returns all authorized device records (LFDI -> SFDI).
func (r *Registry) ListAuthorized() map[string]string {
	result := make(map[string]string)
	if r.db == nil {
		return result
	}
	rows, err := r.db.Query("SELECT lfdi, sfdi FROM authorized_devices")
	if err != nil {
		return result
	}
	defer rows.Close()
	for rows.Next() {
		var lfdi, sfdi string
		if err := rows.Scan(&lfdi, &sfdi); err == nil {
			result[lfdi] = sfdi
		}
	}
	return result
}

// PopulateFromCertDir walks a directory for *.crt files and registers them.
// It specifically looks for files with 'client' in the name.
func (r *Registry) PopulateFromCertDir(dir string) error {
	return filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(info.Name(), ".crt") {
			return nil
		}
		if !strings.Contains(strings.ToLower(info.Name()), "client") {
			return nil
		}

		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}

		block, _ := pem.Decode(data)
		if block == nil {
			return nil
		}

		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil
		}

		lfdi := ComputeLFDI(cert.Raw)
		sfdi := ComputeSFDI(lfdi)

		return r.RegisterLFDI(lfdi, sfdi, cert.Subject.CommonName)
	})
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
