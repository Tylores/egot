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
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
	ConfigError string                    `json:"config_error,omitempty"`
	Algorithms  []ExplorerAlgorithmSchema `json:"algorithms"`
	Configs     []ExplorerSavedConfig     `json:"configs"`
}

// ExplorerSavedConfig persists a named parameter configuration per algorithm in data/explorer/configs.json.
type ExplorerSavedConfig struct {
	Version     int            `json:"version"`
	ID          string         `json:"id"`
	AlgorithmID string         `json:"algorithm_id"`
	Name        string         `json:"name"`
	Params      explorerParams `json:"params"`
	UpdatedAt   time.Time      `json:"updated_at"`
}

// ExplorerRunRequest is the JSON request body accepted by POST /ui/api/explorer/run.
type ExplorerRunRequest struct {
	Algorithm   string         `json:"algorithm"`
	Params      explorerParams `json:"params"`
	FeederDSS   string         `json:"feeder_dss"`
	FleetConfig string         `json:"fleet_config"`
	Steps       int            `json:"steps"`
	StepSeconds int            `json:"step_seconds"`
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
	version     string
	discovery   *schemaDiscovery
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
	return runPython(ctx, em.repoRoot, fullArgs...)
}

// Reject missing/null numeric fields instead of interpreting them as zero.
func (p *ExplorerParamSpec) UnmarshalJSON(data []byte) error {
	type spec ExplorerParamSpec
	var item struct {
		*spec
		Min     *float64 `json:"min"`
		Max     *float64 `json:"max"`
		Step    *float64 `json:"step"`
		Default *float64 `json:"default"`
	}
	item.spec = (*spec)(p)
	if err := json.Unmarshal(data, &item); err != nil {
		return err
	}
	if item.Min == nil || item.Max == nil || item.Step == nil || item.Default == nil {
		return fmt.Errorf("missing numeric bounds, step or default for %q", p.Key)
	}
	p.Min, p.Max, p.Step, p.Default = *item.Min, *item.Max, *item.Step, *item.Default
	return nil
}

var explorerKey = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]*$`)

func validateSchemas(schemas []ExplorerAlgorithmSchema) error {
	if len(schemas) == 0 {
		return errors.New("empty Explorer schema")
	}
	ids := map[string]bool{}
	for _, a := range schemas {
		canonical := strings.ReplaceAll(strings.ToLower(a.ID), "-", "_")
		if !explorerKey.MatchString(a.ID) || ids[canonical] || strings.TrimSpace(a.Name) == "" || a.Params == nil {
			return fmt.Errorf("invalid or duplicate algorithm %q", a.ID)
		}
		ids[canonical] = true
		keys := map[string]bool{}
		for _, p := range a.Params {
			if !explorerKey.MatchString(p.Key) || keys[p.Key] {
				return fmt.Errorf("%s: invalid or duplicate parameter %q", a.ID, p.Key)
			}
			keys[p.Key] = true
			if p.Type != "float" && p.Type != "int" {
				return fmt.Errorf("%s.%s: unsupported type %q", a.ID, p.Key, p.Type)
			}
			for _, v := range []float64{p.Min, p.Max, p.Step, p.Default} {
				if math.IsNaN(v) || math.IsInf(v, 0) {
					return fmt.Errorf("%s.%s: non-finite parameter schema", a.ID, p.Key)
				}
				if p.Type == "int" && (math.Trunc(v) != v || math.Abs(v) > 1<<53-1) {
					return fmt.Errorf("%s.%s: expected safe integers", a.ID, p.Key)
				}
			}
			if p.Min > p.Max || p.Step <= 0 || p.Default < p.Min || p.Default > p.Max || (p.Max-p.Min)/p.Step > 1<<52 {
				return fmt.Errorf("%s.%s: invalid range, step or default", a.ID, p.Key)
			}
		}
	}
	return nil
}

// Same origin, decimal tie tolerance and precision as snap() in explorer.js.
func (p ExplorerParamSpec) snap(v float64) float64 {
	last := math.Floor((p.Max-p.Min)/p.Step + 1e-10)
	n := math.Min(last, math.Floor((v-p.Min)/p.Step+0.5+1e-10))
	x := p.Min + n*p.Step
	if rounded, err := strconv.ParseFloat(strconv.FormatFloat(x, 'g', 15, 64), 64); err == nil {
		x = rounded
	}
	return math.Max(p.Min, math.Min(p.Max, x))
}

func validatedParams(schemas []ExplorerAlgorithmSchema, id string, values map[string]float64) (map[string]float64, error) {
	for _, a := range schemas {
		if a.ID != id {
			continue
		}
		out := make(map[string]float64, len(a.Params))
		for _, p := range a.Params {
			v, ok := values[p.Key]
			if !ok {
				v = p.Default
			}
			if math.IsNaN(v) || math.IsInf(v, 0) || v < p.Min || v > p.Max {
				return nil, fmt.Errorf("%s.%s must be in [%g,%g]", id, p.Key, p.Min, p.Max)
			}
			out[p.Key] = p.snap(v)
		}
		for k := range values {
			if _, ok := out[k]; !ok {
				return nil, fmt.Errorf("unknown parameter %s.%s", id, k)
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("unknown algorithm %q", id)
}

type schemaDiscovery struct {
	done    chan struct{}
	schemas []ExplorerAlgorithmSchema
	err     error
}

func (em *ExplorerManager) schemaVersion() string {
	paths, _ := filepath.Glob(filepath.Join(em.repoRoot, "scripts/services/*.py"))
	var key strings.Builder
	for _, path := range append(paths, filepath.Join(em.repoRoot, "scripts/explore_service.py")) {
		if fi, err := os.Stat(path); err == nil {
			fmt.Fprintf(&key, "%s:%d:%d;", path, fi.ModTime().UnixNano(), fi.Size())
		}
	}
	return key.String()
}

func cloneSchemas(src []ExplorerAlgorithmSchema) []ExplorerAlgorithmSchema {
	out := slices.Clone(src)
	for i := range out {
		out[i].Params = slices.Clone(out[i].Params)
	}
	return out
}

// A refresh joins any current discovery. Only a successful, validated schema
// is cached. A disconnected waiter never blocks the other callers.
func (em *ExplorerManager) GetSchemas(ctx context.Context, refresh bool) ([]ExplorerAlgorithmSchema, error) {
	version := em.schemaVersion()
	em.mu.Lock()
	if f := em.discovery; f != nil {
		em.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-f.done:
			if errors.Is(f.err, context.Canceled) && ctx.Err() == nil {
				return em.GetSchemas(ctx, false)
			}
			return cloneSchemas(f.schemas), f.err
		}
	}
	if !refresh && em.schemaCache != nil && version == em.version {
		out := cloneSchemas(em.schemaCache)
		em.mu.Unlock()
		return out, nil
	}
	f := &schemaDiscovery{done: make(chan struct{})}
	em.discovery = f
	em.schemaCache = nil
	em.mu.Unlock()

	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	raw, err := em.execExploreScript(cctx, []string{"--list-schema"})
	var parsed ExplorerSchemaPayload
	if err == nil {
		err = json.Unmarshal(raw, &parsed)
	}
	if err == nil {
		err = validateSchemas(parsed.Algorithms)
	}
	em.mu.Lock()
	defer em.mu.Unlock()
	if err == nil {
		f.schemas = parsed.Algorithms
		em.schemaCache = f.schemas
		em.version = version
	} else {
		f.err = fmt.Errorf("Explorer schema: %w", err)
	}
	em.discovery = nil
	close(f.done)
	return cloneSchemas(f.schemas), f.err
}

var errSelection = errors.New("invalid Explorer selection")

// The automatic fleet enables DHW in every home. For a saved fleet mirror
// explorer_topology: implicit DER homes get enabled profiles, standalone homes
// without a profile do not. Preserve an explicit false and an omitted enabled.
func explorerDHW(doc *TopologyDoc) (int, int, error) {
	var raw struct {
		Houses map[string]struct {
			Profile *struct {
				Enabled *bool `json:"enabled"`
			} `json:"dhw_profile"`
		} `json:"houses"`
	}
	data, err := os.ReadFile(doc.revisionPath)
	if err != nil {
		return 0, 0, err
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return 0, 0, err
	}
	homes := map[string]bool{}
	for _, dev := range doc.DERs {
		if h := EffectiveDERHouseID(dev); h != "" {
			homes[h] = true
		}
	}
	for hid, h := range raw.Houses {
		if h.Profile != nil {
			homes[hid] = h.Profile.Enabled == nil || *h.Profile.Enabled
		} else if !homes[hid] {
			homes[hid] = false
		}
	}
	count := 0
	for _, v := range homes {
		if v {
			count++
		}
	}
	return count, len(homes), nil
}

// Run resolves every explicit selection before invoking Python.
func (em *ExplorerManager) Run(ctx context.Context, req ExplorerRunRequest) (json.RawMessage, error) {
	req.Algorithm = strings.TrimSpace(req.Algorithm)
	req.FeederDSS = strings.TrimSpace(req.FeederDSS)
	req.FleetConfig = strings.TrimSpace(req.FleetConfig)
	if req.FleetConfig == "" {
		req.FleetConfig = "auto"
	}
	if req.Steps == 0 {
		req.Steps = 288
	}
	if req.StepSeconds == 0 {
		req.StepSeconds = 300
	}
	if req.Steps < 1 || req.Steps > 1008 || req.StepSeconds < 1 || req.StepSeconds > 64800 {
		return nil, fmt.Errorf("%w: invalid horizon or timestep", errSelection)
	}
	var flags []string
	if req.FeederDSS == "synthetic" {
		flags = append(flags, "--synthetic")
	} else {
		if req.FeederDSS == "" || em.configs == nil {
			return nil, fmt.Errorf("%w: choose a feeder or synthetic", errSelection)
		}
		path, rel, err := em.configs.ResolveFeederDSS(req.FeederDSS)
		if err != nil {
			return nil, fmt.Errorf("%w: feeder: %v", errSelection, err)
		}
		req.FeederDSS = rel
		flags = append(flags, "--feeder", path)
	}
	enabled, homes := -1, -1
	var revision string
	if req.FleetConfig != "auto" {
		if em.configs == nil {
			return nil, fmt.Errorf("%w: no topology store", errSelection)
		}
		doc, rel, err := em.configs.LoadTopology(req.FleetConfig)
		if err != nil {
			return nil, fmt.Errorf("%w: topology: %v", errSelection, err)
		}
		enabled, homes, err = explorerDHW(doc)
		if err != nil {
			return nil, fmt.Errorf("%w: topology: %v", errSelection, err)
		}
		revision = doc.revision
		req.FleetConfig = rel
		flags = append(flags, "--fleet-config", doc.revisionPath)
	}
	schemas, err := em.GetSchemas(ctx, false)
	if err != nil {
		return nil, err
	}
	params, err := validatedParams(schemas, req.Algorithm, req.Params)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errSelection, err)
	}
	encoded, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	args := []string{"--run", "--algorithm", req.Algorithm, "--params-json", string(encoded), "--steps", strconv.Itoa(req.Steps), "--step-seconds", strconv.Itoa(req.StepSeconds)}
	cctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	raw, err := em.execExploreScript(cctx, append(args, flags...))
	if err != nil {
		return nil, err
	}
	if revision != "" {
		current, _, err := em.configs.LoadTopology(req.FleetConfig)
		if err != nil || current.revision != revision {
			return nil, fmt.Errorf("%w: topology changed during evaluation, retry", errSelection)
		}
	}
	return explorerResult(raw, req, enabled, homes)
}

// Decoding into interface values rejects non-finite and overflowing numbers
// anywhere in the trace, including optional service-specific extensions.
func explorerResult(raw []byte, req ExplorerRunRequest, enabled, homes int) (json.RawMessage, error) {
	var result map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("invalid Explorer result: %w", err)
	}
	object := func(key string) map[string]any { v, _ := result[key].(map[string]any); return v }
	algo, meta, series, viol := object("algorithm"), object("meta"), object("series"), object("violations")
	text := func(v any) bool { s, _ := v.(string); return strings.TrimSpace(s) != "" }
	count := func(v any) bool { n, ok := v.(float64); return ok && n >= 0 && n == math.Trunc(n) && n <= 1<<53-1 }
	numbers := func(m map[string]any, keys ...string) bool {
		for _, k := range keys {
			v, present := m[k]
			if _, ok := v.(float64); !present || v != nil && !ok {
				return false
			}
		}
		return true
	}
	backend := "opendss"
	if req.FeederDSS == "synthetic" {
		backend = "synthetic_lindistflow"
	}
	solve, ok := meta["solve_sec"].(float64)
	if algo["id"] != req.Algorithm || !text(algo["name"]) || meta["backend"] != backend || !text(meta["feeder"]) ||
		meta["steps"] != float64(req.Steps) || meta["step_seconds"] != float64(req.StepSeconds) ||
		!count(meta["homes"]) || !count(meta["ders"]) || !ok || solve < 0 ||
		!numbers(meta, "mean_attainment_pct", "worst_attainment_pct", "worst_step", "voltage_violation_steps", "voltage_warn_steps", "thermal_violation_steps", "clamp_steps") {
		return nil, errors.New("invalid Explorer algorithm or metadata for requested evaluation")
	}
	for _, key := range []string{"timestamps", "base_kw", "algo_kw", "target_kw", "v_min_pu", "v_med_pu", "v_max_pu", "obj_pct"} {
		arr, _ := series[key].([]any)
		if len(arr) != req.Steps {
			return nil, fmt.Errorf("invalid series.%s length", key)
		}
		for _, v := range arr {
			_, numeric := v.(float64)
			if key == "timestamps" && !text(v) || key != "timestamps" && v != nil && !numeric {
				return nil, fmt.Errorf("invalid series.%s value", key)
			}
		}
	}
	for _, key := range []string{"voltage", "thermal", "clamp"} {
		arr, _ := viol[key].([]any)
		if len(arr) != req.Steps {
			return nil, fmt.Errorf("invalid violations.%s length", key)
		}
		for _, v := range arr {
			if !count(v) || v.(float64) > 2 {
				return nil, fmt.Errorf("invalid violations.%s severity", key)
			}
		}
	}
	snapshots, _ := result["der_snapshots"].([]any)
	if len(snapshots) != req.Steps {
		return nil, errors.New("invalid DER snapshot count")
	}
	for _, step := range snapshots {
		rows, ok := step.([]any)
		if !ok {
			return nil, errors.New("expected DER snapshot array")
		}
		for _, item := range rows {
			row, _ := item.(map[string]any)
			if !text(row["der"]) || !text(row["bus"]) || !text(row["status"]) || !numbers(row, "flex_min_kw", "flex_max_kw", "p_kw", "q_kvar", "v_pu") {
				return nil, errors.New("invalid DER snapshot")
			}
		}
	}
	switch req.Algorithm {
	case "eim":
		limit, ok := meta["ramp_limit_kw_per_step"].(float64)
		violations, isArray := meta["ramp_violation_steps"].([]any)
		if !ok || limit <= 0 || !isArray {
			return nil, errors.New("invalid EIM ramp metadata")
		}
		for _, index := range violations {
			if !count(index) || index.(float64) >= float64(req.Steps) {
				return nil, errors.New("invalid EIM ramp violation index")
			}
		}
	case "reserve":
		reserve := object("reserve")
		if !count(reserve["event_start_step"]) || !count(reserve["event_end_step_exclusive"]) ||
			!numbers(reserve, "requested_kwh", "delivered_kwh", "attainment_pct", "rebound_peak_kw", "rebound_kwh") {
			return nil, errors.New("invalid reserve event summary")
		}
	case "blackstart":
		pickup := object("pickup")
		multipliers, _ := series["pickup_multiplier"].([]any)
		if pickup["model"] != "energized_cold_load_pickup" || !numbers(pickup, "peak_kw", "excess_energy_kwh", "recovery_seconds_after_pickup") || len(multipliers) != req.Steps {
			return nil, errors.New("invalid blackstart pickup result")
		}
		for _, v := range multipliers {
			if n, ok := v.(float64); !ok || n <= 0 {
				return nil, errors.New("invalid pickup multiplier")
			}
		}
	case "deconfliction":
		bd := object("deconfliction_breakdown")
		rows, _ := bd["services"].([]any)
		if len(rows) == 0 || bd["total_services"] != float64(len(rows)) || !count(bd["services_above_85"]) ||
			!numbers(bd, "mean_retention_pct", "max_single_service_loss_pct", "nash_residual") {
			return nil, errors.New("invalid deconfliction breakdown")
		}
		seen := map[string]bool{}
		for _, item := range rows {
			row, _ := item.(map[string]any)
			id, _ := row["id"].(string)
			if id == "" || seen[id] || !text(row["name"]) || !numbers(row, "achieved_pct", "retention_pct", "loss_pct") {
				return nil, errors.New("invalid deconfliction service")
			}
			seen[id] = true
		}
	}
	n := int(meta["homes"].(float64))
	if homes < 0 {
		enabled = n
	} else if n != homes {
		return nil, errors.New("result home count differs from selected fleet")
	}
	meta["algorithm"], meta["fleet_config"], meta["feeder_dss"] = req.Algorithm, req.FleetConfig, req.FeederDSS
	meta["dhw_homes"], meta["dhw_participation_pct"] = enabled, nil
	if n > 0 {
		meta["dhw_participation_pct"] = 100 * float64(enabled) / float64(n)
	}
	return json.Marshal(result)
}

const explorerConfigVersion = 1

func (cfg *ExplorerSavedConfig) validate(schemas []ExplorerAlgorithmSchema) error {
	if cfg.Version != 0 && cfg.Version != explorerConfigVersion {
		return fmt.Errorf("unsupported configuration version %d", cfg.Version)
	}
	if strings.TrimSpace(cfg.Name) == "" || cfg.Params == nil {
		return errors.New("configuration name and params are required")
	}
	params, err := validatedParams(schemas, cfg.AlgorithmID, cfg.Params)
	if err != nil {
		return err
	}
	cfg.Params = params
	cfg.Version = explorerConfigVersion
	return nil
}

// ListConfigs loads saved explorer configurations, optionally filtered by algorithmID.
func (em *ExplorerManager) ListConfigs(algorithmID string) ([]ExplorerSavedConfig, error) {
	schemas, err := em.GetSchemas(context.Background(), false)
	if err != nil {
		return nil, err
	}
	return em.listConfigs(algorithmID, schemas)
}

func (em *ExplorerManager) listConfigs(algorithmID string, schemas []ExplorerAlgorithmSchema) ([]ExplorerSavedConfig, error) {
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
			if err := c.validate(schemas); err != nil {
				return nil, fmt.Errorf("configuration %q: %w", c.Name, err)
			}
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
	return em.saveConfig(context.Background(), cfg)
}

func (em *ExplorerManager) saveConfig(ctx context.Context, cfg ExplorerSavedConfig) (*ExplorerSavedConfig, error) {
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
	schemas, err := em.GetSchemas(ctx, false)
	if err != nil {
		return nil, err
	}
	if err := cfg.validate(schemas); err != nil {
		return nil, err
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
		if cfg.ID != "" && all[i].ID == cfg.ID && all[i].AlgorithmID != cfg.AlgorithmID {
			return nil, errors.New("configuration belongs to another algorithm")
		}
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
		return nil, errors.New("empty Explorer configuration file")
	}
	var list []ExplorerSavedConfig
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("parse explorer configs: %w", err)
	}
	if list == nil {
		return nil, errors.New("expected a list of saved configurations")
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
	Feeders       []FeederEntry
	DefaultFeeder string
	TopologyFiles []string
}

func (wb *Workbench) handleExplorerPage(w http.ResponseWriter, r *http.Request) {
	feeders := wb.Configs.ListLocalFeeders()
	defaultFeeder := ""
	if len(feeders) > 0 {
		defaultFeeder = feeders[0].RelPath
	}
	topoFiles := wb.Configs.ListTopologyFiles()

	data := explorerPageData{
		basePageData: wb.newBaseData(
			r,
			"explorer",
			"Grid Service Algorithm Explorer",
			"Evaluate individual grid services and the uncalibrated deconfliction prototype on an explicit feeder and fleet.",
		),
		Feeders:       feeders,
		DefaultFeeder: defaultFeeder,
		TopologyFiles: topoFiles,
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
	payload := ExplorerSchemaPayload{Algorithms: schemas, Configs: []ExplorerSavedConfig{}}
	configs, err := wb.Explorer.listConfigs("", schemas)
	if err != nil {
		payload.ConfigError = err.Error()
	} else {
		payload.Configs = configs
	}
	writeJSON(w, http.StatusOK, payload)
}

// Explorer parameters are numbers. In particular a JSON null must not
// silently become a zero-valued override in a map[string]float64.
type explorerParams map[string]float64

func (p *explorerParams) UnmarshalJSON(raw []byte) error {
	var values map[string]*float64
	if err := json.Unmarshal(raw, &values); err != nil {
		return err
	}
	if values == nil {
		return errors.New("expected a parameter object")
	}
	*p = explorerParams{}
	for k, v := range values {
		if v == nil {
			return fmt.Errorf("null parameter %s", k)
		}
		(*p)[k] = *v
	}
	return nil
}

func decodeExplorer(w http.ResponseWriter, r *http.Request, v any) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return errors.New("expected one JSON object")
	}
	return nil
}

func (wb *Workbench) handleExplorerRunAPI(w http.ResponseWriter, r *http.Request) {
	req := ExplorerRunRequest{Steps: 288, StepSeconds: 300}
	if err := decodeExplorer(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid explorer run request: %v", err))
		return
	}
	if req.Steps <= 0 || req.StepSeconds <= 0 {
		writeJSONError(w, 400, "expected positive steps and step_seconds")
		return
	}
	raw, err := wb.Explorer.Run(r.Context(), req)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, errSelection) {
			status = http.StatusUnprocessableEntity
		}
		writeJSONError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, raw)
}

func (wb *Workbench) handleExplorerConfigsListAPI(w http.ResponseWriter, r *http.Request) {
	algoID := strings.TrimSpace(r.URL.Query().Get("algorithm_id"))
	schemas, err := wb.Explorer.GetSchemas(r.Context(), false)
	if err != nil {
		writeJSONError(w, 500, err.Error())
		return
	}
	configs, err := wb.Explorer.listConfigs(algoID, schemas)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"configs": configs,
	})
}

func (wb *Workbench) handleExplorerConfigsSaveAPI(w http.ResponseWriter, r *http.Request) {
	var cfg ExplorerSavedConfig
	if err := decodeExplorer(w, r, &cfg); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid config payload: %v", err))
		return
	}
	saved, err := wb.Explorer.saveConfig(r.Context(), cfg)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, saved)
}
