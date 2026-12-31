package registry

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Tylores/egot/sep"
)

func TestComputeSFDI_ZeroPaddedCanonical(t *testing.T) {
	// Leading zero SFDI vector: 0x090B816C1 -> "024279835532"
	lfdi := "090B816C1A000000000000000000000000000000"
	got := ComputeSFDI(lfdi)
	if got != "024279835532" {
		t.Fatalf("ComputeSFDI(%q) = %q, want 024279835532", lfdi, got)
	}
	if len(got) != 12 {
		t.Fatalf("expected 12-digit SFDI, got %d (%q)", len(got), got)
	}

	// Verify consistency with sep.FormatSFDI.
	want, err := sep.FormatSFDI(lfdi)
	if err != nil {
		t.Fatalf("sep.FormatSFDI error: %v", err)
	}
	if got != want {
		t.Fatalf("ComputeSFDI (%q) != sep.FormatSFDI (%q)", got, want)
	}
}

func TestRegistryPersistenceAndLookup(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "egot.db")
	r := New(dbPath)
	if err := r.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	defer r.Close()

	lfdi := "090B816C1A000000000000000000000000000000"
	sfdi := ComputeSFDI(lfdi)
	if err := r.RegisterLFDI(lfdi, sfdi, "client-0001"); err != nil {
		t.Fatalf("RegisterLFDI: %v", err)
	}

	if !r.IsAuthorized(lfdi) {
		t.Fatalf("expected %s to be authorized", lfdi)
	}
	if gotLFDI, ok := r.LookupLFDIBySFDI(sfdi); !ok || gotLFDI != lfdi {
		t.Fatalf("LookupLFDIBySFDI(%q) = (%q, %v), want (%q, true)", sfdi, gotLFDI, ok, lfdi)
	}
	// Also test unpadded SFDI lookup
	if gotLFDI, ok := r.LookupLFDIBySFDI("24279835532"); !ok || gotLFDI != lfdi {
		t.Fatalf("LookupLFDIBySFDI unpadded = (%q, %v), want (%q, true)", gotLFDI, ok, lfdi)
	}
}

func TestRegistryCacheReloadAndUpdates(t *testing.T) {
	for _, name := range []string{":memory:", "file::memory:?cache=shared", "file:devices?mode=memory", filepath.Join(t.TempDir(), "devices?#%.db")} {
		t.Run(name, func(t *testing.T) {
			r := New(name)
			if err := r.Load(); err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if err := r.RegisterLFDI("a", "0001", "client"); err != nil {
				t.Fatal(err)
			}
			if err := r.RegisterLFDI("a", "0002", "client"); err != nil {
				t.Fatal(err)
			}
			if _, ok := r.LookupLFDIBySFDI("1"); ok {
				t.Fatal("stale reverse mapping")
			}
			if _, err := r.db.Exec("INSERT INTO authorized_devices (lfdi,sfdi) VALUES ('b','0003')"); err != nil {
				t.Fatal(err)
			}
			if r.IsAuthorized("b") {
				t.Fatal("unexpected database fallback")
			}
			if err := r.Load(); err != nil {
				t.Fatal(err)
			}
			if r.db.Stats().MaxOpenConnections != 1 {
				t.Fatal("standalone pool not bounded")
			}
			tx, err := r.db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			done := make(chan bool, 1)
			go func() {
				snapshot := r.ListAuthorized()
				delete(snapshot, "b")
				got, ok := r.LookupLFDIBySFDI("3")
				done <- ok && got == "b" && r.IsAuthorized("b") && !r.IsAuthorized("unknown")
			}()
			select {
			case valid := <-done:
				if !valid {
					t.Fatal("incorrect cached authorization")
				}
			case <-time.After(time.Second):
				t.Fatal("cache blocked on SQLite writer")
			}
		})
	}
}

func TestRegistryBulkRollback(t *testing.T) {
	r := New(":memory:")
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := r.PopulateFromCertDir(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Fatal("missing directory should fail")
	}
	dir := t.TempDir()
	for _, name := range []string{"client-0001.crt", "client-0002.crt"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "ssl", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.db.Exec(`CREATE TRIGGER reject_second BEFORE INSERT ON authorized_devices
 WHEN (SELECT count(*) FROM authorized_devices)>0 BEGIN SELECT RAISE(ABORT,'bad cert'); END`); err != nil {
		t.Fatal(err)
	}
	if err := r.PopulateFromCertDir(dir); err == nil {
		t.Fatal("expected registration failure")
	}
	if len(r.ListAuthorized()) != 0 {
		t.Fatal("failed transaction published authorizations")
	}
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	if len(r.ListAuthorized()) != 0 {
		t.Fatal("partially committed registration")
	}
	if _, err := r.db.Exec("DROP TRIGGER reject_second"); err != nil {
		t.Fatal(err)
	}
	if err := r.PopulateFromCertDir(dir); err != nil {
		t.Fatal(err)
	}
	if len(r.ListAuthorized()) != 2 {
		t.Fatal("missing bulk registrations")
	}
}
