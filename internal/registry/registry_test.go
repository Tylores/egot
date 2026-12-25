package registry

import (
	"path/filepath"
	"testing"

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
