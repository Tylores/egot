package integration

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/Tylores/egot/internal/egotserver"
	"github.com/Tylores/egot/internal/operator"
	"github.com/Tylores/egot/internal/registry"
	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/sep"
)

func TestGMLCGridServices_FullFlow(t *testing.T) {
	// 1. Setup Shared Infrastructure (single unified SQLite DB)
	dbPath := filepath.Join(t.TempDir(), "egot_integration.db")
	repo := store.New(dbPath)
	if err := repo.Load(); err != nil {
		t.Fatalf("repo.Load: %v", err)
	}
	defer repo.Close()
	reg := registry.NewWithDB(repo.DB())
	if err := reg.Load(); err != nil {
		t.Fatalf("reg.Load: %v", err)
	}

	// 2. Initialize Handlers
	mux, _, err := egotserver.NewMux(repo, reg)
	if err != nil {
		t.Fatal(err)
	}

	// 3. Mock Device Onboarding
	cert := &x509.Certificate{Raw: []byte("test-integration-cert")}
	lfdi := fmt.Sprintf("%X", sha256.Sum256(cert.Raw))[0:40]
	sfdi, _ := sep.ToSFDI(lfdi)
	reg.RegisterLFDI(lfdi, fmt.Sprintf("%d", sfdi), "Integration Test Device")

	tlsState := &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{cert}}}

	// 4. Grid Service Emulation: Load Shed Availability
	lsa := &sep.LoadShedAvailability{
		SheddablePower:       &sep.ActivePower{Value: 15000},
		AvailabilityDuration: 3600,
	}
	bodyLSA, _ := xml.Marshal(lsa)
	reqLSA := httptest.NewRequest("POST", fmt.Sprintf("/edev/%d/lsl", sfdi), bytes.NewBuffer(bodyLSA))
	reqLSA.TLS = tlsState
	wLSA := httptest.NewRecorder()
	mux.ServeHTTP(wLSA, reqLSA)
	if wLSA.Code != http.StatusCreated {
		t.Fatalf("Failed to post LoadShedAvailability: %d", wLSA.Code)
	}

	// Verify LSA retrieval
	reqGSAL := httptest.NewRequest("GET", fmt.Sprintf("/edev/%d/lsl", sfdi), nil)
	reqGSAL.TLS = tlsState
	wGSAL := httptest.NewRecorder()
	mux.ServeHTTP(wGSAL, reqGSAL)
	var lsaList sep.LoadShedAvailabilityList
	xml.NewDecoder(wGSAL.Body).Decode(&lsaList)
	if len(lsaList.LoadShedAvailability) == 0 || lsaList.LoadShedAvailability[0].SheddablePower.Value != 15000 {
		t.Fatalf("LoadShedAvailability not retrieved correctly: %+v", lsaList)
	}

	// 5. Grid Service Emulation: DER Curves (Volt-Var)
	// ... (rest of the code remains similar)
	curveMRID := sep.NormalizeMRID("volt-var-curve-1")
	vvCurve := &sep.DERCurve{YRefType: new(sep.DERUnitRefType), CreationTime: new(sep.TimeType),
		IdentifiedObject: &sep.IdentifiedObject{
			MRID: &sep.MRIDType{HexBinary128: &curveMRID},
		},
		CurveType: func() *sep.DERCurveType { v := sep.DERCurveType(11); return &v }(),
		CurveData: []*sep.CurveData{
			{Xvalue: 90, Yvalue: 100},
			{Xvalue: 110, Yvalue: -100},
		},
	}
	bodyCurve, _ := xml.Marshal(vvCurve)
	reqCurve := httptest.NewRequest("POST", "/derp/1/dc", bytes.NewBuffer(bodyCurve))
	reqCurve.TLS = tlsState
	wCurve := httptest.NewRecorder()
	mux.ServeHTTP(wCurve, reqCurve)
	if wCurve.Code != http.StatusCreated {
		t.Fatalf("Failed to post DER curve: %d", wCurve.Code)
	}

	// 6. Demand Response Signaling
	now := time.Now().Truncate(time.Minute)
	nowUnix := sep.TimeType(now.Unix())

	edcMRID := sep.NormalizeMRID("dr-signal-001")
	edc := &sep.EndDeviceControl{
		RandomizableEvent: &sep.RandomizableEvent{
			Event: &sep.Event{
				RespondableSubscribableIdentifiedObject: &sep.RespondableSubscribableIdentifiedObject{
					MRID: &sep.MRIDType{HexBinary128: &edcMRID},
				},
				Interval: &sep.DateTimeInterval{
					Start:    &nowUnix,
					Duration: 3600, // 1 hour DR event
				},
			},
		},
	}
	bodyEDC, _ := xml.Marshal(edc)
	reqEDC := httptest.NewRequest("POST", "/dr/1/edc", bytes.NewBuffer(bodyEDC))
	reqEDC.TLS = tlsState
	wEDC := httptest.NewRecorder()
	mux.ServeHTTP(wEDC, reqEDC)
	if wEDC.Code != http.StatusCreated {
		t.Fatalf("Failed to post DR signal: %d", wEDC.Code)
	}

	// 7. Client Response: Flexible Flow Reservations

	// FRQ 1: 5 minutes, 10kW
	mrid1 := "00000000000000000000000000000001"
	frq1 := &sep.FlowReservationRequest{
		IdentifiedObject: &sep.IdentifiedObject{
			MRID: &sep.MRIDType{HexBinary128: &mrid1},
		},
		PowerRequested: &sep.ActivePower{Value: 10000},
		IntervalRequested: &sep.DateTimeInterval{
			Start:    &nowUnix,
			Duration: 300,
		},
		DurationRequested: 300, // Valid EIM duration
	}
	bodyFRQ1, _ := xml.Marshal(frq1)
	reqFRQ1 := httptest.NewRequest("POST", "/frq", bytes.NewBuffer(bodyFRQ1))
	reqFRQ1.TLS = tlsState
	wFRQ1 := httptest.NewRecorder()
	mux.ServeHTTP(wFRQ1, reqFRQ1)
	if wFRQ1.Code != http.StatusCreated {
		t.Fatalf("Failed to post FRQ1: %d", wFRQ1.Code)
	}

	// Test Invalid Duration (Task 1.1)
	frqInvalid := &sep.FlowReservationRequest{
		DurationRequested: 100, // Invalid
	}
	bodyInvalid, _ := xml.Marshal(frqInvalid)
	reqInvalid := httptest.NewRequest("POST", "/frq", bytes.NewBuffer(bodyInvalid))
	reqInvalid.TLS = tlsState
	wInvalid := httptest.NewRecorder()
	mux.ServeHTTP(wInvalid, reqInvalid)
	if wInvalid.Code != http.StatusBadRequest {
		t.Fatalf("Expected BadRequest for invalid duration, got %d", wInvalid.Code)
	}

	// FRQ 2: 15 minutes, 5kW
	mrid2 := "00000000000000000000000000000002"
	frq2 := &sep.FlowReservationRequest{
		IdentifiedObject: &sep.IdentifiedObject{
			MRID: &sep.MRIDType{HexBinary128: &mrid2},
		},
		PowerRequested: &sep.ActivePower{Value: 5000},
		IntervalRequested: &sep.DateTimeInterval{
			Start:    &nowUnix,
			Duration: 900,
		},
		DurationRequested: 900, // Valid EIM duration
	}
	bodyFRQ2, _ := xml.Marshal(frq2)
	reqFRQ2 := httptest.NewRequest("POST", "/frq", bytes.NewBuffer(bodyFRQ2))
	reqFRQ2.TLS = tlsState
	wFRQ2 := httptest.NewRecorder()
	mux.ServeHTTP(wFRQ2, reqFRQ2)
	if wFRQ2.Code != http.StatusCreated {
		t.Fatalf("Failed to post FRQ2: %d", wFRQ2.Code)
	}

	// 8. Operator Dispatch with Feeder-Awareness
	// Fetch all requests
	var allRequests []*sep.FlowReservationRequest
	results := repo.GetByOwner(fmt.Sprintf("%d", sfdi))
	for _, res := range results {
		if frq, ok := res.(*sep.FlowReservationRequest); ok {
			allRequests = append(allRequests, frq)
		}
	}

	if len(allRequests) < 2 {
		t.Fatalf("Expected at least 2 FRQs in store, got %d", len(allRequests))
	}

	// Setup Feeder Topology
	nodeID := "transformer-001"
	topology := operator.FeederTopology{
		Capacities: []operator.NodeCapacity{
			{NodeID: nodeID, CapacityKW: 12.0}, // Limit to 12kW
		},
		Mappings: []operator.DeviceMapping{
			{DeviceLFDI: mrid1, NodeID: nodeID},
			{DeviceLFDI: mrid2, NodeID: nodeID},
		},
	}

	scheduler := operator.NewScheduler(allRequests)
	dispatcher := operator.NewFeederAwareDispatcher(scheduler, nil, topology)

	// Grid need: 15kW for 10 minutes
	gridReq := operator.GridServiceRequest{
		StartTime: now,
		Duration:  10 * time.Minute,
		PowerKW:   15.0,
	}

	scheduled, err := dispatcher.Schedule(gridReq)
	// We expect an error because 15kW > 12kW limit
	if err == nil {
		t.Errorf("Expected feeder limit error, got nil")
	}

	// Verify that the dispatcher correctly limited the dispatch
	totalPower := 0.0
	for _, ev := range scheduled {
		totalPower += float64(ev.Control.DERControlBase.OpModTargetW.Value) * 1e-3
	}

	if totalPower > 12.0 {
		t.Errorf("Feeder limit violated! Scheduled %.2f kW, limit 12.0 kW", totalPower)
	}

	t.Logf("Full integration flow successful. Scheduled %.2f kW within 12.0 kW feeder limit.", totalPower)
}
