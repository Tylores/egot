package webui

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// A single supervisor owns Start, pipe drainage, process-group shutdown and
// Wait. os/exec copies output to our writers and closes the pipes on Wait.
// Writers must continue to accept bytes after reaching their display limit.
type boundedOutput struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	n := min(len(p), b.limit-b.buf.Len())
	b.overflow = b.overflow || n < len(p)
	b.buf.Write(p[:n])
	return len(p), nil
}

type lineWriter struct {
	line      []byte
	truncated bool
	emit      func(string)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	const limit = 8 << 10
	total := len(p)
	for len(p) > 0 {
		part, rest, newline := bytes.Cut(p, []byte{'\n'})
		n := min(len(part), limit-len(w.line))
		w.line = append(w.line, part[:n]...)
		w.truncated = w.truncated || n < len(part)
		if newline {
			w.flush()
		}
		p = rest
	}
	return total, nil
}

func (w *lineWriter) flush() {
	line := strings.TrimSuffix(string(w.line), "\r")
	if w.truncated {
		line += " … [truncated]"
	}
	w.emit(line)
	w.line, w.truncated = w.line[:0], false
}

func uvExecutable() (string, error) {
	bin := strings.TrimSpace(os.Getenv("EGOT_UV_BIN"))
	if bin == "" {
		bin = "uv"
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		return "", fmt.Errorf("locate uv: %w", err)
	}
	return filepath.Abs(path)
}

func runPython(ctx context.Context, root string, args ...string) ([]byte, error) {
	bin, err := uvExecutable()
	if err != nil {
		return nil, err
	}
	stdout := &boundedOutput{limit: 64 << 20}
	stderr := &boundedOutput{limit: 64 << 10}
	if err := supervise(ctx, root, bin, args, stdout, stderr, "", nil); err != nil {
		if diagnostic := strings.TrimSpace(stderr.buf.String()); diagnostic != "" {
			if stderr.overflow {
				diagnostic += " … [truncated]"
			}
			return nil, fmt.Errorf("%w: %s", err, diagnostic)
		}
		return nil, err
	}
	if stdout.overflow {
		return nil, errors.New("Python output exceeds 64 MiB")
	}
	return stdout.buf.Bytes(), nil
}

// Linux can adopt orphaned descendants when the group leader exits first.
var adoptDescendants = func() error { return nil }

func supervise(ctx context.Context, root, bin string, args []string, stdout, stderr io.Writer, client string, started func()) error {
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("missing operation deadline")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := adoptDescendants(); err != nil {
		return err
	}
	cmd := exec.Command(bin, append([]string{"run", "python"}, args...)...)
	cmd.Dir = root
	if client != "" {
		cmd.Env = append(cmd.Environ(), "EGOT_CLIENT_BIN="+client)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		return err
	}
	if started != nil {
		started()
	}
	group := -cmd.Process.Pid
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	waited := false
	var err error
	select {
	case err = <-done:
		waited = true
	case <-ctx.Done():
	}
	// A leader may exit before its descendants, including while they hold
	// output pipes open. Signal the entire group even in that case.
	if syscall.Kill(group, syscall.SIGTERM) == nil {
		until := time.Now().Add(750 * time.Millisecond)
		for time.Now().Before(until) && syscall.Kill(group, 0) == nil {
			time.Sleep(10 * time.Millisecond)
		}
		if e := syscall.Kill(group, syscall.SIGKILL); e != nil && !errors.Is(e, syscall.ESRCH) {
			err = errors.Join(err, e)
		}
	}
	if !waited {
		err = errors.Join(err, <-done)
	}
	// Wait only on adopted children of this operation, never another job.
	until := time.Now().Add(time.Second)
	for {
		pid, e := syscall.Wait4(group, nil, syscall.WNOHANG, nil)
		if errors.Is(e, syscall.EINTR) || pid > 0 {
			continue
		}
		if errors.Is(e, syscall.ECHILD) {
			break
		}
		if e != nil {
			return errors.Join(err, e)
		}
		if time.Now().After(until) {
			return errors.Join(err, errors.New("child cleanup timed out"))
		}
		time.Sleep(10 * time.Millisecond)
	}
	return errors.Join(ctx.Err(), err)
}

// ErrRunAlreadyActive is returned when StartRun is invoked while another run is executing.
var ErrRunAlreadyActive = errors.New("another simulation run is already active")

var stepProgressRe = regexp.MustCompile(`Step\s+(\d+)/(\d+)`)

// ValidScenarios enumerates the supported simulation modes in scripts/egot_sim.py.
var ValidScenarios = map[string]bool{
	"baseline":   true,
	"day-ahead":  true,
	"eim":        true,
	"blackstart": true,
	"reserve":    true,
	"volt-var":   true,
}

// RunRequest specifies parameters for launching a managed simulation run.
type RunRequest struct {
	Label        string   `json:"label"`
	Scenario     string   `json:"scenario"`
	FeederDSS    string   `json:"feeder_dss"`
	TopologyPath string   `json:"topology_path"`
	StepSeconds  int      `json:"step_seconds"`
	MUPPostRate  int      `json:"mup_post_rate,omitempty"`
	Steps        int      `json:"steps"`
	Workers      int      `json:"workers"`
	MockDSS      bool     `json:"mock_dss"`
	ResetDB      bool     `json:"reset_db"`
	PowerKW      *float64 `json:"power_kw,omitempty"`
}

// RunMeta is persisted as data/runs/<runID>/run_meta.json for every run.
type RunMeta struct {
	RunID            string    `json:"run_id"`
	Label            string    `json:"label"`
	Scenario         string    `json:"scenario"`
	Feeder           string    `json:"feeder"`
	FeederDSS        string    `json:"feeder_dss"`
	TopologyPath     string    `json:"topology_path"`
	TopologySnapshot string    `json:"topology_snapshot"`
	StepSeconds      int       `json:"step_seconds"`
	MUPPostRate      int       `json:"mup_post_rate,omitempty"`
	Steps            int       `json:"steps"`
	CurrentStep      int       `json:"current_step"`
	Workers          int       `json:"workers"`
	MockDSS          bool      `json:"mock_dss"`
	ResetDB          bool      `json:"reset_db"`
	Status           string    `json:"status"` // "running", "completed", "cancelled", "failed"
	Error            string    `json:"error,omitempty"`
	StartedAt        time.Time `json:"started_at"`
	FinishedAt       time.Time `json:"finished_at,omitempty"`
}

// StepRecord mirrors one step row in <scenario>_summary.json / <scenario>_steps.csv.
type StepRecord struct {
	Step                    int     `json:"step"`
	Epoch                   int64   `json:"epoch"`
	ISOTime                 string  `json:"iso_time"`
	Scenario                string  `json:"scenario"`
	Feeder                  string  `json:"feeder"`
	ScheduledEvents         int     `json:"scheduled_events"`
	DREvents                int     `json:"dr_events"`
	BusMinPU                float64 `json:"bus_min_pu"`
	BusAvgPU                float64 `json:"bus_avg_pu"`
	BusMaxPU                float64 `json:"bus_max_pu"`
	LossesKW                float64 `json:"losses_kw"`
	ScheduledKWh            float64 `json:"scheduled_kwh"`
	VerifiedKWh             float64 `json:"verified_kwh"`
	VerifiedKVarh           float64 `json:"verified_kvarh"`
	TotalQKVar              float64 `json:"total_q_kvar"`
	CumulativeBillCreditUSD float64 `json:"cumulative_bill_credit_usd"`
	CumulativePPYCreditUSD  float64 `json:"cumulative_ppy_credit_usd"`
	HTTPRequests            int     `json:"http_requests"`
	HTTPErrors              int     `json:"http_errors"`
	HTTPP50Ms               float64 `json:"http_p50_ms"`
	HTTPP95Ms               float64 `json:"http_p95_ms"`
	HTTPMaxMs               float64 `json:"http_max_ms"`
	HTTPStatusCounts        string  `json:"http_status_counts"`
}

// DERRecord mirrors one per-DER verification & settlement record in <scenario>_summary.json.
type DERRecord struct {
	DERID           string  `json:"der_id"`
	LFDI            string  `json:"lfdi"`
	SFDI            string  `json:"sfdi"`
	Bus             string  `json:"bus"`
	DERType         string  `json:"der_type"`
	KV              float64 `json:"kv"`
	RatedKW         float64 `json:"rated_kw"`
	RatedKVar       float64 `json:"rated_kvar"`
	ScheduledKWh    float64 `json:"scheduled_kwh"`
	VerifiedKWh     float64 `json:"verified_kwh"`
	VerifiedKVarh   float64 `json:"verified_kvarh"`
	ComplianceRatio float64 `json:"compliance_ratio"`
	BillCreditUSD   float64 `json:"bill_credit_usd"`
	PPYCreditUSD    float64 `json:"ppy_credit_usd"`
}

// RunSummary mirrors <scenario>_summary.json emitted by scripts/egot_sim.py.
type RunSummary struct {
	Mode              string               `json:"mode"`
	Scenario          string               `json:"scenario"`
	Feeder            string               `json:"feeder"`
	DSSFile           string               `json:"dss_file"`
	DefaultKV         float64              `json:"default_kv"`
	DERCount          int                  `json:"der_count"`
	Steps             int                  `json:"steps"`
	StepSeconds       int                  `json:"step_seconds"`
	Workers           int                  `json:"workers"`
	BusVoltagesPU     map[string]float64   `json:"bus_voltages_pu"`
	StepBusVoltagesPU []map[string]float64 `json:"step_bus_voltages_pu"`
	DERRecords        []DERRecord          `json:"der_records"`
	StepRecords       []StepRecord         `json:"step_records"`
}

// PrivacyPhaseRow mirrors one phase entry in privacy_report.json.
type PrivacyPhaseRow struct {
	Phase                   string   `json:"phase"`
	SEPResources            []string `json:"sep_resources"`
	EndpointCount           int      `json:"endpoint_count"`
	EndpointsHit            []string `json:"endpoints_hit"`
	RequestCount            int      `json:"request_count"`
	ReqBytes                int64    `json:"req_bytes"`
	RespBytes               int64    `json:"resp_bytes"`
	TotalBytes              int64    `json:"total_bytes"`
	P50Ms                   float64  `json:"p50_ms"`
	P95Ms                   float64  `json:"p95_ms"`
	ExposedFields           []string `json:"exposed_fields"`
	WithheldFields          []string `json:"withheld_fields"`
	ExposedFieldCount       int      `json:"exposed_field_count"`
	WithheldFieldCount      int      `json:"withheld_field_count"`
	ExposedVsWithheldRatio  float64  `json:"exposed_vs_withheld_ratio"`
	WithheldProtectionRatio float64  `json:"withheld_protection_ratio"`
}

// PrivacyOutlierDER identifies a DER standing out in a singleton equivalence class or energy z-score.
type PrivacyOutlierDER struct {
	DERID       string   `json:"der_id"`
	VerifiedKWh float64  `json:"verified_kwh"`
	Reasons     []string `json:"reasons"`
}

// PrivacyEquivalenceStats holds k-anonymity and crowd-blending scores for a fleet.
type PrivacyEquivalenceStats struct {
	DERCount                 int                 `json:"der_count"`
	EquivalenceClassCount    int                 `json:"equivalence_class_count"`
	KMin                     int                 `json:"k_min"`
	KMedian                  float64             `json:"k_median"`
	KMean                    float64             `json:"k_mean"`
	KMax                     int                 `json:"k_max"`
	ShannonEntropyBits       float64             `json:"shannon_entropy_bits"`
	WithinClassAnonymityBits float64             `json:"within_class_anonymity_bits"`
	CrowdBlendingScore       float64             `json:"crowd_blending_score"`
	ClassSizes               []int               `json:"class_sizes"`
	OutlierDERs              []PrivacyOutlierDER `json:"outlier_ders"`
	SingletonOutlierCount    int                 `json:"singleton_outlier_count"`
}

// PrivacyRawVsESI summarizes distinguishability reduction across the IEEE 2030.5 ESI boundary.
type PrivacyRawVsESI struct {
	RawEquivalenceClasses int     `json:"raw_equivalence_classes"`
	ESIEquivalenceClasses int     `json:"esi_equivalence_classes"`
	ClassCollapseRatio    float64 `json:"class_collapse_ratio"`
	RawKMin               int     `json:"raw_k_min"`
	ESIKMin               int     `json:"esi_k_min"`
	KMinGain              int     `json:"k_min_gain"`
	RawKMedian            float64 `json:"raw_k_median"`
	ESIKMedian            float64 `json:"esi_k_median"`
	KMedianGain           float64 `json:"k_median_gain"`
	RawEntropyBits        float64 `json:"raw_entropy_bits"`
	ESIEntropyBits        float64 `json:"esi_entropy_bits"`
	EntropyReductionBits  float64 `json:"entropy_reduction_bits"`
	RawOutliers           int     `json:"raw_outliers"`
	ESIOutliers           int     `json:"esi_outliers"`
}

// PrivacyTotals aggregates fleet-wide wire and SEP2 field exposure totals.
type PrivacyTotals struct {
	UniqueEndpoints      int     `json:"unique_endpoints"`
	TotalRequests        int     `json:"total_requests"`
	TotalBytes           int64   `json:"total_bytes"`
	OverallP50Ms         float64 `json:"overall_p50_ms"`
	OverallP95Ms         float64 `json:"overall_p95_ms"`
	TotalExposedFields   int     `json:"total_exposed_fields"`
	TotalWithheldFields  int     `json:"total_withheld_fields"`
	OverallExposureRatio float64 `json:"overall_exposure_ratio"`
	OverallWithheldRatio float64 `json:"overall_withheld_ratio"`
}

// PrivacyReport mirrors data/runs/<runID>/privacy_report.json produced by scripts/analyze_privacy.py.
type PrivacyReport struct {
	RunID                         string                  `json:"run_id"`
	Scenario                      string                  `json:"scenario"`
	Feeder                        string                  `json:"feeder"`
	DERCount                      int                     `json:"der_count"`
	Steps                         int                     `json:"steps"`
	StepSeconds                   int                     `json:"step_seconds"`
	Totals                        PrivacyTotals           `json:"totals"`
	PhaseExposure                 []PrivacyPhaseRow       `json:"phase_exposure"`
	ESICrowdBlending              PrivacyEquivalenceStats `json:"esi_crowd_blending"`
	RawPhysicalDistinguishability PrivacyEquivalenceStats `json:"raw_physical_distinguishability"`
	RawVsESIComparison            PrivacyRawVsESI         `json:"raw_vs_esi_comparison"`
}

// RunDetail aggregates RunMeta, optional completed RunSummary, PrivacyReport, and recent log lines.
type RunDetail struct {
	Meta                RunMeta        `json:"meta"`
	Summary             *RunSummary    `json:"summary,omitempty"`
	SummaryPath         string         `json:"summary_path,omitempty"`
	CSVPath             string         `json:"csv_path,omitempty"`
	TrafficStatsPath    string         `json:"traffic_stats_path,omitempty"`
	Privacy             *PrivacyReport `json:"privacy,omitempty"`
	PrivacyReportPath   string         `json:"privacy_report_path,omitempty"`
	PrivacyTableTexPath string         `json:"privacy_table_tex_path,omitempty"`
	LogLines            []string       `json:"log_lines,omitempty"`
}

// RunEvent is broadcast over SSE during active simulation execution.
type RunEvent struct {
	RunID       string `json:"run_id"`
	Status      string `json:"status"`
	CurrentStep int    `json:"current_step"`
	TotalSteps  int    `json:"total_steps"`
	Line        string `json:"line,omitempty"`
	Error       string `json:"error,omitempty"`
}

// RunManager coordinates single-active-run execution of scripts/egot_sim.py and
// readback of saved runs under data/runs/<runID>/.
type RunManager struct {
	mu          sync.RWMutex
	repoRoot    string
	runsDir     string
	serverURL   string
	operatorURL string
	caPath      string
	configs     *ConfigStore
	traffic     *TrafficBuffer
	resetFn     func() error

	activeMeta   *RunMeta
	activeCancel context.CancelFunc
	activeDone   chan struct{}
	activeLogs   []string

	subMu sync.Mutex
	subs  map[uint64]chan RunEvent
	subID uint64
}

// NewRunManager constructs a RunManager targeting serverURL (https://...) with CA at caPath.
func NewRunManager(
	repoRoot string,
	serverURL string,
	caPath string,
	configs *ConfigStore,
	resetFn func() error,
) *RunManager {
	return &RunManager{
		repoRoot:    repoRoot,
		runsDir:     filepath.Join(repoRoot, "data", "runs"),
		serverURL:   strings.TrimRight(serverURL, "/"),
		operatorURL: "http://127.0.0.1:8080",
		caPath:      caPath,
		configs:     configs,
		resetFn:     resetFn,
		subs:        make(map[uint64]chan RunEvent),
	}
}

// SetTrafficBuffer attaches the mTLS server TrafficBuffer so completed runs
// automatically persist authoritative traffic_stats.json snapshots.
func (rm *RunManager) SetTrafficBuffer(tb *TrafficBuffer) {
	rm.mu.Lock()
	rm.traffic = tb
	rm.mu.Unlock()
}

// IsRunning reports whether a simulation run is currently in flight.
func (rm *RunManager) IsRunning() bool {
	rm.mu.RLock()
	defer rm.mu.RUnlock()
	return rm.activeMeta != nil && rm.activeMeta.Status == "running"
}

// ActiveRun returns a snapshot of the currently running simulation, if any.
func (rm *RunManager) ActiveRun() (*RunMeta, []string) {
	rm.mu.RLock()
	defer rm.mu.RUnlock()
	if rm.activeMeta == nil {
		return nil, nil
	}
	cp := *rm.activeMeta
	logs := append([]string(nil), rm.activeLogs...)
	return &cp, logs
}

// Subscribe registers an SSE listener channel for live run progress events.
func (rm *RunManager) Subscribe() (<-chan RunEvent, func()) {
	ch := make(chan RunEvent, 64)
	rm.subMu.Lock()
	rm.subID++
	id := rm.subID
	rm.subs[id] = ch
	rm.subMu.Unlock()

	cancel := func() {
		rm.subMu.Lock()
		if existing, ok := rm.subs[id]; ok {
			delete(rm.subs, id)
			close(existing)
		}
		rm.subMu.Unlock()
	}
	return ch, cancel
}

func (rm *RunManager) broadcast(ev RunEvent) {
	rm.subMu.Lock()
	for _, ch := range rm.subs {
		select {
		case ch <- ev:
		default:
		}
	}
	rm.subMu.Unlock()
}

// StartRun validates req, optionally performs a clean-slate DB reset, snapshots the
// topology JSON into data/runs/<runID>/, and launches scripts/egot_sim.py asynchronously.
func (rm *RunManager) StartRun(req RunRequest) (*RunMeta, error) {
	scenario := strings.ToLower(strings.TrimSpace(req.Scenario))
	if scenario == "" {
		scenario = "eim"
	}
	if !ValidScenarios[scenario] {
		return nil, fmt.Errorf("unsupported scenario %q", req.Scenario)
	}

	absDSS, relDSS, err := rm.configs.ResolveFeederDSS(req.FeederDSS)
	if err != nil {
		return nil, err
	}
	topoDoc, relTopo, err := rm.configs.LoadTopology(req.TopologyPath)
	if err != nil {
		return nil, err
	}
	if len(topoDoc.DERs) == 0 {
		return nil, errors.New("active topology has 0 DERs configured")
	}

	// Validate the exact document that will be snapshotted, before resetting state.
	if err := rm.configs.ValidateManifest(topoDoc); err != nil {
		return nil, fmt.Errorf("invalid topology manifest: %w", err)
	}
	stepSec := req.StepSeconds
	if stepSec <= 0 {
		stepSec = 300
	}
	mupPostRate := req.MUPPostRate
	if mupPostRate <= 0 {
		mupPostRate = 3600
	}
	steps := req.Steps
	if steps <= 0 {
		steps = 4
	}
	workers := req.Workers
	if workers <= 0 {
		workers = 4
	}

	rm.mu.Lock()
	if rm.activeMeta != nil && rm.activeMeta.Status == "running" {
		rm.mu.Unlock()
		return nil, ErrRunAlreadyActive
	}

	if req.ResetDB && rm.resetFn != nil {
		if rErr := rm.resetFn(); rErr != nil {
			rm.mu.Unlock()
			return nil, fmt.Errorf("pre-run DB reset: %w", rErr)
		}
	}

	now := time.Now().UTC()
	var suffix [2]byte
	_, _ = rand.Read(suffix[:])
	runID := fmt.Sprintf("%s-%s-%s", now.Format("20060102-150405"), scenario, hex.EncodeToString(suffix[:]))
	runDir := filepath.Join(rm.runsDir, runID)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		rm.mu.Unlock()
		return nil, fmt.Errorf("create run dir: %w", err)
	}

	// Snapshot topology JSON with absolute cert/key paths resolved relative to repoRoot
	// so the snapshot remains self-consistent inside data/runs/<runID>/.
	snapDoc := *topoDoc
	snapDoc.DERs = make(map[string]DERSpec, len(topoDoc.DERs))
	for id, sp := range topoDoc.DERs {
		if !filepath.IsAbs(sp.Cert) {
			sp.Cert = filepath.Join(rm.repoRoot, filepath.FromSlash(sp.Cert))
		}
		if !filepath.IsAbs(sp.Key) {
			sp.Key = filepath.Join(rm.repoRoot, filepath.FromSlash(sp.Key))
		}
		snapDoc.DERs[id] = sp
	}
	snapPath := filepath.Join(runDir, "topology_snapshot.json")
	snapBytes, err := json.MarshalIndent(snapDoc, "", "  ")
	if err != nil {
		rm.mu.Unlock()
		return nil, fmt.Errorf("encode topology snapshot: %w", err)
	}
	if err := os.WriteFile(snapPath, append(snapBytes, '\n'), 0o644); err != nil {
		rm.mu.Unlock()
		return nil, fmt.Errorf("write topology snapshot: %w", err)
	}

	label := strings.TrimSpace(req.Label)
	if label == "" {
		label = fmt.Sprintf("%s on %s (%d×%ds)", strings.ToUpper(scenario), topoDoc.Feeder, steps, stepSec)
	}

	meta := &RunMeta{
		RunID:            runID,
		Label:            label,
		Scenario:         scenario,
		Feeder:           topoDoc.Feeder,
		FeederDSS:        relDSS,
		TopologyPath:     relTopo,
		TopologySnapshot: "topology_snapshot.json",
		StepSeconds:      stepSec,
		MUPPostRate:      mupPostRate,
		Steps:            steps,
		CurrentStep:      0,
		Workers:          workers,
		MockDSS:          req.MockDSS,
		ResetDB:          req.ResetDB,
		Status:           "running",
		StartedAt:        now,
	}
	_ = writeRunMeta(runDir, meta)

	ctx, cancel := context.WithTimeout(context.Background(), 24*time.Hour)
	rm.activeMeta = meta
	rm.activeCancel = cancel
	done := make(chan struct{})
	rm.activeDone = done
	rm.activeLogs = nil
	metaCopy := *meta
	rm.mu.Unlock()

	go func() {
		defer close(done)
		defer cancel()
		rm.executeProcess(ctx, runDir, absDSS, snapPath, req.PowerKW, meta)
	}()
	return &metaCopy, nil
}

// StopRun cancels the active simulation run if one is running.
func (rm *RunManager) StopRun() bool {
	rm.mu.Lock()
	cancel, done := rm.activeCancel, rm.activeDone
	running := rm.activeMeta != nil && rm.activeMeta.Status == "running"
	rm.mu.Unlock()
	if running && cancel != nil {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
		return true
	}
	return false
}

func (rm *RunManager) executeProcess(
	ctx context.Context,
	runDir string,
	absDSS string,
	snapPath string,
	powerKW *float64,
	meta *RunMeta,
) {
	scriptPath := filepath.Join(rm.repoRoot, "scripts", "egot_sim.py")
	caAbs := rm.caPath
	if !filepath.IsAbs(caAbs) {
		caAbs = filepath.Join(rm.repoRoot, filepath.FromSlash(caAbs))
	}

	postRate := meta.MUPPostRate
	if postRate <= 0 {
		postRate = 3600
	}

	args := []string{
		scriptPath,
		"--mode", "live",
		"--dss", absDSS,
		"--server", rm.serverURL,
		"--operator-url", rm.operatorURL,
		"--ca", caAbs,
		"--topology", snapPath,
		"--scenario", meta.Scenario,
		"--step-seconds", strconv.Itoa(meta.StepSeconds),
		"--mup-post-rate", strconv.Itoa(postRate),
		"--steps", strconv.Itoa(meta.Steps),
		"--workers", strconv.Itoa(meta.Workers),
		"--out-dir", runDir,
	}
	if meta.MockDSS {
		args = append(args, "--mock-dss")
	}
	if powerKW != nil {
		args = append(args, "--power-kw", fmt.Sprintf("%.4f", *powerKW))
	}

	logFile, err := os.Create(filepath.Join(runDir, "run.log"))
	if err != nil {
		rm.finishRun(runDir, meta, "failed", err.Error())
		return
	}
	var logErr error
	writer := &lineWriter{emit: func(line string) {
		if logErr == nil {
			_, logErr = fmt.Fprintln(logFile, line)
		}
		curStep := 0
		if m := stepProgressRe.FindStringSubmatch(line); len(m) == 3 {
			if v, err := strconv.Atoi(m[1]); err == nil {
				curStep = v
			}
		}
		rm.mu.Lock()
		if curStep > meta.CurrentStep {
			meta.CurrentStep = curStep
		}
		if len(rm.activeLogs) >= 300 {
			rm.activeLogs = rm.activeLogs[1:]
		}
		rm.activeLogs = append(rm.activeLogs, line)
		stepSnap := meta.CurrentStep
		totalSnap := meta.Steps
		rm.mu.Unlock()

		rm.broadcast(RunEvent{
			RunID:       meta.RunID,
			Status:      "running",
			CurrentStep: stepSnap,
			TotalSteps:  totalSnap,
			Line:        line,
		})
	}}
	bin, waitErr := uvExecutable()
	if waitErr == nil {
		waitErr = supervise(ctx, rm.repoRoot, bin, args, writer, writer, "", nil)
	}
	if len(writer.line) > 0 {
		writer.flush()
	}
	waitErr = errors.Join(waitErr, logErr, logFile.Close())

	if ctx.Err() == context.Canceled {
		rm.finishRun(runDir, meta, "cancelled", "cancelled by user")
		return
	}
	if waitErr != nil {
		rm.finishRun(runDir, meta, "failed", waitErr.Error())
		return
	}
	rm.postProcessCompletedRun(ctx, runDir, meta)
	rm.finishRun(runDir, meta, "completed", "")
}

func (rm *RunManager) postProcessCompletedRun(ctx context.Context, runDir string, meta *RunMeta) {
	rm.mu.RLock()
	tb := rm.traffic
	rm.mu.RUnlock()

	if tb != nil {
		snap := tb.SnapshotSince(meta.StartedAt, meta.RunID)
		if snap.TotalRequests > 0 {
			if b, err := json.MarshalIndent(snap, "", "  "); err == nil {
				_ = os.WriteFile(filepath.Join(runDir, "traffic_stats.json"), append(b, '\n'), 0o644)
			}
		}
	}

	analyzer := filepath.Join(rm.repoRoot, "scripts", "analyze_privacy.py")
	if _, err := os.Stat(analyzer); err == nil {
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if _, err := runPython(cctx, rm.repoRoot, analyzer, "--run-dir", runDir); err != nil {
			slog.Warn("privacy analysis failed", "error", err)
		}
	}
}

func (rm *RunManager) finishRun(runDir string, meta *RunMeta, status, errMsg string) {
	rm.mu.Lock()
	meta.Status = status
	meta.Error = errMsg
	if status == "completed" {
		meta.CurrentStep = meta.Steps
	}
	meta.FinishedAt = time.Now().UTC()
	_ = writeRunMeta(runDir, meta)
	stepSnap := meta.CurrentStep
	totalSnap := meta.Steps
	runID := meta.RunID
	rm.activeCancel = nil
	rm.mu.Unlock()

	rm.broadcast(RunEvent{
		RunID:       runID,
		Status:      status,
		CurrentStep: stepSnap,
		TotalSteps:  totalSnap,
		Error:       errMsg,
	})
}

func writeRunMeta(runDir string, meta *RunMeta) error {
	b, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := filepath.Join(runDir, "run_meta.json.tmp")
	dst := filepath.Join(runDir, "run_meta.json")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// RunDir validates runID and returns its absolute directory path under data/runs/.
func (rm *RunManager) RunDir(runID string) (string, error) {
	runID = strings.TrimSpace(runID)
	if !safeIDPattern.MatchString(runID) {
		return "", fmt.Errorf("invalid run ID %q", runID)
	}
	runDir := filepath.Join(rm.runsDir, runID)
	if st, err := os.Stat(runDir); err != nil || !st.IsDir() {
		return "", fmt.Errorf("run %s not found", runID)
	}
	return runDir, nil
}

// ListRuns returns all saved runs under data/runs/ ordered newest-first.
func (rm *RunManager) ListRuns() []RunMeta {
	entries, err := os.ReadDir(rm.runsDir)
	if err != nil {
		return nil
	}
	var runs []RunMeta
	for _, ent := range entries {
		if !ent.IsDir() || !safeIDPattern.MatchString(ent.Name()) {
			continue
		}
		metaPath := filepath.Join(rm.runsDir, ent.Name(), "run_meta.json")
		data, rErr := os.ReadFile(metaPath)
		if rErr != nil {
			continue
		}
		var m RunMeta
		if json.Unmarshal(data, &m) == nil && m.RunID != "" {
			runs = append(runs, m)
		}
	}
	sort.Slice(runs, func(i, j int) bool {
		return runs[i].StartedAt.After(runs[j].StartedAt)
	})
	return runs
}

// LoadRun reads run_meta.json, <scenario>_summary.json, privacy_report.json, and run.log for runID.
func (rm *RunManager) LoadRun(runID string) (*RunDetail, error) {
	return rm.loadRun(context.Background(), runID)
}

func (rm *RunManager) loadRun(ctx context.Context, runID string) (*RunDetail, error) {
	runID = strings.TrimSpace(runID)
	if !safeIDPattern.MatchString(runID) {
		return nil, fmt.Errorf("invalid run ID %q", runID)
	}
	runDir := filepath.Join(rm.runsDir, runID)
	metaBytes, err := os.ReadFile(filepath.Join(runDir, "run_meta.json"))
	if err != nil {
		return nil, fmt.Errorf("run %s not found: %w", runID, err)
	}
	var meta RunMeta
	if err := json.Unmarshal(metaBytes, &meta); err != nil {
		return nil, fmt.Errorf("decode run_meta.json: %w", err)
	}

	detail := &RunDetail{Meta: meta}
	summaryPath := filepath.Join(runDir, meta.Scenario+"_summary.json")
	if sumBytes, sErr := os.ReadFile(summaryPath); sErr == nil {
		var sum RunSummary
		if json.Unmarshal(sumBytes, &sum) == nil {
			detail.Summary = &sum
			detail.SummaryPath = summaryPath
		}
	}
	csvPath := filepath.Join(runDir, meta.Scenario+"_steps.csv")
	if _, cErr := os.Stat(csvPath); cErr == nil {
		detail.CSVPath = csvPath
	}
	trafficPath := filepath.Join(runDir, "traffic_stats.json")
	if _, tErr := os.Stat(trafficPath); tErr == nil {
		detail.TrafficStatsPath = trafficPath
	}

	privPath := filepath.Join(runDir, "privacy_report.json")
	if _, pErr := os.Stat(privPath); pErr != nil && meta.Status == "completed" && detail.Summary != nil {
		analyzer := filepath.Join(rm.repoRoot, "scripts", "analyze_privacy.py")
		if _, aErr := os.Stat(analyzer); aErr == nil {
			cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			if _, err := runPython(cctx, rm.repoRoot, analyzer, "--run-dir", runDir); err != nil {
				slog.Warn("privacy analysis failed", "error", err)
			}
		}
	}
	if privBytes, pErr := os.ReadFile(privPath); pErr == nil {
		var pr PrivacyReport
		if json.Unmarshal(privBytes, &pr) == nil {
			detail.Privacy = &pr
			detail.PrivacyReportPath = privPath
		}
	}
	texPath := filepath.Join(runDir, "privacy_table.tex")
	if _, txErr := os.Stat(texPath); txErr == nil {
		detail.PrivacyTableTexPath = texPath
	}

	if f, err := os.Open(filepath.Join(runDir, "run.log")); err == nil {
		defer f.Close()
		const maxTail = 2 << 20
		if st, err := f.Stat(); err == nil && st.Size() > maxTail {
			_, _ = f.Seek(-maxTail, io.SeekEnd)
		}
		logBytes, _ := io.ReadAll(io.LimitReader(f, maxTail))
		lines := strings.Split(strings.TrimRight(string(logBytes), "\n"), "\n")
		if len(lines) > 200 {
			lines = lines[len(lines)-200:]
		}
		detail.LogLines = lines
	}
	return detail, nil
}
