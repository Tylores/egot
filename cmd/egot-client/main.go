// Command egot-client is a reusable IEEE 2030.5-2023 mTLS DER client supporting:
//   - --mode=standalone: single DER client bound to one leaf mTLS certificate
//     and a DeviceDriver (mock or future real hardware such as SunSpec/CTA-2045).
//   - --mode=fleet-worker: loads up to 10,000+ distinct per-DER mTLS certificates
//     into one Go process with a shared RootCA pool, shared TLS 1.3 session cache,
//     and bounded HTTP/2 worker pool driven over stdin/stdout JSON-lines by
//     scripts/egot_sim.py.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Tylores/egot/pkg/egotclient"
	"github.com/Tylores/egot/sep"
)

type manifestFile struct {
	DERs map[string]manifestDER `json:"ders"`
}

type manifestDER struct {
	Cert    string  `json:"cert"`
	Key     string  `json:"key"`
	RatedKW float64 `json:"rated_kw,omitempty"`
}

type workerCommand struct {
	Cmd          string                                `json:"cmd"`
	Step         int                                   `json:"step,omitempty"`
	Epoch        int64                                 `json:"epoch,omitempty"`
	Scenario     string                                `json:"scenario,omitempty"`
	ForceFlush   bool                                  `json:"force_flush,omitempty"`
	PollControls bool                                  `json:"poll_controls,omitempty"`
	LSL          map[string]lslPayload                 `json:"lsl,omitempty"`
	Bids         map[string]bidPayload                 `json:"bids,omitempty"`
	Telemetry    map[string]egotclient.TelemetrySample `json:"telemetry,omitempty"`
}

type lslPayload struct {
	ShedKW      float64 `json:"shed_kw"`
	DurationSec uint32  `json:"duration_sec"`
}

type bidPayload struct {
	PowerW          float64 `json:"power_w"`
	EnergyWh        float64 `json:"energy_wh"`
	DurationSec     uint32  `json:"duration_sec"`
	ShedKW          float64 `json:"shed_kw,omitempty"`
	ShedDurationSec uint32  `json:"shed_duration_sec,omitempty"`
	SkipFRQ         bool    `json:"skip_frq,omitempty"`
}

type controlOut struct {
	PowerKW      float64      `json:"power_kw"`
	HasPower     bool         `json:"has_power"`
	ShedActive   bool         `json:"shed_active"`
	VoltVarCurve [][2]float64 `json:"volt_var_curve,omitempty"`
}

type settleOut struct {
	BillCreditUSD float64 `json:"bill_credit_usd"`
	PPYCreditUSD  float64 `json:"ppy_credit_usd"`
}

type derMetaOut struct {
	LFDI   string `json:"lfdi"`
	SFDI   string `json:"sfdi"`
	EdevID string `json:"edev_id"`
	MUPID  string `json:"mup_id"`
}

type httpStatsOut struct {
	TotalRequests int            `json:"total_requests"`
	ErrorCount    int            `json:"error_count"`
	StatusCounts  map[string]int `json:"status_counts"`
	P50Ms         float64        `json:"p50_ms"`
	P95Ms         float64        `json:"p95_ms"`
}

type workerResponse struct {
	OK              bool                     `json:"ok"`
	Cmd             string                   `json:"cmd"`
	Error           string                   `json:"error,omitempty"`
	Registered      int                      `json:"registered,omitempty"`
	FlushedClients  int                      `json:"flushed_clients,omitempty"`
	FlushedReadings int                      `json:"flushed_readings,omitempty"`
	Errors          int                      `json:"errors"`
	FirstError      string                   `json:"first_error,omitempty"`
	DERMeta         map[string]derMetaOut    `json:"der_meta,omitempty"`
	Controls        map[string]controlOut    `json:"controls,omitempty"`
	VoltVarCurves   map[string][][2]float64  `json:"volt_var_curves,omitempty"`
	Settlement      map[string]settleOut     `json:"settlement,omitempty"`
	HTTPStats       httpStatsOut             `json:"http_stats"`
}

type statsCollector struct {
	mu           sync.Mutex
	total        int
	errCount     int
	statusCounts map[string]int
	latencies    []float64
}

func newStatsCollector() *statsCollector {
	return &statsCollector{
		statusCounts: make(map[string]int),
	}
}

func (sc *statsCollector) record(status int, latencyMs float64) {
	sc.mu.Lock()
	sc.total++
	if status == 0 || status >= 400 {
		sc.errCount++
	}
	sc.statusCounts[fmt.Sprintf("%d", status)]++
	sc.latencies = append(sc.latencies, latencyMs)
	sc.mu.Unlock()
}

func (sc *statsCollector) drain() httpStatsOut {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	out := httpStatsOut{
		TotalRequests: sc.total,
		ErrorCount:    sc.errCount,
		StatusCounts:  sc.statusCounts,
	}
	if len(sc.latencies) > 0 {
		sort.Float64s(sc.latencies)
		out.P50Ms = percentile(sc.latencies, 50)
		out.P95Ms = percentile(sc.latencies, 95)
	}
	sc.total = 0
	sc.errCount = 0
	sc.statusCounts = make(map[string]int)
	sc.latencies = sc.latencies[:0]
	return out
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil((p/100.0)*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return math.Round(sorted[idx]*1000.0) / 1000.0
}

func main() {
	mode := flag.String("mode", "standalone", "Execution mode: standalone | fleet-worker")
	serverURL := flag.String("server", "https://localhost:8443", "egot-server HTTPS base URL")
	caFile := flag.String("ca", "ssl/ca.crt", "Path to root CA certificate")
	certFile := flag.String("cert", "ssl/client-0001.crt", "Path to DER leaf certificate (standalone mode)")
	keyFile := flag.String("key", "ssl/client-0001.key", "Path to DER private key (standalone mode)")
	derID := flag.String("der-id", "der_0001", "DER identifier (standalone mode)")
	ratedKW := flag.Float64("rated-kw", 5.0, "Rated kW for standalone MockDriver")
	manifestPath := flag.String("manifest", "", "Path to DER fleet manifest / topology JSON (fleet-worker mode)")
	concurrency := flag.Int("concurrency", 256, "Max concurrent in-flight HTTP/2 workers (fleet-worker mode)")
	stepSeconds := flag.Uint("step-seconds", uint(egotclient.DefaultStepSeconds), "Telemetry interval in seconds")
	postRate := flag.Uint("post-rate", uint(egotclient.DefaultPostRateSeconds), "MUP batching postRate in seconds (300, 900, 3600, 86400)")
	steps := flag.Int("steps", 1, "Number of control steps to run in standalone mode (0 = until signal)")
	interval := flag.Duration("interval", 0, "Wall-clock sleep between standalone steps")
	keepAlive := flag.Bool("keep-alive", true, "Keep persistent HTTP/2+TLS 1.3 connections open per DER")
	flag.Parse()

	log.SetOutput(os.Stderr)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	switch *mode {
	case "standalone":
		if err := runStandalone(ctx, *serverURL, *caFile, *certFile, *keyFile, *derID, *ratedKW, uint32(*stepSeconds), uint32(*postRate), *steps, *interval); err != nil {
			log.Fatalf("egot-client standalone failed: %v", err)
		}
	case "fleet-worker":
		if *manifestPath == "" {
			log.Fatal("egot-client: --manifest is required in fleet-worker mode")
		}
		if err := runFleetWorker(ctx, *serverURL, *caFile, *manifestPath, *concurrency, uint32(*stepSeconds), uint32(*postRate), *keepAlive); err != nil {
			log.Fatalf("egot-client fleet-worker failed: %v", err)
		}
	default:
		log.Fatalf("egot-client: unsupported --mode %q (expected standalone or fleet-worker)", *mode)
	}
}

func runStandalone(
	ctx context.Context,
	serverURL, caFile, certFile, keyFile, derID string,
	ratedKW float64,
	stepSec, postRate uint32,
	steps int,
	interval time.Duration,
) error {
	sharedTLS, err := egotclient.NewSharedTLSResources(caFile, 64)
	if err != nil {
		return err
	}
	cli, err := egotclient.NewClient(egotclient.ClientConfig{
		DERID:           derID,
		BaseURL:         serverURL,
		CertFile:        certFile,
		KeyFile:         keyFile,
		SharedTLS:       sharedTLS,
		StepSeconds:     stepSec,
		PostRateSeconds: postRate,
	})
	if err != nil {
		return err
	}
	defer cli.CloseIdleConnections()

	log.Printf("egot-client standalone: DER=%s LFDI=%s SFDI=%s postRate=%ds", cli.DERID, cli.LFDI, cli.SFDI, postRate)

	if _, err := cli.DiscoverDCAP(ctx); err != nil {
		return fmt.Errorf("DiscoverDCAP: %w", err)
	}
	if _, err := cli.GetTime(ctx); err != nil {
		return fmt.Errorf("GetTime: %w", err)
	}
	if _, err := cli.RegisterEndDevice(ctx, postRate); err != nil {
		return fmt.Errorf("RegisterEndDevice: %w", err)
	}
	if err := cli.PostLoadShedAvailability(ctx, ratedKW, postRate); err != nil {
		return fmt.Errorf("PostLoadShedAvailability: %w", err)
	}
	if _, err := cli.RegisterMUP(ctx, derID, postRate); err != nil {
		return fmt.Errorf("RegisterMUP: %w", err)
	}

	driver := egotclient.NewMockDriver(ratedKW, stepSec)
	for stepIdx := 0; steps == 0 || stepIdx < steps; stepIdx++ {
		if ctx.Err() != nil {
			break
		}
		forceFinal := steps > 0 && stepIdx == steps-1
		if err := cli.RunControlStep(ctx, driver, stepIdx, forceFinal); err != nil {
			return fmt.Errorf("step %d: %w", stepIdx, err)
		}
		if interval > 0 && (steps == 0 || stepIdx < steps-1) {
			select {
			case <-ctx.Done():
			case <-time.After(interval):
			}
		}
	}

	if _, err := cli.FlushMUP(ctx); err != nil {
		return fmt.Errorf("final FlushMUP: %w", err)
	}
	log.Printf("egot-client standalone: completed cleanly for DER=%s", cli.DERID)
	return nil
}

func checkRlimitAdvisory(numClients int, keepAlive bool) bool {
	if numClients <= 1000 {
		return keepAlive
	}
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err == nil {
		recommended := uint64(numClients*2 + 1024)
		if rl.Cur < recommended {
			log.Printf("egot-client: advisory: %d distinct mTLS clients detected with RLIMIT_NOFILE=%d (< %d). "+
				"For persistent 10k-socket keep-alive runs, set `ulimit -n 65536` and widen `net.ipv4.ip_local_port_range`.",
				numClients, rl.Cur, recommended)
			if rl.Cur < uint64(numClients+512) && keepAlive {
				log.Printf("egot-client: auto-disabling idle keep-alive sockets to stay within RLIMIT_NOFILE=%d (TLS 1.3 session resumption active).", rl.Cur)
				return false
			}
		}
	}
	return keepAlive
}

func runFleetWorker(
	ctx context.Context,
	serverURL, caFile, manifestPath string,
	concurrency int,
	stepSec, postRate uint32,
	keepAlive bool,
) error {
	if concurrency <= 0 {
		concurrency = 256
	}

	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return fmt.Errorf("read manifest %s: %w", manifestPath, err)
	}
	var manifest manifestFile
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return fmt.Errorf("parse manifest %s: %w", manifestPath, err)
	}
	if len(manifest.DERs) == 0 {
		return fmt.Errorf("manifest %s contains zero DER entries", manifestPath)
	}

	derIDs := make([]string, 0, len(manifest.DERs))
	for id := range manifest.DERs {
		derIDs = append(derIDs, id)
	}
	sort.Strings(derIDs)

	effectiveKeepAlive := checkRlimitAdvisory(len(derIDs), keepAlive)

	cacheCap := len(derIDs) * 2
	if cacheCap < 16384 {
		cacheCap = 16384
	}
	sharedTLS, err := egotclient.NewSharedTLSResources(caFile, cacheCap)
	if err != nil {
		return err
	}

	stats := newStatsCollector()
	clients := make(map[string]*egotclient.Client, len(derIDs))
	baseDir := filepath.Dir(manifestPath)

	for _, id := range derIDs {
		spec := manifest.DERs[id]
		certPath := resolvePath(spec.Cert, baseDir)
		keyPath := resolvePath(spec.Key, baseDir)
		cli, err := egotclient.NewClient(egotclient.ClientConfig{
			DERID:             id,
			BaseURL:           serverURL,
			CertFile:          certPath,
			KeyFile:           keyPath,
			SharedTLS:         sharedTLS,
			StepSeconds:       stepSec,
			PostRateSeconds:   postRate,
			DisableKeepAlives: !effectiveKeepAlive,
			OnRequest:         stats.record,
		})
		if err != nil {
			return fmt.Errorf("init client %s: %w", id, err)
		}
		clients[id] = cli
	}
	defer func() {
		for _, cli := range clients {
			cli.CloseIdleConnections()
		}
	}()

	log.Printf("egot-client fleet-worker ready: %d distinct mTLS clients, concurrency=%d, postRate=%ds, keepAlive=%v",
		len(clients), concurrency, postRate, effectiveKeepAlive)

	scanner := bufio.NewScanner(os.Stdin)
	// Allow up to 64 MB per JSON-lines command for 10,000+ DER payloads.
	scanner.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	enc := json.NewEncoder(os.Stdout)

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var cmd workerCommand
		if err := json.Unmarshal(line, &cmd); err != nil {
			_ = enc.Encode(workerResponse{OK: false, Error: fmt.Sprintf("invalid command JSON: %v", err)})
			continue
		}

		if cmd.Cmd == "shutdown" {
			_ = enc.Encode(workerResponse{OK: true, Cmd: "shutdown", HTTPStats: stats.drain()})
			return nil
		}

		resp := handleFleetCommand(ctx, cmd, derIDs, clients, concurrency, postRate, stats)
		if err := enc.Encode(resp); err != nil {
			return fmt.Errorf("encode response: %w", err)
		}
	}
	return scanner.Err()
}

func resolvePath(p, baseDir string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	if _, err := os.Stat(p); err == nil {
		return p
	}
	alt := filepath.Join(baseDir, p)
	if _, err := os.Stat(alt); err == nil {
		return alt
	}
	return p
}

func runPool(ctx context.Context, ids []string, concurrency int, fn func(id string) error) (int, string) {
	if concurrency > len(ids) {
		concurrency = len(ids)
	}
	if concurrency < 1 {
		concurrency = 1
	}

	jobs := make(chan string, len(ids))
	for _, id := range ids {
		jobs <- id
	}
	close(jobs)

	var errCount atomic.Int64
	var firstErrMu sync.Mutex
	var firstErr string

	var wg sync.WaitGroup
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range jobs {
				if ctx.Err() != nil {
					return
				}
				if err := fn(id); err != nil {
					errCount.Add(1)
					firstErrMu.Lock()
					if firstErr == "" {
						firstErr = fmt.Sprintf("%s: %v", id, err)
					}
					firstErrMu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	return int(errCount.Load()), firstErr
}

func handleFleetCommand(
	ctx context.Context,
	cmd workerCommand,
	derIDs []string,
	clients map[string]*egotclient.Client,
	concurrency int,
	postRate uint32,
	stats *statsCollector,
) workerResponse {
	resp := workerResponse{OK: true, Cmd: cmd.Cmd}

	switch cmd.Cmd {
	case "register":
		meta := make(map[string]derMetaOut, len(derIDs))
		var metaMu sync.Mutex
		var regOK atomic.Int64

		errCnt, firstErr := runPool(ctx, derIDs, concurrency, func(id string) error {
			cli := clients[id]
			if _, err := cli.DiscoverDCAP(ctx); err != nil {
				return err
			}
			if _, err := cli.GetTime(ctx); err != nil {
				return err
			}
			edevID, err := cli.RegisterEndDevice(ctx, postRate)
			if err != nil {
				return err
			}
			shedKW := 5.0
			shedDur := uint32(3600)
			if lsl, ok := cmd.LSL[id]; ok {
				shedKW = lsl.ShedKW
				if lsl.DurationSec > 0 {
					shedDur = lsl.DurationSec
				}
			}
			if err := cli.PostLoadShedAvailability(ctx, shedKW, shedDur); err != nil {
				return err
			}
			mupID, err := cli.RegisterMUP(ctx, id, postRate)
			if err != nil {
				return err
			}
			regOK.Add(1)
			metaMu.Lock()
			meta[id] = derMetaOut{LFDI: cli.LFDI, SFDI: cli.SFDI, EdevID: edevID, MUPID: mupID}
			metaMu.Unlock()
			return nil
		})
		resp.Registered = int(regOK.Load())
		resp.DERMeta = meta
		resp.Errors = errCnt
		resp.FirstError = firstErr
		resp.OK = errCnt == 0

	case "bid":
		curvesOut := make(map[string][][2]float64)
		var curveMu sync.Mutex

		errCnt, firstErr := runPool(ctx, derIDs, concurrency, func(id string) error {
			cli := clients[id]
			bid, hasBid := cmd.Bids[id]
			if cmd.Scenario == "baseline" {
				return nil
			}
			if cmd.Scenario == "volt-var" || cmd.Scenario == "blackstart" {
				_, _, curves, err := cli.PollDERPrograms(ctx)
				if err != nil {
					return err
				}
				extracted := egotclient.ExtractControlCommand(nil, nil, nil, curves)
				if len(extracted.VoltVarCurve) > 0 {
					curveMu.Lock()
					curvesOut[id] = extracted.VoltVarCurve
					curveMu.Unlock()
				}
			}
			if hasBid && bid.ShedKW > 0 && (cmd.Scenario == "blackstart" || cmd.Scenario == "reserve") {
				dur := bid.ShedDurationSec
				if dur == 0 {
					dur = bid.DurationSec
				}
				if err := cli.PostLoadShedAvailability(ctx, bid.ShedKW, dur); err != nil {
					return err
				}
			}
			if hasBid && !bid.SkipFRQ && (cmd.Scenario == "day-ahead" || cmd.Scenario == "eim" || cmd.Scenario == "volt-var" || cmd.Scenario == "reserve") {
				if err := cli.PostFlowReservationRequest(ctx, bid.PowerW, bid.EnergyWh, bid.DurationSec, cmd.Epoch); err != nil {
					return err
				}
			}
			return nil
		})
		if len(curvesOut) > 0 {
			resp.VoltVarCurves = curvesOut
		}
		resp.Errors = errCnt
		resp.FirstError = firstErr
		resp.OK = errCnt == 0

	case "poll_controls":
		controls := make(map[string]controlOut, len(derIDs))
		var ctrlMu sync.Mutex

		errCnt, firstErr := runPool(ctx, derIDs, concurrency, func(id string) error {
			cli := clients[id]
			if cmd.Scenario == "baseline" {
				return nil
			}
			var (
				frps   *sep.FlowReservationResponseList
				dercs  *sep.DERControlList
				edcs   *sep.EndDeviceControlList
				curves *sep.DERCurveList
				err    error
			)
			switch cmd.Scenario {
			case "blackstart":
				edcs, err = cli.PollDR(ctx)
				if err != nil {
					return err
				}
			case "reserve":
				frps, err = cli.PollFlowReservationResponses(ctx)
				if err != nil {
					return err
				}
				edcs, err = cli.PollDR(ctx)
				if err != nil {
					return err
				}
			case "volt-var":
				frps, err = cli.PollFlowReservationResponses(ctx)
				if err != nil {
					return err
				}
				_, dercs, curves, err = cli.PollDERPrograms(ctx)
				if err != nil {
					return err
				}
			default:
				frps, err = cli.PollFlowReservationResponses(ctx)
				if err != nil {
					return err
				}
				_, dercs, _, err = cli.PollDERPrograms(ctx)
				if err != nil {
					return err
				}
			}
			extracted := egotclient.ExtractControlCommandForEpoch(frps, dercs, edcs, curves, cmd.Epoch)
			ctrlMu.Lock()
			controls[id] = controlOut{
				PowerKW:      extracted.PowerKW,
				HasPower:     extracted.HasPower,
				ShedActive:   extracted.ShedActive,
				VoltVarCurve: extracted.VoltVarCurve,
			}
			ctrlMu.Unlock()
			return nil
		})
		resp.Controls = controls
		resp.Errors = errCnt
		resp.FirstError = firstErr
		resp.OK = errCnt == 0

	case "step":
		var flushedClients atomic.Int64
		var flushedReadings atomic.Int64
		var controls map[string]controlOut
		var ctrlMu sync.Mutex
		if cmd.PollControls {
			controls = make(map[string]controlOut, len(derIDs))
		}

		errCnt, firstErr := runPool(ctx, derIDs, concurrency, func(id string) error {
			cli := clients[id]
			if cmd.PollControls && cmd.Scenario != "baseline" {
				frps, err := cli.PollFlowReservationResponses(ctx)
				if err != nil {
					return err
				}
				_, dercs, curves, err := cli.PollDERPrograms(ctx)
				if err != nil {
					return err
				}
				extracted := egotclient.ExtractControlCommandForEpoch(frps, dercs, nil, curves, cmd.Epoch)
				ctrlMu.Lock()
				controls[id] = controlOut{
					PowerKW:      extracted.PowerKW,
					HasPower:     extracted.HasPower,
					ShedActive:   extracted.ShedActive,
					VoltVarCurve: extracted.VoltVarCurve,
				}
				ctrlMu.Unlock()
			}
			if sample, ok := cmd.Telemetry[id]; ok {
				if sample.Timestamp == 0 && cmd.Epoch > 0 {
					sample.Timestamp = cmd.Epoch
				}
				flushed, n, err := cli.RecordTelemetryAndMaybeFlush(ctx, cmd.Step, sample, cmd.ForceFlush)
				if err != nil {
					return err
				}
				if flushed {
					flushedClients.Add(1)
					flushedReadings.Add(int64(n))
				}
			}
			return nil
		})
		resp.FlushedClients = int(flushedClients.Load())
		resp.FlushedReadings = int(flushedReadings.Load())
		resp.Controls = controls
		resp.Errors = errCnt
		resp.FirstError = firstErr
		resp.OK = errCnt == 0

	case "flush_mup":
		var flushedClients atomic.Int64
		var flushedReadings atomic.Int64

		errCnt, firstErr := runPool(ctx, derIDs, concurrency, func(id string) error {
			cli := clients[id]
			n, err := cli.FlushMUP(ctx)
			if err != nil {
				return err
			}
			if n > 0 {
				flushedClients.Add(1)
				flushedReadings.Add(int64(n))
			}
			return nil
		})
		resp.FlushedClients = int(flushedClients.Load())
		resp.FlushedReadings = int(flushedReadings.Load())
		resp.Errors = errCnt
		resp.FirstError = firstErr
		resp.OK = errCnt == 0

	case "settle":
		settleMap := make(map[string]settleOut, len(derIDs))
		var settleMu sync.Mutex

		errCnt, firstErr := runPool(ctx, derIDs, concurrency, func(id string) error {
			cli := clients[id]
			_, bpList, _, err := cli.GetBilling(ctx)
			if err != nil {
				return err
			}
			ab, err := cli.GetPrepayment(ctx)
			if err != nil {
				return err
			}
			var billUSD, ppyUSD float64
			if bpList != nil {
				for _, bp := range bpList.BillingPeriod {
					if bp != nil && bp.BillToDate != 0 {
						billUSD += float64(bp.BillToDate) * 1e-3
					}
				}
			}
			if ab != nil && ab.AvailableCredit != nil {
				ppyUSD = float64(ab.AvailableCredit.Value) * 1e-3
			}
			settleMu.Lock()
			settleMap[id] = settleOut{BillCreditUSD: billUSD, PPYCreditUSD: ppyUSD}
			settleMu.Unlock()
			return nil
		})
		resp.Settlement = settleMap
		resp.Errors = errCnt
		resp.FirstError = firstErr
		resp.OK = errCnt == 0

	default:
		resp.OK = false
		resp.Error = fmt.Sprintf("unknown command %q", cmd.Cmd)
	}

	resp.HTTPStats = stats.drain()
	return resp
}
