package webui_test

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Tylores/egot/internal/operator"
	"github.com/Tylores/egot/internal/registry"
	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/internal/webui"
	"github.com/Tylores/egot/sep"
)

func repoRootDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("unable to locate test caller path")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

func makeClientCert(t *testing.T, sslDir string) (*x509.Certificate, string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(100),
		Subject:      pkix.Name{CommonName: "client-0001"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse cert: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if sslDir != "" {
		if err := os.WriteFile(filepath.Join(sslDir, "client-0001.crt"), certPEM, 0o600); err != nil {
			t.Fatalf("write client cert: %v", err)
		}
	}
	lfdi := sep.ComputeLFDI(cert.Raw)
	sfdi, err := sep.FormatSFDI(lfdi)
	if err != nil {
		t.Fatalf("FormatSFDI: %v", err)
	}
	return cert, lfdi, sfdi
}

func TestTrafficRingBuffer_MetadataOnlyAndBounds(t *testing.T) {
	// 1. Verify ESI phase classification across all 5 phases.
	phaseCases := []struct {
		method string
		path   string
		want   string
	}{
		{"GET", "/dcap", webui.PhaseRegistration},
		{"GET", "/tm", webui.PhaseRegistration},
		{"POST", "/edev", webui.PhaseRegistration},
		{"POST", "/edev/12345/rg", webui.PhaseRegistration},
		{"POST", "/mup", webui.PhaseRegistration},
		{"POST", "/edev/12345/lsl", webui.PhaseScheduling},
		{"POST", "/frq", webui.PhaseScheduling},
		{"POST", "/edev/12345/frq", webui.PhaseScheduling},
		{"GET", "/derp/1/dc", webui.PhaseScheduling},
		{"POST", "/operator/schedule", webui.PhaseScheduling},
		{"POST", "/operator/dr", webui.PhaseScheduling},
		{"POST", "/operator/clock", webui.PhaseScheduling},
		{"GET", "/frp", webui.PhaseOperation},
		{"GET", "/derp/1/actderc", webui.PhaseOperation},
		{"GET", "/dr/1/actedc", webui.PhaseOperation},
		{"POST", "/mup/mup-1/mr", webui.PhaseVerify},
		{"POST", "/rsps/1/rsp", webui.PhaseVerify},
		{"POST", "/operator/settlement", webui.PhaseSettlement},
		{"GET", "/tp/1", webui.PhaseSettlement},
		{"GET", "/bill/12345/ca/1/actbp", webui.PhaseSettlement},
		{"GET", "/ppy/12345/ab", webui.PhaseSettlement},
	}
	for _, tc := range phaseCases {
		if got := webui.InferESIPhase(tc.method, tc.path); got != tc.want {
			t.Errorf("InferESIPhase(%s, %s) = %q, want %q", tc.method, tc.path, got, tc.want)
		}
	}

	// 2. Verify middleware captures metadata & allowlisted headers ONLY (never XML bodies)
	//    and enforces ring buffer capacity eviction.
	tb := webui.NewTrafficBuffer(4)
	cert, wantLFDI, wantSFDI := makeClientCert(t, "")

	const reqSecret = "<FlowReservationRequest>SECRET_REQ_XML_BODY_DO_NOT_LOG</FlowReservationRequest>"
	const respSecret = "<FlowReservationResponse>SECRET_RESP_XML_BODY_DO_NOT_LOG</FlowReservationResponse>"

	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", sep.ContentType)
		w.Header().Set("Location", "/frq/item-1")
		w.Header().Set("X-Sensitive-Internal", "SHOULD_NOT_BE_CAPTURED")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(respSecret))
	})
	wrapped := tb.Middleware(backend)

	// Send 6 requests into capacity-4 ring buffer.
	for i := 1; i <= 6; i++ {
		path := fmt.Sprintf("/frq/req-%d", i)
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(reqSecret))
		req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}}
		req.Header.Set("Content-Type", sep.ContentType)
		req.Header.Set("Accept", sep.ContentType)
		req.Header.Set("User-Agent", "EGoT-Test-DER/1.0")
		req.Header.Set("Authorization", "Bearer SECRET_TOKEN_DO_NOT_CAPTURE")

		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("unexpected status %d", rec.Code)
		}
	}

	entries, summary := tb.Query(webui.TrafficFilter{})
	if len(entries) != 4 || summary.TotalBuffered != 4 {
		t.Fatalf("expected bounded 4 entries after 6 writes, got len=%d buffered=%d", len(entries), summary.TotalBuffered)
	}
	// Newest-first ordering: req-6, req-5, req-4, req-3 (req-1 and req-2 evicted).
	if entries[0].Path != "/frq/req-6" || entries[3].Path != "/frq/req-3" {
		t.Fatalf("unexpected ring buffer eviction order: first=%s last=%s", entries[0].Path, entries[3].Path)
	}

	e0 := entries[0]
	if e0.LFDI != wantLFDI || e0.SFDI != wantSFDI {
		t.Errorf("peer identity = (%s, %s), want (%s, %s)", e0.LFDI, e0.SFDI, wantLFDI, wantSFDI)
	}
	if e0.Phase != webui.PhaseScheduling {
		t.Errorf("phase = %s, want %s", e0.Phase, webui.PhaseScheduling)
	}
	if e0.ReqBytes != int64(len(reqSecret)) || e0.RespBytes != int64(len(respSecret)) {
		t.Errorf("byte counts = (%d, %d), want (%d, %d)", e0.ReqBytes, e0.RespBytes, len(reqSecret), len(respSecret))
	}
	if e0.Headers["Location"] != "/frq/item-1" || e0.Headers["User-Agent"] != "EGoT-Test-DER/1.0" {
		t.Errorf("missing allowlisted headers: %+v", e0.Headers)
	}
	if _, bad := e0.Headers["Authorization"]; bad {
		t.Errorf("non-allowlisted Authorization header must not be captured")
	}
	if _, bad := e0.Headers["X-Sensitive-Internal"]; bad {
		t.Errorf("non-allowlisted response header must not be captured")
	}

	serialized, _ := json.Marshal(struct {
		Entries []webui.TrafficEntry
		Summary webui.TrafficSummary
	}{entries, summary})
	dump := string(serialized)
	if strings.Contains(dump, "SECRET_REQ_XML_BODY") || strings.Contains(dump, "SECRET_RESP_XML_BODY") || strings.Contains(dump, "SECRET_TOKEN") {
		t.Fatalf("ring buffer leaked secret payload/header content: %s", dump)
	}
}

func TestSmartDSListParserAndAntiTraversal(t *testing.T) {
	feedersDir := t.TempDir()

	// 1. Strict anti-traversal checks on S3 prefixes and download paths.
	badPaths := [][2]string{
		{"SMART-DS/v1.0/../../etc/passwd", "AUS/P1R/f1/Master.dss"},
		{"SMART-DS/v1.0/2018/AUS/Master.dss", "../escape/Master.dss"},
		{"SMART-DS/v1.0/2018/AUS/Master.dss", "/abs/path/Master.dss"},
		{"SMART-DS/v1.0/2018/AUS/Master.dss", `AUS\P1R\Master.dss`},
		{"OTHER-BUCKET/file.dss", "AUS/P1R/file.dss"},
		{"SMART-DS/v1.0/2018/AUS/Master.dss", "C:Master.dss"},
	}
	for _, bp := range badPaths {
		if _, err := webui.ValidateDownloadPath(feedersDir, bp[0], bp[1]); err == nil {
			t.Errorf("ValidateDownloadPath(%q, %q) succeeded, expected traversal rejection", bp[0], bp[1])
		}
	}

	goodTarget, err := webui.ValidateDownloadPath(
		feedersDir,
		"SMART-DS/v1.0/2018/AUS/P1R/scenarios/base_timeseries/opendss/p1rhs0_1247/Master.dss",
		"AUS/P1R/p1rhs0_1247/Master.dss",
	)
	if err != nil {
		t.Fatalf("expected valid download path, got error: %v", err)
	}
	if !strings.HasPrefix(goodTarget, feedersDir) {
		t.Fatalf("resolved path %q outside feedersDir %q", goodTarget, feedersDir)
	}

	// 1b. ParseLoadShapeProfileRefs extraction and anti-traversal validation.
	sampleLoadShapes := `
! Commented out reference must be ignored: file=../../../profiles/ignored.csv
// Another comment: file=../../../profiles/ignored2.csv
New Loadshape.res_1 npts=35040 interval=0.25 mult=(file=../../../../../profiles/res_kw_1.csv) qmult=(file=../../../profiles/res_kvar_1.csv)
New Loadshape.com_2 npts=35040 interval=0.25 mult=(file="profiles/com_kw_2.csv") ! trailing comment file=../../../profiles/ignored3.csv
New Loadshape.dup_1 npts=35040 interval=0.25 mult=(file=../../../profiles/res_kw_1.csv)
`
	profRefs, err := webui.ParseLoadShapeProfileRefs(sampleLoadShapes)
	if err != nil {
		t.Fatalf("ParseLoadShapeProfileRefs valid sample failed: %v", err)
	}
	wantRefs := []string{"com_kw_2.csv", "res_kvar_1.csv", "res_kw_1.csv"}
	if len(profRefs) != len(wantRefs) {
		t.Fatalf("ParseLoadShapeProfileRefs got %v, want %v", profRefs, wantRefs)
	}
	for i := range wantRefs {
		if profRefs[i] != wantRefs[i] {
			t.Errorf("profRefs[%d] = %q, want %q", i, profRefs[i], wantRefs[i])
		}
	}

	badLoadShapes := []string{
		`New Loadshape.bad1 mult=(file=../../../profiles/../../etc/passwd)`,
		`New Loadshape.bad2 mult=(file=profiles/sub/evil.csv)`,
		`New Loadshape.bad3 mult=(file=/etc/passwd)`,
		`New Loadshape.bad4 mult=(file=..\..\..\profiles\win.csv)`,
	}
	for _, badLS := range badLoadShapes {
		if _, err := webui.ParseLoadShapeProfileRefs(badLS); err == nil {
			t.Errorf("ParseLoadShapeProfileRefs(%q) succeeded, expected traversal rejection", badLS)
		}
	}

	// 2. Mock OEDI S3 server verifying ListObjectsV2 XML parsing, User_Guide cache,
	// feeder download, and referenced LoadShapes.dss profile CSV downloads.
	feederPrefix := "SMART-DS/v1.0/2018/AUS/P1R/scenarios/base_timeseries/opendss/p1rhs0_1247/"
	parentPrefix := "SMART-DS/v1.0/2018/AUS/P1R/scenarios/base_timeseries/opendss/"
	profilesPrefix := "SMART-DS/v1.0/2018/AUS/P1R/profiles/"

	mockS3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("list-type") == "2" {
			pref := r.URL.Query().Get("prefix")
			delim := r.URL.Query().Get("delimiter")
			w.Header().Set("Content-Type", "application/xml")
			switch {
			case pref == feederPrefix && delim == "/":
				_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult>
  <Name>oedi-data-lake</Name>
  <Prefix>`+feederPrefix+`</Prefix>
  <IsTruncated>false</IsTruncated>
  <CommonPrefixes><Prefix>`+feederPrefix+`subfeeder_1/</Prefix></CommonPrefixes>
  <Contents><Key>`+feederPrefix+`Master.dss</Key><Size>74</Size></Contents>
  <Contents><Key>`+feederPrefix+`Lines.dss</Key><Size>26</Size></Contents>
  <Contents><Key>`+feederPrefix+`LoadShapes.dss</Key><Size>499</Size></Contents>
</ListBucketResult>`)
			case pref == feederPrefix && delim == "":
				_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult>
  <Name>oedi-data-lake</Name>
  <Prefix>`+feederPrefix+`</Prefix>
  <IsTruncated>false</IsTruncated>
  <Contents><Key>`+feederPrefix+`Master.dss</Key><Size>74</Size></Contents>
  <Contents><Key>`+feederPrefix+`Lines.dss</Key><Size>26</Size></Contents>
  <Contents><Key>`+feederPrefix+`LoadShapes.dss</Key><Size>499</Size></Contents>
  <Contents><Key>`+feederPrefix+`analysis/plot.png</Key><Size>9999</Size></Contents>
</ListBucketResult>`)
			case pref == parentPrefix && delim == "/":
				_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult>
  <Name>oedi-data-lake</Name>
  <Prefix>`+parentPrefix+`</Prefix>
  <IsTruncated>false</IsTruncated>
  <Contents><Key>`+parentPrefix+`Buscoords.dss</Key><Size>24</Size></Contents>
</ListBucketResult>`)
			default:
				_, _ = fmt.Fprint(w, `<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`)
			}
			return
		}

		switch r.URL.Path {
		case "/" + webui.SmartDSUserGuideKey:
			_, _ = fmt.Fprint(w, "# SMART-DS User Guide\nSelect P1R for rural or P1U for urban feeders.")
		case "/" + feederPrefix + "Master.dss":
			_, _ = fmt.Fprint(w, "Clear\nNew Circuit.test_smartds\nRedirect LoadShapes.dss\nRedirect Lines.dss\n")
		case "/" + feederPrefix + "Lines.dss":
			_, _ = fmt.Fprint(w, "New Line.L1 Bus1=A Bus2=B\n")
		case "/" + feederPrefix + "LoadShapes.dss":
			_, _ = fmt.Fprint(w, sampleLoadShapes)
		case "/" + parentPrefix + "Buscoords.dss":
			_, _ = fmt.Fprint(w, "A 10.0 20.0\nB 15.0 25.0\n")
		case "/" + profilesPrefix + "res_kw_1.csv":
			_, _ = fmt.Fprint(w, "0.45\n0.52\n0.61\n")
		case "/" + profilesPrefix + "res_kvar_1.csv":
			_, _ = fmt.Fprint(w, "0.11\n0.14\n0.16\n")
		case "/" + profilesPrefix + "com_kw_2.csv":
			_, _ = fmt.Fprint(w, "0.80\n0.85\n0.90\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockS3.Close()

	client := webui.NewSmartDSClient(feedersDir, mockS3.URL)
	browse, err := client.ListPrefix(t.Context(), feederPrefix)
	if err != nil {
		t.Fatalf("ListPrefix: %v", err)
	}
	if !browse.HasMasterDSS || len(browse.Folders) != 1 || len(browse.Files) != 3 {
		t.Fatalf("unexpected browse result: %+v", browse)
	}

	guide, err := client.FetchUserGuide(t.Context())
	if err != nil || !strings.Contains(guide, "SMART-DS User Guide") {
		t.Fatalf("FetchUserGuide failed: err=%v guide=%q", err, guide)
	}

	job, err := client.StartDownload(feederPrefix)
	if err != nil {
		t.Fatalf("StartDownload: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var finalJob webui.DownloadJob
	for time.Now().Before(deadline) {
		j, _ := client.GetJob(job.ID)
		finalJob = j
		if j.Status == "completed" || j.Status == "failed" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if finalJob.Status != "completed" {
		t.Fatalf("download job did not complete: %+v", finalJob)
	}
	if finalJob.ProfilesTotal != 3 || finalJob.ProfilesCompleted != 3 {
		t.Fatalf("expected 3/3 profile CSVs downloaded, got %d/%d", finalJob.ProfilesCompleted, finalJob.ProfilesTotal)
	}

	// Verify feeder .dss files downloaded into feeders/2018/AUS/P1R/scenarios/base_timeseries/opendss/p1rhs0_1247/
	destBase := filepath.Join(feedersDir, "2018", "AUS", "P1R", "scenarios", "base_timeseries", "opendss", "p1rhs0_1247")
	for _, fname := range []string{"Master.dss", "Lines.dss", "LoadShapes.dss", "Buscoords.dss"} {
		if _, err := os.Stat(filepath.Join(destBase, fname)); err != nil {
			t.Errorf("expected downloaded file %s: %v", fname, err)
		}
	}
	// Verify all referenced profile CSVs downloaded into feeders/2018/AUS/P1R/profiles/<filename>
	profilesDir := filepath.Join(feedersDir, "2018", "AUS", "P1R", "profiles")
	for _, csvName := range wantRefs {
		if _, err := os.Stat(filepath.Join(profilesDir, csvName)); err != nil {
			t.Errorf("expected downloaded SMART-DS profile CSV %s: %v", csvName, err)
		}
	}
	if _, err := os.Stat(filepath.Join(destBase, "analysis", "plot.png")); !os.IsNotExist(err) {
		t.Errorf("expected analysis/plot.png to be skipped")
	}
}

func TestTrafficSnapshotSince(t *testing.T) {
	tb := webui.NewTrafficBuffer(32)
	t0 := time.Now().UTC().Add(-10 * time.Second)
	tb.Record(webui.TrafficEntry{
		Timestamp: t0,
		Method:    "GET",
		Path:      "/dcap",
		Status:    200,
		LatencyMs: 1.0,
		ReqBytes:  0,
		RespBytes: 250,
		Phase:     webui.PhaseRegistration,
	})

	runStart := time.Now().UTC()
	sample := []webui.TrafficEntry{
		{Timestamp: runStart, Method: "GET", Path: "/dcap", Status: 200, LatencyMs: 1.2, RespBytes: 300, Phase: webui.PhaseRegistration},
		{Timestamp: runStart, Method: "POST", Path: "/edev/167261211391/frq", Status: 201, LatencyMs: 2.5, ReqBytes: 280, Phase: webui.PhaseScheduling},
		{Timestamp: runStart, Method: "POST", Path: "/edev/024279835532/frq", Status: 201, LatencyMs: 3.1, ReqBytes: 280, Phase: webui.PhaseScheduling},
		{Timestamp: runStart, Method: "GET", Path: "/derp/1/actderc", Status: 200, LatencyMs: 1.8, RespBytes: 410, Phase: webui.PhaseOperation},
		{Timestamp: runStart, Method: "POST", Path: "/mup/mup-der1/mr", Status: 201, LatencyMs: 2.2, ReqBytes: 520, Phase: webui.PhaseVerify},
		{Timestamp: runStart, Method: "GET", Path: "/bill/167261211391/ca/1/actbp", Status: 200, LatencyMs: 1.9, RespBytes: 360, Phase: webui.PhaseSettlement},
	}
	for _, e := range sample {
		tb.Record(e)
	}

	snap := tb.SnapshotSince(runStart, "run-test-01")
	if snap.TotalRequests != len(sample) {
		t.Fatalf("SnapshotSince TotalRequests = %d, want %d", snap.TotalRequests, len(sample))
	}
	sched := snap.ByPhase[webui.PhaseScheduling]
	if sched.Requests != 2 || sched.UniqueEndpoints != 1 || sched.Endpoints["POST /edev/{id}/frq"] != 2 {
		t.Fatalf("unexpected Scheduling snapshot normalization: %+v", sched)
	}
	ver := snap.ByPhase[webui.PhaseVerify]
	if ver.Requests != 1 || ver.Endpoints["POST /mup/{mup_id}/mr"] != 1 {
		t.Fatalf("unexpected Verify snapshot normalization: %+v", ver)
	}
	set := snap.ByPhase[webui.PhaseSettlement]
	if set.Requests != 1 || set.Endpoints["GET /bill/{id}/ca/1/actbp"] != 1 {
		t.Fatalf("unexpected Settlement snapshot normalization: %+v", set)
	}
}

func TestPreRunCleanSlateReset(t *testing.T) {
	tmp := t.TempDir()
	sslDir := filepath.Join(tmp, "ssl")
	if err := os.MkdirAll(sslDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_, lfdi, _ := makeClientCert(t, sslDir)

	repo := store.New(filepath.Join(tmp, "egot.db"))
	if err := repo.Load(); err != nil {
		t.Fatalf("repo.Load: %v", err)
	}
	defer repo.Close()

	reg := registry.NewWithDB(repo.DB())
	if err := reg.Load(); err != nil {
		t.Fatalf("reg.Load: %v", err)
	}
	if err := reg.PopulateFromCertDir(sslDir); err != nil {
		t.Fatalf("PopulateFromCertDir: %v", err)
	}

	opSvc := operator.NewService(repo, reg)
	if err := opSvc.SeedDefaultTariff(); err != nil {
		t.Fatalf("SeedDefaultTariff: %v", err)
	}

	// Dirty operational state: add FRQ/Bill records and pin simulated clock.
	frqID := "frq-stale-1"
	if err := repo.SetWithOwner("123:frq-stale-1", &sep.FlowReservationRequest{
		IdentifiedObject: &sep.IdentifiedObject{MRID: &sep.MRIDType{HexBinary128: &frqID}},
	}, "123"); err != nil {
		t.Fatalf("SetWithOwner: %v", err)
	}
	opSvc.Clock().SetUnix(1735128000)
	if !opSvc.Clock().IsSimulated() {
		t.Fatal("expected simulated clock before reset")
	}

	// Execute clean-slate reset.
	wb, err := webui.New(webui.Options{RepoRoot: tmp, SSLDir: sslDir, Operator: opSvc, Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	routeRequest(t, wb, "/ui/api/system/reset", url.Values{}, 303)

	if _, exists := repo.Get("123:frq-stale-1"); exists {
		t.Fatal("stale operational FRQ row survived ResetOperationalState")
	}
	if opSvc.Clock().IsSimulated() {
		t.Fatal("expected SimClock to reset back to wall-clock mode")
	}
	if !reg.IsAuthorized(lfdi) {
		t.Fatalf("expected authorized_devices entry %s to be preserved across reset", lfdi)
	}
	if _, ok := repo.Get("tp:1"); !ok {
		t.Fatal("expected TariffProfile tp:1 to be re-seeded after reset")
	}
	if _, ok := repo.Get("global:dc:volt-var-1"); !ok {
		t.Fatal("expected Volt-Var DERCurve global:dc:volt-var-1 to be re-seeded after reset")
	}
}

func floatPtr(v float64) *float64 { return &v }

func TestCompareRunsDeltaMathAndCSV(t *testing.T) {
	baseRun := &webui.RunDetail{
		Meta: webui.RunMeta{RunID: "run-base", Label: "Baseline", Scenario: "baseline", Status: "completed"},
		Summary: &webui.RunSummary{
			Scenario:    "baseline",
			DERRecords:  []webui.DERRecord{{DERID: "der_0001"}},
			StepSeconds: 300,
			StepRecords: []webui.StepRecord{
				{Step: 0, ISOTime: "2026-12-25T12:00:00Z", BusMinPU: 1.0535, BusAvgPU: 1.0542, BusMaxPU: 1.0550, LossesKW: 10.82, HTTPP95Ms: 3.0},
				{Step: 1, ISOTime: "2026-12-25T12:05:00Z", BusMinPU: 0.9435, BusAvgPU: 0.9443, BusMaxPU: 0.9450, LossesKW: 10.82, HTTPP95Ms: 3.0},
			},
		},
	}
	svcRun := &webui.RunDetail{
		Meta: webui.RunMeta{RunID: "run-vv", Label: "Volt-Var", Scenario: "volt-var", Status: "completed"},
		Summary: &webui.RunSummary{
			Scenario:    "volt-var",
			StepSeconds: 300,
			DERRecords: []webui.DERRecord{
				{DERID: "der_0001", ScheduledKWh: 1.25, VerifiedKWh: 1.25, VerifiedKVarh: 0.32, ComplianceRatio: floatPtr(1.0), BillCreditUSD: 0.375, PPYCreditUSD: 0.375},
			},
			StepRecords: []webui.StepRecord{
				{Step: 0, ISOTime: "2026-12-25T12:00:00Z", BusMinPU: 1.0440, BusAvgPU: 1.0460, BusMaxPU: 1.0480, LossesKW: 8.66, ScheduledKWh: 1.25, VerifiedKWh: 1.25, VerifiedKVarh: -0.32, HTTPP95Ms: 5.5, CumulativeBillCreditUSD: 0.186, CumulativePPYCreditUSD: 0.186},
				{Step: 1, ISOTime: "2026-12-25T12:05:00Z", BusMinPU: 0.9560, BusAvgPU: 0.9620, BusMaxPU: 0.9690, LossesKW: 8.10, ScheduledKWh: 1.25, VerifiedKWh: 1.25, VerifiedKVarh: 0.32, HTTPP95Ms: 7.5, CumulativeBillCreditUSD: 0.375, CumulativePPYCreditUSD: 0.375},
			},
		},
	}

	rep, err := webui.CompareRuns(baseRun, svcRun)
	if err != nil {
		t.Fatalf("CompareRuns: %v", err)
	}
	if *rep.ExcursionStepsA != 2 || *rep.ExcursionStepsB != 0 {
		t.Errorf("ExcursionSteps A->B = %d->%d, want 2->0", *rep.ExcursionStepsA, *rep.ExcursionStepsB)
	}
	if math.Abs(*rep.DeltaMinPU-(0.9560-0.9435)) > 1e-4 {
		t.Errorf("DeltaMinPU = %f, want +0.0125", *rep.DeltaMinPU)
	}
	if *rep.MeanLossReductionPct <= 20.0 {
		t.Errorf("MeanLossReductionPct = %f, expected > 20%%", *rep.MeanLossReductionPct)
	}
	if *rep.SettledCreditUSDB != 0.375 || *rep.ComplianceRatioB != 1.0 {
		t.Errorf("unexpected settlement/compliance: credit=%f comp=%f", *rep.SettledCreditUSDB, *rep.ComplianceRatioB)
	}

	csvBytes, err := webui.ExportComparisonCSV(rep)
	if err != nil {
		t.Fatalf("ExportComparisonCSV: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(csvBytes)), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "step,iso_time_a,iso_time_b,min_pu_a,min_pu_b") {
		t.Fatalf("unexpected CSV output (%d lines): %s", len(lines), string(csvBytes))
	}
}

func copyFileForTest(t *testing.T, src, dst string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read %s: %v", src, err)
	}
	if err := os.WriteFile(dst, b, 0o644); err != nil {
		t.Fatalf("write %s: %v", dst, err)
	}
}

func TestWorkbenchAllSixViewsHTTP200(t *testing.T) {
	realRoot := repoRootDir(t)
	ws := t.TempDir()

	// Point uv at the repo's pre-synced .venv so temporary test workspaces execute offline cleanly.
	t.Setenv("UV_PROJECT_ENVIRONMENT", filepath.Join(realRoot, ".venv"))

	// Stage minimal isolated workspace so test never mutates the git working tree.
	copyFileForTest(t, filepath.Join(realRoot, "pyproject.toml"), filepath.Join(ws, "pyproject.toml"))
	copyFileForTest(t, filepath.Join(realRoot, "uv.lock"), filepath.Join(ws, "uv.lock"))
	copyFileForTest(t, filepath.Join(realRoot, "model", "IEEE13Nodeckt.dss"), filepath.Join(ws, "model", "IEEE13Nodeckt.dss"))
	copyFileForTest(t, filepath.Join(realRoot, "scripts", "export_feeder_graph.py"), filepath.Join(ws, "scripts", "export_feeder_graph.py"))
	copyFileForTest(t, filepath.Join(realRoot, "scripts", "der_models.py"), filepath.Join(ws, "scripts", "der_models.py"))
	copyFileForTest(t, filepath.Join(realRoot, "scripts", "dhw_coupling.py"), filepath.Join(ws, "scripts", "dhw_coupling.py"))
	copyFileForTest(t, filepath.Join(realRoot, "scripts", "preview_house_profile.py"), filepath.Join(ws, "scripts", "preview_house_profile.py"))
	copyFileForTest(t, filepath.Join(realRoot, "scripts", "analyze_privacy.py"), filepath.Join(ws, "scripts", "analyze_privacy.py"))
	copyFileForTest(t, filepath.Join(realRoot, "scripts", "generate_dissertation_plots.py"), filepath.Join(ws, "scripts", "generate_dissertation_plots.py"))
	copyFileForTest(t, filepath.Join(realRoot, "scripts", "egot_sim.py"), filepath.Join(ws, "scripts", "egot_sim.py"))
	copyFileForTest(t, filepath.Join(realRoot, "scripts", "gen_topology.py"), filepath.Join(ws, "scripts", "gen_topology.py"))
	copyFileForTest(t, filepath.Join(realRoot, "config", "der_topology.example.json"), filepath.Join(ws, "config", "der_topology.example.json"))
	copyFileForTest(t, filepath.Join(realRoot, "config", "scenarios", "baseline_5m.json"), filepath.Join(ws, "config", "scenarios", "baseline_5m.json"))
	copyFileForTest(t, filepath.Join(realRoot, "config", "scenarios", "volt_var_5m.json"), filepath.Join(ws, "config", "scenarios", "volt_var_5m.json"))

	sslDir := filepath.Join(ws, "ssl")
	if err := os.MkdirAll(sslDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_, lfdi, sfdi := makeClientCert(t, sslDir)

	// Seed two completed runs (baseline + volt-var) so /ui/runs/{runID} and /ui/compare exercise full chart/table/privacy/figure templates.
	seedRun := func(runID, scenario string, credit float64) {
		rdir := filepath.Join(ws, "data", "runs", runID)
		if err := os.MkdirAll(rdir, 0o755); err != nil {
			t.Fatal(err)
		}
		meta := webui.RunMeta{
			RunID:       runID,
			Label:       "Seeded " + scenario,
			Scenario:    scenario,
			Feeder:      "IEEE13Nodeckt",
			FeederDSS:   "model/IEEE13Nodeckt.dss",
			StepSeconds: 300,
			Steps:       2,
			CurrentStep: 2,
			Workers:     2,
			Status:      "completed",
			StartedAt:   time.Now().UTC(),
			FinishedAt:  time.Now().UTC(),
		}
		mb, _ := json.Marshal(meta)
		_ = os.WriteFile(filepath.Join(rdir, "run_meta.json"), mb, 0o644)

		sum := webui.RunSummary{
			Mode:          "live",
			Scenario:      scenario,
			Feeder:        "IEEE13Nodeckt",
			DefaultKV:     0.24,
			DERCount:      1,
			Steps:         2,
			StepSeconds:   300,
			BusVoltagesPU: map[string]float64{"671": 1.005, "632": 1.002},
			DERRecords: []webui.DERRecord{
				{DERID: "der_0001", LFDI: lfdi, SFDI: sfdi, Bus: "671", DERType: "pv", KV: 0.24, RatedKW: 6.0, ComplianceRatio: floatPtr(1.0), BillCreditUSD: credit, PPYCreditUSD: credit},
			},
			StepRecords: []webui.StepRecord{
				{Step: 0, ISOTime: "2026-12-25T12:00:00Z", BusMinPU: 0.995, BusAvgPU: 1.001, BusMaxPU: 1.005, LossesKW: 9.2, ScheduledKWh: 0.5, VerifiedKWh: 0.5, HTTPP50Ms: 1.8, HTTPP95Ms: 3.4, CumulativeBillCreditUSD: credit / 2, CumulativePPYCreditUSD: credit / 2},
				{Step: 1, ISOTime: "2026-12-25T12:05:00Z", BusMinPU: 0.996, BusAvgPU: 1.002, BusMaxPU: 1.006, LossesKW: 9.1, ScheduledKWh: 0.5, VerifiedKWh: 0.5, HTTPP50Ms: 1.9, HTTPP95Ms: 3.6, CumulativeBillCreditUSD: credit, CumulativePPYCreditUSD: credit},
			},
		}
		sb, _ := json.Marshal(sum)
		_ = os.WriteFile(filepath.Join(rdir, scenario+"_summary.json"), sb, 0o644)
		if err := os.WriteFile(filepath.Join(rdir, "traffic_stats.json"), []byte(`{"total_requests":17}`), 0644); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(
			filepath.Join(rdir, scenario+"_steps.csv"),
			[]byte("step,bus_min_pu,bus_avg_pu,bus_max_pu,losses_kw,scheduled_kwh,verified_kwh,verified_kvarh,cumulative_bill_credit_usd,cumulative_ppy_credit_usd\n0,0.995,1.001,1.005,9.2,0.5,0.5,0.1,0.18,0.18\n1,0.996,1.002,1.006,9.1,0.5,0.5,0.1,0.375,0.375\n"),
			0o644,
		)
	}
	seedRun("20261225-120000-baseline-aa11", "baseline", 0.0)
	seedRun("20261225-120500-volt-var-bb22", "volt-var", 0.375)

	repo := store.New(filepath.Join(ws, "egot.db"))
	if err := repo.Load(); err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	reg := registry.NewWithDB(repo.DB())
	if err := reg.Load(); err != nil {
		t.Fatal(err)
	}
	_ = reg.PopulateFromCertDir(sslDir)

	opSvc := operator.NewService(repo, reg)
	_ = opSvc.SeedDefaultTariff()

	wb, err := webui.New(webui.Options{
		RepoRoot: ws,
		SSLDir:   sslDir,
		MTLSAddr: "localhost:8443",
		UIAddr:   "127.0.0.1:8080",
		Operator: opSvc,
		Registry: reg,
	})
	if err != nil {
		t.Fatalf("webui.New: %v", err)
	}

	t.Cleanup(wb.Runs.Close)
	for _, id := range []string{"20261225-120000-baseline-aa11", "20261225-120500-volt-var-bb22"} {
		retryPrivacy(t, wb, id)
		awaitPrivacy(t, wb, id, "completed")
	}

	wb.Traffic.Record(webui.TrafficEntry{
		Timestamp: time.Now().UTC(),
		Method:    "POST",
		Path:      "/frq",
		Status:    201,
		LatencyMs: 2.45,
		ReqBytes:  312,
		RespBytes: 0,
		LFDI:      lfdi,
		SFDI:      sfdi,
		Phase:     webui.PhaseScheduling,
		Headers:   map[string]string{"Content-Type": sep.ContentType, "Location": "/frq/1"},
	})

	routes := []struct {
		path       string
		wantSubstr string
	}{
		{"/ui/feeders", "Network &amp; Feeder Manager"},
		{"/ui/ders", "DER Fleet &amp; Schedules"},
		{"/ui/scenarios", "Scenario Builder &amp; Run Controls"},
		{"/ui/traffic", "Protocol Traffic &amp; Latency Inspector"},
		{"/ui/runs", "Measurements, Verification &amp; Settlement"},
		{"/ui/runs/20261225-120500-volt-var-bb22", "Privacy &amp; ESI Boundary Exposure Analysis"},
		{"/ui/compare", "Export LaTeX Figures (PNG + EPS)"},
		{"/ui/partials/traffic", "ESI Lifecycle Phase Telemetry Breakdown"},
		{"/ui/static/vendor/htmx.min.js", "htmx"},
		{"/ui/static/workbench.css", "--bg-rail"},
		{"/ui/static/feeder_canvas.js", "EGoTFeederCanvas"},
		{"/ui/static/charts.js", "EGoTCharts"},
		{"/ui/api/runs/20261225-120500-volt-var-bb22/steps.csv", "step,bus_min_pu"},
		{"/ui/api/runs/20261225-120500-volt-var-bb22/summary.json", "volt-var"},
		{"/ui/api/runs/20261225-120500-volt-var-bb22/traffic_stats.json", `"total_requests":17`},
		{"/ui/api/runs/20261225-120500-volt-var-bb22/privacy_report.json", `"esi_crowd_blending"`},
		{"/ui/api/runs/20261225-120500-volt-var-bb22/privacy_table.tex", `\begin{tabular}`},
		{"/ui/api/compare/export.csv?runA=20261225-120000-baseline-aa11&runB=20261225-120500-volt-var-bb22", "delta_losses_kw"},
	}

	handler := wb.Handler()
	for _, rt := range routes {
		req := httptest.NewRequest(http.MethodGet, rt.path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200 (body=%s)", rt.path, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if !strings.Contains(body, rt.wantSubstr) {
			t.Errorf("GET %s body missing expected %q", rt.path, rt.wantSubstr)
		}
	}

	// Verify /ui/api/compare/figures.zip generates and zips all 4 PNG + EPS pairs + privacy_table.tex.
	figReq := httptest.NewRequest(
		http.MethodGet,
		"/ui/api/compare/figures.zip?runA=20261225-120000-baseline-aa11&runB=20261225-120500-volt-var-bb22",
		nil,
	)
	figRec := httptest.NewRecorder()
	handler.ServeHTTP(figRec, figReq)
	if figRec.Code != http.StatusOK {
		t.Fatalf("GET figures.zip status = %d, body = %s", figRec.Code, figRec.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(figRec.Body.Bytes()), int64(figRec.Body.Len()))
	if err != nil {
		t.Fatalf("open figures.zip: %v", err)
	}
	zipFiles := make(map[string]uint64, len(zr.File))
	for _, zf := range zr.File {
		zipFiles[zf.Name] = zf.UncompressedSize64
	}
	expectedArtifacts := []string{
		"voltage_losses_comparison.png",
		"voltage_losses_comparison.eps",
		"energy_settlement.png",
		"energy_settlement.eps",
		"protocol_overhead.png",
		"protocol_overhead.eps",
		"privacy_analysis.png",
		"privacy_analysis.eps",
		"privacy_table.tex",
	}
	for _, wantName := range expectedArtifacts {
		if sz, ok := zipFiles[wantName]; !ok || sz == 0 {
			t.Errorf("figures.zip missing non-empty %s (found=%v size=%d)", wantName, ok, sz)
		}
	}
}

func TestHouseAndDHWProfileRoundTripAndValidation(t *testing.T) {
	realRoot := repoRootDir(t)
	ws := t.TempDir()
	copyFileForTest(
		t,
		filepath.Join(realRoot, "config", "der_topology.example.json"),
		filepath.Join(ws, "config", "der_topology.example.json"),
	)
	sslDir := filepath.Join(ws, "ssl")
	if err := os.MkdirAll(sslDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, _ = makeClientCert(t, sslDir)

	cs := webui.NewConfigStore(ws, sslDir, nil)

	// 1. Valid house + DHW profile upsert & JSON round-trip.
	dhw := webui.DHWProfileSpec{
		Enabled:          true,
		Bedrooms:         4,
		ClimateLocation:  "Phoenix-Sky Harbor Intl AP, AZ",
		TankTempF:        135.0,
		MixedTempF:       110.0,
		StartDay:         200,
		NumDays:          2,
		Seed:             777,
		IncludeDryer:     true,
		DryerDelayMin:    12.0,
		DryerDurationMin: 50.0,
	}
	savedRel, err := cs.UpsertHouse("", "house_sec_12", webui.HouseSpec{
		Bus:        "sec_12",
		LoadName:   "load_sec_12",
		DHWProfile: &dhw,
	})
	if err != nil {
		t.Fatalf("UpsertHouse valid failed: %v", err)
	}
	if savedRel != "data/topologies/active_topology.json" {
		t.Fatalf("savedRel = %q, want data/topologies/active_topology.json", savedRel)
	}

	// Link a clothes washer DER to house_sec_12 with appliance_role="cw".
	_, err = cs.CreateDER(savedRel, "der_cw_12", webui.DERSpec{
		Bus:           "sec_12",
		HouseID:       "house_sec_12",
		KV:            0.24,
		Phases:        1,
		ApplianceRole: "cw",
		RatedKW:       0.8,
	})
	if err != nil {
		t.Fatalf("CreateDER with house_id + appliance_role failed: %v", err)
	}

	doc, _, err := cs.LoadTopology(savedRel)
	if err != nil {
		t.Fatalf("LoadTopology after round-trip: %v", err)
	}
	gotHouse, ok := doc.Houses["house_sec_12"]
	if !ok || gotHouse.DHWProfile == nil {
		t.Fatalf("house_sec_12 missing after round-trip: %+v", doc.Houses)
	}
	if gotHouse.LoadName != "load_sec_12" || gotHouse.DHWProfile.Bedrooms != 4 || gotHouse.DHWProfile.Seed != 777 {
		t.Fatalf("unexpected house_sec_12 round-trip values: %+v / %+v", gotHouse, gotHouse.DHWProfile)
	}
	gotDER, ok := doc.DERs["der_cw_12"]
	if !ok || gotDER.HouseID != "house_sec_12" || gotDER.ApplianceRole != "cw" || gotDER.DERType != "appliance" {
		t.Fatalf("unexpected der_cw_12 round-trip values: %+v", gotDER)
	}

	hViews := cs.BuildHouseViews(doc)
	foundView := false
	for _, hv := range hViews {
		if hv.ID == "house_sec_12" {
			foundView = true
			if !hv.HasExplicit || len(hv.MemberDERs) != 1 || hv.MemberDERs[0] != "der_cw_12" {
				t.Fatalf("unexpected HouseView for house_sec_12: %+v", hv)
			}
		}
	}
	if !foundView {
		t.Fatal("BuildHouseViews did not include house_sec_12")
	}

	// 2. Validation rejections for out-of-range DHW parameters and invalid appliance_role.
	badBedrooms := dhw
	badBedrooms.Bedrooms = 9
	if _, err := cs.UpsertHouse(savedRel, "house_bad_br", webui.HouseSpec{Bus: "671", DHWProfile: &badBedrooms}); err == nil {
		t.Error("expected validation error for bedrooms=9, got nil")
	}

	badTemps := dhw
	badTemps.TankTempF = 105.0
	badTemps.MixedTempF = 110.0
	if _, err := cs.UpsertHouse(savedRel, "house_bad_t", webui.HouseSpec{Bus: "671", DHWProfile: &badTemps}); err == nil {
		t.Error("expected validation error when tank_temp_f <= mixed_temp_f, got nil")
	}

	badYear := dhw
	badYear.StartDay = 365
	badYear.NumDays = 2
	if _, err := cs.UpsertHouse(savedRel, "house_bad_day", webui.HouseSpec{Bus: "671", DHWProfile: &badYear}); err == nil {
		t.Error("expected validation error when start_day + num_days - 1 > 365, got nil")
	}

	if _, err := cs.CreateDER(savedRel, "der_bad_role", webui.DERSpec{
		Bus:           "sec_12",
		ApplianceRole: "toaster",
	}); err == nil {
		t.Error("expected validation error for unsupported appliance_role='toaster', got nil")
	}
}

func TestHouseProfilePreviewEndpointsWithMockRunner(t *testing.T) {
	realRoot := repoRootDir(t)
	ws := t.TempDir()
	copyFileForTest(
		t,
		filepath.Join(realRoot, "model", "IEEE13Nodeckt.dss"),
		filepath.Join(ws, "model", "IEEE13Nodeckt.dss"),
	)
	copyFileForTest(
		t,
		filepath.Join(realRoot, "config", "der_topology.example.json"),
		filepath.Join(ws, "config", "der_topology.example.json"),
	)
	sslDir := filepath.Join(ws, "ssl")
	if err := os.MkdirAll(sslDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, _ = makeClientCert(t, sslDir)

	repo := store.New(filepath.Join(ws, "egot.db"))
	if err := repo.Load(); err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	reg := registry.NewWithDB(repo.DB())
	_ = reg.Load()
	opSvc := operator.NewService(repo, reg)

	wb, err := webui.New(webui.Options{
		RepoRoot: ws,
		SSLDir:   sslDir,
		MTLSAddr: "localhost:8443",
		UIAddr:   "127.0.0.1:8080",
		Operator: opSvc,
		Registry: reg,
	})
	if err != nil {
		t.Fatalf("webui.New: %v", err)
	}

	var capturedReq webui.HousePreviewRequest
	var capturedSeed int
	wb.Configs.SetProfilePreviewRunner(func(_ context.Context, req webui.HousePreviewRequest) (*webui.HouseProfilePreview, error) {
		capturedReq = req
		raw, rErr := os.ReadFile(req.TopologyPath)
		if rErr != nil {
			return nil, rErr
		}
		var doc webui.TopologyDoc
		if jErr := json.Unmarshal(raw, &doc); jErr != nil {
			return nil, jErr
		}
		dhw := webui.DefaultDHWProfileSpec()
		if h, ok := doc.Houses[req.HouseID]; ok && h.DHWProfile != nil {
			dhw = *h.DHWProfile
		}
		capturedSeed = dhw.Seed
		return &webui.HouseProfilePreview{
			HouseID:       req.HouseID,
			Bus:           "671",
			LoadName:      "671",
			LoadSource:    "opendss",
			LoadNote:      "Matched OpenDSS Load.671",
			StepSeconds:   req.StepSeconds,
			Steps:         4,
			DHWProfile:    dhw,
			Timestamps:    []string{"2007-06-29T00:00:00", "2007-06-29T00:05:00", "2007-06-29T00:10:00", "2007-06-29T00:15:00"},
			OrigKW:        []float64{3.2, 4.0, 2.5, 3.0},
			DisaggBaseKW:  []float64{3.2, 0.0, 1.7, 3.0},
			DERUncoordKW:  []float64{0.0, 4.5, 0.8, 0.0},
			ModifiedNetKW: []float64{3.2, 4.5, 2.5, 3.0},
			DeltaKW:       []float64{0.0, 4.0, 0.8, 0.0},
			DeviceKW: map[string][]float64{
				"water_heater": {0.0, 4.5, 0.0, 0.0},
				"cw":           {0.0, 0.0, 0.8, 0.0},
			},
			ClampedSteps: []int{1},
			HotVolumeGal: []float64{0.0, 8.4, 2.1, 0.0},
			MainsTempF:   []float64{64.5, 64.5, 64.5, 64.5},
			TankTempC:    []float64{54.0, 49.2, 50.8, 52.4},
			ApplianceEvents: []webui.HouseApplianceEvent{
				{LoadID: "cw-1", Device: "cw", StartStep: 2, EndStep: 8, StartTime: "2007-06-29T00:10:00", DurationMin: 30, HotVolumeGal: 5.2},
				{LoadID: "dryer-1", Device: "dryer", StartStep: 10, EndStep: 19, StartTime: "2007-06-29T00:50:00", DurationMin: 45, HotVolumeGal: 0},
			},
			Summary: webui.HouseProfileSummary{
				OrigKWh:          1.058,
				DisaggBaseKWh:    0.658,
				DERUncoordKWh:    0.442,
				SubtractedKWh:    0.400,
				TotalHotGal:      10.5,
				MeanMainsTempF:   floatPtr(64.5),
				MinTankTempC:     49.2,
				MaxTankTempC:     54.0,
				ClampedStepCount: 1,
			},
		}, nil
	})

	handler := wb.Handler()

	// 1. GET /ui/ders renders HTTP 200 with House DHW & Load Disaggregation Preview panel.
	getRec := httptest.NewRecorder()
	handler.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/ui/ders", nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /ui/ders status = %d, want 200", getRec.Code)
	}
	if !strings.Contains(getRec.Body.String(), "House DHW &amp; Load Disaggregation Preview") {
		t.Fatalf("GET /ui/ders missing House DHW preview panel")
	}

	partial := routeRequest(t, wb, "/ui/partials/ders/profile-preview?dss=model/IEEE13Nodeckt.dss&topology=config/der_topology.example.json&house_id=house_671", nil, 200)
	if !strings.Contains(partial.Body.String(), "data-preview=") {
		t.Fatal(partial.Body)
	}
	// 2. POST /ui/api/ders/profile-preview JSON contract (with regen_seed=true).
	jsonBody := `{"dss":"model/IEEE13Nodeckt.dss","topology":"config/der_topology.example.json","house_id":"house_671","step_seconds":300,"steps":288,"regen_seed":true}`
	apiReq := httptest.NewRequest(http.MethodPost, "/ui/api/ders/profile-preview", strings.NewReader(jsonBody))
	apiReq.Header.Set("Content-Type", "application/json")
	apiRec := httptest.NewRecorder()
	handler.ServeHTTP(apiRec, apiReq)
	if apiRec.Code != http.StatusOK {
		t.Fatalf("POST /ui/api/ders/profile-preview status = %d, body = %s", apiRec.Code, apiRec.Body.String())
	}
	var gotPreview webui.HouseProfilePreview
	if err := json.Unmarshal(apiRec.Body.Bytes(), &gotPreview); err != nil {
		t.Fatalf("decode preview JSON: %v", err)
	}
	if gotPreview.HouseID != "house_671" || len(gotPreview.OrigKW) != 4 || len(gotPreview.ClampedSteps) != 1 {
		t.Fatalf("unexpected preview JSON payload: %+v", gotPreview)
	}
	if capturedReq.HouseID != "house_671" || capturedSeed == 42 || gotPreview.DHWProfile.Seed != capturedSeed {
		t.Fatalf("expected regen_seed to rotate seed away from 42, got capturedSeed=%d previewSeed=%d", capturedSeed, gotPreview.DHWProfile.Seed)
	}

	// 3. POST /ui/partials/ders/profile-preview HTML fragment contract.
	form := url.Values{
		"form_revision":    {"27"},
		"dss":              {"model/IEEE13Nodeckt.dss"},
		"topology":         {"config/der_topology.example.json"},
		"house_id":         {"house_671"},
		"bus":              {"671"},
		"load_name":        {"671"},
		"bedrooms":         {"3"},
		"climate_location": {"Denver Intl AP, CO"},
		"tank_temp_f":      {"130.0"},
		"mixed_temp_f":     {"110.0"},
		"start_day":        {"180"},
		"num_days":         {"1"},
		"seed":             {"42"},
	}
	partReq := httptest.NewRequest(http.MethodPost, "/ui/partials/ders/profile-preview", strings.NewReader(form.Encode()))
	partReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	partReq.Header.Set("HX-Request", "true")
	partRec := httptest.NewRecorder()
	handler.ServeHTTP(partRec, partReq)
	if partRec.Code != http.StatusOK {
		t.Fatalf("POST /ui/partials/ders/profile-preview status = %d, body = %s", partRec.Code, partRec.Body.String())
	}
	htmlOut := partRec.Body.String()
	if strings.Contains(htmlOut, "<script") {
		t.Fatal("preview should be data only")
	}
	for _, want := range []string{
		"canvas-house-disagg",
		"canvas-house-dhw-strip",
		"data-preview=", "form_revision",
		"Clamped: 1 / 4 steps",
		"cw · step 2–8",
		"dryer · step 10–19",
	} {
		if !strings.Contains(htmlOut, want) {
			t.Errorf("preview HTML partial missing %q", want)
		}
	}
}

func makeSyntheticSMARTDSGraph(numLaterals, homesPerLateral int) *webui.FeederGraph {
	buses := make([]webui.FeederBus, 0, 2+numLaterals*(1+homesPerLateral))
	branches := make([]webui.FeederBranch, 0, 1+numLaterals*(1+homesPerLateral))

	x0, y0 := 0.0, 0.0
	x1, y1 := 100.0, 0.0
	buses = append(buses,
		webui.FeederBus{ID: "sourcebus", X: &x0, Y: &y0, HasCoord: true, KVBase: 115.0, IsSecondary: false},
		webui.FeederBus{ID: "sub_pri", X: &x1, Y: &y1, HasCoord: true, KVBase: 12.47, IsSecondary: false},
	)
	branches = append(branches, webui.FeederBranch{Name: "sub_tx", From: "sourcebus", To: "sub_pri", Kind: "transformer"})

	for l := 0; l < numLaterals; l++ {
		latBus := fmt.Sprintf("pri_lat_%02d", l+1)
		lx := 300.0 + float64(l)*220.0
		ly := float64((l%4)-1) * 180.0
		buses = append(buses, webui.FeederBus{
			ID: latBus, X: &lx, Y: &ly, HasCoord: true, KVBase: 12.47, IsSecondary: false,
		})
		branches = append(branches, webui.FeederBranch{
			Name: fmt.Sprintf("line_lat_%02d", l+1), From: "sub_pri", To: latBus, Kind: "line",
		})

		txName := fmt.Sprintf("tx_lat_%02d", l+1)
		for h := 0; h < homesPerLateral; h++ {
			secBus := fmt.Sprintf("sec_l%02d_h%03d", l+1, h+1)
			hx := lx + 40.0 + float64(h%10)*12.0
			hy := ly + float64(h/10)*12.0
			buses = append(buses, webui.FeederBus{
				Services: []webui.FeederService{{LoadName: "load_" + secBus, KV: 0.24, Conn: "delta", Phases: 1, Conductors: []int{1, 2}}}, ID: secBus, X: &hx, Y: &hy, HasCoord: true, KVBase: 0.24, IsSecondary: true,
			})
			branches = append(branches, webui.FeederBranch{
				Name: txName, From: latBus, To: secBus, Kind: "transformer",
			})
		}
	}

	return &webui.FeederGraph{
		Feeder:         fmt.Sprintf("SMARTDS_%d_homes", numLaterals*homesPerLateral),
		DSSPath:        "feeders/synthetic/Master.dss",
		Source:         "synthetic",
		HasCoordinates: true,
		Buses:          buses,
		Branches:       branches,
	}
}

func lateralPVVariance(doc *webui.TopologyDoc, graph *webui.FeederGraph) float64 {
	resBuses := make([]webui.FeederBus, 0)
	for _, b := range graph.Buses {
		if b.IsSecondary {
			resBuses = append(resBuses, b)
		}
	}
	busLat, latOrder, _ := webui.AssignBusLaterals(graph, resBuses)
	latTotals := make(map[string]int, len(latOrder))
	latPV := make(map[string]int, len(latOrder))
	for _, b := range resBuses {
		lat := busLat[strings.ToLower(b.ID)]
		latTotals[lat]++
	}
	for _, sp := range doc.DERs {
		if sp.DERType == "pv" {
			lat := busLat[strings.Split(strings.ToLower(sp.Bus), ".")[0]]
			latPV[lat]++
		}
	}
	rates := make([]float64, 0, len(latOrder))
	var sum float64
	for _, lat := range latOrder {
		if latTotals[lat] == 0 {
			continue
		}
		r := float64(latPV[lat]) / float64(latTotals[lat])
		rates = append(rates, r)
		sum += r
	}
	if len(rates) == 0 {
		return 0
	}
	mean := sum / float64(len(rates))
	var sq float64
	for _, r := range rates {
		d := r - mean
		sq += d * d
	}
	return sq / float64(len(rates))
}

func TestFleetDistributorEndpoint_ReproducibilityDHWPairingAndClustering(t *testing.T) {
	realRoot := repoRootDir(t)
	ws := t.TempDir()
	copyFileForTest(
		t,
		filepath.Join(realRoot, "config", "der_topology.example.json"),
		filepath.Join(ws, "config", "der_topology.example.json"),
	)
	sslDir := filepath.Join(ws, "ssl")
	if err := os.MkdirAll(sslDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, _ = makeClientCert(t, sslDir)

	repo := store.New(filepath.Join(ws, "egot.db"))
	if err := repo.Load(); err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	reg := registry.NewWithDB(repo.DB())
	_ = reg.Load()
	opSvc := operator.NewService(repo, reg)

	wb, err := webui.New(webui.Options{
		RepoRoot: ws,
		SSLDir:   sslDir,
		MTLSAddr: "localhost:8443",
		UIAddr:   "127.0.0.1:8080",
		Operator: opSvc,
		Registry: reg,
	})
	if err != nil {
		t.Fatalf("webui.New: %v", err)
	}

	// 16 laterals x 25 secondary homes = 400 residential homes.
	synthGraph := makeSyntheticSMARTDSGraph(16, 25)
	wb.Configs.SetGraphExtractor(func(_ context.Context, _, _ string) (*webui.FeederGraph, error) {
		// Return a fresh copy of buses so enrichment doesn't mutate shared test state.
		cp := *synthGraph
		cp.Buses = append([]webui.FeederBus(nil), synthGraph.Buses...)
		cp.Branches = append([]webui.FeederBranch(nil), synthGraph.Branches...)
		return &cp, nil
	})

	handler := wb.Handler()

	// 0. Verify embedded static house_schematic.jpg serves HTTP 200 JPEG bytes.
	imgRec := httptest.NewRecorder()
	handler.ServeHTTP(imgRec, httptest.NewRequest(http.MethodGet, "/ui/static/house_schematic.jpg", nil))
	if imgRec.Code != http.StatusOK {
		t.Fatalf("GET /ui/static/house_schematic.jpg status = %d, want 200", imgRec.Code)
	}
	if imgBytes := imgRec.Body.Bytes(); len(imgBytes) < 100 || imgBytes[0] != 0xFF || imgBytes[1] != 0xD8 {
		t.Fatalf("house_schematic.jpg did not return valid JPEG data (len=%d)", len(imgBytes))
	}

	postDistribute := func(body string) (*webui.TopologyDoc, webui.DistributionSummary) {
		req := httptest.NewRequest(http.MethodPost, "/ui/api/ders/distribute", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /ui/api/ders/distribute status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			TopologyPath string                    `json:"topology_path"`
			Summary      webui.DistributionSummary `json:"summary"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode distribute response: %v", err)
		}
		doc, _, err := wb.Configs.LoadTopology(resp.TopologyPath)
		if err != nil {
			t.Fatalf("LoadTopology(%s): %v", resp.TopologyPath, err)
		}
		return doc, resp.Summary
	}

	// 1. Deterministic reproducibility for the same seed.
	clusteredPayload := `{"preset":"mid_2030","feeder_dss":"feeders/synthetic/Master.dss","spatial_mode":"clustered","peer_alpha":0.70,"pair_bess_with_pv":true,"mtls_mode":"per_der","seed":20305}`
	docA, sumA := postDistribute(clusteredPayload)
	docB, sumB := postDistribute(clusteredPayload)

	rawA, _ := json.Marshal(docA)
	rawB, _ := json.Marshal(docB)
	if !bytes.Equal(rawA, rawB) {
		t.Fatalf("expected deterministic identical topology for identical seed; summaries A=%+v B=%+v", sumA, sumB)
	}

	// 2. 100% dhw-event-gen assignment across all 400 homes.
	if sumA.FeederHomes != 400 || sumA.DHWHomes != 400 || len(docA.Houses) != 400 {
		t.Fatalf("expected 400/400 homes with dhw-event-gen enabled, got homes=%d dhw=%d map=%d", sumA.FeederHomes, sumA.DHWHomes, len(docA.Houses))
	}
	for hid, h := range docA.Houses {
		if h.DHWProfile == nil || !h.DHWProfile.Enabled {
			t.Fatalf("house %s missing enabled dhw_profile", hid)
		}
	}

	// 3. Target fleet-wide adoption accuracy (+/- 1 home) in clustered mode: PV=20% (80), BESS=10% (40).
	if math.Abs(float64(sumA.PVCount-80)) > 1 {
		t.Errorf("clustered PV count = %d, want 80 (+/-1)", sumA.PVCount)
	}
	if math.Abs(float64(sumA.BESSCount-40)) > 1 {
		t.Errorf("clustered BESS count = %d, want 40 (+/-1)", sumA.BESSCount)
	}

	// 4. BESS-with-PV pairing rate must be significantly higher than random (~20%) when enabled.
	if sumA.BESSCount == 0 {
		t.Fatal("expected non-zero BESS count")
	}
	pairingRate := float64(sumA.BESSPairedPV) / float64(sumA.BESSCount)
	if pairingRate < 0.95 {
		t.Errorf("expected BESS-with-PV pairing rate >= 0.95 (when BESS 10%% <= PV 20%%), got %.3f (%d/%d)", pairingRate, sumA.BESSPairedPV, sumA.BESSCount)
	}

	// 5. Every physical DER requires its own client.
	if sumA.MTLSMode != webui.MTLSModePerDER || sumA.MTLSClients != sumA.DistributedDERs || sumA.MTLSClients == 0 {
		t.Errorf("expected per_der mTLS clients == DERs, got clients=%d ders=%d mode=%s", sumA.MTLSClients, sumA.DistributedDERs, sumA.MTLSMode)
	}

	// 6. Clustered peer-effect mode produces higher inter-lateral variance than Uniform mode at the same fleet adoption %.
	uniformPayload := `{"preset":"mid_2030","feeder_dss":"feeders/synthetic/Master.dss","spatial_mode":"uniform","peer_alpha":0.0,"pair_bess_with_pv":true,"mtls_mode":"per_der","seed":20305}`
	docUniform, sumUniform := postDistribute(uniformPayload)
	if sumUniform.MTLSClients != sumUniform.DistributedDERs {
		t.Errorf("expected per_der mTLS clients == DistributedDERs, got %d vs %d", sumUniform.MTLSClients, sumUniform.DistributedDERs)
	}

	varClustered := lateralPVVariance(docA, synthGraph)
	varUniform := lateralPVVariance(docUniform, synthGraph)
	if varClustered <= varUniform*2.0 {
		t.Errorf("expected clustered inter-lateral PV variance (%.5f) >> uniform variance (%.5f)", varClustered, varUniform)
	}

	// 7. GET /ui/ders renders interactive cutaway studio (1344x756 SVG, 6 zones, ESI 2030.5, 3 presets).
	dersRec := httptest.NewRecorder()
	handler.ServeHTTP(dersRec, httptest.NewRequest(http.MethodGet, "/ui/ders", nil))
	if dersRec.Code != http.StatusOK {
		t.Fatalf("GET /ui/ders status = %d, want 200", dersRec.Code)
	}
	dersHTML := dersRec.Body.String()
	for _, want := range []string{
		`viewBox="0 0 1344 756"`,
		`/ui/static/house_schematic.jpg`,
		`data-zone="pv"`,
		`data-zone="bess"`,
		`data-zone="hvac"`,
		`data-zone="ev"`,
		`data-zone="wh"`,
		`data-zone="appliances"`,
		`ESI 2030.5`,
		`Current / RECS Baseline`,
		`2030 Mid-Electrification`,
		`2040 High-DER`,
		`Distribute Across Feeder`,
	} {
		if !strings.Contains(dersHTML, want) {
			t.Errorf("GET /ui/ders missing expected studio element %q", want)
		}
	}

	// 8. GET /ui/api/feeders/graph returns DER density enrichment fields.
	graphRec := httptest.NewRecorder()
	handler.ServeHTTP(graphRec, httptest.NewRequest(http.MethodGet, "/ui/api/feeders/graph?dss=feeders/synthetic/Master.dss", nil))
	if graphRec.Code != http.StatusOK {
		t.Fatalf("GET /ui/api/feeders/graph status = %d, body=%s", graphRec.Code, graphRec.Body.String())
	}
	var enriched webui.FeederGraph
	if err := json.Unmarshal(graphRec.Body.Bytes(), &enriched); err != nil {
		t.Fatalf("decode enriched feeder graph: %v", err)
	}
	enrichedWithDER := 0
	for _, b := range enriched.Buses {
		if b.DERCount > 0 && b.DERKW > 0 && b.HouseCount > 0 && b.LateralID != "" {
			enrichedWithDER++
		}
	}
	if enrichedWithDER == 0 {
		t.Fatal("expected /ui/api/feeders/graph buses to include non-zero der_count, der_kw, house_count, and lateral_id")
	}
}

func TestFleetDistributorPerformance_2000Homes(t *testing.T) {
	// 25 laterals x 80 secondary homes = 2,000 synthetic residential homes.
	graph := makeSyntheticSMARTDSGraph(25, 80)
	cfg := webui.FleetPresetConfig(webui.PresetMid2030)
	cfg.SpatialMode = webui.SpatialModeClustered
	cfg.PeerAlpha = 0.70
	cfg.PairBESSWithPV = true
	cfg.MTLSMode = webui.MTLSModePerDER
	cfg.Seed = 424242

	start := time.Now()
	doc, summary, err := webui.DistributeFleetOnGraph(graph, cfg, nil)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("DistributeFleetOnGraph(2000 homes): %v", err)
	}
	if elapsed >= time.Second {
		t.Fatalf("expected 2,000-home distribution to finish well under 1s, took %v", elapsed)
	}
	if summary.FeederHomes != 2000 || summary.DHWHomes != 2000 || len(doc.Houses) != 2000 {
		t.Fatalf("expected 2000 homes with 100%% DHW, got homes=%d dhw=%d", summary.FeederHomes, summary.DHWHomes)
	}
	if math.Abs(float64(summary.PVCount-400)) > 1 {
		t.Errorf("2000-home PV count = %d, want 400 (+/-1)", summary.PVCount)
	}
	if math.Abs(float64(summary.BESSCount-200)) > 1 {
		t.Errorf("2000-home BESS count = %d, want 200 (+/-1)", summary.BESSCount)
	}
	if summary.BESSPairedPV != summary.BESSCount {
		t.Errorf("expected all %d BESS paired with PV (since 10%% <= 20%%), got %d", summary.BESSCount, summary.BESSPairedPV)
	}
	t.Logf("Distributed %d DERs across %d homes (%d mTLS clients, %.1f kW) in %v",
		summary.DistributedDERs, summary.FeederHomes, summary.MTLSClients, summary.TotalRatedKW, elapsed)
}

func TestExplorerPageAndConfigAPIs(t *testing.T) {
	ws := t.TempDir()
	sslDir := filepath.Join(ws, "ssl")
	if err := os.MkdirAll(sslDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "model"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "model", "IEEE13Nodeckt.dss"), []byte("Clear\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	repo := store.New(filepath.Join(ws, "egot.db"))
	if err := repo.Load(); err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	reg := registry.NewWithDB(repo.DB())
	_ = reg.Load()
	opSvc := operator.NewService(repo, reg)

	wb, err := webui.New(webui.Options{
		RepoRoot: ws,
		SSLDir:   sslDir,
		MTLSAddr: "localhost:8443",
		UIAddr:   "127.0.0.1:8080",
		Operator: opSvc,
		Registry: reg,
	})
	if err != nil {
		t.Fatalf("webui.New: %v", err)
	}

	schemaCalls := 0
	var lastRunArgs []string
	wb.Explorer.SetRunner(func(_ context.Context, args []string) ([]byte, error) {
		if len(args) > 0 && args[0] == "--list-schema" {
			schemaCalls++
			return []byte(`{
				"algorithms": [
					{
						"id": "volt_var",
						"name": "Volt-Var",
						"subtitle": "IEEE 1547 CurveType=11 reactive power control",
						"objective_label": "Keep feeder voltages within ANSI 0.95-1.05 pu",
						"params": [
							{"key": "q_max_pu", "label": "Max Reactive", "group": "Inverter", "type": "float", "min": 0.1, "max": 0.6, "step": 0.05, "default": 0.44, "unit": "pu"}
						]
					},
					{
						"id": "deconfliction",
						"name": "Deconfliction",
						"subtitle": "Socially concave game multi-service solver",
						"objective_label": "Balance Volt-Var, EIM, Reserve, and Thermal Comfort",
						"params": [
							{"key":"w_eim","type":"float","min":0,"max":2,"step":0.05,"default":1},
							{"key": "w_volt_var", "label": "Volt-Var Weight", "group": "Service Weights", "type": "float", "min": 0.0, "max": 5.0, "step": 0.1, "default": 1.0, "unit": ""}
						]
					}
				]
			}`), nil
		}
		lastRunArgs = append([]string(nil), args...)
		return []byte(`{
			"algorithm":{"id":"deconfliction","name":"Deconfliction"},
			"meta": {"backend":"opendss","step_seconds":300,"mean_attainment_pct":92.5,"worst_attainment_pct":92.5,"worst_step":0,
			 "voltage_violation_steps":0,"voltage_warn_steps":0,"thermal_violation_steps":0,"clamp_steps":0,
			 "feeder": "IEEE13Nodeckt", "homes": 6, "ders": 12, "steps": 1, "solve_sec": 0.12},
			"series": {"timestamps": ["00:00"], "base_kw": [100.0], "algo_kw": [95.0], "target_kw": [94.0], "v_min_pu": [0.98], "v_med_pu": [1.00], "v_max_pu": [1.02], "obj_pct": [92.5]},
			"violations": {"voltage": [0], "thermal": [0], "clamp": [0]},
			"der_snapshots": [[]],
			"deconfliction_breakdown": {"services": [{"id": "volt_var", "name": "Volt-Var", "achieved_pct": 94.0,"retention_pct":94.0, "loss_pct": 6.0}], "total_services":1,"mean_retention_pct": 94.0, "services_above_85": 1, "max_single_service_loss_pct": 6.0, "nash_residual": 0.012}
		}`), nil
	})

	handler := wb.Handler()

	// 1. GET /ui/explorer renders HTML cleanly with expected workbench hooks.
	pageRec := httptest.NewRecorder()
	handler.ServeHTTP(pageRec, httptest.NewRequest(http.MethodGet, "/ui/explorer", nil))
	if pageRec.Code != http.StatusOK {
		t.Fatalf("GET /ui/explorer status = %d, want 200; body=%s", pageRec.Code, pageRec.Body.String())
	}
	pageHTML := pageRec.Body.String()
	for _, want := range []string{
		"Grid Service Algorithm Explorer",
		"Algorithm Sandbox",
		"exp-algo-tabs",
		"/ui/static/explorer.js",
		"Constraint Violation Strip",
		"View Python <code>PARAM_SCHEMA</code> JSON",
		"Run OpenDSS",
	} {
		if !strings.Contains(pageHTML, want) {
			t.Errorf("GET /ui/explorer missing %q", want)
		}
	}

	// 2. Embedded /ui/static/explorer.js serves HTTP 200.
	jsRec := httptest.NewRecorder()
	handler.ServeHTTP(jsRec, httptest.NewRequest(http.MethodGet, "/ui/static/explorer.js", nil))
	if jsRec.Code != http.StatusOK || !strings.Contains(jsRec.Body.String(), "/ui/api/explorer/schema") {
		t.Fatalf("GET /ui/static/explorer.js status=%d len=%d", jsRec.Code, jsRec.Body.Len())
	}

	// 3. GET /ui/api/explorer/schema caches result and honors ?refresh=1.
	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ui/api/explorer/schema", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /ui/api/explorer/schema status=%d body=%s", rec.Code, rec.Body.String())
		}
		var payload webui.ExplorerSchemaPayload
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode schema payload: %v", err)
		}
		if len(payload.Algorithms) != 2 {
			t.Fatalf("expected 2 algorithms, got %d", len(payload.Algorithms))
		}
	}
	if schemaCalls != 1 {
		t.Errorf("expected cached schema call count = 1, got %d", schemaCalls)
	}
	refreshRec := httptest.NewRecorder()
	handler.ServeHTTP(refreshRec, httptest.NewRequest(http.MethodGet, "/ui/api/explorer/schema?refresh=1", nil))
	if refreshRec.Code != http.StatusOK || schemaCalls != 2 {
		t.Errorf("expected ?refresh=1 to re-invoke runner (status=%d, calls=%d)", refreshRec.Code, schemaCalls)
	}

	// 4. POST /ui/api/explorer/configs/save validates and persists configurations.
	badRec := httptest.NewRecorder()
	handler.ServeHTTP(badRec, httptest.NewRequest(http.MethodPost, "/ui/api/explorer/configs/save", strings.NewReader(`{"algorithm_id":"deconfliction","name":""}`)))
	if badRec.Code != http.StatusBadRequest {
		t.Errorf("empty name save status = %d, want 400", badRec.Code)
	}

	saveCfg := func(body string) webui.ExplorerSavedConfig {
		req := httptest.NewRequest(http.MethodPost, "/ui/api/explorer/configs/save", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("POST /ui/api/explorer/configs/save status=%d body=%s", rec.Code, rec.Body.String())
		}
		var saved webui.ExplorerSavedConfig
		if err := json.Unmarshal(rec.Body.Bytes(), &saved); err != nil {
			t.Fatalf("decode saved config: %v", err)
		}
		return saved
	}

	saved1 := saveCfg(`{"algorithm_id":"deconfliction","name":"Voltage First","params":{"w_volt_var":2.5,"w_eim":0.5}}`)
	saved2 := saveCfg(`{"algorithm_id":"volt_var","name":"Aggressive VV","params":{"q_max_pu":0.55}}`)
	// Updating same (algorithm_id, name) keeps ID and updates params in place.
	saved1Updated := saveCfg(`{"algorithm_id":"deconfliction","name":"Voltage First","params":{"w_volt_var":3.0,"w_eim":0.4}}`)
	if saved1Updated.ID != saved1.ID {
		t.Errorf("expected in-place update to preserve ID %q, got %q", saved1.ID, saved1Updated.ID)
	}
	if saved1Updated.Params["w_volt_var"] != 3.0 {
		t.Errorf("expected updated w_volt_var=3.0, got %v", saved1Updated.Params["w_volt_var"])
	}

	// 5. GET /ui/api/explorer/configs lists all and filters by algorithm_id.
	listAllRec := httptest.NewRecorder()
	handler.ServeHTTP(listAllRec, httptest.NewRequest(http.MethodGet, "/ui/api/explorer/configs", nil))
	if listAllRec.Code != http.StatusOK {
		t.Fatalf("GET /ui/api/explorer/configs status=%d", listAllRec.Code)
	}
	var listAll struct {
		Configs []webui.ExplorerSavedConfig `json:"configs"`
	}
	if err := json.Unmarshal(listAllRec.Body.Bytes(), &listAll); err != nil {
		t.Fatalf("decode listAll: %v", err)
	}
	if len(listAll.Configs) != 2 {
		t.Fatalf("expected 2 saved configs total (after in-place update), got %d", len(listAll.Configs))
	}

	listFilteredRec := httptest.NewRecorder()
	handler.ServeHTTP(listFilteredRec, httptest.NewRequest(http.MethodGet, "/ui/api/explorer/configs?algorithm_id=volt_var", nil))
	var listFiltered struct {
		Configs []webui.ExplorerSavedConfig `json:"configs"`
	}
	if err := json.Unmarshal(listFilteredRec.Body.Bytes(), &listFiltered); err != nil {
		t.Fatalf("decode listFiltered: %v", err)
	}
	if len(listFiltered.Configs) != 1 || listFiltered.Configs[0].ID != saved2.ID {
		t.Fatalf("expected 1 filtered volt_var config (%q), got %+v", saved2.ID, listFiltered.Configs)
	}

	// 6. POST /ui/api/explorer/run invokes runner with expected flags and returns trace JSON.
	runReq := httptest.NewRequest(
		http.MethodPost,
		"/ui/api/explorer/run",
		strings.NewReader(`{"algorithm":"deconfliction","params":{"w_volt_var":2.2},"feeder_dss":"model/IEEE13Nodeckt.dss","steps":1}`),
	)
	runReq.Header.Set("Content-Type", "application/json")
	runRec := httptest.NewRecorder()
	handler.ServeHTTP(runRec, runReq)
	if runRec.Code != http.StatusOK {
		t.Fatalf("POST /ui/api/explorer/run status=%d body=%s", runRec.Code, runRec.Body.String())
	}
	var runResp map[string]any
	if err := json.Unmarshal(runRec.Body.Bytes(), &runResp); err != nil {
		t.Fatalf("decode run response: %v", err)
	}
	if _, ok := runResp["deconfliction_breakdown"]; !ok {
		t.Errorf("expected deconfliction_breakdown in run response")
	}
	joinedArgs := strings.Join(lastRunArgs, " ")
	for _, wantArg := range []string{"--run", "--algorithm deconfliction", "--steps 1", "--feeder"} {
		if !strings.Contains(joinedArgs, wantArg) {
			t.Errorf("expected runner args %q to contain %q", joinedArgs, wantArg)
		}
	}
}

func testProvisioner(t *testing.T) (string, *webui.ConfigStore) {
	t.Helper()
	root := t.TempDir()
	ssl := filepath.Join(root, "ssl")
	if err := os.Mkdir(ssl, 0700); err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "temporary WebUI CA"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	raw, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string]*pem.Block{"ca.crt": {Type: "CERTIFICATE", Bytes: raw}, "ca.key": {Type: "EC PRIVATE KEY", Bytes: priv}} {
		if err := os.WriteFile(filepath.Join(ssl, name), pem.EncodeToMemory(b), 0600); err != nil {
			t.Fatal(err)
		}
	}
	reg := registry.New(":memory:")
	if err := reg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	return root, webui.NewConfigStore(root, ssl, reg)
}

func TestWorkbenchIdentityParity10k(t *testing.T) {
	_, cs := testProvisioner(t)
	const n = 10000
	doc := &webui.TopologyDoc{DERs: make(map[string]webui.DERSpec, n)}
	for i := range n {
		doc.DERs[fmt.Sprintf("d%04d", i)] = webui.DERSpec{Bus: "671", HouseID: "shared", Phases: 1}
	}
	path, err := cs.SaveTopology("", doc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cs.RegenerateCertsAndSync(t.Context(), path, n); err != nil {
		t.Fatal(err)
	}
	if done, total := cs.CertificateProgress(); done != n || total != n {
		t.Fatalf("progress %d/%d", done, total)
	}
	doc, _, err = cs.LoadTopology(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.ValidateManifest(doc); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, d := range doc.DERs {
		for _, v := range []string{d.Cert, d.Key, d.LFDI, d.SFDI} {
			if v == "" || seen[v] {
				t.Fatalf("invalid or duplicate identity %q", v)
			}
			seen[v] = true
		}
	}
	if len(seen) != 4*n || webui.ComputeFleetSummary(doc).MTLSClients != n {
		t.Fatal("identity count")
	}
	if _, err := cs.DeleteDER(path, "d0002"); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.CreateDER(path, "replacement", webui.DERSpec{Bus: "671"}); err != nil {
		t.Fatal(err)
	}
	changed, _, err := cs.LoadTopology(path)
	if err != nil {
		t.Fatal(err)
	}
	if d := changed.DERs["replacement"]; seen[d.Cert] || seen[d.Key] {
		t.Fatal("reused certificate slot")
	}
	if err := cs.ValidateManifest(changed); err == nil {
		t.Fatal("accepted missing client")
	}
	doc.DERs["d0001"] = doc.DERs["d0000"]
	if err := cs.ValidateManifest(doc); err == nil {
		t.Fatal("accepted shared client")
	}
}

// G1 exercises the same partial POST and snapshot path used by the canvas.
func TestCanvasOverrideAndSnapshot(t *testing.T) {
	root, cs := testProvisioner(t)
	const original = `{"timezone":"America/Denver","future":{"serial":9007199254740993},"ders":{"battery":{"bus":"671.1.2.3.0","phases":3,"conn":"wye","der_type":"battery","appliance_role":"battery","rated_kw":5,"capacity_kwh":16.34,"volt_var_curve":[[0.95,0.4],[1.05,-0.4]],"schedule":[{"start_step":0,"end_step":6,"kw":-2}],"model_params":{"v2g_enabled":false,"custom":[null,12]}}}}`
	var doc webui.TopologyDoc
	if err := json.Unmarshal([]byte(original), &doc); err != nil {
		t.Fatal(err)
	}
	path, err := cs.SaveTopology("", &doc)
	if err != nil {
		t.Fatal(err)
	}
	wb, err := webui.New(webui.Options{RepoRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	post := func(operation, id string) string {
		values := url.Values{"operation": {operation}, "der_id": {id}, "rated_kw": {"0"}, "topology": {path}}
		r := httptest.NewRequest("POST", "/ui/api/ders/upsert", strings.NewReader(values.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		wb.Handler().ServeHTTP(rec, r)
		if rec.Code != 303 {
			t.Fatalf("post: %d %s", rec.Code, rec.Body.String())
		}
		u, err := url.Parse(rec.Header().Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		return u.Query().Get("err")
	}
	if post("create", "battery") == "" || post("update", "missing") == "" {
		t.Fatal("missing create/update guard")
	}
	if err := post("update", "battery"); err != "" {
		t.Fatal(err)
	}
	verify := func(data []byte) {
		t.Helper()
		var d webui.TopologyDoc
		if err := json.Unmarshal(data, &d); err != nil {
			t.Fatal(err)
		}
		sp := d.DERs["battery"]
		if sp.RatedKW != 0 || sp.CapacityKWh != 16.34 || sp.Phases != 3 || sp.ApplianceRole != "battery" || sp.Conn != "wye" ||
			len(sp.VoltVarCurve) != 2 || sp.VoltVarCurve[1][1] != -0.4 || len(sp.Schedule) != 1 || sp.Schedule[0].KW == nil || *sp.Schedule[0].KW != -2 ||
			string(d.Extra["timezone"]) != `"America/Denver"` || !bytes.Contains(d.Extra["future"], []byte("9007199254740993")) ||
			!bytes.Contains(sp.Extra["model_params"], []byte("false")) || !bytes.Contains(data, []byte(`"rated_kw": 0`)) {
			t.Fatalf("lost fields: %s", data)
		}
	}
	verifyFile := func(path string) {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		verify(b)
	}
	verifyFile(filepath.Join(root, path))
	copyFileForTest(t, filepath.Join(repoRootDir(t), "model", "IEEE13Nodeckt.dss"), filepath.Join(root, "model", "IEEE13Nodeckt.dss"))
	req := webui.RunRequest{TopologyPath: path, FeederDSS: "model/IEEE13Nodeckt.dss", Scenario: "baseline"}
	stubSimulation(t, root, "exit 0") // only the snapshot is under test
	if _, err := wb.Runs.StartRun(req); err == nil || !strings.Contains(err.Error(), "identity") {
		t.Fatalf("missing identity accepted: %v", err)
	}
	if _, err := cs.RegenerateCertsAndSync(t.Context(), path, 1); err != nil {
		t.Fatal(err)
	}
	meta, err := wb.Runs.StartRun(req)
	if err != nil {
		t.Fatal(err)
	}
	defer wb.Runs.StopRun()
	verifyFile(filepath.Join(root, "data", "runs", meta.RunID, meta.TopologySnapshot))
	if _, err := cs.UpdateDER(path, "battery", func(d *webui.DERSpec) error { d.Schedule = nil; return nil }); err != nil {
		t.Fatal(err)
	}
	cleared, _, err := cs.LoadTopology(path)
	if err != nil || len(cleared.DERs["battery"].Schedule) > 0 {
		t.Fatal("cleared schedule restored")
	}
}

func TestMatchedDistributionAndServiceTerminals(t *testing.T) {
	cfg := webui.DefaultFleetDistributionConfig()
	cfg.Seed = 0
	wh := cfg.Devices["wh"]
	wh.MeanKW = 3.75
	cfg.Devices["wh"] = wh
	graph := makeSyntheticSMARTDSGraph(17, 11)
	cfg.SpatialMode = webui.SpatialModeUniform
	a, x, err := webui.DistributeFleetOnGraph(graph, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SpatialMode = webui.SpatialModeClustered
	_, y, err := webui.DistributeFleetOnGraph(graph, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if a.Distribution.Seed != 0 {
		t.Fatal("zero seed lost")
	}
	for k, spec := range cfg.Devices {
		u, c := x.Categories[k], y.Categories[k]
		if u.Count != c.Count || u.Count != int(math.Round(187*spec.PenetrationPct/100)) ||
			math.Abs(u.MeanKW-spec.MeanKW) > 1e-9 || math.Abs(c.MeanKW-spec.MeanKW) > 1e-9 ||
			math.Abs(c.TotalKW-u.TotalKW) > 1e-9 || math.Abs(u.MeanKWh-spec.MeanKWh) > 1e-9 {
			t.Fatalf("%s: %+v %+v", k, u, c)
		}
	}
	for _, d := range a.DERs {
		h := a.Houses[d.HouseID]
		if h.LoadName != "load_"+h.Bus || d.Bus != h.Bus+".1.2" || d.KV != .24 || d.Phases != 1 || d.Conn != "delta" {
			t.Fatalf("bad service %+v %+v", h, d)
		}
		if d.DERType == "water_heater" && (d.RatedKW < wh.MinKW || d.RatedKW > wh.MaxKW) {
			t.Fatal("rating out of bounds")
		}
	}
	graph = &webui.FeederGraph{Buses: []webui.FeederBus{{ID: "671", KVBase: 4.16}}}
	if _, _, err := webui.DistributeFleetOnGraph(graph, cfg, nil); err == nil {
		t.Fatal("accepted unconfirmed load")
	}
	graph.Buses[0].Services = []webui.FeederService{
		{LoadName: "water", Conductors: []int{2, 0}, Phases: 1, Conn: "wye", KV: 2.4},
		{LoadName: "equipment", Conductors: []int{1, 2, 3}, Phases: 3, Conn: "delta", KV: 4.16},
	}
	for k, v := range cfg.Devices {
		v.PenetrationPct = 100
		cfg.Devices[k] = v
	}
	cfg.EnforceAllDHW = false
	doc, summary, err := webui.DistributeFleetOnGraph(graph, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if summary.DHWHomes != 0 || summary.FeederHomes != 2 || len(doc.DERs) != 12 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	for _, d := range doc.DERs {
		h := doc.Houses[d.HouseID]
		if h.LoadName == "water" && d.Bus == "671.2.0" && d.Phases == 1 && d.KV == 2.4 || h.LoadName == "equipment" && d.Bus == "671.1.2.3" && d.Phases == 3 && d.KV == 4.16 {
			continue
		}
		t.Fatalf("wrong load service: %+v %+v", h, d)
	}
}

func TestTopologyErrorDisablesEditors(t *testing.T) {
	root := t.TempDir()
	wb, err := webui.New(webui.Options{RepoRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "data", "topologies")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "invalid.json"), []byte(`{"ders":{},"distribution":{"peer_alpha":9}}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, page := range []string{"ders", "feeders"} {
		for _, file := range []string{"invalid", "missing"} {
			rr := httptest.NewRecorder()
			wb.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/ui/"+page+"?topology=data/topologies/"+file+".json", nil))
			body := rr.Body.String()
			if !strings.Contains(body, "Editing is disabled") || strings.Contains(body, "/ui/api/ders/upsert") || strings.Contains(body, "/ui/api/ders/distribute") {
				t.Fatalf("%s %s editor enabled", page, file)
			}
		}
	}
}

func TestIEEE13GraphService(t *testing.T) {
	cs := webui.NewConfigStore(repoRootDir(t), t.TempDir(), nil)
	graph, err := cs.ExtractFeederGraph(t.Context(), "model/IEEE13Nodeckt.dss", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, bus := range graph.Buses {
		if bus.ID != "671" {
			continue
		}
		for _, s := range bus.Services {
			if strings.EqualFold(s.LoadName, "L1") && s.Conn == "wye" && s.Phases == 3 && math.Abs(s.KV-4.16) < 1e-6 && fmt.Sprint(s.Conductors) == "[1 2 3 0]" {
				return
			}
		}
	}
	t.Fatalf("%s did not expose the Load.L1 terminal on bus 671", graph.Source)
}

func TestStudioInspectorAndHouseValidation(t *testing.T) {
	wb, err := webui.New(webui.Options{RepoRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	graph := makeSyntheticSMARTDSGraph(1, 3)
	wb.Configs.SetGraphExtractor(func(context.Context, string, string) (*webui.FeederGraph, error) { return graph, nil })
	post := func(route string, values url.Values) string {
		t.Helper()
		req := httptest.NewRequest("POST", route, strings.NewReader(values.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rr := httptest.NewRecorder()
		wb.Handler().ServeHTTP(rr, req)
		if rr.Code != 303 {
			t.Fatalf("%d: %s", rr.Code, rr.Body.String())
		}
		u, err := url.Parse(rr.Header().Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		return u.Query().Get("err")
	}
	cfg := webui.DefaultFleetDistributionConfig()
	cfg.Seed = 0
	cfg.EnforceAllDHW = false
	cfg.FeederDSS = "model/test.dss"
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	const distribute = "/ui/api/ders/distribute"
	if msg := post(distribute, url.Values{"distribution_json": {string(raw)}, "seed": {"0"}}); msg != "" {
		t.Fatal(msg)
	}
	doc, _, err := wb.Configs.LoadTopology("")
	if err != nil || doc.Distribution.Seed != 0 || doc.Distribution.EnforceAllDHW {
		t.Fatalf("zero seed or DHW flag lost: %v", err)
	}
	for _, bad := range []string{strings.Replace(string(raw), `"mean_kw":5`, `"mean_kw":null`, 1), strings.Replace(string(raw), `"penetration_pct":10`, `"penetration_pct":null`, 1)} {
		if msg := post(distribute, url.Values{"distribution_json": {bad}}); msg == "" {
			t.Fatal("cleared inspector field accepted")
		}
	}
	if msg := post("/ui/api/ders/houses/upsert", url.Values{"house_id": {"home"}, "bus": {"671"}, "load_name": {"missing"}, "dhw_enabled": {"on"}}); msg == "" {
		t.Fatal("enabled Option B for unmatched load")
	}
}

func stubSimulation(t *testing.T, root, script string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, "scripts"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "scripts", "egot_sim.py"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	uv := filepath.Join(root, "uv")
	if err := os.WriteFile(uv, []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EGOT_UV_BIN", uv)
	t.Setenv("EGOT_CLIENT_BIN", "/bin/true")
}

func simulationFixture(t *testing.T, script string) (string, *webui.Workbench, webui.RunRequest) {
	t.Helper()
	root, cs := testProvisioner(t)
	path, err := cs.SaveTopology("", &webui.TopologyDoc{DERs: map[string]webui.DERSpec{"d": {Bus: "671", Phases: 1, RatedKW: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cs.RegenerateCertsAndSync(t.Context(), path, 1); err != nil {
		t.Fatal(err)
	}
	copyFileForTest(t, filepath.Join(repoRootDir(t), "model", "IEEE13Nodeckt.dss"), filepath.Join(root, "model", "IEEE13Nodeckt.dss"))
	stubSimulation(t, root, script)
	wb, err := webui.New(webui.Options{RepoRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { wb.Runs.StopRun() })
	return root, wb, webui.RunRequest{TopologyPath: path, FeederDSS: "model/IEEE13Nodeckt.dss", Scenario: "baseline"}
}

// G4: normal logs may be dropped, but even a saturated subscriber must see
// all transitions. A fresh subscriber must never receive an old terminal run.
func TestRunStreamLifecycleAndOversizedLog(t *testing.T) {
	root, wb, req := simulationFixture(t, `
printf '%0200000d\n' 0
echo 'Step 1/4 after long line' >&2
i=0
while [ "$i" -lt 1000 ]; do echo "$i"; i=$((i+1)); done
printf 'final partial line'`)
	server := httptest.NewServer(wb.Handler())
	defer server.Close()
	client := http.Client{Timeout: 10 * time.Second}
	var lastID uint64
	for i := 0; i < 2; i++ {
		resp, err := client.Get(server.URL + "/ui/api/runs/stream")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		meta, err := wb.Runs.StartRun(req)
		if err != nil {
			t.Fatal(err)
		}
		scan := bufio.NewScanner(resp.Body)
		var transitions []string
		var id uint64
		for scan.Scan() {
			line := scan.Text()
			if strings.HasPrefix(line, "id: ") {
				if _, err := fmt.Sscanf(line, "id: %d", &id); err != nil {
					t.Fatal(err)
				}
			}
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var event webui.RunEvent
			if err := json.Unmarshal([]byte(line[6:]), &event); err != nil {
				t.Fatal(err)
			}
			if event.RunID != meta.RunID || event.ID != id || event.ID <= lastID {
				t.Fatalf("unexpected event %+v", event)
			}
			lastID = event.ID
			if event.Line == "" {
				transitions = append(transitions, event.Status)
			}
			if event.Status == "completed" || event.Status == "failed" {
				break
			}
		}
		resp.Body.Close()
		if err := scan.Err(); err != nil {
			t.Fatal(err)
		}
		if strings.Join(transitions, ",") != "preparing,running,completed" {
			t.Fatalf("transitions: %v", transitions)
		}
		if active, _ := wb.Runs.ActiveRun(); active != nil {
			t.Fatal("retained terminal run")
		}
		state := httptest.NewRecorder()
		wb.Handler().ServeHTTP(state, httptest.NewRequest("GET", "/ui/api/runs/state", nil))
		var snap struct {
			Active *webui.RunMeta
			Last   *webui.RunMeta `json:"last_completed"`
			Logs   []string
		}
		if err := json.Unmarshal(state.Body.Bytes(), &snap); err != nil || snap.Active != nil || snap.Last == nil || snap.Last.RunID != meta.RunID || len(snap.Logs) != 300 || snap.Logs[299] != "final partial line" {
			t.Fatalf("bad terminal snapshot: %s", state.Body)
		}
		log, err := os.ReadFile(filepath.Join(root, "data/runs", meta.RunID, "run.log"))
		if err != nil || !bytes.Contains(log, []byte("[truncated]\nStep 1/4 after long line")) || len(log) > 20000 {
			t.Fatalf("bad log size %d: %v", len(log), err)
		}
	}
	page := httptest.NewRecorder()
	wb.Handler().ServeHTTP(page, httptest.NewRequest("GET", "/ui/scenarios", nil))
	if strings.Contains(page.Body.String(), "location.reload") || !strings.Contains(page.Body.String(), "/ui/api/runs/state") {
		t.Fatal("run page does not reconcile in place")
	}
}

const stubbornJob = `
trap '' TERM
sleep 60 &
echo "$$ $!" > pids
wait`

func waitForJob(t *testing.T, root string) [2]int {
	t.Helper()
	var p [2]int
	for until := time.Now().Add(3 * time.Second); time.Now().Before(until); {
		b, _ := os.ReadFile(filepath.Join(root, "pids"))
		if n, _ := fmt.Sscan(string(b), &p[0], &p[1]); n == 2 {
			return p
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("subprocess never started")
	return p
}

func assertReaped(t *testing.T, pids [2]int) {
	t.Helper()
	for _, pid := range pids {
		if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
			t.Errorf("pid %d survived: %v", pid, err)
		}
	}
}

// G5: neither the group leader nor a TERM-ignoring descendant may linger.
func TestWorkbenchProcessGroups(t *testing.T) {
	t.Run("deadline", func(t *testing.T) {
		root, wb, _ := simulationFixture(t, stubbornJob)
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		_, err := wb.Explorer.GetSchemas(ctx, true)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected deadline, got %v", err)
		}
		assertReaped(t, waitForJob(t, root))
	})
	t.Run("cancel", func(t *testing.T) {
		root, wb, req := simulationFixture(t, stubbornJob)
		form := url.Values{"topology_path": {req.TopologyPath}, "feeder_dss": {req.FeederDSS}, "scenario": {req.Scenario}}
		start := httptest.NewRequest("POST", "/ui/api/runs/start", strings.NewReader(form.Encode()))
		start.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		start.Header.Set("Accept", "application/json")
		started := httptest.NewRecorder()
		wb.Handler().ServeHTTP(started, start)
		if started.Code != 202 {
			t.Fatalf("start: %d %s", started.Code, started.Body)
		}
		pids := waitForJob(t, root)
		stale := httptest.NewRequest("POST", "/ui/api/runs/stop", strings.NewReader("run_id=previous"))
		stale.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp := httptest.NewRecorder()
		wb.Handler().ServeHTTP(resp, stale)
		if resp.Code != 409 || !wb.Runs.IsRunning() {
			t.Fatal("stale stop cancelled a different run")
		}
		for _, op := range []string{"system/reset", "ders/delete"} {
			rec := httptest.NewRecorder()
			wb.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/ui/api/"+op, nil))
			if rec.Code != 409 {
				t.Errorf("%s during run returned %d", op, rec.Code)
			}
		}
		if _, err := wb.Runs.StartRun(req); !errors.Is(err, webui.ErrRunAlreadyActive) {
			t.Fatalf("concurrent start: %v", err)
		}
		out := make(chan string, 1)
		go func() { out <- wb.Runs.StopRun() }()
		for until := time.Now().Add(time.Second); ; {
			m, _ := wb.Runs.ActiveRun()
			if m != nil && m.Status == "cancellation_requested" {
				break
			}
			if m == nil || time.Now().After(until) {
				t.Fatal("missing cancellation request")
			}
			time.Sleep(5 * time.Millisecond)
		}
		if result := <-out; result != "terminated" {
			t.Fatalf("stop: %s", result)
		}
		assertReaped(t, pids)
	})
}

func TestRunPreflightBeforeReset(t *testing.T) {
	root, wb, req := simulationFixture(t, "exit 0")
	req.ResetDB = true
	var resets int
	rm := webui.NewRunManager(root, "https://localhost", "ssl/ca.crt", wb.Configs, func() error {
		resets++
		for _, file := range []string{"topology_snapshot.json", "run_meta.json", "run.log"} {
			matches, _ := filepath.Glob(filepath.Join(root, "data/runs/*", file))
			if len(matches) != 1 {
				t.Errorf("missing %s before reset", file)
			}
		}
		return nil
	})
	defer rm.StopRun()
	for _, field := range []string{"uv", "client", "step", "batch", "directory"} {
		t.Run(field, func(t *testing.T) {
			bad := req
			switch field {
			case "uv":
				t.Setenv("EGOT_UV_BIN", filepath.Join(root, "absent"))
			case "client":
				t.Setenv("EGOT_CLIENT_BIN", filepath.Join(root, "absent"))
			case "step":
				bad.StepSeconds = 600
			case "batch":
				bad.MUPPostRate = 901
			case "directory":
				path := filepath.Join(root, "data/runs")
				if err := os.WriteFile(path, nil, 0600); err != nil {
					t.Fatal(err)
				}
				defer os.Remove(path)
			}
			if _, err := rm.StartRun(bad); err == nil || resets != 0 || rm.IsRunning() {
				t.Fatalf("failed preflight reset state: %v, %d", err, resets)
			}
		})
	}
	if _, err := rm.StartRun(req); err != nil || resets != 1 {
		t.Fatalf("valid preflight: %v, resets %d", err, resets)
	}
}

// G6: edits based on one revision cannot silently overwrite one another.
func TestTopologyEditRevision(t *testing.T) {
	_, wb, req := simulationFixture(t, "exit 0")
	stale, _, err := wb.Configs.LoadTopology(req.TopologyPath)
	if err != nil {
		t.Fatal(err)
	}
	var revision string
	for _, page := range []string{"ders", "feeders"} {
		rec := httptest.NewRecorder()
		wb.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/ui/"+page, nil))
		match := regexp.MustCompile(`name="topology_revision" value="([0-9a-f]{64})"`).FindStringSubmatch(rec.Body.String())
		if match == nil || (revision != "" && match[1] != revision) {
			t.Fatalf("no matching revision in %s (%d)", page, rec.Code)
		}
		revision = match[1]
	}
	post := func(endpoint string, fields url.Values) *httptest.ResponseRecorder {
		fields.Set("topology", req.TopologyPath)
		fields.Set("topology_revision", revision)
		rec := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/ui/api/ders/"+endpoint, strings.NewReader(fields.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		wb.Handler().ServeHTTP(rec, r)
		return rec
	}
	done := make(chan *httptest.ResponseRecorder, 2)
	go func() {
		done <- post("houses/upsert", url.Values{"house_id": {"h"}, "house_bus": {"671"}, "bus": {"671"}, "dhw_enabled_present": {"1"}})
	}()
	go func() {
		done <- post("upsert", url.Values{"der_id": {"d"}, "operation": {"update"}, "rated_kw": {"7"}})
	}()
	success, conflict := <-done, <-done
	if success.Code == 409 {
		success, conflict = conflict, success
	}
	if success.Code != 303 || success.Result().Header.Get("Location") == "" || strings.Contains(success.Header().Get("Location"), "err=") || conflict.Code != 409 || !strings.Contains(conflict.Body.String(), "Reload") {
		t.Fatalf("edits: %d %s / %d %s", success.Code, success.Header().Get("Location"), conflict.Code, conflict.Body)
	}
	if _, err := wb.Configs.SaveTopology(req.TopologyPath, stale); err == nil {
		t.Fatal("stale store document overwrote editor changes")
	}
}

type disconnectedStream struct {
	*httptest.ResponseRecorder
	writes   int
	deadline time.Time
}

func (w *disconnectedStream) SetWriteDeadline(d time.Time) error {
	w.deadline = d
	return nil
}

func (w *disconnectedStream) Write(p []byte) (int, error) {
	w.writes++
	if w.deadline.IsZero() || time.Until(w.deadline) > 5*time.Second {
		panic("missing bounded SSE write deadline")
	}
	return 0, io.ErrClosedPipe
}

func TestWorkbenchStreamsStopOnWriteFailure(t *testing.T) {
	wb, err := webui.New(webui.Options{RepoRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"traffic", "runs"} {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		w := &disconnectedStream{ResponseRecorder: httptest.NewRecorder()}
		wb.Handler().ServeHTTP(w, httptest.NewRequestWithContext(ctx, "GET", "/ui/api/"+name+"/stream", nil))
		if ctx.Err() != nil || w.writes != 1 {
			t.Errorf("%s stream failed to close on first write error", name)
		}
		cancel()
	}
}

func TestExplorerBoundedDiagnostics(t *testing.T) {
	root := t.TempDir()
	stubSimulation(t, root, "printf '%0200000d' 0 >&2; exit 7")
	em := webui.NewExplorerManager(root, nil)
	_, err := em.GetSchemas(t.Context(), true)
	if err == nil || !strings.Contains(err.Error(), "exit status 7") || len(err.Error()) > 66000 {
		t.Fatal("missing failure or unbounded diagnostic output")
	}
}

func retryPrivacy(t *testing.T, wb *webui.Workbench, id string) {
	t.Helper()
	rec := httptest.NewRecorder()
	wb.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/ui/api/runs/"+id+"/privacy/retry", nil))
	if rec.Code != 303 {
		t.Errorf("retry privacy: %d %s", rec.Code, rec.Body)
	}
}

func awaitPrivacy(t *testing.T, wb *webui.Workbench, id, want string) *webui.RunDetail {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; {
		d, err := wb.Runs.LoadRun(id)
		if err != nil {
			t.Fatal(err)
		}
		if d.PrivacyStatus.Status == want {
			return d
		}
		if time.Now().After(deadline) || d.PrivacyStatus.Status == "failed" {
			t.Fatalf("want %s, got %+v", want, d.PrivacyStatus)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCompareCohortAlignmentAndHistograms(t *testing.T) {
	run := func(seconds int) *webui.RunDetail {
		return &webui.RunDetail{Meta: webui.RunMeta{Status: "completed", Feeder: "feeder", TopologyPath: "one"},
			Summary: &webui.RunSummary{StepSeconds: seconds, ClientBackend: "go", DERRecords: []webui.DERRecord{{DERID: "d", HouseID: "h", LFDI: "AB"}},
				StepRecords: []webui.StepRecord{{Epoch: 120, LossesKW: 60}}}}
	}
	for _, seconds := range []int{60, 120} {
		report, err := webui.CompareRuns(run(seconds), run(seconds))
		if err != nil {
			t.Fatal(err)
		}
		if report.TotalLossKWhA != float64(seconds)/60 || report.ComplianceRatioB != nil || report.MinPUA != nil || report.ExcursionStepsB != nil || report.LatencyA.P95Ms != nil {
			t.Fatalf("unexpected integration or invented metrics: %+v", report)
		}
	}
	for reason, change := range map[string]func(*webui.RunDetail){
		"feeder":    func(d *webui.RunDetail) { d.Meta.Feeder = "another" },
		"topology":  func(d *webui.RunDetail) { d.Meta.TopologyPath = "another" },
		"snapshot":  func(d *webui.RunDetail) { d.TopologyHash = "changed" },
		"cohort":    func(d *webui.RunDetail) { d.Summary.DERRecords[0].HouseID = "another" },
		"timestep":  func(d *webui.RunDetail) { d.Summary.StepSeconds = 120 },
		"backend":   func(d *webui.RunDetail) { d.Meta.MockDSS = true },
		"client":    func(d *webui.RunDetail) { d.Summary.ClientBackend = "python" },
		"timestamp": func(d *webui.RunDetail) { d.Summary.StepRecords[0].Epoch = 180 },
		"duplicate": func(d *webui.RunDetail) {
			d.Summary.StepRecords = append(d.Summary.StepRecords, d.Summary.StepRecords[0])
		},
	} {
		t.Run(reason, func(t *testing.T) {
			b := run(60)
			change(b)
			if _, err := webui.CompareRuns(run(60), b); err == nil {
				t.Fatal("incompatible comparison accepted")
			}
		})
	}
	a, b := run(60), run(60)
	a.Summary.StepRecords = append(a.Summary.StepRecords, webui.StepRecord{Epoch: 180, LossesKW: 3})
	b.Summary.StepRecords = []webui.StepRecord{
		{Epoch: 240, ScheduledKWh: 30, VerifiedKWh: 50, CumulativeBillCreditUSD: 100},
		{Epoch: 120, ScheduledKWh: 2, VerifiedKWh: 1, CumulativeBillCreditUSD: 15, HTTPP95Ms: 2},
		{Epoch: 60, ScheduledKWh: 50, VerifiedKWh: 80, CumulativeBillCreditUSD: 10},
		{Epoch: 180, ScheduledKWh: 2, VerifiedKWh: 2, CumulativeBillCreditUSD: 18, HTTPP95Ms: 200},
	}
	b.Traffic = &webui.RunTrafficSnapshot{TotalRequests: 100, ByPhase: map[string]*webui.RunPhaseTrafficSnapshot{
		"a": {Requests: 94, LatencyDistribution: webui.LatencyDistribution{Histogram: map[int64]int{2000: 94}}},
		"b": {Requests: 6, LatencyDistribution: webui.LatencyDistribution{Histogram: map[int64]int{200000: 6}}},
	}}
	r, err := webui.CompareRuns(a, b)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.AlignedSteps) != 2 || r.VerifiedKWhB != 3 || *r.SettledCreditUSDB != 8 || *r.AlignedSteps[0].CreditUSDB != 5 || r.ComplianceObservations != 2 || *r.ComplianceRatioB != .75 || *r.LatencyB.P95Ms != 200 {
		t.Fatalf("wrong aligned metrics: %+v", r)
	}
	b.Summary.MUPPostRate = 3600
	r, err = webui.CompareRuns(a, b)
	if err != nil || r.SettledCreditUSDB != nil || r.DeltaCreditUSD != nil {
		t.Fatal("attributed final batched settlement to a partial window")
	}
}

// G3: the simulation owns traffic_stats.json, even if the ring wraps and is cleared.
func TestServerAccumulatorAndBackgroundPrivacy(t *testing.T) {
	root, wb, req := simulationFixture(t, `
case "$3" in
  *egot_sim.py)
    shift 3
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --defer-privacy) deferred=yes ;;
        --out-dir) dir=$2 ;;
      esac
      shift
    done
    test "$deferred" = yes || exit 2
    echo '{"total_requests":42,"latency_us":{"2000":42}}' > "$dir/traffic_stats.json"
    echo '{"scenario":"baseline","step_seconds":60,"step_records":[{"epoch":60}]}' > "$dir/baseline_summary.json"
    touch ready
    while [ ! -e release ]; do sleep 0.02; done ;;
  *analyze_privacy.py)
    echo attempt >> attempts
    if [ ! -e retry ]; then echo "analysis unavailable" >&2; exit 4; fi
    while [ ! -e publish ]; do sleep 0.02; done
    echo '{"traffic_source":"observed","totals":{"overall_exposure_ratio":null},"observed_endpoint_activity":{"Operation":{"requests":10,"endpoints":["GET /test"]}},"measured_payload_field_counts":{"Operation":{"power":3}},"identifier_aware":{"der":{"der_count":7,"k_min":1}},"payload_only":{"household":{"esi":{"household_count":5,"k_min":2}}}}' > "$5/privacy_report.json" ;;
  *) exit 9 ;;
esac`)
	t.Cleanup(wb.Runs.Close)
	touch := func(name string) {
		if err := os.WriteFile(filepath.Join(root, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	meta, err := wb.Runs.StartRun(req)
	if err != nil {
		t.Fatal(err)
	}
	id := meta.RunID
	for until := time.Now().Add(5 * time.Second); ; {
		if _, err := os.Stat(filepath.Join(root, "ready")); err == nil {
			break
		}
		if time.Now().After(until) {
			t.Fatal("simulation did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	for i := 0; i < 2300; i++ {
		wb.Traffic.Record(webui.TrafficEntry{Phase: webui.PhaseOperation, Method: "GET", Path: "/dcap", LatencyMs: 2.001, Status: 200, RespBytes: 8})
	}
	wb.Traffic.Clear()
	touch("release")
	failed := awaitPrivacy(t, wb, id, "failed")
	if !strings.Contains(failed.PrivacyStatus.Error, "analysis unavailable") || wb.Runs.IsRunning() {
		t.Fatalf("failure not isolated: %+v", failed)
	}
	var snapshot webui.RunTrafficSnapshot
	data, err := os.ReadFile(failed.InspectorSnapshotPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.TotalRequests != 2300 || snapshot.Histogram[2010] != 2300 || snapshot.RespBytes != 18400 || !snapshot.RingTruncated || snapshot.RingRetained != 0 || snapshot.Source != "server_run_window" {
		t.Fatalf("bad server snapshot: %+v", snapshot)
	}
	for range 5 {
		if _, err := wb.Runs.LoadRun(id); err != nil {
			t.Fatal(err)
		}
	}
	assertAttempts := func(n int) {
		got, err := os.ReadFile(filepath.Join(root, "attempts"))
		if err != nil || strings.Count(string(got), "attempt") != n {
			t.Fatalf("expected %d launches, got %q (%v)", n, got, err)
		}
	}
	assertAttempts(1)
	touch("retry")
	var group sync.WaitGroup
	for range 10 {
		group.Go(func() { retryPrivacy(t, wb, id) })
	}
	group.Wait()
	awaitPrivacy(t, wb, id, "running")
	touch("publish")
	completed := awaitPrivacy(t, wb, id, "completed")
	assertAttempts(2)
	wb.Traffic.Clear()
	data, err = os.ReadFile(completed.TrafficStatsPath)
	if err != nil || string(data) != "{\"total_requests\":42,\"latency_us\":{\"2000\":42}}\n" {
		t.Fatalf("worker artifact changed: %s", data)
	}
	page := httptest.NewRecorder()
	wb.Handler().ServeHTTP(page, httptest.NewRequest("GET", "/ui/runs/"+id, nil))
	for _, label := range []string{"N/A", "power · 3", "GET /test", "Household · payload only", "DER · identifier-aware"} {
		if !strings.Contains(page.Body.String(), label) {
			t.Errorf("missing dashboard field %q (status %d)", label, page.Code)
		}
	}
}

func TestIsolatedComparisonExports(t *testing.T) {
	root := t.TempDir()
	stubSimulation(t, root, `
name=$(basename "$5")
for stem in voltage_losses_comparison energy_settlement protocol_overhead privacy_analysis; do
  for ext in png eps; do echo "$name" > "$9/$stem.$ext"; done
done
echo junk > "$9/unrelated.png"
sleep 0.1`)
	wb, err := webui.New(webui.Options{RepoRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"base1", "base2", "service"} {
		dir := filepath.Join(root, "data/runs", id)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		scenario := "baseline"
		if id == "service" {
			scenario = "eim"
		}
		for name, body := range map[string]string{
			"run_meta.json":            fmt.Sprintf(`{"run_id":%q,"scenario":%q,"status":"completed"}`, id, scenario),
			scenario + "_summary.json": `{"step_seconds":60,"step_records":[{"epoch":60,"bus_min_pu":0.98,"bus_avg_pu":1,"bus_max_pu":1.03}]}`,
			"privacy_report.json":      `{"traffic_source":"observed"}`,
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	var wg sync.WaitGroup
	for _, id := range []string{"base1", "base2"} {
		wg.Go(func() {
			rec := httptest.NewRecorder()
			wb.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/ui/api/compare/figures.zip?runA="+id+"&runB=service", nil))
			z, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
			if err != nil || len(z.File) != 8 {
				t.Errorf("invalid ZIP: %v, HTTP %d", err, rec.Code)
				return
			}
			for _, f := range z.File {
				r, err := f.Open()
				if err != nil {
					t.Error(err)
					return
				}
				data, err := io.ReadAll(r)
				r.Close()
				if err != nil || strings.TrimSpace(string(data)) != id {
					t.Errorf("mixed figures for %s: %s", id, data)
				}
			}
		})
	}
	wg.Wait()
	if _, err := os.Stat(filepath.Join(root, "data/runs/service/latex_figures")); !os.IsNotExist(err) {
		t.Fatal("figures written to shared run directory")
	}
}

// G9: one discovery per version, no poisoned cache, and snapping relative to min.
func TestExplorerSchemaGate(t *testing.T) {
	root := t.TempDir()
	em := webui.NewExplorerManager(root, nil)
	const param = `{"key":"gain","type":"float","min":0.1,"max":1,"step":0.2,"default":0.3}`
	const algo = `{"id":"eim","name":"EIM","params":[` + param + `]}`
	envelope := func(a string) []byte { return []byte(`{"algorithms":[` + a + `]}`) }
	for _, bad := range []string{
		algo + "," + algo, strings.Replace(algo, param, param+","+param, 1),
		strings.Replace(algo, `"step":0.2`, `"step":0`, 1),
		strings.Replace(algo, `"min":0.1`, `"min":2`, 1),
		strings.Replace(algo, `"max":1`, `"max":1e500`, 1),
		strings.Replace(algo, `"default":0.3`, `"default":null`, 1),
		strings.Replace(algo, `"default":0.3`, `"default":2`, 1),
		strings.Replace(algo, "float", "select", 1), strings.Replace(algo, "eim", "bad id", 1),
	} {
		calls := 0
		em.SetRunner(func(context.Context, []string) ([]byte, error) {
			calls++
			if calls == 1 {
				return envelope(bad), nil
			}
			return envelope(algo), nil
		})
		if _, err := em.GetSchemas(t.Context(), false); err == nil {
			t.Fatalf("accepted %s", bad)
		}
		if _, err := em.GetSchemas(t.Context(), false); err != nil || calls != 2 {
			t.Fatalf("bad cache: %v", err)
		}
	}
	var calls atomic.Int32
	em.SetRunner(func(context.Context, []string) ([]byte, error) {
		calls.Add(1)
		time.Sleep(10 * time.Millisecond)
		return envelope(algo), nil
	})
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			schemas, err := em.GetSchemas(t.Context(), false)
			if err != nil {
				t.Error(err)
				return
			}
			schemas[0].Params[0].Min = 100
		})
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("cold discovery ran %d times", calls.Load())
	}
	path := filepath.Join(root, "scripts", "services")
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "eim.py"), []byte("# updated"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := em.GetSchemas(t.Context(), false); err != nil || calls.Load() != 2 {
		t.Fatal("schema version did not invalidate cache", err)
	}
	cfg := webui.ExplorerSavedConfig{Name: "test", AlgorithmID: "eim", Params: map[string]float64{"gain": 0.4}}
	saved, err := em.SaveConfig(cfg)
	if err != nil || saved.Version != 1 || saved.Params["gain"] != 0.5 {
		t.Fatalf("quantization/version: %+v %v", saved, err)
	}
	for _, params := range []map[string]float64{{"bad": 0.3}, {"gain": math.NaN()}, {"gain": 1.1}} {
		cfg.Params = params
		if _, err := em.SaveConfig(cfg); err == nil {
			t.Fatalf("accepted %v", params)
		}
	}
	saved.Version = 2
	if _, err := em.SaveConfig(*saved); err == nil {
		t.Fatal("accepted unknown configuration version")
	}
	em.SetRunner(func(context.Context, []string) ([]byte, error) {
		return envelope(strings.Replace(algo, "gain", "other", 1)), nil
	})
	if _, err := em.ListConfigs(""); err == nil {
		t.Fatal("loaded stale configuration for changed schema")
	}
}

func TestExplorerSelectionAndTraceContract(t *testing.T) {
	root, wb, req := simulationFixture(t, "exit 0")
	h := wb.Handler()
	const trace = `{"algorithm":{"id":"eim","name":"EIM"},"meta":{"backend":"synthetic_lindistflow","ramp_limit_kw_per_step":2,"ramp_violation_steps":[],"feeder":"synthetic","homes":2,"ders":1,"steps":1,"step_seconds":300,"solve_sec":0.1,"mean_attainment_pct":null,"worst_attainment_pct":null,"worst_step":null,"voltage_violation_steps":0,"voltage_warn_steps":0,"thermal_violation_steps":0,"clamp_steps":0},"series":{"timestamps":["00:00"],"base_kw":[1],"algo_kw":[2],"target_kw":[2],"v_min_pu":[null],"v_med_pu":[null],"v_max_pu":[null],"obj_pct":[null]},"violations":{"voltage":[0],"thermal":[0],"clamp":[0]},"der_snapshots":[[]]}`
	output := trace
	var args string
	wb.Explorer.SetRunner(func(_ context.Context, a []string) ([]byte, error) {
		if a[0] == "--list-schema" {
			return []byte(`{"algorithms":[{"id":"eim","name":"EIM","params":[{"key":"gain","type":"float","min":0.1,"max":1,"step":0.2,"default":0.3}]}]}`), nil
		}
		args = strings.Join(a, " ")
		return []byte(output), nil
	})
	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/ui/api/explorer/run", strings.NewReader(body)))
		return rec
	}
	for _, body := range []string{
		`{"algorithm":"eim","feeder_dss":"model/absent.dss"}`,
		`{"algorithm":"eim","feeder_dss":"synthetic","fleet_config":"data/topologies/missing.json"}`,
		`{"algorithm":"missing","feeder_dss":"synthetic"}`,
		`{"algorithm":"eim","feeder_dss":"synthetic","params":{"gain":null}}`,
		`{"algorithm":"eim","feeder_dss":"synthetic","steps":1009}`,
		`{"algorithm":"eim","feeder_dss":"synthetic","step_seconds":0}`,
	} {
		rec := post(body)
		if (rec.Code != 400 && rec.Code != 422) || !strings.Contains(rec.Body.String(), "error") || args != "" {
			t.Fatalf("selection %s: %d %s args %s", body, rec.Code, rec.Body, args)
		}
	}
	doc, _, err := wb.Configs.LoadTopology(req.TopologyPath)
	if err != nil {
		t.Fatal(err)
	}
	profile := webui.DefaultDHWProfileSpec()
	profile.Enabled = false
	doc.Houses = map[string]webui.HouseSpec{"extra": {Bus: "611", DHWProfile: &profile}}
	if _, err := wb.Configs.SaveTopology(req.TopologyPath, doc); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"algorithm":"eim","feeder_dss":"synthetic","fleet_config":%q,"steps":1,"params":{"gain":0.44}}`, req.TopologyPath)
	rec := post(body)
	if rec.Code != 200 || !strings.Contains(args, "--synthetic --fleet-config "+filepath.Join(root, req.TopologyPath)) ||
		!strings.Contains(args, `"gain":0.5`) || !strings.Contains(rec.Body.String(), `"dhw_participation_pct":50`) || !strings.Contains(rec.Body.String(), `"mean_attainment_pct":null`) {
		t.Fatalf("run %d %s args %s", rec.Code, rec.Body, args)
	}
	for _, output = range []string{"null", "{}", strings.Replace(trace, `"eim"`, `"reserve"`, 1), strings.Replace(trace, "[null]", "[]", 1), strings.Replace(trace, "[2]", "[1e400]", 1), strings.Replace(trace, "[[]]", "[null]", 1), strings.Replace(trace, `"ramp_violation_steps":[]`, `"ramp_violation_steps":[1]`, 1)} {
		if rec := post(body); rec.Code != 502 {
			t.Fatalf("malformed result: %d %s", rec.Code, rec.Body)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "data/explorer"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "data/explorer/configs.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/ui/api/explorer/schema", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "config_error") || !strings.Contains(rec.Body.String(), "eim") {
		t.Fatalf("schema unavailable: %s", rec.Body)
	}
}

func TestScenarioPresetExecutionContract(t *testing.T) {
	root, wb, fixture := simulationFixture(t, `case "$*" in *egot_sim.py*) printf "%s" "$*" > launch.args;; esac`)
	h := wb.Handler()
	post := func(path string, f url.Values) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("POST", "/ui/api/"+path, strings.NewReader(f.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Accept", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	fields := url.Values{"id": {"roundtrip"}, "label": {"My test"}, "scenario": {"eim"}, "feeder_dss": {fixture.FeederDSS},
		"topology_path": {fixture.TopologyPath}, "step_seconds": {"900"}, "mup_post_rate": {"3600"}, "steps": {"48"}, "workers": {"8"},
		"power_kw": {"12.34567"}, "mock_dss": {"true"}, "reset_db": {"false"}}
	for key, values := range map[string][]string{
		"power_kw": {"NaN", "-Inf", "+Inf", "nope"}, "step_seconds": {"0", "600", "65536", "xx"}, "mup_post_rate": {"0", "901", "4294967296"},
		"workers": {"-1", "513", "no"}, "steps": {"2001", "1.5"}, "feeder_dss": {"model/missing.dss"}, "topology_path": {"data/topologies/missing.json"},
	} {
		old := fields.Get(key)
		for _, value := range values {
			fields.Set(key, value)
			for _, path := range []string{"scenarios/save", "runs/start"} {
				if rec := post(path, fields); rec.Code != 400 {
					t.Fatalf("%s accepted %s=%s: %d %s", path, key, value, rec.Code, rec.Body)
				}
			}
		}
		fields.Set(key, old)
	}
	if rec := post("scenarios/save", fields); rec.Code/100 != 3 {
		t.Fatalf("save failed: %d %s", rec.Code, rec.Body)
	}
	list := wb.Configs.ListScenarioPresets()
	if len(list) != 1 {
		t.Fatalf("presets: %+v", list)
	}
	p := list[0]
	if p.PowerKW == nil || *p.PowerKW != 12.34567 || !p.MockDSS || p.ResetDB || p.MUPPostRate != 3600 || p.Workers != 8 || p.StepSeconds != 900 || p.Steps != 48 || p.TopologyPath != fixture.TopologyPath || p.FeederDSS != fixture.FeederDSS {
		t.Fatalf("saved preset: %+v", p)
	}
	page := httptest.NewRecorder()
	h.ServeHTTP(page, httptest.NewRequest("GET", "/ui/scenarios", nil))
	if page.Code != 200 || !strings.Contains(page.Body.String(), "data-preset=") || !strings.Contains(page.Body.String(), "12.34567") || strings.Contains(page.Body.String(), "12 readings/POST") {
		t.Fatal("missing saved preset or stale batch label")
	}
	meta, err := wb.Runs.StartRun(webui.RunRequest{Label: p.Label, Scenario: p.Scenario, FeederDSS: p.FeederDSS, TopologyPath: p.TopologyPath, StepSeconds: p.StepSeconds, MUPPostRate: p.MUPPostRate, Steps: p.Steps, Workers: p.Workers, PowerKW: p.PowerKW, MockDSS: p.MockDSS, ResetDB: p.ResetDB})
	if err != nil {
		t.Fatal(err)
	}
	if meta.PowerKW == nil || *meta.PowerKW != 12.34567 {
		t.Fatal("power override missing from run")
	}
	for deadline := time.Now().Add(5 * time.Second); wb.Runs.IsRunning() && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	b, err := os.ReadFile(filepath.Join(root, "launch.args"))
	if err != nil {
		t.Fatal(err)
	}
	for _, arg := range []string{"--power-kw 12.34567", "--mock-dss", "--steps 48", "--step-seconds 900", "--mup-post-rate 3600", "--workers 8"} {
		if !strings.Contains(string(b), arg) {
			t.Fatalf("no %q in %s", arg, b)
		}
	}
}

func routeRequest(t *testing.T, wb *webui.Workbench, path string, form url.Values, status int) *httptest.ResponseRecorder {
	t.Helper()
	method := "GET"
	if form != nil {
		method = "POST"
	}
	req := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if strings.Contains(path, "/smartds/") {
		req.Header.Set("HX-Request", "true")
	}
	if strings.Contains(path, "/api/runs/") {
		req.Header.Set("Accept", "application/json")
	}
	rec := httptest.NewRecorder()
	wb.Handler().ServeHTTP(rec, req)
	loc := rec.Header().Get("Location")
	if rec.Code != status || strings.Contains(loc, "err=") {
		t.Fatalf("%s %s: %d %s %.400s", method, path, rec.Code, loc, rec.Body.String())
	}
	return rec
}

func TestWorkbenchMutationAndLifecycleRoutes(t *testing.T) {
	_, wb, req := simulationFixture(t, "exec sleep 30")
	for _, p := range []string{"/", "/ui", "/ui/"} {
		if got := routeRequest(t, wb, p, nil, 302).Header().Get("Location"); got != "/ui/feeders" {
			t.Fatal(got)
		}
	}
	edit := func(op string, form url.Values) {
		form.Set("topology", req.TopologyPath)
		routeRequest(t, wb, "/ui/api/ders/"+op, form, 303)
	}
	edit("houses/upsert", url.Values{"house_id": {"h"}, "house_bus": {"671"}, "bus": {"671"}, "dhw_enabled_present": {"1"}})
	edit("upsert", url.Values{"der_id": {"extra"}, "operation": {"create"}, "rated_kw": {"7"}, "bus": {"671"}, "house_id": {"h"}})
	edit("regen-certs", url.Values{"count": {"2"}})
	doc, _, err := wb.Configs.LoadTopology(req.TopologyPath)
	if err != nil || doc.DERs["extra"].LFDI == "" || doc.DERs["extra"].LFDI == doc.DERs["d"].LFDI || doc.Houses["h"].Bus != "671" {
		t.Fatalf("missing house or unique certificate: %v %+v", err, doc)
	}
	edit("delete", url.Values{"der_id": {"extra"}})
	edit("houses/delete", url.Values{"house_id": {"h"}})
	doc, _, err = wb.Configs.LoadTopology(req.TopologyPath)
	if err != nil || len(doc.DERs) != 1 || len(doc.Houses) != 0 {
		t.Fatalf("failed deletes %v %+v", err, doc)
	}
	wb.Traffic.Record(webui.TrafficEntry{Path: "/dcap", Status: 200})
	routeRequest(t, wb, "/ui/api/traffic/clear", url.Values{}, 303)
	if entries, _ := wb.Traffic.Query(webui.TrafficFilter{}); len(entries) != 0 {
		t.Fatal("traffic retained")
	}
	started := routeRequest(t, wb, "/ui/api/runs/start", url.Values{"scenario": {"baseline"}, "feeder_dss": {req.FeederDSS}, "topology_path": {req.TopologyPath}, "workers": {"1"}, "step_seconds": {"300"}, "steps": {"1"}, "mup_post_rate": {"300"}}, 202)
	var run webui.RunMeta
	if err := json.Unmarshal(started.Body.Bytes(), &run); err != nil || run.RunID == "" {
		t.Fatal(started.Body)
	}
	routeRequest(t, wb, "/ui/api/system/reset", url.Values{}, 409)
	stopped := routeRequest(t, wb, "/ui/api/runs/stop", url.Values{"run_id": {run.RunID}}, 200)
	if !strings.Contains(stopped.Body.String(), "terminated") {
		t.Fatal(stopped.Body)
	}
}

func TestSmartDSRoutesAndIntegrity(t *testing.T) {
	const prefix = "SMART-DS/v1.0/2018/AUS/P1R/scenarios/base_timeseries/opendss/"
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Query().Get("prefix")
		switch {
		case r.URL.Path == "/"+webui.SmartDSUserGuideKey:
			fmt.Fprint(w, "Test guide")
		case p == prefix:
			fmt.Fprint(w, "<ListBucketResult/>")
		case p != "":
			size := 3
			if strings.HasSuffix(p, "oversize/") {
				size = 256<<20 + 1
			}
			fmt.Fprintf(w, "<ListBucketResult><Contents><Key>%sMaster.dss</Key><Size>%d</Size></Contents></ListBucketResult>", p, size)
		case strings.Contains(r.URL.Path, "/hold"):
			started <- struct{}{}
			select {
			case <-release:
				fmt.Fprint(w, "new")
			case <-r.Context().Done():
			}
		case strings.Contains(r.URL.Path, "/cancel/"):
			started <- struct{}{}
			<-r.Context().Done()
		case strings.Contains(r.URL.Path, "/large-header/"):
			w.Header().Set("Content-Length", "268435457")
			w.WriteHeader(200)
		case strings.Contains(r.URL.Path, "/checksum/"):
			w.Header().Set("X-Amz-Checksum-Sha256", "invalid")
			fmt.Fprint(w, "bad")
		case strings.Contains(r.URL.Path, "/short/"):
			w.(http.Flusher).Flush()
			fmt.Fprint(w, "ab")
		default:
			t.Errorf("unexpected object GET %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer s3.Close()
	root := t.TempDir()
	wb, err := webui.New(webui.Options{RepoRoot: root, SmartDSBaseURL: s3.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer wb.SmartDS.Close()
	browse := routeRequest(t, wb, "/ui/partials/smartds/browse?prefix="+prefix+"hold/", nil, 200)
	if !strings.Contains(browse.Body.String(), "Master.dss") {
		t.Fatal(browse.Body)
	}
	guide := routeRequest(t, wb, "/ui/partials/smartds/guide", nil, 200)
	if !strings.Contains(guide.Body.String(), "Test guide") {
		t.Fatal(guide.Body)
	}
	post := func(name string, code int) *httptest.ResponseRecorder {
		return routeRequest(t, wb, "/ui/api/smartds/download", url.Values{"prefix": {prefix + name + "/"}}, code)
	}
	waitStart := func() {
		t.Helper()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatalf("no transfer: %+v", wb.SmartDS.GetJobs())
		}
	}
	waitJob := func(name, status string) webui.DownloadJob {
		t.Helper()
		until := time.Now().Add(3 * time.Second)
		for time.Now().Before(until) {
			for _, j := range wb.SmartDS.GetJobs() {
				if j.Prefix == prefix+name+"/" && j.Status != "running" {
					if j.Status != status {
						t.Fatalf("unexpected job %+v", j)
					}
					return j
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("job timeout %+v", wb.SmartDS.GetJobs())
		return webui.DownloadJob{}
	}
	post("hold", 200)
	waitStart()
	if rec := post("hold/", 409); !strings.Contains(rec.Body.String(), "request-error") {
		t.Fatal(rec.Body)
	}
	if !strings.Contains(routeRequest(t, wb, "/ui/partials/smartds/jobs", nil, 200).Body.String(), "hx-trigger") {
		t.Fatal("no polling")
	}
	for i := 1; i <= 3; i++ {
		post(fmt.Sprintf("hold%d", i), 200)
		waitStart()
	}
	post("busy", 429)
	close(release)
	for _, name := range []string{"hold", "hold1", "hold2", "hold3"} {
		waitJob(name, "completed")
	}
	for name, reason := range map[string]string{"oversize": "limit", "short": "size", "checksum": "SHA-256", "large-header": "Content-Length"} {
		rel, err := webui.MapSmartDSPrefixToLocalRel(prefix + name + "/")
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(root, "feeders", rel)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		old := filepath.Join(dir, "Master.dss")
		if err := os.WriteFile(old, []byte("old"), 0644); err != nil {
			t.Fatal(err)
		}
		post(name, 200)
		j := waitJob(name, "failed")
		if !strings.Contains(j.Error, reason) {
			t.Fatalf("%s: %s", name, j.Error)
		}
		b, err := os.ReadFile(old)
		files, _ := os.ReadDir(dir)
		if err != nil || string(b) != "old" || len(files) != 1 {
			t.Fatalf("partial publish %s %v %v", b, files, err)
		}
	}
	if strings.Contains(routeRequest(t, wb, "/ui/partials/smartds/jobs", nil, 200).Body.String(), "hx-trigger") {
		t.Fatal("polling after terminal jobs")
	}
	post("cancel", 200)
	waitStart()
	if err := wb.NewHTTPServer().Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitJob("cancel", "failed")
	if _, err := wb.SmartDS.StartDownload(prefix + "late/"); !errors.Is(err, context.Canceled) {
		t.Fatalf("start after shutdown: %v", err)
	}
}

func TestLateralDiameter(t *testing.T) {
	// Compare with the original all-pairs definition on small fixtures.
	points := webui.LateralPoints{}
	for n := 0; n < 90; n++ {
		var want float64
		for _, p := range points {
			for _, q := range points {
				want = max(want, math.Hypot(p[0]-q[0], p[1]-q[1]))
			}
		}
		if got := points.Diameter(); got != want {
			t.Fatalf("n=%d diameter %g want %g", n, got, want)
		}
		y := 0
		if n > 10 {
			y = (n * 7) % 23
		}
		points[fmt.Sprint(n)] = [2]float64{float64(n * n % 29), float64(y)}
	}
}
