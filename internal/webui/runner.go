package webui

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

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

// RunDetail aggregates RunMeta, optional completed RunSummary, and recent log lines.
type RunDetail struct {
	Meta        RunMeta     `json:"meta"`
	Summary     *RunSummary `json:"summary,omitempty"`
	SummaryPath string      `json:"summary_path,omitempty"`
	CSVPath     string      `json:"csv_path,omitempty"`
	LogLines    []string    `json:"log_lines,omitempty"`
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
	mu        sync.RWMutex
	repoRoot  string
	runsDir   string
	serverURL string
	caPath    string
	python    string
	configs   *ConfigStore
	resetFn   func() error

	activeMeta   *RunMeta
	activeCancel context.CancelFunc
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
	py := "python3"
	if envPy := os.Getenv("EGOT_PYTHON"); envPy != "" {
		py = envPy
	}
	return &RunManager{
		repoRoot:  repoRoot,
		runsDir:   filepath.Join(repoRoot, "data", "runs"),
		serverURL: strings.TrimRight(serverURL, "/"),
		caPath:    caPath,
		python:    py,
		configs:   configs,
		resetFn:   resetFn,
		subs:      make(map[uint64]chan RunEvent),
	}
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

	stepSec := req.StepSeconds
	if stepSec <= 0 {
		stepSec = 300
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
	snapBytes, _ := json.MarshalIndent(snapDoc, "", "  ")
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
		Steps:            steps,
		CurrentStep:      0,
		Workers:          workers,
		MockDSS:          req.MockDSS,
		ResetDB:          req.ResetDB,
		Status:           "running",
		StartedAt:        now,
	}
	_ = writeRunMeta(runDir, meta)

	ctx, cancel := context.WithCancel(context.Background())
	rm.activeMeta = meta
	rm.activeCancel = cancel
	rm.activeLogs = nil
	metaCopy := *meta
	rm.mu.Unlock()

	go rm.executeProcess(ctx, runDir, absDSS, snapPath, req.PowerKW, meta)
	return &metaCopy, nil
}

// StopRun cancels the active simulation run if one is running.
func (rm *RunManager) StopRun() bool {
	rm.mu.Lock()
	cancel := rm.activeCancel
	running := rm.activeMeta != nil && rm.activeMeta.Status == "running"
	rm.mu.Unlock()
	if running && cancel != nil {
		cancel()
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

	args := []string{
		scriptPath,
		"--mode", "live",
		"--dss", absDSS,
		"--server", rm.serverURL,
		"--ca", caAbs,
		"--topology", snapPath,
		"--scenario", meta.Scenario,
		"--step-seconds", strconv.Itoa(meta.StepSeconds),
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

	logFile, _ := os.Create(filepath.Join(runDir, "run.log"))
	defer func() {
		if logFile != nil {
			_ = logFile.Close()
		}
	}()

	cmd := exec.CommandContext(ctx, rm.python, args...)
	cmd.Dir = rm.repoRoot
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	startErr := cmd.Start()
	if startErr != nil {
		_ = pw.Close()
		_ = pr.Close()
		rm.finishRun(runDir, meta, "failed", startErr.Error())
		return
	}

	var scanWG sync.WaitGroup
	scanWG.Add(1)
	go func() {
		defer scanWG.Done()
		scanner := bufio.NewScanner(pr)
		for scanner.Scan() {
			line := scanner.Text()
			if logFile != nil {
				_, _ = fmt.Fprintln(logFile, line)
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
		}
	}()

	waitErr := cmd.Wait()
	_ = pw.Close()
	scanWG.Wait()
	_ = pr.Close()

	if ctx.Err() == context.Canceled {
		rm.finishRun(runDir, meta, "cancelled", "cancelled by user")
		return
	}
	if waitErr != nil {
		rm.finishRun(runDir, meta, "failed", waitErr.Error())
		return
	}
	rm.finishRun(runDir, meta, "completed", "")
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

// LoadRun reads run_meta.json, <scenario>_summary.json, and run.log for runID.
func (rm *RunManager) LoadRun(runID string) (*RunDetail, error) {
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
	if logBytes, lErr := os.ReadFile(filepath.Join(runDir, "run.log")); lErr == nil {
		lines := strings.Split(strings.TrimRight(string(logBytes), "\n"), "\n")
		if len(lines) > 200 {
			lines = lines[len(lines)-200:]
		}
		detail.LogLines = lines
	}
	return detail, nil
}
