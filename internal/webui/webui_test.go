package webui_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

	// 2. Mock OEDI S3 server verifying ListObjectsV2 XML parsing, User_Guide cache, and feeder download.
	feederPrefix := "SMART-DS/v1.0/2018/AUS/P1R/scenarios/base_timeseries/opendss/p1rhs0_1247/"
	parentPrefix := "SMART-DS/v1.0/2018/AUS/P1R/scenarios/base_timeseries/opendss/"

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
  <Contents><Key>`+feederPrefix+`Master.dss</Key><Size>42</Size></Contents>
  <Contents><Key>`+feederPrefix+`Lines.dss</Key><Size>64</Size></Contents>
</ListBucketResult>`)
			case pref == feederPrefix && delim == "":
				_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult>
  <Name>oedi-data-lake</Name>
  <Prefix>`+feederPrefix+`</Prefix>
  <IsTruncated>false</IsTruncated>
  <Contents><Key>`+feederPrefix+`Master.dss</Key><Size>42</Size></Contents>
  <Contents><Key>`+feederPrefix+`Lines.dss</Key><Size>64</Size></Contents>
  <Contents><Key>`+feederPrefix+`analysis/plot.png</Key><Size>9999</Size></Contents>
</ListBucketResult>`)
			case pref == parentPrefix && delim == "/":
				_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult>
  <Name>oedi-data-lake</Name>
  <Prefix>`+parentPrefix+`</Prefix>
  <IsTruncated>false</IsTruncated>
  <Contents><Key>`+parentPrefix+`Buscoords.dss</Key><Size>31</Size></Contents>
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
			_, _ = fmt.Fprint(w, "Clear\nNew Circuit.test_smartds\nRedirect Lines.dss\n")
		case "/" + feederPrefix + "Lines.dss":
			_, _ = fmt.Fprint(w, "New Line.L1 Bus1=A Bus2=B\n")
		case "/" + parentPrefix + "Buscoords.dss":
			_, _ = fmt.Fprint(w, "A 10.0 20.0\nB 15.0 25.0\n")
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
	if !browse.HasMasterDSS || len(browse.Folders) != 1 || len(browse.Files) != 2 {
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
	// Verify Master.dss, Lines.dss, and parent Buscoords.dss downloaded, while analysis/plot.png was skipped.
	destBase := filepath.Join(feedersDir, "AUS", "P1R", "p1rhs0_1247")
	for _, fname := range []string{"Master.dss", "Lines.dss", "Buscoords.dss"} {
		if _, err := os.Stat(filepath.Join(destBase, fname)); err != nil {
			t.Errorf("expected downloaded file %s: %v", fname, err)
		}
	}
	if _, err := os.Stat(filepath.Join(destBase, "analysis", "plot.png")); !os.IsNotExist(err) {
		t.Errorf("expected analysis/plot.png to be skipped")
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
	if err := opSvc.ResetOperationalState(sslDir); err != nil {
		t.Fatalf("ResetOperationalState: %v", err)
	}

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

func TestCompareRunsDeltaMathAndCSV(t *testing.T) {
	baseRun := &webui.RunDetail{
		Meta: webui.RunMeta{RunID: "run-base", Label: "Baseline", Scenario: "baseline", Status: "completed"},
		Summary: &webui.RunSummary{
			Scenario:    "baseline",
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
				{DERID: "der_0001", ScheduledKWh: 1.25, VerifiedKWh: 1.25, VerifiedKVarh: 0.32, ComplianceRatio: 1.0, BillCreditUSD: 0.375, PPYCreditUSD: 0.375},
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
	if rep.ExcursionStepsA != 2 || rep.ExcursionStepsB != 0 {
		t.Errorf("ExcursionSteps A->B = %d->%d, want 2->0", rep.ExcursionStepsA, rep.ExcursionStepsB)
	}
	if math.Abs(rep.DeltaMinPU-(0.9560-0.9435)) > 1e-4 {
		t.Errorf("DeltaMinPU = %f, want +0.0125", rep.DeltaMinPU)
	}
	if rep.MeanLossReductionPct <= 20.0 {
		t.Errorf("MeanLossReductionPct = %f, expected > 20%%", rep.MeanLossReductionPct)
	}
	if rep.SettledCreditUSDB != 0.375 || rep.ComplianceRatioB != 1.0 {
		t.Errorf("unexpected settlement/compliance: credit=%f comp=%f", rep.SettledCreditUSDB, rep.ComplianceRatioB)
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

	// Stage minimal isolated workspace so test never mutates the git working tree.
	copyFileForTest(t, filepath.Join(realRoot, "model", "IEEE13Nodeckt.dss"), filepath.Join(ws, "model", "IEEE13Nodeckt.dss"))
	copyFileForTest(t, filepath.Join(realRoot, "scripts", "export_feeder_graph.py"), filepath.Join(ws, "scripts", "export_feeder_graph.py"))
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

	// Seed two completed runs (baseline + volt-var) so /ui/runs/{runID} and /ui/compare exercise full chart/table templates.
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
				{DERID: "der_0001", LFDI: lfdi, SFDI: sfdi, Bus: "671", DERType: "pv", KV: 0.24, ComplianceRatio: 1.0, BillCreditUSD: credit, PPYCreditUSD: credit},
			},
			StepRecords: []webui.StepRecord{
				{Step: 0, ISOTime: "2026-12-25T12:00:00Z", BusMinPU: 0.995, BusAvgPU: 1.001, BusMaxPU: 1.005, LossesKW: 9.2, CumulativeBillCreditUSD: credit / 2, CumulativePPYCreditUSD: credit / 2},
				{Step: 1, ISOTime: "2026-12-25T12:05:00Z", BusMinPU: 0.996, BusAvgPU: 1.002, BusMaxPU: 1.006, LossesKW: 9.1, CumulativeBillCreditUSD: credit, CumulativePPYCreditUSD: credit},
			},
		}
		sb, _ := json.Marshal(sum)
		_ = os.WriteFile(filepath.Join(rdir, scenario+"_summary.json"), sb, 0o644)
		_ = os.WriteFile(filepath.Join(rdir, scenario+"_steps.csv"), []byte("step,losses_kw\n0,9.2\n1,9.1\n"), 0o644)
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
		{"/ui/runs/20261225-120500-volt-var-bb22", "Per-DER Verification"},
		{"/ui/compare", "Baseline vs. Grid Service Comparison"},
		{"/ui/partials/traffic", "ESI Lifecycle Phase Telemetry Breakdown"},
		{"/ui/static/vendor/htmx.min.js", "htmx"},
		{"/ui/static/workbench.css", "--bg-rail"},
		{"/ui/static/feeder_canvas.js", "EGoTFeederCanvas"},
		{"/ui/static/charts.js", "EGoTCharts"},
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
}
