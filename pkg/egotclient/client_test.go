package egotclient_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/xml"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tylores/egot/internal/egotserver"
	"github.com/Tylores/egot/internal/registry"
	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/pkg/egotclient"
	"github.com/Tylores/egot/sep"
)

func TestMUPBatcherHourlyBufferingAndStagger(t *testing.T) {
	// 1. Verify deterministic stagger spreads 1,200 DERs evenly across 12 buckets (3600s / 300s).
	buckets := make([]int, 12)
	for i := 0; i < 1200; i++ {
		derID := fmt.Sprintf("der_%05d", i)
		b := egotclient.NewMUPBatcher(derID, 300, 3600)
		if b.StepsPerPostRate() != 12 {
			t.Fatalf("StepsPerPostRate = %d, want 12", b.StepsPerPostRate())
		}
		off := b.StaggerOffset()
		if off < 0 || off >= 12 {
			t.Fatalf("StaggerOffset = %d out of [0,12)", off)
		}
		buckets[off]++
		// Determinism check: identical derID yields identical stagger.
		if b2 := egotclient.NewMUPBatcher(derID, 300, 3600); b2.StaggerOffset() != off {
			t.Fatalf("stagger not deterministic for %s: %d vs %d", derID, off, b2.StaggerOffset())
		}
	}
	for idx, cnt := range buckets {
		if cnt < 50 || cnt > 150 {
			t.Fatalf("stagger bucket %d poorly balanced: got %d (expected ~100)", idx, cnt)
		}
	}

	// 2. Verify hourly batching produces 12-reading <MirrorReadingSet> with exact timePeriods.
	b := egotclient.NewMUPBatcher("der_hourly_test", 300, 3600)
	baseEpoch := int64(1700000000)
	for i := 0; i < 12; i++ {
		b.Add(egotclient.TelemetrySample{
			Timestamp:   baseEpoch + int64(i*300),
			DurationSec: 300,
			PowerW:      2400.0,
			ReactiveVar: -300.0,
			EnergyWh:    200.0,
			VoltagePu:   1.012,
		})
	}

	list, sampleCount := b.BuildMirrorMeterReadingList("der_hourly_test")
	if sampleCount != 12 {
		t.Fatalf("sampleCount = %d, want 12", sampleCount)
	}
	if list == nil || len(list.MirrorMeterReading) < 3 {
		t.Fatalf("expected Wh, W, var (and V) channels in MirrorMeterReadingList, got %+v", list)
	}

	// Marshal to XML and confirm root namespace + MirrorReadingSet structure.
	xmlBytes, err := sep.MarshalXML(list)
	if err != nil {
		t.Fatalf("sep.MarshalXML: %v", err)
	}
	var roundTrip sep.MirrorMeterReadingList
	if err := xml.Unmarshal(xmlBytes, &roundTrip); err != nil {
		t.Fatalf("xml.Unmarshal: %v", err)
	}

	foundWh := false
	for _, mmr := range roundTrip.MirrorMeterReading {
		if mmr.ReadingType != nil && mmr.ReadingType.Uom != nil && uint8(*mmr.ReadingType.Uom) == 72 {
			foundWh = true
			if len(mmr.MirrorReadingSet) != 1 {
				t.Fatalf("expected 1 MirrorReadingSet for Wh, got %d", len(mmr.MirrorReadingSet))
			}
			rs := mmr.MirrorReadingSet[0]
			if len(rs.Reading) != 12 {
				t.Fatalf("expected 12 readings in Wh MirrorReadingSet, got %d", len(rs.Reading))
			}
			if rs.TimePeriod == nil || rs.TimePeriod.Duration != 3600 {
				t.Fatalf("expected MirrorReadingSet duration 3600, got %+v", rs.TimePeriod)
			}
			for i, r := range rs.Reading {
				wantStart := sep.TimeType(baseEpoch + int64(i*300))
				if r.TimePeriod == nil || r.TimePeriod.Start == nil || *r.TimePeriod.Start != wantStart || r.TimePeriod.Duration != 300 {
					t.Fatalf("reading[%d] bad timePeriod: %+v", i, r.TimePeriod)
				}
				if r.Value != 200 {
					t.Fatalf("reading[%d] value = %d, want 200", i, r.Value)
				}
			}
		}
	}
	if !foundWh {
		t.Fatalf("Wh (Uom=72) channel not found in MirrorMeterReadingList")
	}

	// 3. Verify pre-settlement forced flush triggers on partial buffer.
	b.ClearPrefix(sampleCount)
	if b.ShouldFlush(0, true) {
		t.Fatal("ShouldFlush should be false when buffer is empty")
	}
	b.Add(egotclient.TelemetrySample{Timestamp: baseEpoch, DurationSec: 300, PowerW: 1000, EnergyWh: 83.33})
	if !b.ShouldFlush(0, true) {
		t.Fatal("ShouldFlush(forceFinal=true) should be true for partial buffer")
	}
}

func mintTestPKI(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey, tls.Certificate, *x509.CertPool) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "egot-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}

	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen server key: %v", err)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create server cert: %v", err)
	}
	srvCert := tls.Certificate{
		Certificate: [][]byte{srvDER, caDER},
		PrivateKey:  srvKey,
	}

	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	return caCert, caKey, srvCert, pool
}

func mintClientCert(t *testing.T, caCert *x509.Certificate, caKey *ecdsa.PrivateKey, serial int64, cn string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen client key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create client cert: %v", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse client cert: %v", err)
	}
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
		Leaf:        leaf,
	}
}

func TestClientFullLifecycleWithMockDriver(t *testing.T) {
	caCert, caKey, srvCert, pool := mintTestPKI(t)
	clientCert := mintClientCert(t, caCert, caKey, 100, "der-standalone-1")

	dbPath := filepath.Join(t.TempDir(), "egot_client.db")
	repo := store.New(dbPath)
	if err := repo.Load(); err != nil {
		t.Fatalf("repo.Load: %v", err)
	}
	defer repo.Close()

	reg := registry.NewWithDB(repo.DB())
	if err := reg.Load(); err != nil {
		t.Fatalf("reg.Load: %v", err)
	}
	lfdi := sep.ComputeLFDI(clientCert.Leaf.Raw)
	sfdi := sep.SFDIFromCert(clientCert.Leaf.Raw)
	if err := reg.RegisterLFDI(lfdi, sfdi, "der-standalone-1"); err != nil {
		t.Fatalf("RegisterLFDI: %v", err)
	}

	mux, opSvc, err := egotserver.NewMux(repo, reg)
	if err != nil {
		t.Fatal(err)
	}
	if err := opSvc.SeedDefaultTariff(); err != nil {
		t.Fatalf("SeedDefaultTariff: %v", err)
	}

	ts := httptest.NewUnstartedServer(mux)
	ts.EnableHTTP2 = true
	ts.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{srvCert},
		ClientAuth:   tls.VerifyClientCertIfGiven,
		ClientCAs:    pool,
		NextProtos:   []string{"h2", "http/1.1"},
	}
	ts.StartTLS()
	defer ts.Close()

	sharedTLS := egotclient.NewSharedTLSResourcesFromPool(pool, 64)
	cli, err := egotclient.NewClient(egotclient.ClientConfig{
		DERID:           "der-standalone-1",
		BaseURL:         ts.URL,
		Cert:            &clientCert,
		SharedTLS:       sharedTLS,
		StepSeconds:     300,
		PostRateSeconds: 3600,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer cli.CloseIdleConnections()

	ctx := context.Background()
	if _, err := cli.DiscoverDCAP(ctx); err != nil {
		t.Fatalf("DiscoverDCAP: %v", err)
	}
	if _, err := cli.GetTime(ctx); err != nil {
		t.Fatalf("GetTime: %v", err)
	}
	if _, err := cli.RegisterEndDevice(ctx, 3600); err != nil {
		t.Fatalf("RegisterEndDevice: %v", err)
	}
	if err := cli.PostLoadShedAvailability(ctx, 5.0, 3600); err != nil {
		t.Fatalf("PostLoadShedAvailability: %v", err)
	}
	if _, err := cli.RegisterMUP(ctx, "der-standalone-1", 3600); err != nil {
		t.Fatalf("RegisterMUP: %v", err)
	}
	if err := cli.PostFlowReservationRequest(ctx, 5000, 5000, 3600, 1700000000); err != nil {
		t.Fatalf("PostFlowReservationRequest: %v", err)
	}

	driver := egotclient.NewMockDriver(5.0, 300)
	for step := 0; step < 5; step++ {
		if err := cli.RunControlStep(ctx, driver, step, step == 4); err != nil {
			t.Fatalf("RunControlStep(%d): %v", step, err)
		}
	}

	if cli.Batcher().BufferedCount() != 0 {
		t.Fatalf("expected 0 buffered readings after final flush, got %d", cli.Batcher().BufferedCount())
	}

	count, err := repo.CountMUPReadings()
	if err != nil {
		t.Fatalf("CountMUPReadings: %v", err)
	}
	if count == 0 {
		t.Fatal("expected persisted MUP rows after forced flush")
	}
}

func newTestClient(t *testing.T, handler http.HandlerFunc) *egotclient.Client {
	t.Helper()
	ca, key, _, pool := mintTestPKI(t)
	cert := mintClientCert(t, ca, key, 101, "test-der")
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	cli, err := egotclient.NewClient(egotclient.ClientConfig{
		DERID: "test-der", BaseURL: ts.URL, Cert: &cert,
		SharedTLS: egotclient.NewSharedTLSResourcesFromPool(pool, 8),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cli.CloseIdleConnections)
	return cli
}

func TestClientSessionResumptionAndBurstReuse(t *testing.T) {
	ca, key, server, pool := mintTestPKI(t)
	type request struct {
		peer, addr string
		resumed    bool
	}
	observed := make(chan request, 1)
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Proto != "HTTP/1.1" {
			t.Errorf("unexpected protocol %s", r.Proto)
		}
		observed <- request{sep.ComputeLFDI(r.TLS.PeerCertificates[0].Raw), r.RemoteAddr, r.TLS.DidResume}
		fmt.Fprint(w, "<DeviceCapability/>")
	}))
	ts.EnableHTTP2 = true
	ts.TLS = &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{server},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool,
		NextProtos: []string{"h2", "http/1.1"},
	}
	ts.StartTLS()
	defer ts.Close()
	shared := egotclient.NewSharedTLSResourcesFromPool(pool, 8)
	for i := range 2 {
		// Even identical application IDs must not share tickets across leaves.
		cert := mintClientCert(t, ca, key, int64(101+i), "test-der")
		cli, err := egotclient.NewClient(egotclient.ClientConfig{
			DERID: "test-der", BaseURL: ts.URL, Cert: &cert, SharedTLS: shared,
		})
		if err != nil {
			t.Fatal(err)
		}
		var firstAddr string
		for j := range 3 {
			if j == 2 {
				cli.CloseIdleConnections()
			}
			if _, err := cli.DiscoverDCAP(t.Context()); err != nil {
				t.Fatal(err)
			}
			got := <-observed
			if got.peer != cli.LFDI || got.resumed != (j == 2) {
				t.Fatalf("leaf %d, request %d: %+v, want peer %s and resumption only on reconnect", i, j, got, cli.LFDI)
			}
			if j == 0 {
				firstAddr = got.addr
			} else if j == 1 && got.addr != firstAddr {
				t.Fatal("connection not reused within burst")
			}
		}
		cli.CloseIdleConnections()
	}
}

func TestFlushMUPConcurrent(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var posts atomic.Int32
	cli := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if posts.Add(1) == 1 {
			close(started)
			<-release
		}
		w.WriteHeader(http.StatusCreated)
	})
	cli.Batcher().Add(egotclient.TelemetrySample{Timestamp: 100})
	done := make(chan int, 2)
	flush := func() {
		n, err := cli.FlushMUP(t.Context())
		if err != nil {
			t.Errorf("FlushMUP: %v", err)
		}
		done <- n
	}
	go flush()
	<-started
	cli.Batcher().Add(egotclient.TelemetrySample{Timestamp: 400})
	go flush()
	close(release)
	a, b := <-done, <-done
	if a != 1 || b != 1 || posts.Load() != 2 || cli.Batcher().BufferedCount() != 0 {
		t.Fatalf("flush counts = %d, %d, posts = %d, queued = %d", a, b, posts.Load(), cli.Batcher().BufferedCount())
	}
}

func TestFlushMUPRetry(t *testing.T) {
	payloads := make(chan []byte, 3)
	var posts atomic.Int32
	cli := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		payloads <- body
		if posts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
	cli.Batcher().Add(egotclient.TelemetrySample{Timestamp: 100})
	if n, err := cli.FlushMUP(t.Context()); err == nil || n != 0 {
		t.Fatalf("failed POST: n=%d, err=%v", n, err)
	}
	cli.Batcher().Add(egotclient.TelemetrySample{Timestamp: 400})
	if n, err := cli.FlushMUP(t.Context()); err != nil || n != 2 || posts.Load() != 3 {
		t.Fatalf("retry: n=%d, posts=%d, err=%v", n, posts.Load(), err)
	}
	first, retry, next := <-payloads, <-payloads, <-payloads
	if !bytes.Equal(first, retry) || bytes.Equal(first, next) {
		t.Fatal("retry should repeat the original reading set exactly, then send new samples separately")
	}
}

func TestMUPBufferBound(t *testing.T) {
	b := egotclient.NewMUPBatcher("test", 1, ^uint32(0))
	for i := range 1024 {
		if err := b.Add(egotclient.TelemetrySample{Timestamp: int64(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if !b.ShouldFlush(0, false) || b.Add(egotclient.TelemetrySample{}) == nil || b.BufferedCount() != 1024 {
		t.Fatal("full buffer must request a flush and reject overflow")
	}
	b.ClearPrefix(1023)
	list, n := b.BuildMirrorMeterReadingList("test")
	if n != 1 || *list.MirrorMeterReading[0].MirrorReadingSet[0].TimePeriod.Start != 1023 {
		t.Fatal("ClearPrefix did not preserve the tail")
	}
}

func TestClientResponseBounds(t *testing.T) {
	var calls atomic.Int32
	cli := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			fmt.Fprint(w, "  \n")
		case 2:
			fmt.Fprint(w, "<DeviceCapability/>", strings.Repeat(" ", 8<<20))
		default:
			fmt.Fprint(w, "<DeviceCapability/>")
		}
	})
	for _, want := range []string{"empty", "exceeds"} {
		if _, err := cli.DiscoverDCAP(t.Context()); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("expected %q error, got %v", want, err)
		}
	}
	if _, err := cli.DiscoverDCAP(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestRunControlStepPollErrors(t *testing.T) {
	for _, path := range []string{"/dr/1/actedc", "/edev/1/frp"} {
		cli := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == path {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			fmt.Fprint(w, "<List/>")
		})
		err := cli.RunControlStep(t.Context(), egotclient.NewMockDriver(1, 300), 0, false)
		if err == nil || !strings.Contains(err.Error(), path) || cli.Batcher().BufferedCount() != 0 {
			t.Fatalf("failed poll %s: err=%v, buffered=%d", path, err, cli.Batcher().BufferedCount())
		}
	}
}

func TestExtractControlCommandSkipsInactiveEvents(t *testing.T) {
	start := sep.TimeType(100)
	event := &sep.Event{
		Interval:    &sep.DateTimeInterval{Start: &start, Duration: 300},
		EventStatus: &sep.EventStatus{CurrentStatus: 2},
	}
	random := &sep.RandomizableEvent{Event: event}
	power := &sep.ActivePower{Value: 5000}
	frps := &sep.FlowReservationResponseList{FlowReservationResponse: []*sep.FlowReservationResponse{
		{Event: event, PowerAvailable: power},
	}}
	dercs := &sep.DERControlList{DERControl: []*sep.DERControl{
		{RandomizableEvent: random, DERControlBase: &sep.DERControlBase{OpModTargetW: &sep.ActivePowerControlType{ActivePower: power}}},
	}}
	edcs := &sep.EndDeviceControlList{EndDeviceControl: []*sep.EndDeviceControl{{RandomizableEvent: random}}}
	for _, status := range []uint8{2, 3, 4} {
		event.EventStatus.CurrentStatus = status
		for _, epoch := range []int64{0, 100} {
			cmd := egotclient.ExtractControlCommandForEpoch(frps, dercs, edcs, nil, epoch)
			if cmd.HasPower || cmd.ShedActive || len(cmd.FlowResponses)+len(cmd.DERControls)+len(cmd.EndDeviceControls) != 0 {
				t.Fatalf("inactive status %d reached driver: %+v", status, cmd)
			}
		}
	}
}
