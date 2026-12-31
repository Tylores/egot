package handler

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/Tylores/egot/internal/egotserver/identity"
	"github.com/Tylores/egot/internal/registry"
	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/sep"
)

func TestMUPPersistenceAcrossRestart(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "egot.db")

	cert := &x509.Certificate{Raw: []byte("mup-persistence-test-cert")}
	lfdi := sep.ComputeLFDI(cert.Raw)
	sfdi := sep.SFDIFromCert(cert.Raw)
	tlsState := &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{cert}}}

	// Phase 1: open unified SQLite DB, register MUP, post meter reading to /mup/{id}/mr, then close DB.
	repo1 := store.New(dbPath)
	if err := repo1.Load(); err != nil {
		t.Fatalf("repo1.Load: %v", err)
	}
	reg1 := registry.NewWithDB(repo1.DB())
	if err := reg1.Load(); err != nil {
		t.Fatalf("reg1.Load: %v", err)
	}
	if err := reg1.RegisterLFDI(lfdi, sfdi, "mup-test-der"); err != nil {
		t.Fatalf("RegisterLFDI: %v", err)
	}

	h1 := NewHandler(repo1)

	mrid := "mup-meter-1"
	mupPayload := &sep.MirrorUsagePoint{
		UsagePointBase: &sep.UsagePointBase{
			IdentifiedObject: &sep.IdentifiedObject{
				MRID:        &sep.MRIDType{HexBinary128: &mrid},
				Description: "Test DER Meter",
			},
		},
	}
	body, _ := xml.Marshal(mupPayload)
	reqCreate := httptest.NewRequest(http.MethodPost, "/mup", bytes.NewReader(body))
	reqCreate.TLS = tlsState
	wCreate := httptest.NewRecorder()
	identity.Authenticate(reg1, http.HandlerFunc(h1.POSTMirrorUsagePointList)).ServeHTTP(wCreate, reqCreate)
	if wCreate.Code != http.StatusCreated {
		t.Fatalf("POST /mup status = %d, want 201", wCreate.Code)
	}
	if loc := wCreate.Header().Get("Location"); loc != "/mup/mup-meter-1" {
		t.Fatalf("Location = %q, want /mup/mup-meter-1", loc)
	}

	// Post a MirrorMeterReading via /mup/{id}/mr
	start := sep.TimeType(1700000000)
	mmr := &sep.MirrorMeterReading{
		Reading: &sep.Reading{
			ReadingBase: &sep.ReadingBase{
				Value: 7500, // 7.5 kW
				TimePeriod: &sep.DateTimeInterval{
					Start:    &start,
					Duration: 1800, // 30 minutes
				},
			},
		},
	}
	mmrBody, _ := xml.Marshal(mmr)
	reqMR := httptest.NewRequest(http.MethodPost, "/mup/mup-meter-1/mr", bytes.NewReader(mmrBody))
	reqMR.TLS = tlsState
	reqMR.SetPathValue("id1", "mup-meter-1")
	wMR := httptest.NewRecorder()
	identity.Authenticate(reg1, http.HandlerFunc(h1.POSTMirrorMeterReadingList)).ServeHTTP(wMR, reqMR)
	if wMR.Code != http.StatusCreated {
		t.Fatalf("POST /mup/mup-meter-1/mr status = %d, want 201", wMR.Code)
	}

	if err := repo1.Close(); err != nil {
		t.Fatalf("repo1.Close: %v", err)
	}

	// Phase 2: reopen the same SQLite DB to simulate server restart and verify readings persisted.
	repo2 := store.New(dbPath)
	if err := repo2.Load(); err != nil {
		t.Fatalf("repo2.Load: %v", err)
	}
	defer repo2.Close()
	reg2 := registry.NewWithDB(repo2.DB())
	if err := reg2.Load(); err != nil {
		t.Fatalf("reg2.Load: %v", err)
	}

	h2 := NewHandler(repo2)

	reqGet := httptest.NewRequest(http.MethodGet, "/mup/mup-meter-1", nil)
	reqGet.TLS = tlsState
	reqGet.SetPathValue("id1", "mup-meter-1")
	wGet := httptest.NewRecorder()
	identity.Authenticate(reg2, http.HandlerFunc(h2.GETMirrorUsagePoint)).ServeHTTP(wGet, reqGet)
	if wGet.Code != http.StatusOK {
		t.Fatalf("GET /mup/mup-meter-1 after restart status = %d, want 200", wGet.Code)
	}

	var gotMUP sep.MirrorUsagePoint
	if err := xml.NewDecoder(wGet.Body).Decode(&gotMUP); err != nil {
		t.Fatalf("decode MirrorUsagePoint: %v", err)
	}
	if len(gotMUP.MirrorMeterReading) != 1 {
		t.Fatalf("expected 1 persisted reading after restart, got %d", len(gotMUP.MirrorMeterReading))
	}
	if gotMUP.MirrorMeterReading[0].Reading == nil || gotMUP.MirrorMeterReading[0].Reading.Value != 7500 {
		t.Fatalf("unexpected reading value after restart: %+v", gotMUP.MirrorMeterReading[0])
	}

	// Also verify GET /mup/{id}/mr
	reqGetMR := httptest.NewRequest(http.MethodGet, "/mup/mup-meter-1/mr", nil)
	reqGetMR.TLS = tlsState
	reqGetMR.SetPathValue("id1", "mup-meter-1")
	wGetMR := httptest.NewRecorder()
	identity.Authenticate(reg2, http.HandlerFunc(h2.GETMirrorMeterReadingList)).ServeHTTP(wGetMR, reqGetMR)
	if wGetMR.Code != http.StatusOK {
		t.Fatalf("GET /mup/mup-meter-1/mr status = %d, want 200", wGetMR.Code)
	}
	var gotList sep.MirrorMeterReadingList
	if err := xml.NewDecoder(wGetMR.Body).Decode(&gotList); err != nil {
		t.Fatalf("decode MirrorMeterReadingList: %v", err)
	}
	if len(gotList.MirrorMeterReading) != 1 || gotList.MirrorMeterReading[0].Reading.Value != 7500 {
		t.Fatalf("unexpected MirrorMeterReadingList: %+v", gotList)
	}
}
