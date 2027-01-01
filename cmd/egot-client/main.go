// Command egot-client is a reusable IEEE 2030.5-2023 mTLS DER client supporting:
//   - --mode=standalone: single DER client bound to one leaf mTLS certificate
//     and a DeviceDriver (mock or future real hardware such as SunSpec/CTA-2045).
//   - --mode=fleet-worker: loads up to 10,000+ distinct per-DER mTLS certificates
//     into one Go process with a shared RootCA pool, shared TLS 1.3 session cache,
//     and bounded HTTP/1.1 worker pool driven over stdin/stdout JSON-lines by
//     scripts/egot_sim.py.
package main

import (
	"bufio"
	"bytes"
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
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Tylores/egot/pkg/egotclient"
	"github.com/Tylores/egot/sep"
)

type manifestFile struct {
	Mode         string `json:"mtls_mode"`
	Distribution struct {
		Mode string `json:"mtls_mode"`
	} `json:"distribution"`
	DERs map[string]manifestDER `json:"ders"`
}

type manifestDER struct {
	LFDI    string  `json:"lfdi"`
	SFDI    string  `json:"sfdi"`
	Cert    string  `json:"cert"`
	Key     string  `json:"key"`
	RatedKW float64 `json:"rated_kw,omitempty"`
}

type award struct {
	Subject string `json:"subject"`
	DRID    string `json:"dr_mrid"`
}

type workerCommand struct {
	Awards       map[string]award                      `json:"awards,omitempty"`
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
	PowerW          float64  `json:"power_w"`
	EnergyWh        float64  `json:"energy_wh"`
	DurationSec     uint32   `json:"duration_sec"`
	ShedKW          *float64 `json:"shed_kw,omitempty"`
	ShedDurationSec *uint32  `json:"shed_duration_sec,omitempty"`
	SkipFRQ         bool     `json:"skip_frq,omitempty"`
}

type controlOut struct {
	LFDI         string                    `json:"lfdi"`
	PowerEvent   *egotclient.EventIdentity `json:"power_event,omitempty"`
	ShedEvent    *egotclient.EventIdentity `json:"shed_event,omitempty"`
	ShedKW       float64                   `json:"shed_kw"`
	PowerKW      float64                   `json:"power_kw"`
	HasPower     bool                      `json:"has_power"`
	ShedActive   bool                      `json:"shed_active"`
	VoltVarCurve [][2]float64              `json:"volt_var_curve,omitempty"`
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

type endpointStats struct {
	Requests      int           `json:"requests"`
	Errors        int           `json:"errors"`
	RequestBytes  int64         `json:"req_bytes"`
	ResponseBytes int64         `json:"resp_bytes"`
	Histogram     map[int64]int `json:"latency_us"`
	MaxMS         float64       `json:"max_ms"`
}

type httpStatsOut struct {
	TotalRequests int                       `json:"total_requests"`
	ErrorCount    int                       `json:"error_count"`
	StatusCounts  map[string]int            `json:"status_counts"`
	RequestBytes  int64                     `json:"req_bytes"`
	ResponseBytes int64                     `json:"resp_bytes"`
	Histogram     map[int64]int             `json:"latency_us"`
	MaxMS         float64                   `json:"max_ms"`
	Endpoints     map[string]*endpointStats `json:"endpoints"`
}

type workerResponse struct {
	Processed       int                     `json:"processed"`
	OK              bool                    `json:"ok"`
	Cmd             string                  `json:"cmd"`
	Error           string                  `json:"error,omitempty"`
	Registered      int                     `json:"registered"`
	FlushedClients  int                     `json:"flushed_clients"`
	FlushedReadings int                     `json:"flushed_readings"`
	Errors          int                     `json:"errors"`
	FirstError      string                  `json:"first_error,omitempty"`
	DERMeta         map[string]derMetaOut   `json:"der_meta,omitempty"`
	Controls        map[string]controlOut   `json:"controls,omitempty"`
	VoltVarCurves   map[string][][2]float64 `json:"volt_var_curves,omitempty"`
	Settlement      map[string]settleOut    `json:"settlement,omitempty"`
	HTTPStats       httpStatsOut            `json:"http_stats"`
}

type statsCollector struct {
	mu    sync.Mutex
	stats httpStatsOut
}

func emptyStats() httpStatsOut {
	return httpStatsOut{StatusCounts: make(map[string]int), Histogram: make(map[int64]int), Endpoints: make(map[string]*endpointStats)}
}

func newStatsCollector() *statsCollector { return &statsCollector{stats: emptyStats()} }

// Inclusive upper edges in microseconds, three significant decimal digits.
// The number of buckets is bounded by the range of time.Duration.
func latencyBucket(elapsed time.Duration) int64 {
	us := elapsed.Microseconds()
	if elapsed%time.Microsecond != 0 {
		us++
	}
	width := int64(1)
	for us/width >= 1000 {
		width *= 10
	}
	return (us + width - 1) / width * width
}

func endpointKey(method, path string) string {
	path, _, _ = strings.Cut(path, "?")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) > 1 {
		switch parts[0] {
		case "edev", "bill", "ppy":
			parts[1] = "{id}"
		case "mup":
			parts[1] = "{mup_id}"
		}
	}
	return method + " /" + strings.Join(parts, "/")
}

func (sc *statsCollector) record(method, path string, status int, elapsed time.Duration, req, resp int64) {
	key := endpointKey(method, path)
	bucket := latencyBucket(elapsed)
	ms := float64(elapsed) / float64(time.Millisecond)
	sc.mu.Lock()
	defer sc.mu.Unlock()
	s := &sc.stats
	ep := s.Endpoints[key]
	if ep == nil {
		ep = &endpointStats{Histogram: make(map[int64]int)}
		s.Endpoints[key] = ep
	}
	s.TotalRequests++
	ep.Requests++
	if status == 0 || status >= 400 {
		s.ErrorCount++
		ep.Errors++
	}
	s.StatusCounts[fmt.Sprint(status)]++
	s.Histogram[bucket]++
	ep.Histogram[bucket]++
	s.MaxMS = max(s.MaxMS, ms)
	ep.MaxMS = max(ep.MaxMS, ms)
	s.RequestBytes += req
	ep.RequestBytes += req
	s.ResponseBytes += resp
	ep.ResponseBytes += resp
}

func (sc *statsCollector) drain() httpStatsOut {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	out := sc.stats
	sc.stats = emptyStats()
	return out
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
	concurrency := flag.Int("concurrency", 256, "Max concurrent in-flight HTTP/1.1 workers (fleet-worker mode)")
	stepSeconds := flag.Uint("step-seconds", uint(egotclient.DefaultStepSeconds), "Telemetry interval in seconds")
	postRate := flag.Uint("post-rate", uint(egotclient.DefaultPostRateSeconds), "MUP batching postRate in seconds (300, 900, 3600, 86400)")
	steps := flag.Int("steps", 1, "Number of control steps to run in standalone mode (0 = until signal)")
	interval := flag.Duration("interval", 0, "Wall-clock sleep between standalone steps")
	keepAlive := flag.Bool("keep-alive", true, "Reuse HTTP/1.1 connections within each DER worker task")
	flag.Parse()
	if *stepSeconds == 0 || *stepSeconds > math.MaxUint32 || *postRate == 0 || *postRate > math.MaxUint32 {
		log.Fatal("invalid step duration or post rate")
	}

	log.SetOutput(os.Stderr)
	signal.Ignore(syscall.SIGPIPE)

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
			if ctx.Err() != nil {
				break
			}
			return fmt.Errorf("step %d: %w", stepIdx, err)
		}
		if interval > 0 && (steps == 0 || stepIdx < steps-1) {
			select {
			case <-ctx.Done():
			case <-time.After(interval):
			}
		}
	}

	flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := cli.FlushMUP(flushCtx); err != nil {
		return fmt.Errorf("final FlushMUP: %w", err)
	}
	log.Printf("egot-client standalone: completed cleanly for DER=%s", cli.DERID)
	return nil
}

func checkRlimitAdvisory(numClients, concurrency int) {
	// Each worker holds at most one socket. Leave room for files and pipes.
	workers := min(numClients, concurrency)
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err == nil && rl.Cur < uint64(workers+64) {
		log.Printf("egot-client: advisory: RLIMIT_NOFILE=%d may be too low for %d concurrent workers. Reduce --concurrency or raise the open file limit.", rl.Cur, workers)
	}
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
	for _, mode := range []string{manifest.Mode, manifest.Distribution.Mode} {
		if mode != "" && mode != "per_der" {
			return fmt.Errorf("manifest requires per_der mTLS")
		}
	}
	if len(manifest.DERs) == 0 {
		return fmt.Errorf("manifest %s contains zero DER entries", manifestPath)
	}

	derIDs := make([]string, 0, len(manifest.DERs))
	for id := range manifest.DERs {
		derIDs = append(derIDs, id)
	}
	sort.Strings(derIDs)

	checkRlimitAdvisory(len(derIDs), concurrency)
	sharedTLS, err := egotclient.NewSharedTLSResources(caFile, len(derIDs)+1024)
	if err != nil {
		return err
	}

	stats := newStatsCollector()
	clients := make(map[string]*egotclient.Client, len(derIDs))
	baseDir := filepath.Dir(manifestPath)

	seen := make(map[string]string)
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
			DisableKeepAlives: !keepAlive,
			OnHTTPStats:       stats.record,
		})
		if err != nil {
			return fmt.Errorf("init client %s: %w", id, err)
		}
		if id == "" || (spec.LFDI != "" && !strings.EqualFold(spec.LFDI, cli.LFDI)) ||
			(spec.SFDI != "" && spec.SFDI != cli.SFDI) {
			return fmt.Errorf("manifest identity mismatch for %q", id)
		}
		// LFDI is derived from the leaf DER bytes, including for copies under other paths.
		for _, key := range []string{cli.LFDI, cli.SFDI} {
			if prior, ok := seen[key]; ok {
				return fmt.Errorf("duplicate certificate or device identity: %s and %s", prior, id)
			}
			seen[key] = id
		}
		clients[id] = cli
	}
	log.Printf("egot-client fleet-worker ready: %d distinct mTLS clients, concurrency=%d, postRate=%ds, keepAlive=%v",
		len(clients), concurrency, postRate, keepAlive)

	scanner := bufio.NewScanner(os.Stdin)
	// Allow up to 64 MB per JSON-lines command for 10,000+ DER payloads.
	scanner.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	lines := make(chan []byte)
	go func() {
		defer close(lines)
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			select {
			case lines <- bytes.Clone(line):
			case <-ctx.Done():
				return
			}
		}
	}()

	enc := json.NewEncoder(os.Stdout)
	for {
		select {
		case <-ctx.Done():
			return nil
		case line, ok := <-lines:
			if !ok {
				return scanner.Err()
			}
			var cmd workerCommand
			var resp workerResponse
			decoder := json.NewDecoder(bytes.NewReader(line))
			decoder.DisallowUnknownFields()
			if !json.Valid(line) {
				resp.Error = "invalid command JSON"
			} else if err := decoder.Decode(&cmd); err != nil {
				resp.Error = fmt.Sprintf("invalid command JSON: %v", err)
			} else if cmd.Cmd == "shutdown" {
				resp = workerResponse{OK: true, Cmd: "shutdown", HTTPStats: stats.drain()}
			} else {
				resp = handleFleetCommand(ctx, cmd, derIDs, clients, concurrency, postRate, stats)
			}
			if err := enc.Encode(resp); err != nil {
				return fmt.Errorf("encode response: %w", err)
			}
			if resp.Cmd == "shutdown" {
				return nil
			}
		}
	}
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
				err := ctx.Err()
				if err == nil {
					err = fn(id)
				}
				if err != nil {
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

func validateCommand(cmd workerCommand, ids []string) error {
	if cmd.Cmd == "bid" || cmd.Cmd == "step" || cmd.Cmd == "poll_controls" {
		if cmd.Epoch <= 0 || cmd.Step < 0 {
			return fmt.Errorf("invalid command time")
		}
		switch cmd.Scenario {
		case "eim", "day-ahead", "baseline", "blackstart", "reserve", "volt-var":
		default:
			return fmt.Errorf("invalid scenario")
		}
	}
	for _, id := range ids {
		switch cmd.Cmd {
		case "register":
			if cmd.LSL != nil {
				v, ok := cmd.LSL[id]
				if !ok || len(cmd.LSL) != len(ids) || v.DurationSec == 0 || v.ShedKW < 0 {
					return fmt.Errorf("invalid availability for %s", id)
				}
			}
		case "bid":
			b, ok := cmd.Bids[id]
			d := b.DurationSec
			if !ok || len(cmd.Bids) != len(ids) || d == 0 || (b.ShedKW != nil && *b.ShedKW < 0) || (b.ShedDurationSec != nil && *b.ShedDurationSec == 0) {
				return fmt.Errorf("invalid bid for %s", id)
			}
			if !b.SkipFRQ && cmd.Scenario != "blackstart" && (d > 65535 || (d != 300 && d != 900 && d%3600 != 0) ||
				math.Abs(b.EnergyWh-b.PowerW*float64(d)/3600) > 0.500001) {
				return fmt.Errorf("invalid reservation duration or energy for %s", id)
			}
		case "step":
			t, ok := cmd.Telemetry[id]
			if !ok || len(cmd.Telemetry) != len(ids) || t.DurationSec == 0 || (t.Timestamp != 0 && t.Timestamp != cmd.Epoch) {
				return fmt.Errorf("invalid telemetry for %s", id)
			}
		}
		if cmd.Cmd == "poll_controls" || cmd.PollControls {
			target, ok := cmd.Awards[id]
			if target.Subject != "" && target.Subject != sep.NormalizeMRID(fmt.Sprintf("frq-%s-%d", id, cmd.Epoch)) {
				return fmt.Errorf("unexpected reservation subject for %s", id)
			}
			if !ok || len(cmd.Awards) != len(ids) {
				return fmt.Errorf("missing awards for %s", id)
			}
		}
	}
	return nil
}

func pollFleetControl(ctx context.Context, cli *egotclient.Client, cmd workerCommand, target award) (controlOut, error) {
	out := controlOut{LFDI: cli.LFDI}
	if cmd.Scenario == "baseline" {
		return out, nil
	}
	var (
		frps   *sep.FlowReservationResponseList
		dercs  *sep.DERControlList
		edcs   *sep.EndDeviceControlList
		curves *sep.DERCurveList
		err    error
	)
	if target.Subject != "" {
		frps, err = cli.PollFlowReservationResponses(ctx)
		if err != nil {
			return out, err
		}
	}
	if target.Subject != "" || cmd.Scenario == "volt-var" {
		_, dercs, curves, err = cli.PollDERPrograms(ctx)
		if err != nil {
			return out, err
		}
	}
	if target.DRID != "" || cmd.PollControls {
		edcs, err = cli.PollDR(ctx)
		if err != nil {
			return out, err
		}
	}
	extracted := egotclient.ExtractFleetControl(frps, dercs, edcs, curves, cmd.Epoch, target.Subject, target.DRID)
	out.PowerEvent, out.ShedEvent = extracted.PowerEvent, extracted.ShedEvent
	out.PowerKW, out.HasPower = extracted.PowerKW, extracted.HasPower
	out.ShedKW, out.ShedActive = extracted.ShedKW, extracted.ShedActive
	out.VoltVarCurve = extracted.VoltVarCurve
	return out, nil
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
	resp := workerResponse{Cmd: cmd.Cmd}
	if err := validateCommand(cmd, derIDs); err != nil {
		resp.Error, resp.Errors = err.Error(), 1
		return resp
	}
	run := func(task func(string, *egotclient.Client) error) {
		errCnt, firstErr := runPool(ctx, derIDs, concurrency, func(id string) error {
			cli := clients[id]
			defer cli.CloseIdleConnections()
			return task(id, cli)
		})
		resp.Processed = len(derIDs) - errCnt
		resp.Errors = errCnt
		resp.FirstError = firstErr
		resp.OK = errCnt == 0 && ctx.Err() == nil
	}

	switch cmd.Cmd {
	case "register":
		meta := make(map[string]derMetaOut, len(derIDs))
		var metaMu sync.Mutex
		var regOK atomic.Int64

		run(func(id string, cli *egotclient.Client) error {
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

	case "bid":
		curvesOut := make(map[string][][2]float64)
		var curveMu sync.Mutex

		run(func(id string, cli *egotclient.Client) error {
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
			if hasBid && bid.ShedKW != nil && (cmd.Scenario == "blackstart" || cmd.Scenario == "reserve") {
				dur := bid.DurationSec
				if bid.ShedDurationSec != nil {
					dur = *bid.ShedDurationSec
				}
				if err := cli.PostLoadShedAvailability(ctx, *bid.ShedKW, dur); err != nil {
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

	case "poll_controls", "step":
		var flushedClients, flushedReadings atomic.Int64
		var controls map[string]controlOut
		var ctrlMu sync.Mutex
		poll := cmd.Cmd == "poll_controls" || cmd.PollControls
		if poll {
			controls = make(map[string]controlOut, len(derIDs))
		}

		run(func(id string, cli *egotclient.Client) error {
			if poll {
				out, err := pollFleetControl(ctx, cli, cmd, cmd.Awards[id])
				if err != nil {
					return err
				}
				ctrlMu.Lock()
				controls[id] = out
				ctrlMu.Unlock()
			}
			if cmd.Cmd != "step" {
				return nil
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

	case "flush_mup":
		var flushedClients atomic.Int64
		var flushedReadings atomic.Int64

		run(func(id string, cli *egotclient.Client) error {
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

	case "settle":
		settleMap := make(map[string]settleOut, len(derIDs))
		var settleMu sync.Mutex

		run(func(id string, cli *egotclient.Client) error {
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

	default:
		resp.OK = false
		resp.Error = fmt.Sprintf("unknown command %q", cmd.Cmd)
	}

	resp.HTTPStats = stats.drain()
	return resp
}
