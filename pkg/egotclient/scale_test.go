package egotclient_test

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Tylores/egot/internal/egotserver"
	"github.com/Tylores/egot/internal/registry"
	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/pkg/egotclient"
	"github.com/Tylores/egot/sep"
)

var (
	scaleClientsFlag     = flag.Int("egot.scale-clients", 1000, "Number of distinct mTLS DER clients for TestScaleMTLSFleet (set 10000 for 10k benchmark)")
	scaleConcurrencyFlag = flag.Int("egot.scale-concurrency", 256, "Bounded HTTP/2 worker pool concurrency for TestScaleMTLSFleet")
	scaleStepsFlag       = flag.Int("egot.scale-steps", 12, "Number of 5-minute steps (12 = 1 simulated hour with staggered postRate=3600)")
)

func readPeakRSSMB() float64 {
	raw, err := os.ReadFile("/proc/self/status")
	if err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(line, "VmHWM:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					if kb, pErr := strconv.ParseFloat(fields[1], 64); pErr == nil {
						return kb / 1024.0
					}
				}
			}
		}
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return float64(ms.Sys) / (1024.0 * 1024.0)
}

// TestScaleMTLSFleet exercises 1,000+ (configurable up to 10,000 via
// -egot.scale-clients=10000 or EGOT_SCALE_CLIENTS=10000) distinct per-DER mTLS
// client certificates against an in-process egot-server backed by WAL SQLite +
// append-only batched mup_readings, verifying 0 HTTP errors and reporting peak
// RSS and per-step wall time.
func TestScaleMTLSFleet(t *testing.T) {
	numClients := *scaleClientsFlag
	if envN := strings.TrimSpace(os.Getenv("EGOT_SCALE_CLIENTS")); envN != "" {
		if parsed, err := strconv.Atoi(envN); err == nil && parsed > 0 {
			numClients = parsed
		}
	}
	if testing.Short() && numClients > 100 {
		numClients = 100
	}
	concurrency := *scaleConcurrencyFlag
	if concurrency > numClients {
		concurrency = numClients
	}
	numSteps := *scaleStepsFlag
	if numSteps <= 0 {
		numSteps = 12
	}

	// Determine whether RLIMIT_NOFILE can hold 2*numClients persistent sockets.
	// If the OS limit is lower (e.g. default 1024/4096), keep-alives are disabled
	// so only `concurrency` sockets are open at once while TLS 1.3 session cache
	// accelerates re-handshakes for all distinct client certificates.
	disableKeepAlives := false
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err == nil {
		if rl.Cur < uint64(numClients*2+1024) {
			disableKeepAlives = true
			t.Logf("RLIMIT_NOFILE=%d < %d; running %d distinct mTLS clients with bounded concurrency=%d + TLS 1.3 session resumption (set `ulimit -n 65536` for persistent sockets).",
				rl.Cur, numClients*2+1024, numClients, concurrency)
		}
	}

	tStart := time.Now()
	caCert, caKey, srvCert, pool := mintTestPKI(t)

	dbPath := filepath.Join(t.TempDir(), "scale.db")
	repo := store.New(dbPath)
	if err := repo.Load(); err != nil {
		t.Fatalf("repo.Load: %v", err)
	}
	defer repo.Close()

	reg := registry.NewWithDB(repo.DB())
	if err := reg.Load(); err != nil {
		t.Fatalf("reg.Load: %v", err)
	}

	// Mint N distinct ECDSA P-256 client certificates (1 distinct cert per DER)
	// and authorize them in SQLite in one transaction for fast test setup.
	certs := make([]tls.Certificate, numClients)
	tx, err := repo.DB().Begin()
	if err != nil {
		t.Fatalf("begin auth tx: %v", err)
	}
	stmt, err := tx.Prepare("INSERT OR REPLACE INTO authorized_devices (lfdi, sfdi, common_name) VALUES (?, ?, ?)")
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("prepare auth insert: %v", err)
	}
	for i := 0; i < numClients; i++ {
		cn := fmt.Sprintf("der_%05d", i+1)
		c := mintClientCert(t, caCert, caKey, int64(1000+i), cn)
		certs[i] = c
		lfdi := sep.ComputeLFDI(c.Leaf.Raw)
		sfdi := sep.SFDIFromCert(c.Leaf.Raw)
		if _, err := stmt.Exec(lfdi, sfdi, cn); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			t.Fatalf("insert auth device %d: %v", i, err)
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit auth tx: %v", err)
	}
	// Reload in-memory registry cache from the unified SQLite DB.
	if err := reg.Load(); err != nil {
		t.Fatalf("reg.Load after bulk insert: %v", err)
	}

	mux, opSvc := egotserver.NewMux(repo, reg)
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

	// Create 1 shared RootCA pool + TLS 1.3 LRU session cache across all N DER clients.
	sharedTLS := egotclient.NewSharedTLSResourcesFromPool(pool, numClients*2+1024)
	clients := make([]*egotclient.Client, numClients)
	var totalHTTPReqs atomic.Int64
	var totalHTTPErrors atomic.Int64

	for i := 0; i < numClients; i++ {
		cCopy := certs[i]
		cli, err := egotclient.NewClient(egotclient.ClientConfig{
			DERID:             fmt.Sprintf("der_%05d", i+1),
			BaseURL:           ts.URL,
			Cert:              &cCopy,
			SharedTLS:         sharedTLS,
			StepSeconds:       300,
			PostRateSeconds:   3600,
			DisableKeepAlives: disableKeepAlives,
			OnRequest: func(status int, _ float64) {
				totalHTTPReqs.Add(1)
				if status == 0 || status >= 400 {
					totalHTTPErrors.Add(1)
				}
			},
		})
		if err != nil {
			t.Fatalf("NewClient(%d): %v", i, err)
		}
		clients[i] = cli
	}
	defer func() {
		for _, cli := range clients {
			cli.CloseIdleConnections()
		}
	}()

	setupDur := time.Since(tStart)
	ctx := context.Background()

	runConcurrent := func(fn func(idx int, cli *egotclient.Client) error) {
		jobs := make(chan int, numClients)
		for i := 0; i < numClients; i++ {
			jobs <- i
		}
		close(jobs)

		var firstErrMu sync.Mutex
		var firstErr error
		var wg sync.WaitGroup
		for w := 0; w < concurrency; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for idx := range jobs {
					if err := fn(idx, clients[idx]); err != nil {
						firstErrMu.Lock()
						if firstErr == nil {
							firstErr = fmt.Errorf("client %d: %w", idx, err)
						}
						firstErrMu.Unlock()
					}
				}
			}()
		}
		wg.Wait()
		if firstErr != nil {
			t.Fatalf("concurrent fleet phase failed: %v", firstErr)
		}
	}

	// Phase 1: Register all N distinct mTLS clients.
	tReg := time.Now()
	runConcurrent(func(_ int, cli *egotclient.Client) error {
		if _, err := cli.DiscoverDCAP(ctx); err != nil {
			return err
		}
		if _, err := cli.RegisterEndDevice(ctx, 3600); err != nil {
			return err
		}
		if _, err := cli.RegisterMUP(ctx, cli.DERID, 3600); err != nil {
			return err
		}
		return nil
	})
	regDur := time.Since(tReg)

	// Phase 4: Run `numSteps` 5-minute intervals with hourly postRate=3600 staggered batching.
	tSteps := time.Now()
	baseEpoch := int64(1735128000)
	var stepFlushPosts atomic.Int64
	for step := 0; step < numSteps; step++ {
		stepEpoch := baseEpoch + int64(step*300)
		isLast := step == numSteps-1
		runConcurrent(func(idx int, cli *egotclient.Client) error {
			sample := egotclient.TelemetrySample{
				Timestamp:   stepEpoch,
				DurationSec: 300,
				PowerW:      2400.0 + float64(idx%100),
				ReactiveVar: -150.0,
				EnergyWh:    200.0,
				VoltagePu:   1.005,
			}
			flushed, _, err := cli.RecordTelemetryAndMaybeFlush(ctx, step, sample, isLast)
			if err != nil {
				return err
			}
			if flushed {
				stepFlushPosts.Add(1)
			}
			return nil
		})
	}
	stepsDur := time.Since(tSteps)

	// Confirm every client's local buffer drained cleanly before settlement.
	for i, cli := range clients {
		if rem := cli.Batcher().BufferedCount(); rem != 0 {
			t.Fatalf("client %d still has %d buffered readings after final flush", i, rem)
		}
	}

	if err := repo.FlushMUPReadings(); err != nil {
		t.Fatalf("FlushMUPReadings: %v", err)
	}
	persistedRows, err := repo.CountMUPReadings()
	if err != nil {
		t.Fatalf("CountMUPReadings: %v", err)
	}
	// Each sample emits 4 channels (Wh, W, var, V) -> numClients * numSteps * 4 rows.
	wantRows := int64(numClients * numSteps * 4)
	if persistedRows != wantRows {
		t.Fatalf("CountMUPReadings = %d, want %d", persistedRows, wantRows)
	}

	if errs := totalHTTPErrors.Load(); errs != 0 {
		t.Fatalf("HTTP error count = %d, want 0", errs)
	}

	peakRSSMB := readPeakRSSMB()
	avgStepMs := float64(stepsDur.Milliseconds()) / float64(numSteps)
	t.Logf("SCALE BENCHMARK PASS: clients=%d concurrency=%d steps=%d | setup=%v register=%v steps_total=%v (avg_step=%.1fms) | http_reqs=%d http_errors=%d mup_flushes=%d mup_rows=%d | peak_rss=%.1f MB",
		numClients, concurrency, numSteps,
		setupDur.Round(time.Millisecond),
		regDur.Round(time.Millisecond),
		stepsDur.Round(time.Millisecond),
		avgStepMs,
		totalHTTPReqs.Load(),
		totalHTTPErrors.Load(),
		stepFlushPosts.Load(),
		persistedRows,
		peakRSSMB,
	)
}
