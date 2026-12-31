package webui

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ExplorerParamSpec mirrors one parameter schema item emitted by scripts/explore_service.py --list-schema.
type ExplorerParamSpec struct {
	Key         string  `json:"key"`
	Label       string  `json:"label"`
	Group       string  `json:"group"`
	Type        string  `json:"type"`
	Min         float64 `json:"min"`
	Max         float64 `json:"max"`
	Step        float64 `json:"step"`
	Default     float64 `json:"default"`
	Unit        string  `json:"unit"`
	Description string  `json:"description,omitempty"`
}

// ExplorerAlgorithmSchema describes one registered Python grid service algorithm.
type ExplorerAlgorithmSchema struct {
	ID             string              `json:"id"`
	Name           string              `json:"name"`
	Subtitle       string              `json:"subtitle"`
	ObjectiveLabel string              `json:"objective_label"`
	Params         []ExplorerParamSpec `json:"params"`
}

// ExplorerSchemaPayload is the JSON envelope returned by GET /ui/api/explorer/schema.
type ExplorerSchemaPayload struct {
	Algorithms []ExplorerAlgorithmSchema `json:"algorithms"`
	Configs    []ExplorerSavedConfig     `json:"configs"`
}

// ExplorerSavedConfig persists a named parameter configuration per algorithm in data/explorer/configs.json.
type ExplorerSavedConfig struct {
	ID          string             `json:"id"`
	AlgorithmID string             `json:"algorithm_id"`
	Name        string             `json:"name"`
	Params      map[string]float64 `json:"params"`
	UpdatedAt   time.Time          `json:"updated_at"`
}

// ExplorerRunRequest is the JSON request body accepted by POST /ui/api/explorer/run.
type ExplorerRunRequest struct {
	Algorithm   string             `json:"algorithm"`
	Params      map[string]float64 `json:"params"`
	FeederDSS   string             `json:"feeder_dss"`
	FleetConfig string             `json:"fleet_config"`
	Steps       int                `json:"steps"`
	StepSeconds int                `json:"step_seconds"`
}

// ExplorerRunnerFunc allows unit tests to mock explore_service.py execution.
type ExplorerRunnerFunc func(ctx context.Context, args []string) ([]byte, error)

// ExplorerManager manages schema caching, headless OpenDSS execution, and saved
// algorithm weight configurations for /ui/explorer.
type ExplorerManager struct {
	mu          sync.RWMutex
	repoRoot    string
	configs     *ConfigStore
	storePath   string
	schemaCache []ExplorerAlgorithmSchema
	runner      ExplorerRunnerFunc
}

// NewExplorerManager constructs an ExplorerManager rooted at repoRoot.
func NewExplorerManager(repoRoot string, configs *ConfigStore) *ExplorerManager {
	return &ExplorerManager{
		repoRoot:  repoRoot,
		configs:   configs,
		storePath: filepath.Join(repoRoot, "data", "explorer", "configs.json"),
	}
}

// SetRunner injects a mock command runner for Go unit tests.
func (em *ExplorerManager) SetRunner(fn ExplorerRunnerFunc) {
	em.mu.Lock()
	em.runner = fn
	em.schemaCache = nil
	em.mu.Unlock()
}

func (em *ExplorerManager) execExploreScript(ctx context.Context, args []string) ([]byte, error) {
	em.mu.RLock()
	runner := em.runner
	em.mu.RUnlock()
	if runner != nil {
		return runner(ctx, args)
	}

	scriptPath := filepath.Join(em.repoRoot, "scripts", "explore_service.py")
	fullArgs := append([]string{scriptPath}, args...)
	cmd := uvPythonCommand(ctx, em.repoRoot, fullArgs...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("explore_service.py failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// GetSchemas returns the auto-discovered Python PARAM_SCHEMA list, caching it in memory unless refresh is true.
func (em *ExplorerManager) GetSchemas(ctx context.Context, refresh bool) ([]ExplorerAlgorithmSchema, error) {
	if !refresh {
		em.mu.RLock()
		if len(em.schemaCache) > 0 {
			out := append([]ExplorerAlgorithmSchema(nil), em.schemaCache...)
			em.mu.RUnlock()
			return out, nil
		}
		em.mu.RUnlock()
	}

	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	raw, err := em.execExploreScript(cctx, []string{"--list-schema"})
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Algorithms []ExplorerAlgorithmSchema `json:"algorithms"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("parse explorer schema JSON: %w", err)
	}
	if len(parsed.Algorithms) == 0 {
		return nil, errors.New("explore_service.py returned 0 algorithms")
	}

	em.mu.Lock()
	em.schemaCache = parsed.Algorithms
	out := append([]ExplorerAlgorithmSchema(nil), em.schemaCache...)
	em.mu.Unlock()
	return out, nil
}

// Run executes explore_service.py headlessly and returns its raw JSON horizon trace.
func (em *ExplorerManager) Run(ctx context.Context, req ExplorerRunRequest) (json.RawMessage, error) {
	algoID := strings.TrimSpace(req.Algorithm)
	if algoID == "" {
		algoID = "deconfliction"
	}
	if !safeIDPattern.MatchString(algoID) {
		return nil, fmt.Errorf("invalid algorithm ID %q", algoID)
	}

	steps := req.Steps
	if steps <= 0 {
		steps = 288
	}
	if steps > 1008 {
		steps = 1008
	}
	stepSec := req.StepSeconds
	if stepSec <= 0 {
		stepSec = 300
	}

	paramsMap := req.Params
	if paramsMap == nil {
		paramsMap = map[string]float64{}
	}
	paramsBytes, err := json.Marshal(paramsMap)
	if err != nil {
		return nil, fmt.Errorf("marshal params: %w", err)
	}

	args := []string{
		"--run",
		"--algorithm", algoID,
		"--params-json", string(paramsBytes),
		"--steps", strconv.Itoa(steps),
		"--step-seconds", strconv.Itoa(stepSec),
	}

	if em.configs != nil {
		if dssRef := strings.TrimSpace(req.FeederDSS); dssRef != "" {
			if absDSS, _, rErr := em.configs.ResolveFeederDSS(dssRef); rErr == nil && absDSS != "" {
				args = append(args, "--feeder", absDSS)
			}
		}
		if topoRef := strings.TrimSpace(req.FleetConfig); topoRef != "" && topoRef != "auto" {
			if _, relTopo, tErr := em.configs.LoadTopology(topoRef); tErr == nil && relTopo != "" {
				absTopo := filepath.Join(em.repoRoot, filepath.FromSlash(relTopo))
				args = append(args, "--fleet-config", absTopo)
			}
		}
	}

	cctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()

	raw, err := em.execExploreScript(cctx, args)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(raw)
	if !json.Valid(trimmed) {
		return nil, errors.New("explore_service.py returned invalid JSON")
	}
	return json.RawMessage(trimmed), nil
}

// ListConfigs loads saved explorer configurations, optionally filtered by algorithmID.
func (em *ExplorerManager) ListConfigs(algorithmID string) ([]ExplorerSavedConfig, error) {
	em.mu.RLock()
	defer em.mu.RUnlock()

	all, err := em.readConfigsLocked()
	if err != nil {
		return nil, err
	}
	filter := strings.TrimSpace(algorithmID)
	out := make([]ExplorerSavedConfig, 0, len(all))
	for _, c := range all {
		if filter == "" || c.AlgorithmID == filter {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out, nil
}

// SaveConfig creates or updates a named algorithm parameter configuration.
func (em *ExplorerManager) SaveConfig(cfg ExplorerSavedConfig) (*ExplorerSavedConfig, error) {
	cfg.AlgorithmID = strings.TrimSpace(cfg.AlgorithmID)
	cfg.Name = strings.TrimSpace(cfg.Name)
	if cfg.AlgorithmID == "" || !safeIDPattern.MatchString(cfg.AlgorithmID) {
		return nil, fmt.Errorf("invalid algorithm_id %q", cfg.AlgorithmID)
	}
	if cfg.Name == "" {
		return nil, errors.New("configuration name is required")
	}
	if len(cfg.Name) > 80 {
		cfg.Name = cfg.Name[:80]
	}
	if cfg.Params == nil {
		cfg.Params = map[string]float64{}
	}
	cfg.UpdatedAt = time.Now().UTC()

	em.mu.Lock()
	defer em.mu.Unlock()

	all, err := em.readConfigsLocked()
	if err != nil {
		return nil, err
	}

	// Update existing entry if matching (algorithm_id, name) or matching ID.
	replaced := false
	for i := range all {
		if (cfg.ID != "" && all[i].ID == cfg.ID) ||
			(all[i].AlgorithmID == cfg.AlgorithmID && strings.EqualFold(all[i].Name, cfg.Name)) {
			cfg.ID = all[i].ID
			all[i] = cfg
			replaced = true
			break
		}
	}
	if !replaced {
		if cfg.ID == "" {
			var b [4]byte
			_, _ = rand.Read(b[:])
			cfg.ID = fmt.Sprintf("cfg-%s-%s", cfg.AlgorithmID, hex.EncodeToString(b[:]))
		}
		all = append(all, cfg)
	}

	if err := em.writeConfigsLocked(all); err != nil {
		return nil, err
	}
	saved := cfg
	return &saved, nil
}

func (em *ExplorerManager) readConfigsLocked() ([]ExplorerSavedConfig, error) {
	raw, err := os.ReadFile(em.storePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []ExplorerSavedConfig{}, nil
		}
		return nil, fmt.Errorf("read explorer configs: %w", err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return []ExplorerSavedConfig{}, nil
	}
	var list []ExplorerSavedConfig
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("parse explorer configs: %w", err)
	}
	return list, nil
}

func (em *ExplorerManager) writeConfigsLocked(list []ExplorerSavedConfig) error {
	if err := os.MkdirAll(filepath.Dir(em.storePath), 0o755); err != nil {
		return fmt.Errorf("mkdir explorer config dir: %w", err)
	}
	encoded, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	tmpPath := em.storePath + ".tmp"
	if err := os.WriteFile(tmpPath, append(encoded, '\n'), 0o644); err != nil {
		return fmt.Errorf("write explorer configs tmp: %w", err)
	}
	if err := os.Rename(tmpPath, em.storePath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename explorer configs: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Workbench HTTP Handlers for /ui/explorer
// ---------------------------------------------------------------------------

type explorerPageData struct {
	basePageData
	Feeders         []FeederEntry
	DefaultFeeder   string
	TopologyFiles   []string
	DefaultTopology string
}

func (wb *Workbench) handleExplorerPage(w http.ResponseWriter, r *http.Request) {
	feeders := wb.Configs.ListLocalFeeders()
	defaultFeeder := ""
	if len(feeders) > 0 {
		defaultFeeder = feeders[0].RelPath
	}
	topoFiles := wb.Configs.ListTopologyFiles()
	defaultTopo := "auto"
	if len(topoFiles) > 0 {
		defaultTopo = topoFiles[0]
	}

	data := explorerPageData{
		basePageData: wb.newBaseData(
			r,
			"explorer",
			"Grid Service Algorithm Explorer",
			"Headless OpenDSS + dhw-event-gen algorithm sandbox for tuning individual grid services and socially concave multi-service deconfliction.",
		),
		Feeders:         feeders,
		DefaultFeeder:   defaultFeeder,
		TopologyFiles:   topoFiles,
		DefaultTopology: defaultTopo,
	}
	wb.renderPage(w, "explorer", data)
}

func (wb *Workbench) handleExplorerSchemaAPI(w http.ResponseWriter, r *http.Request) {
	refresh := r.URL.Query().Get("refresh") == "1" || r.URL.Query().Get("refresh") == "true"
	schemas, err := wb.Explorer.GetSchemas(r.Context(), refresh)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	configs, err := wb.Explorer.ListConfigs("")
	if err != nil {
		configs = []ExplorerSavedConfig{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(ExplorerSchemaPayload{
		Algorithms: schemas,
		Configs:    configs,
	})
}

func (wb *Workbench) handleExplorerRunAPI(w http.ResponseWriter, r *http.Request) {
	var req ExplorerRunRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid explorer run request: %v", err))
		return
	}
	raw, err := wb.Explorer.Run(r.Context(), req)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}

func (wb *Workbench) handleExplorerConfigsListAPI(w http.ResponseWriter, r *http.Request) {
	algoID := strings.TrimSpace(r.URL.Query().Get("algorithm_id"))
	configs, err := wb.Explorer.ListConfigs(algoID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"configs": configs,
	})
}

func (wb *Workbench) handleExplorerConfigsSaveAPI(w http.ResponseWriter, r *http.Request) {
	var cfg ExplorerSavedConfig
	if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid config payload: %v", err))
		return
	}
	saved, err := wb.Explorer.SaveConfig(cfg)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(saved)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
