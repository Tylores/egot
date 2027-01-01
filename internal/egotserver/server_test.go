package egotserver_test

import (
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
	"encoding/xml"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tylores/egot/internal/egotserver"
	"github.com/Tylores/egot/internal/operator"
	"github.com/Tylores/egot/internal/registry"
	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/internal/webui"
	"github.com/Tylores/egot/sep"
)

type testPKI struct {
	sslDir     string
	caPool     *x509.CertPool
	serverCert tls.Certificate
	clientCert tls.Certificate
	clientX509 *x509.Certificate
	clientPEM  []byte
}

func generateTestPKI(t *testing.T) testPKI {
	t.Helper()
	sslDir := t.TempDir()

	// 1. Generate CA
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "EGoT Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	if err := os.WriteFile(filepath.Join(sslDir, "ca.crt"), caPEM, 0o600); err != nil {
		t.Fatalf("write ca.crt: %v", err)
	}

	// 2. Generate Server cert for 127.0.0.1 / localhost
	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate server key: %v", err)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "localhost"},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create server cert: %v", err)
	}
	srvKeyBytes, _ := x509.MarshalECPrivateKey(srvKey)
	srvCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvDER})
	srvKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: srvKeyBytes})
	if err := os.WriteFile(filepath.Join(sslDir, "server.crt"), srvCertPEM, 0o600); err != nil {
		t.Fatalf("write server.crt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sslDir, "server.key"), srvKeyPEM, 0o600); err != nil {
		t.Fatalf("write server.key: %v", err)
	}
	serverTLSCert, err := tls.X509KeyPair(srvCertPEM, srvKeyPEM)
	if err != nil {
		t.Fatalf("load server keypair: %v", err)
	}

	// 3. Generate DER Client cert
	cliKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate client key: %v", err)
	}
	cliTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: "client-0001"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	cliDER, err := x509.CreateCertificate(rand.Reader, cliTmpl, caCert, &cliKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create client cert: %v", err)
	}
	cliX509, err := x509.ParseCertificate(cliDER)
	if err != nil {
		t.Fatalf("parse client cert: %v", err)
	}
	cliKeyBytes, _ := x509.MarshalECPrivateKey(cliKey)
	cliCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cliDER})
	cliKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: cliKeyBytes})
	if err := os.WriteFile(filepath.Join(sslDir, "client-0001.crt"), cliCertPEM, 0o600); err != nil {
		t.Fatalf("write client-0001.crt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sslDir, "client-0001.key"), cliKeyPEM, 0o600); err != nil {
		t.Fatalf("write client-0001.key: %v", err)
	}
	clientTLSCert, err := tls.X509KeyPair(cliCertPEM, cliKeyPEM)
	if err != nil {
		t.Fatalf("load client keypair: %v", err)
	}

	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)

	return testPKI{
		sslDir:     sslDir,
		caPool:     pool,
		serverCert: serverTLSCert,
		clientCert: clientTLSCert,
		clientX509: cliX509,
		clientPEM:  cliCertPEM,
	}
}

func TestExcludedRoutesAndNoHeaderCertSpoofing(t *testing.T) {
	pki := generateTestPKI(t)
	dbPath := filepath.Join(t.TempDir(), "egot.db")

	repo := store.New(dbPath)
	if err := repo.Load(); err != nil {
		t.Fatalf("repo.Load: %v", err)
	}
	defer repo.Close()

	reg := registry.NewWithDB(repo.DB())
	if err := reg.Load(); err != nil {
		t.Fatalf("reg.Load: %v", err)
	}
	if err := reg.PopulateFromCertDir(pki.sslDir); err != nil {
		t.Fatalf("PopulateFromCertDir: %v", err)
	}

	mux, _, err := egotserver.NewMux(repo, reg)
	if err != nil {
		t.Fatal(err)
	}

	// Excluded services (File, BRS, SDevice) must NOT be registered on egot-server.
	for _, excluded := range []string{"/file", "/brs", "/sdev"} {
		req := httptest.NewRequest(http.MethodGet, excluded, nil)
		req.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{pki.clientX509}}}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404 (excluded from egot-server)", excluded, w.Code)
		}
	}

	// X-SSL-Client-Cert header forwarding must NOT authenticate a request without r.TLS.PeerCertificates.
	reqSpoof := httptest.NewRequest(http.MethodGet, "/dcap", nil)
	reqSpoof.RemoteAddr = "127.0.0.1:54321"
	reqSpoof.Header.Set("X-SSL-Client-Cert", string(pki.clientPEM))
	wSpoof := httptest.NewRecorder()
	mux.ServeHTTP(wSpoof, reqSpoof)
	if wSpoof.Code != http.StatusUnauthorized {
		t.Errorf("GET /dcap with X-SSL-Client-Cert only status = %d, want 401", wSpoof.Code)
	}
}

func TestEndToEndMTLSClosedLoopSmoke(t *testing.T) {
	pki := generateTestPKI(t)
	dbPath := filepath.Join(t.TempDir(), "egot.db")

	startServer := func() (baseURL, adminURL string, shutdown func()) {
		repo := store.New(dbPath)
		if err := repo.Load(); err != nil {
			t.Fatalf("repo.Load: %v", err)
		}
		reg := registry.NewWithDB(repo.DB())
		if err := reg.Load(); err != nil {
			t.Fatalf("reg.Load: %v", err)
		}
		if err := reg.PopulateFromCertDir(pki.sslDir); err != nil {
			t.Fatalf("PopulateFromCertDir: %v", err)
		}

		mux, opSvc, err := egotserver.NewMux(repo, reg)
		if err != nil {
			t.Fatal(err)
		}
		if err := opSvc.SeedDefaultTariff(); err != nil {
			t.Fatalf("SeedDefaultTariff: %v", err)
		}

		httpSrv, err := egotserver.NewHTTPServer("127.0.0.1:0", pki.sslDir, mux)
		if err != nil {
			t.Fatalf("NewHTTPServer: %v", err)
		}
		httpSrv.TLSConfig.Certificates = []tls.Certificate{pki.serverCert}

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen: %v", err)
		}
		go func() {
			if err := httpSrv.ServeTLS(ln, "", ""); err != http.ErrServerClosed {
				t.Errorf("ServeTLS: %v", err)
			}
		}()

		admin := httptest.NewServer(egotserver.NewAdminHandler(opSvc, nil, nil))
		return "https://" + ln.Addr().String(), admin.URL, func() {
			admin.Close()
			_ = httpSrv.Close()
			_ = repo.Close()
		}
	}

	baseURL, adminURL, stop1 := startServer()

	noCert := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pki.caPool}}, Timeout: 5 * time.Second}
	if resp, err := noCert.Get(baseURL + "/operator/clock"); err == nil {
		resp.Body.Close()
		t.Fatal("mTLS listener accepted a connection without a client certificate")
	}
	// Standard TLS 1.2+ mTLS HTTP client (no CCM-8 requirement).
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				MinVersion:   tls.VersionTLS12,
				RootCAs:      pki.caPool,
				Certificates: []tls.Certificate{pki.clientCert},
			},
		},
		Timeout: 10 * time.Second,
	}

	lfdi := sep.ComputeLFDI(pki.clientX509.Raw)
	sfdiVal, err := sep.ToSFDI(lfdi)
	if err != nil {
		t.Fatalf("sep.ToSFDI: %v", err)
	}
	sfdiID := fmt.Sprintf("%d", sfdiVal)

	// ── Phase 1: Registration (DCAP -> Time -> EndDevice -> Registration PIN) ──
	resp, err := client.Get(baseURL + "/dcap")
	if err != nil {
		t.Fatalf("GET /dcap: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /dcap status = %d, want 200", resp.StatusCode)
	}
	var dcap sep.DeviceCapability
	if err := xml.NewDecoder(resp.Body).Decode(&dcap); err != nil {
		t.Fatalf("decode /dcap: %v", err)
	}
	resp.Body.Close()
	if dcap.EndDeviceListLink == nil || dcap.EndDeviceListLink.HrefAttr != "/edev" {
		t.Fatalf("unexpected /dcap EndDeviceListLink: %+v", dcap.EndDeviceListLink)
	}
	if dcap.FunctionSetAssignmentsBase == nil || dcap.CustomerAccountListLink == nil || dcap.CustomerAccountListLink.HrefAttr != "/bill" {
		t.Fatalf("missing /bill link in /dcap")
	}

	resp, err = client.Get(baseURL + "/tm")
	if err != nil {
		t.Fatalf("GET /tm: %v", err)
	}
	var sTime sep.Time
	if err := xml.NewDecoder(resp.Body).Decode(&sTime); err != nil {
		t.Fatalf("decode /tm: %v", err)
	}
	resp.Body.Close()
	if sTime.Quality != 7 {
		t.Fatalf("Time.Quality = %d, want 7", sTime.Quality)
	}

	edevPayload, _ := xml.Marshal(&sep.EndDevice{
		ExternalDevice: &sep.ExternalDevice{
			AbstractDevice: &sep.AbstractDevice{
				LFDI: sep.HexBinary160(lfdi),
				SFDI: &sfdiVal,
			},
		},
	})
	resp, err = client.Post(baseURL+"/edev", sep.ContentType, bytes.NewReader(edevPayload))
	if err != nil {
		t.Fatalf("POST /edev: %v", err)
	}
	edevLoc := resp.Header.Get("Location")
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || edevLoc != "/edev/"+sfdiID {
		t.Fatalf("POST /edev status=%d loc=%q, want 201 /edev/%s", resp.StatusCode, edevLoc, sfdiID)
	}

	resp, err = client.Get(baseURL + edevLoc + "/rg")
	if err != nil {
		t.Fatalf("GET %s/rg: %v", edevLoc, err)
	}
	var rg sep.Registration
	if err := xml.NewDecoder(resp.Body).Decode(&rg); err != nil {
		t.Fatalf("decode /rg: %v", err)
	}
	resp.Body.Close()
	if rg.PIN == nil || *rg.PIN != 111115 {
		t.Fatalf("unexpected registration PIN: %+v", rg.PIN)
	}

	// ── Phase 2: Scheduling (POST /frq -> POST /operator/schedule -> GET /frp & /derp/1/actderc) ──
	now := time.Now().Truncate(time.Minute)
	startUnix := sep.TimeType(now.Unix())
	frqMRID := sep.NormalizeMRID("frq-smoke-001")
	frqPayload, _ := xml.Marshal(&sep.FlowReservationRequest{
		IdentifiedObject: &sep.IdentifiedObject{
			MRID: &sep.MRIDType{HexBinary128: &frqMRID},
		},
		DurationRequested: 3600,                           // 1-hour Day-Ahead / Energy Scheduling reservation
		PowerRequested:    &sep.ActivePower{Value: 10000}, // 10 kW injection
		IntervalRequested: &sep.DateTimeInterval{
			Start:    &startUnix,
			Duration: 3600,
		},
	})
	resp, err = client.Post(baseURL+"/frq", sep.ContentType, bytes.NewReader(frqPayload))
	if err != nil {
		t.Fatalf("POST /frq: %v", err)
	}
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("POST /frq status=%d body=%s, want 201", resp.StatusCode, string(body))
	}
	resp.Body.Close()

	schedReqBytes, _ := json.Marshal(operator.ScheduleRequest{
		StartTime: now,
		Duration:  time.Hour,
		PowerKW:   10.0,
	})
	resp, err = http.Post(adminURL+"/operator/schedule", "application/json", bytes.NewReader(schedReqBytes))
	if err != nil {
		t.Fatalf("POST /operator/schedule: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("POST /operator/schedule status=%d body=%s", resp.StatusCode, string(body))
	}
	var schedResp operator.ScheduleResponse
	if err := json.NewDecoder(resp.Body).Decode(&schedResp); err != nil {
		t.Fatalf("decode /operator/schedule: %v", err)
	}
	resp.Body.Close()
	if schedResp.ScheduledCount != 1 {
		t.Fatalf("ScheduledCount = %d, want 1 (warning=%q)", schedResp.ScheduledCount, schedResp.Warning)
	}

	// Read back FlowReservationResponse over mTLS
	resp, err = client.Get(baseURL + "/frp")
	if err != nil {
		t.Fatalf("GET /frp: %v", err)
	}
	var frpList sep.FlowReservationResponseList
	if err := xml.NewDecoder(resp.Body).Decode(&frpList); err != nil {
		t.Fatalf("decode /frp: %v", err)
	}
	resp.Body.Close()
	if len(frpList.FlowReservationResponse) != 1 || frpList.FlowReservationResponse[0].PowerAvailable.Value != 10000 {
		t.Fatalf("unexpected /frp response list: %+v", frpList.FlowReservationResponse)
	}

	// Read back Active DERControl over mTLS
	resp, err = client.Get(baseURL + "/derp/1/actderc")
	if err != nil {
		t.Fatalf("GET /derp/1/actderc: %v", err)
	}
	var dercList sep.DERControlList
	if err := xml.NewDecoder(resp.Body).Decode(&dercList); err != nil {
		t.Fatalf("decode /derp/1/actderc: %v", err)
	}
	resp.Body.Close()
	if len(dercList.DERControl) != 1 || dercList.DERControl[0].DERControlBase.OpModTargetW.Value != 10000 {
		t.Fatalf("unexpected /derp/1/actderc list: %+v", dercList.DERControl)
	}

	// ── Phase 3 & 4: Operation & Verify (POST /rsps/1/rsp + POST /mup + POST /mup/{id}/mr) ──
	rspPayload, _ := xml.Marshal(&sep.Response{
		EndDeviceLFDI: sep.HexBinary160(lfdi),
		Status:        3, // Completed
		Subject:       &sep.MRIDType{HexBinary128: &frqMRID},
	})
	resp, err = client.Post(baseURL+"/rsps/1/rsp", sep.ContentType, bytes.NewReader(rspPayload))
	if err != nil {
		t.Fatalf("POST /rsps/1/rsp: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /rsps/1/rsp status=%d, want 201", resp.StatusCode)
	}

	mupMRID := sep.NormalizeMRID("mup-smoke-1")
	mupPayload, _ := xml.Marshal(&sep.MirrorUsagePoint{
		UsagePointBase: &sep.UsagePointBase{
			IdentifiedObject: &sep.IdentifiedObject{
				MRID:        &sep.MRIDType{HexBinary128: &mupMRID},
				Description: "Smoke Test DER Meter",
			},
		},
		DeviceLFDI: sep.HexBinary160(lfdi),
	})
	resp, err = client.Post(baseURL+"/mup", sep.ContentType, bytes.NewReader(mupPayload))
	if err != nil {
		t.Fatalf("POST /mup: %v", err)
	}
	mupLoc := resp.Header.Get("Location")
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || mupLoc != "/mup/"+mupMRID {
		t.Fatalf("POST /mup status=%d loc=%q", resp.StatusCode, mupLoc)
	}

	// Report actual delivery: 10,000 W for 3600 s => 10.0 kWh (100% accuracy)
	mmrPayload, _ := xml.Marshal(&sep.MirrorMeterReading{
		Reading: &sep.Reading{
			ReadingBase: &sep.ReadingBase{
				Value: 10000,
				TimePeriod: &sep.DateTimeInterval{
					Start:    &startUnix,
					Duration: 3600,
				},
			},
		},
	})
	resp, err = client.Post(baseURL+mupLoc+"/mr", sep.ContentType, bytes.NewReader(mmrPayload))
	if err != nil {
		t.Fatalf("POST %s/mr: %v", mupLoc, err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST %s/mr status=%d, want 201", mupLoc, resp.StatusCode)
	}

	// ── Phase 5: Settlement (POST /operator/settlement -> GET /tp, /bill, /ppy) ──
	resp, err = http.Post(adminURL+"/operator/settlement", "application/json", bytes.NewReader([]byte(`{}`)))
	if err != nil {
		t.Fatalf("POST /operator/settlement: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("POST /operator/settlement status=%d body=%s", resp.StatusCode, string(body))
	}
	var settleResp operator.SettlementResponse
	if err := json.NewDecoder(resp.Body).Decode(&settleResp); err != nil {
		t.Fatalf("decode /operator/settlement: %v", err)
	}
	resp.Body.Close()
	if len(settleResp.Records) != 1 {
		t.Fatalf("expected 1 settled record, got %d", len(settleResp.Records))
	}
	rec := settleResp.Records[0]
	// 10 kWh * 1.0 accuracy * $0.15/kWh = $1.50 = 1500 milli-USD
	if rec.CreditMilliUSD != 1500 {
		t.Fatalf("CreditMilliUSD = %d, want 1500 (report=%+v)", rec.CreditMilliUSD, rec.PerformanceReport)
	}

	// Shut down server & close DB, then restart against the same SQLite DB to verify persistence!
	stop1()
	baseURL2, _, stop2 := startServer()
	defer stop2()

	// Verify TariffProfile over HTTPS mTLS
	resp, err = client.Get(baseURL2 + "/tp/1/rc/1/tti/1/cti")
	if err != nil {
		t.Fatalf("GET /tp/1/rc/1/tti/1/cti: %v", err)
	}
	var ctiList sep.ConsumptionTariffIntervalList
	if err := xml.NewDecoder(resp.Body).Decode(&ctiList); err != nil {
		t.Fatalf("decode CTI list: %v", err)
	}
	resp.Body.Close()
	if len(ctiList.ConsumptionTariffInterval) == 0 || ctiList.ConsumptionTariffInterval[0].Price != 150 {
		t.Fatalf("unexpected CTI rate: %+v", ctiList.ConsumptionTariffInterval)
	}

	// Verify Bill CustomerAccount + active BillingPeriod credit + HistoricalReading over HTTPS mTLS
	resp, err = client.Get(baseURL2 + "/bill")
	if err != nil {
		t.Fatalf("GET /bill: %v", err)
	}
	var acctList sep.CustomerAccountList
	if err := xml.NewDecoder(resp.Body).Decode(&acctList); err != nil {
		t.Fatalf("decode /bill: %v", err)
	}
	resp.Body.Close()
	if len(acctList.CustomerAccount) != 1 {
		t.Fatalf("expected 1 CustomerAccount after restart, got %d", len(acctList.CustomerAccount))
	}

	resp, err = client.Get(baseURL2 + rec.ActiveBillingHref)
	if err != nil {
		t.Fatalf("GET %s: %v", rec.ActiveBillingHref, err)
	}
	var bpList sep.BillingPeriodList
	if err := xml.NewDecoder(resp.Body).Decode(&bpList); err != nil {
		t.Fatalf("decode actbp: %v", err)
	}
	resp.Body.Close()
	if len(bpList.BillingPeriod) != 1 || bpList.BillingPeriod[0].BillToDate != 1500 {
		t.Fatalf("unexpected settled BillingPeriod: %+v", bpList.BillingPeriod)
	}

	resp, err = client.Get(baseURL2 + "/bill/" + sfdiID + "/ca/1/ver")
	if err != nil {
		t.Fatalf("GET /bill/%s/ca/1/ver: %v", sfdiID, err)
	}
	var hrList sep.HistoricalReadingList
	if err := xml.NewDecoder(resp.Body).Decode(&hrList); err != nil {
		t.Fatalf("decode /ver: %v", err)
	}
	resp.Body.Close()
	if len(hrList.HistoricalReading) != 1 || !strings.Contains(hrList.HistoricalReading[0].Description, "credit_milli_usd=1500") {
		t.Fatalf("unexpected HistoricalReading settlement record: %+v", hrList.HistoricalReading)
	}

	// Verify PPY AccountBalance credit update over HTTPS mTLS
	resp, err = client.Get(baseURL2 + rec.AccountBalanceHref)
	if err != nil {
		t.Fatalf("GET %s: %v", rec.AccountBalanceHref, err)
	}
	var ab sep.AccountBalance
	if err := xml.NewDecoder(resp.Body).Decode(&ab); err != nil {
		t.Fatalf("decode /ppy/ab: %v", err)
	}
	resp.Body.Close()
	if ab.AvailableCredit == nil || ab.AvailableCredit.Value != 1500 {
		t.Fatalf("unexpected PPY AccountBalance credit: %+v", ab.AvailableCredit)
	}

	// Verify MUP reading persisted across restart too
	resp, err = client.Get(baseURL2 + mupLoc + "/mr")
	if err != nil {
		t.Fatalf("GET %s/mr after restart: %v", mupLoc, err)
	}
	var mrList sep.MirrorMeterReadingList
	if err := xml.NewDecoder(resp.Body).Decode(&mrList); err != nil {
		t.Fatalf("decode /mup/mr after restart: %v", err)
	}
	resp.Body.Close()
	if len(mrList.MirrorMeterReading) != 1 || mrList.MirrorMeterReading[0].Reading.Value != 10000 {
		t.Fatalf("MUP reading did not persist across restart: %+v", mrList.MirrorMeterReading)
	}
}

func TestSimClockAndOperatorDREndpoints(t *testing.T) {
	pki := generateTestPKI(t)
	dbPath := filepath.Join(t.TempDir(), "egot_clock_dr.db")

	repo := store.New(dbPath)
	if err := repo.Load(); err != nil {
		t.Fatalf("repo.Load: %v", err)
	}
	defer repo.Close()

	reg := registry.NewWithDB(repo.DB())
	if err := reg.Load(); err != nil {
		t.Fatalf("reg.Load: %v", err)
	}
	if err := reg.PopulateFromCertDir(pki.sslDir); err != nil {
		t.Fatalf("PopulateFromCertDir: %v", err)
	}

	mux, opSvc, err := egotserver.NewMux(repo, reg)
	if err != nil {
		t.Fatal(err)
	}
	if err := opSvc.SeedDefaultTariff(); err != nil {
		t.Fatalf("SeedDefaultTariff: %v", err)
	}

	tlsState := &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{pki.clientX509}}}
	lfdi := sep.ComputeLFDI(pki.clientX509.Raw)
	sfdiVal, _ := sep.ToSFDI(lfdi)
	sfdiID := fmt.Sprintf("%d", sfdiVal)

	admin := egotserver.NewAdminHandler(opSvc, nil, nil)
	serveAdmin := func(w http.ResponseWriter, req *http.Request) {
		req.RemoteAddr = "127.0.0.1:12345"
		admin.ServeHTTP(w, req)
	}
	// 1. Default /operator/clock is wall-clock (simulated=false).
	w := httptest.NewRecorder()
	serveAdmin(w, httptest.NewRequest(http.MethodGet, "/operator/clock", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /operator/clock status = %d", w.Code)
	}
	var clk operator.ClockResponse
	if err := json.NewDecoder(w.Body).Decode(&clk); err != nil {
		t.Fatalf("decode clock: %v", err)
	}
	if clk.Simulated {
		t.Fatalf("expected wall-clock default (simulated=false), got true")
	}

	// 2. Pin simulated clock to 1700000000 and advance by 300s, verify /tm reflects 1700000300.
	w = httptest.NewRecorder()
	serveAdmin(w, httptest.NewRequest(http.MethodPost, "/operator/clock", strings.NewReader(`{"epoch_seconds":1700000000,"advance_seconds":300}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("POST /operator/clock status = %d", w.Code)
	}

	reqTm := httptest.NewRequest(http.MethodGet, "/tm", nil)
	reqTm.TLS = tlsState
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, reqTm)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /tm status = %d", w.Code)
	}
	var tm sep.Time
	if err := xml.NewDecoder(w.Body).Decode(&tm); err != nil {
		t.Fatalf("decode /tm: %v", err)
	}
	if int64(tm.CurrentTime) != 1700000300 {
		t.Fatalf("/tm CurrentTime = %d, want 1700000300", tm.CurrentTime)
	}

	// 3. Reset clock back to wall clock.
	w = httptest.NewRecorder()
	serveAdmin(w, httptest.NewRequest(http.MethodPost, "/operator/clock", strings.NewReader(`{"reset":true}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("POST /operator/clock reset status = %d", w.Code)
	}
	_ = json.NewDecoder(w.Body).Decode(&clk)
	if clk.Simulated {
		t.Fatalf("expected simulated=false after reset")
	}

	// 4. Register LoadShedAvailability via POST /edev/{id}/lsl, trigger POST /operator/dr with topology,
	//    and read back EndDeviceControl on GET /dr/1/actedc.
	lsaBody, _ := xml.Marshal(&sep.LoadShedAvailability{
		SheddablePower:       &sep.ActivePower{Value: 8000}, // 8 kW
		AvailabilityDuration: 3600,
	})
	reqLSA := httptest.NewRequest(http.MethodPost, "/edev/"+sfdiID+"/lsl", bytes.NewReader(lsaBody))
	reqLSA.TLS = tlsState
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, reqLSA)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST /edev/%s/lsl status = %d, want 201", sfdiID, w.Code)
	}

	drReqBytes, _ := json.Marshal(operator.DRRequest{
		DurationSeconds: 900,
		PowerKW:         6.0,
		Topology: &operator.FeederTopology{
			Capacities: []operator.NodeCapacity{{NodeID: "671", CapacityKW: 50.0}},
			Mappings:   []operator.DeviceMapping{{DeviceLFDI: lfdi, NodeID: "671"}},
		},
	})
	w = httptest.NewRecorder()
	serveAdmin(w, httptest.NewRequest(http.MethodPost, "/operator/dr", bytes.NewReader(drReqBytes)))
	if w.Code != http.StatusOK {
		t.Fatalf("POST /operator/dr status = %d body=%s", w.Code, w.Body.String())
	}
	var drResp operator.DRResponse
	if err := json.NewDecoder(w.Body).Decode(&drResp); err != nil {
		t.Fatalf("decode /operator/dr: %v", err)
	}
	if drResp.ScheduledCount != 1 {
		t.Fatalf("DR ScheduledCount = %d, want 1 (warning=%q)", drResp.ScheduledCount, drResp.Warning)
	}

	reqActEDC := httptest.NewRequest(http.MethodGet, "/dr/1/actedc", nil)
	reqActEDC.TLS = tlsState
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, reqActEDC)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /dr/1/actedc status = %d", w.Code)
	}
	var edcList sep.EndDeviceControlList
	if err := xml.NewDecoder(w.Body).Decode(&edcList); err != nil {
		t.Fatalf("decode /dr/1/actedc: %v", err)
	}
	if len(edcList.EndDeviceControl) != 1 {
		t.Fatalf("expected 1 active EndDeviceControl, got %d", len(edcList.EndDeviceControl))
	}

	// 5. Verify seeded Volt-Var DERCurve (CurveType=11) on GET /derp/1/dc and nested GET /edev/{id}/der.
	reqDC := httptest.NewRequest(http.MethodGet, "/derp/1/dc", nil)
	reqDC.TLS = tlsState
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, reqDC)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /derp/1/dc status = %d", w.Code)
	}
	var dcList sep.DERCurveList
	if err := xml.NewDecoder(w.Body).Decode(&dcList); err != nil {
		t.Fatalf("decode /derp/1/dc: %v", err)
	}
	if len(dcList.DERCurve) == 0 || dcList.DERCurve[0].CurveType == nil || *dcList.DERCurve[0].CurveType != 11 {
		t.Fatalf("expected seeded Volt-Var CurveType=11, got %+v", dcList.DERCurve)
	}

	reqDER := httptest.NewRequest(http.MethodGet, "/edev/"+sfdiID+"/der", nil)
	reqDER.TLS = tlsState
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, reqDER)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /edev/%s/der status = %d, want 200", sfdiID, w.Code)
	}
}

func TestSEPAccessBoundaries(t *testing.T) {
	repo := store.New(":memory:")
	if err := repo.Load(); err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	reg := registry.NewWithDB(repo.DB(), repo.ReadDB())
	if err := reg.Load(); err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	register := func(name string) (*tls.ConnectionState, string, string) {
		cert := &x509.Certificate{Raw: []byte(name)}
		lfdi := sep.ComputeLFDI(cert.Raw)
		sfdi, err := sep.ToSFDI(lfdi)
		if err != nil {
			t.Fatal(err)
		}
		id := fmt.Sprint(sfdi)
		if err := reg.RegisterLFDI(lfdi, id, name); err != nil {
			t.Fatal(err)
		}
		return &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{cert}}}, lfdi, id
	}
	alice, _, own := register("alice")
	bob, lfdi, other := register("bob")
	mux, op, err := egotserver.NewMux(repo, reg)
	if err != nil {
		t.Fatal(err)
	}
	admin := egotserver.NewAdminHandler(op, nil, nil)
	const local = "127.0.0.1:5000"
	check := func(h http.Handler, state *tls.ConnectionState, peer, method, path, body string, want int) {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.TLS = state
		r.RemoteAddr = peer
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("%s %s from %s: got %d, want %d", method, path, peer, w.Code, want)
		}
	}
	check(mux, &tls.ConnectionState{PeerCertificates: alice.VerifiedChains[0]}, local, "GET", "/dcap", "", 401)
	check(mux, &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{Raw: []byte("unregistered")}}}}, local, "GET", "/dcap", "", 403)
	for _, path := range []string{"/operator/clock", "/operator/dr", "/operator/schedule", "/operator/settlement"} {
		check(mux, nil, local, "POST", path, "{}", 401)
		check(mux, alice, local, "POST", path, "{}", 404)
		check(admin, nil, "192.0.2.10:1234", "POST", path, "{}", 403)
	}
	check(admin, nil, local, "GET", "/operator/clock", "", 200)
	check(admin, nil, local, "GET", "/dcap", "", 404)
	crossSite := httptest.NewRequest("POST", "/operator/clock", strings.NewReader("{}"))
	crossSite.RemoteAddr = local
	crossSite.Header.Set("Sec-Fetch-Site", "cross-site")
	blocked := httptest.NewRecorder()
	admin.ServeHTTP(blocked, crossSite)
	if blocked.Code != http.StatusForbidden {
		t.Errorf("cross-site operator request status = %d", blocked.Code)
	}
	check(mux, bob, local, "POST", "/edev", "<EndDevice/>", 201)
	check(mux, bob, local, "GET", "/edev/"+other, "", 200)
	for _, path := range []string{"/edev/" + other, "/edev/" + other + "/rg", "/edev/" + other + "/der", "/edev/" + other + "/frq", "/edev/" + other + "/frp", "/bill/" + other, "/bill/" + other + "/ca/1/ver", "/ppy/" + other, "/ppy/" + other + "/ab", "/edev/0" + own} {
		for _, method := range []string{"GET", "PUT", "HEAD", "POST", "DELETE"} {
			check(mux, alice, local, method, path, "", 403)
		}
	}
	check(mux, alice, local, "PUT", "/ppy/"+own+"/ab", "", 403)
	check(mux, alice, local, "POST", "/tp", "", 403)
	check(mux, alice, local, "POST", "/tp/1/rc/1/tti/1/cti", "", 403)
	spoof := "<MirrorUsagePoint><deviceLFDI>" + lfdi + "</deviceLFDI></MirrorUsagePoint>"
	check(mux, alice, local, "POST", "/mup", spoof, 403)
	check(mux, alice, local, "PUT", "/mup/1", spoof, 403)
	check(mux, alice, local, "POST", "/mup/1/mr", spoof, 403)
	check(mux, alice, local, "GET", "/mup/1", "", 404)
	check(mux, alice, local, "POST", "/rsps/1/rsp", "<Response><endDeviceLFDI>"+lfdi+"</endDeviceLFDI></Response>", 403)
	oversized := strings.Repeat(" ", (4<<20)+1)
	check(mux, alice, local, "POST", "/edev", oversized, 413)
	check(admin, nil, local, "POST", "/operator/settlement", oversized, 413)
	r := httptest.NewRequest("POST", "/operator/clock", strings.NewReader("{}"+oversized))
	r.RemoteAddr = local
	r.ContentLength = -1
	w := httptest.NewRecorder()
	admin.ServeHTTP(w, r)
	if w.Code != 413 {
		t.Errorf("chunked request status = %d, want 413", w.Code)
	}
}

func TestShutdownWithOpenSSE(t *testing.T) {
	wb, err := webui.New(webui.Options{RepoRoot: t.TempDir(), UIAddr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	srv := wb.NewHTTPServer()
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	client := &http.Client{Timeout: 5 * time.Second}
	var streams []io.ReadCloser
	for _, path := range []string{"/ui/api/runs/stream", "/ui/api/traffic/stream"} {
		resp, err := client.Get("http://" + ln.Addr().String() + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
			t.Fatalf("opening %s: %s", path, resp.Status)
		}
		streams = append(streams, resp.Body)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != http.ErrServerClosed {
		t.Fatal(err)
	}
	for _, stream := range streams {
		if _, err := io.Copy(io.Discard, stream); err != nil {
			t.Errorf("SSE stream failed to close cleanly: %v", err)
		}
	}
}

func TestCSIPResourceLifecycle(t *testing.T) {
	repo := store.New(":memory:")
	if err := repo.Load(); err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	reg := registry.NewWithDB(repo.DB(), repo.ReadDB())
	if err := reg.Load(); err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	cert := &x509.Certificate{Raw: []byte("csip fixture")}
	lfdi := sep.ComputeLFDI(cert.Raw)
	sfdi, err := sep.ToSFDI(lfdi)
	if err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprint(sfdi)
	if err := reg.RegisterLFDI(lfdi, id, "csip"); err != nil {
		t.Fatal(err)
	}
	mux, _, err := egotserver.NewMux(repo, reg)
	if err != nil {
		t.Fatal(err)
	}
	send := func(method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{cert}}}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s got %d, want %d: %s", method, path, w.Code, status, w.Body)
		}
		if status >= 400 && (w.Header().Get("Content-Type") != sep.ContentType || !strings.Contains(w.Body.String(), "<reasonCode>")) {
			t.Errorf("%s %s missing SEP error: %s", method, path, w.Body)
		}
		if (status == 204 || method == "HEAD") && w.Body.Len() != 0 {
			t.Errorf("%s %s unexpected payload %s", method, path, w.Body)
		}
		return w
	}
	edev := "/edev/" + id
	for _, path := range []string{"/ntfy", "/rsps", "/rsps/1/rsp", "/edev", edev + "/rg", edev + "/lsl"} {
		for _, body := range []string{"", "<bad", "<Wrong/>"} {
			send("POST", path, body, 400)
		}
	}
	send("POST", edev+"/rg", "<Registration/>", 400)
	send("POST", edev+"/rg", "<Registration><pIN>111111</pIN></Registration>", 403)
	send("POST", "/edev", "<EndDevice/>", 201)
	if got := send("PUT", edev, "", 405).Header().Get("Allow"); got != "GET, HEAD" {
		t.Fatalf("Allow = %q", got)
	}
	send("UNKNOWN", "/tm", "", 501)
	send("GET", edev+"/dstat", "", 501)
	send("POST", edev+"/lsl", `<LoadShedAvailability><sheddablePower><multiplier>2</multiplier><value>50</value></sheddablePower></LoadShedAvailability>`, 201)
	w := send("GET", edev+"/lsl?l=0", "", 200)
	if !strings.Contains(w.Body.String(), `all="1" results="0"`) {
		t.Fatal(w.Body)
	}
	send("GET", edev+"/lsl?l=-1", "", 400)
	const request = `<FlowReservationRequest><mRID>ABCD</mRID><durationRequested>300</durationRequested><intervalRequested><duration>300</duration><start>10</start></intervalRequested><powerRequested><multiplier>3</multiplier><value>5</value></powerRequested></FlowReservationRequest>`
	tooLarge := strings.Replace(request, ">5<", ">6<", 1)
	send("POST", "/frq", tooLarge, 400)
	send("POST", "/frq", request, 201)
	send("PUT", "/frq/ABCD", tooLarge, 400)
	send("PUT", "/frq/ABCD", request, 204)
	send("POST", "/frq", strings.Replace(request, "ABCD", "ABC", 1), 400)
	send("POST", "/mup", "<MirrorUsagePoint><roleFlags>GG</roleFlags></MirrorUsagePoint>", 400)
	const curve = `<DERCurve><mRID>ABCD</mRID><creationTime>0</creationTime><CurveData><xvalue>0</xvalue><yvalue>1</yvalue></CurveData><curveType>0</curveType><yRefType>0</yRefType></DERCurve>`
	for _, bad := range []string{strings.Replace(curve, "<curveType>0", "<curveType>15", 1), strings.Replace(curve, "<CurveData>", strings.Repeat("<CurveData/>", 10)+"<CurveData>", 1), strings.Replace(curve, "<creationTime>0</creationTime>", "", 1), strings.Replace(curve, "<yRefType>0</yRefType>", "", 1)} {
		send("POST", "/derp/1/dc", bad, 400)
	}
	send("POST", "/derp/1/dc", curve, 201)
	send("POST", "/derp/1/derc", `<DERControl><mRID>ABCD</mRID><DERControlBase><opModConnect>false</opModConnect></DERControlBase></DERControl>`, 201)
	send("HEAD", "/derp/1/dc/ABCD", "", 200)
	send("DELETE", "/derp/1/dc/ABCD", "", 204)
	send("GET", "/derp/1/dc/ABCD", "", 404)
	send("GET", "/frq/ABCD", "", 200)
	if !strings.Contains(send("GET", "/derp/1/derc/ABCD", "", 200).Body.String(), "<opModConnect>false</opModConnect>") {
		t.Fatal("disconnect lost")
	}
	// Sparse controls must not panic while populating the embedded event.
	prev := ""
	for i := 0; i < 2; i++ {
		loc := send("POST", "/dr/1/edc", "<EndDeviceControl/>", 201).Header().Get("Location")
		if loc == prev || !strings.HasPrefix(loc, "/dr/1/edc/") {
			t.Fatal(loc)
		}
		send("GET", loc, "", 200)
		prev = loc
	}
}
