package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Tylores/egot/internal/registry"
)

var safeIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// ScheduleWindowSpec defines an optional active cycle/step window for a DER.
type ScheduleWindowSpec struct {
	StartStep *int     `json:"start_step,omitempty"`
	EndStep   *int     `json:"end_step,omitempty"`
	StartHour *int     `json:"start_hour,omitempty"`
	EndHour   *int     `json:"end_hour,omitempty"`
	KW        *float64 `json:"kw,omitempty"`
	Scale     *float64 `json:"scale,omitempty"`
}

// DERSpec represents a single DER entry in a feeder-agnostic topology JSON file.
type DERSpec struct {
	Bus          string               `json:"bus"`
	KV           float64              `json:"kv"`
	Phases       int                  `json:"phases"`
	DERType      string               `json:"der_type,omitempty"`
	RatedKW      float64              `json:"rated_kw"`
	RatedKVar    float64              `json:"rated_kvar"`
	Cert         string               `json:"cert"`
	Key          string               `json:"key"`
	LFDI         string               `json:"lfdi"`
	SFDI         string               `json:"sfdi"`
	VoltVarCurve [][2]float64         `json:"volt_var_curve,omitempty"`
	Schedule     []ScheduleWindowSpec `json:"schedule,omitempty"`
}

// DERView augments DERSpec with runtime certificate/registry authorization status for the UI.
type DERView struct {
	ID            string  `json:"id"`
	Spec          DERSpec `json:"spec"`
	CertExists    bool    `json:"cert_exists"`
	KeyExists     bool    `json:"key_exists"`
	Authorized    bool    `json:"authorized"`
	ScheduleText  string  `json:"schedule_text"`
	VoltVarText   string  `json:"volt_var_text"`
}

// TopologyDoc models the shared DER topology JSON schema (compatible with scripts/gen_topology.py
// and scripts/egot_sim.py).
type TopologyDoc struct {
	Notes          string             `json:"_notes,omitempty"`
	Feeder         string             `json:"feeder"`
	DefaultKV      float64            `json:"default_kv"`
	NodeCapacities map[string]float64 `json:"node_capacities"`
	DERs           map[string]DERSpec `json:"ders"`
}

// FeederEntry describes a selectable local OpenDSS feeder circuit.
type FeederEntry struct {
	Name    string `json:"name"`
	RelPath string `json:"rel_path"`
	AbsPath string `json:"abs_path"`
	Source  string `json:"source"` // "built-in" or "smart-ds"
}

// FeederBus represents one node in the extracted feeder graph JSON.
type FeederBus struct {
	ID          string   `json:"id"`
	X           *float64 `json:"x"`
	Y           *float64 `json:"y"`
	HasCoord    bool     `json:"has_coord"`
	KVBase      float64  `json:"kv_base"`
	IsSecondary bool     `json:"is_secondary"`
	PU          *float64 `json:"pu"`
}

// FeederBranch represents one line or transformer edge in the feeder graph JSON.
type FeederBranch struct {
	Name string `json:"name"`
	From string `json:"from"`
	To   string `json:"to"`
	Kind string `json:"kind"` // "line" or "transformer"
}

// FeederGraph holds the extracted topology returned to the HTML5 <canvas> renderer.
type FeederGraph struct {
	Feeder            string         `json:"feeder"`
	DSSPath           string         `json:"dss_path"`
	Source            string         `json:"source"`
	HasCoordinates    bool           `json:"has_coordinates"`
	MissingCoordCount int            `json:"missing_coord_count"`
	Buses             []FeederBus    `json:"buses"`
	Branches          []FeederBranch `json:"branches"`
}

// ScenarioPreset represents a saved simulation configuration preset.
type ScenarioPreset struct {
	ID           string   `json:"id"`
	Label        string   `json:"label"`
	Description  string   `json:"description,omitempty"`
	Scenario     string   `json:"scenario"` // baseline, day-ahead, eim, blackstart, reserve, volt-var
	FeederDSS    string   `json:"feeder_dss"`
	TopologyPath string   `json:"topology_path"`
	StepSeconds  int      `json:"step_seconds"`
	Steps        int      `json:"steps"`
	Workers      int      `json:"workers"`
	MockDSS      bool     `json:"mock_dss"`
	ResetDB      bool     `json:"reset_db"`
	PowerKW      *float64 `json:"power_kw,omitempty"`
	BuiltIn      bool     `json:"built_in,omitempty"`
}

// ConfigStore manages local OpenDSS feeders, DER topology JSONs, SSL client certificate
// regeneration, and scenario presets.
type ConfigStore struct {
	mu       sync.Mutex
	repoRoot string
	sslDir   string
	reg      *registry.Registry
	python   string
}

// NewConfigStore constructs a ConfigStore rooted at repoRoot.
func NewConfigStore(repoRoot, sslDir string, reg *registry.Registry) *ConfigStore {
	py := "python3"
	if envPy := os.Getenv("EGOT_PYTHON"); envPy != "" {
		py = envPy
	}
	return &ConfigStore{
		repoRoot: repoRoot,
		sslDir:   sslDir,
		reg:      reg,
		python:   py,
	}
}

// DefaultActiveTopologyRel returns the default editable topology path relative to repoRoot.
func (cs *ConfigStore) DefaultActiveTopologyRel() string {
	userTopo := filepath.Join(cs.repoRoot, "config", "der_topology.json")
	if _, err := os.Stat(userTopo); err == nil {
		return "config/der_topology.json"
	}
	return "data/topologies/active_topology.json"
}

// EnsureActiveTopology ensures an editable topology file exists, seeding from
// config/der_topology.example.json if needed.
func (cs *ConfigStore) EnsureActiveTopology() (string, error) {
	rel := cs.DefaultActiveTopologyRel()
	abs, err := cs.resolveTopologyPath(rel)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(abs); err == nil {
		return rel, nil
	}

	examplePath := filepath.Join(cs.repoRoot, "config", "der_topology.example.json")
	data, err := os.ReadFile(examplePath)
	if err != nil {
		// Construct minimal default topology doc if example file is absent.
		doc := TopologyDoc{
			Feeder:         "IEEE13Nodeckt",
			DefaultKV:      0.24,
			NodeCapacities: map[string]float64{"671": 50.0},
			DERs:           map[string]DERSpec{},
		}
		data, _ = json.MarshalIndent(doc, "", "  ")
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(abs, data, 0o644); err != nil {
		return "", err
	}
	return rel, nil
}

// ListTopologyFiles lists available topology JSON paths relative to repoRoot.
func (cs *ConfigStore) ListTopologyFiles() []string {
	_, _ = cs.EnsureActiveTopology()
	var files []string
	seen := make(map[string]bool)

	addIfExists := func(rel string) {
		p := filepath.Join(cs.repoRoot, filepath.FromSlash(rel))
		if info, err := os.Stat(p); err == nil && !info.IsDir() && !seen[rel] {
			seen[rel] = true
			files = append(files, rel)
		}
	}

	addIfExists("config/der_topology.json")
	addIfExists("data/topologies/active_topology.json")
	if matches, err := filepath.Glob(filepath.Join(cs.repoRoot, "data", "topologies", "*.json")); err == nil {
		for _, m := range matches {
			if rel, rErr := filepath.Rel(cs.repoRoot, m); rErr == nil {
				addIfExists(filepath.ToSlash(rel))
			}
		}
	}
	addIfExists("config/der_topology.example.json")
	return files
}

func (cs *ConfigStore) resolveTopologyPath(relPath string) (string, error) {
	cleaned := strings.TrimSpace(relPath)
	if cleaned == "" {
		cleaned = cs.DefaultActiveTopologyRel()
	}
	cleaned = filepath.ToSlash(filepath.Clean(cleaned))
	if strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "..") || strings.Contains(cleaned, "/../") {
		return "", fmt.Errorf("invalid topology path %q", relPath)
	}
	if !(strings.HasPrefix(cleaned, "config/") || strings.HasPrefix(cleaned, "data/topologies/")) ||
		!strings.HasSuffix(cleaned, ".json") {
		return "", fmt.Errorf("topology path %q must reside under config/ or data/topologies/ (*.json)", relPath)
	}
	absRoot, err := filepath.Abs(cs.repoRoot)
	if err != nil {
		return "", err
	}
	absTarget := filepath.Clean(filepath.Join(absRoot, filepath.FromSlash(cleaned)))
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("topology path %q escapes repository root", relPath)
	}
	return absTarget, nil
}

// LoadTopology reads and parses a topology JSON file.
func (cs *ConfigStore) LoadTopology(relPath string) (*TopologyDoc, string, error) {
	if strings.TrimSpace(relPath) == "" {
		var err error
		relPath, err = cs.EnsureActiveTopology()
		if err != nil {
			return nil, "", err
		}
	}
	abs, err := cs.resolveTopologyPath(relPath)
	if err != nil {
		return nil, "", err
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return nil, "", err
	}
	var doc TopologyDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, "", fmt.Errorf("decode topology %s: %w", relPath, err)
	}
	if doc.DefaultKV <= 0 {
		doc.DefaultKV = 0.24
	}
	if doc.NodeCapacities == nil {
		doc.NodeCapacities = make(map[string]float64)
	}
	if doc.DERs == nil {
		doc.DERs = make(map[string]DERSpec)
	}
	relNorm, _ := filepath.Rel(cs.repoRoot, abs)
	return &doc, filepath.ToSlash(relNorm), nil
}

// SaveTopology writes doc atomically to relPath (redirecting writes aimed at
// config/der_topology.example.json into data/topologies/active_topology.json
// so the tracked example config stays clean).
func (cs *ConfigStore) SaveTopology(relPath string, doc *TopologyDoc) (string, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()

	if strings.TrimSpace(relPath) == "" || filepath.ToSlash(filepath.Clean(relPath)) == "config/der_topology.example.json" {
		relPath = cs.DefaultActiveTopologyRel()
	}
	abs, err := cs.resolveTopologyPath(relPath)
	if err != nil {
		return "", err
	}
	if doc.DefaultKV <= 0 {
		doc.DefaultKV = 0.24
	}
	if doc.NodeCapacities == nil {
		doc.NodeCapacities = make(map[string]float64)
	}
	if doc.DERs == nil {
		doc.DERs = make(map[string]DERSpec)
	}
	for _, der := range doc.DERs {
		if der.Bus != "" {
			if _, ok := doc.NodeCapacities[der.Bus]; !ok {
				doc.NodeCapacities[der.Bus] = 50.0
			}
		}
	}

	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return "", err
	}
	encoded, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", err
	}
	encoded = append(encoded, '\n')
	tmp := abs + ".tmp"
	if err := os.WriteFile(tmp, encoded, 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, abs); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	relNorm, _ := filepath.Rel(cs.repoRoot, abs)
	return filepath.ToSlash(relNorm), nil
}

// BuildDERViews returns sorted DERView records enriched with cert/key file checks and registry status.
func (cs *ConfigStore) BuildDERViews(doc *TopologyDoc) []DERView {
	if doc == nil {
		return nil
	}
	ids := make([]string, 0, len(doc.DERs))
	for id := range doc.DERs {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	views := make([]DERView, 0, len(ids))
	for _, id := range ids {
		sp := doc.DERs[id]
		if sp.KV <= 0 {
			sp.KV = doc.DefaultKV
		}
		if sp.Phases <= 0 {
			sp.Phases = 1
		}
		certAbs := sp.Cert
		if !filepath.IsAbs(certAbs) {
			certAbs = filepath.Join(cs.repoRoot, filepath.FromSlash(sp.Cert))
		}
		keyAbs := sp.Key
		if !filepath.IsAbs(keyAbs) {
			keyAbs = filepath.Join(cs.repoRoot, filepath.FromSlash(sp.Key))
		}
		_, certErr := os.Stat(certAbs)
		_, keyErr := os.Stat(keyAbs)
		auth := false
		if cs.reg != nil && sp.LFDI != "" {
			auth = cs.reg.IsAuthorized(strings.ToUpper(sp.LFDI))
		}
		schedBytes, _ := json.Marshal(sp.Schedule)
		schedText := ""
		if len(sp.Schedule) > 0 {
			schedText = string(schedBytes)
		}
		vvBytes, _ := json.Marshal(sp.VoltVarCurve)
		vvText := ""
		if len(sp.VoltVarCurve) > 0 {
			vvText = string(vvBytes)
		}
		views = append(views, DERView{
			ID:           id,
			Spec:         sp,
			CertExists:   certErr == nil,
			KeyExists:    keyErr == nil,
			Authorized:   auth,
			ScheduleText: schedText,
			VoltVarText:  vvText,
		})
	}
	return views
}

// UpsertDER adds or updates a DER entry in relPath (auto-assigning an available client cert if omitted).
func (cs *ConfigStore) UpsertDER(relPath, derID string, spec DERSpec) (string, error) {
	derID = strings.TrimSpace(derID)
	if !safeIDPattern.MatchString(derID) {
		return "", fmt.Errorf("invalid DER ID %q (use letters, digits, '_', '-', '.')", derID)
	}
	if strings.TrimSpace(spec.Bus) == "" {
		return "", errors.New("DER bus is required")
	}

	doc, resolvedRel, err := cs.LoadTopology(relPath)
	if err != nil {
		return "", err
	}
	if spec.KV <= 0 {
		spec.KV = doc.DefaultKV
	}
	if spec.Phases <= 0 {
		spec.Phases = 1
	}
	if spec.RatedKW == 0 {
		spec.RatedKW = 10.0
	}
	if spec.RatedKVar == 0 {
		spec.RatedKVar = 5.0
	}

	// Preserve or auto-select client certificate if blank.
	if existing, ok := doc.DERs[derID]; ok {
		if spec.Cert == "" {
			spec.Cert = existing.Cert
		}
		if spec.Key == "" {
			spec.Key = existing.Key
		}
		if spec.LFDI == "" {
			spec.LFDI = existing.LFDI
		}
		if spec.SFDI == "" {
			spec.SFDI = existing.SFDI
		}
	}
	if spec.Cert == "" {
		idx := len(doc.DERs) + 1
		spec.Cert = fmt.Sprintf("ssl/client-%04d.crt", idx)
		spec.Key = fmt.Sprintf("ssl/client-%04d.key", idx)
	}
	if spec.Key == "" && strings.HasSuffix(spec.Cert, ".crt") {
		spec.Key = strings.TrimSuffix(spec.Cert, ".crt") + ".key"
	}

	// Derive LFDI/SFDI directly if the certificate exists on disk.
	certAbs := spec.Cert
	if !filepath.IsAbs(certAbs) {
		certAbs = filepath.Join(cs.repoRoot, filepath.FromSlash(spec.Cert))
	}
	if data, rErr := os.ReadFile(certAbs); rErr == nil {
		if lfdi, sfdi := parseCertIDs(data); lfdi != "" {
			spec.LFDI = lfdi
			spec.SFDI = sfdi
		}
	}

	doc.DERs[derID] = spec
	return cs.SaveTopology(resolvedRel, doc)
}

// DeleteDER removes derID from relPath.
func (cs *ConfigStore) DeleteDER(relPath, derID string) (string, error) {
	doc, resolvedRel, err := cs.LoadTopology(relPath)
	if err != nil {
		return "", err
	}
	delete(doc.DERs, strings.TrimSpace(derID))
	return cs.SaveTopology(resolvedRel, doc)
}

// RegenerateCertsAndSync mints client-0001..client-NNNN certs via scripts/gen-ssl.sh,
// refreshes the live device registry from sslDir, and syncs LFDI/SFDI values in relPath.
func (cs *ConfigStore) RegenerateCertsAndSync(ctx context.Context, relPath string, clientCount int) (string, error) {
	doc, resolvedRel, err := cs.LoadTopology(relPath)
	if err != nil {
		return "", err
	}
	if clientCount <= 0 {
		clientCount = len(doc.DERs)
		if clientCount < 5 {
			clientCount = 5
		}
	}
	if clientCount > 200 {
		return "", errors.New("clientCount capped at 200 for UI generation")
	}

	genScript := filepath.Join(cs.repoRoot, "scripts", "gen-ssl.sh")
	caKey := filepath.Join(cs.sslDir, "ca.key")
	if _, err := os.Stat(caKey); os.IsNotExist(err) {
		cmdRefresh := exec.CommandContext(ctx, "bash", genScript, "refresh")
		cmdRefresh.Dir = cs.repoRoot
		if out, cErr := cmdRefresh.CombinedOutput(); cErr != nil {
			return "", fmt.Errorf("gen-ssl.sh refresh failed: %w (%s)", cErr, strings.TrimSpace(string(out)))
		}
	}

	cmdClients := exec.CommandContext(ctx, "bash", genScript, "clients", fmt.Sprintf("%d", clientCount))
	cmdClients.Dir = cs.repoRoot
	if out, cErr := cmdClients.CombinedOutput(); cErr != nil {
		return "", fmt.Errorf("gen-ssl.sh clients failed: %w (%s)", cErr, strings.TrimSpace(string(out)))
	}

	if cs.reg != nil {
		if err := cs.reg.PopulateFromCertDir(cs.sslDir); err != nil {
			return "", fmt.Errorf("populate registry from %s: %w", cs.sslDir, err)
		}
	}

	// Sync each DER's LFDI/SFDI against its assigned client-XXXX.crt (or assign numbered certs).
	ids := make([]string, 0, len(doc.DERs))
	for id := range doc.DERs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for i, id := range ids {
		sp := doc.DERs[id]
		if sp.Cert == "" {
			sp.Cert = fmt.Sprintf("ssl/client-%04d.crt", i+1)
			sp.Key = fmt.Sprintf("ssl/client-%04d.key", i+1)
		}
		certAbs := sp.Cert
		if !filepath.IsAbs(certAbs) {
			certAbs = filepath.Join(cs.repoRoot, filepath.FromSlash(sp.Cert))
		}
		if data, rErr := os.ReadFile(certAbs); rErr == nil {
			if lfdi, sfdi := parseCertIDs(data); lfdi != "" {
				sp.LFDI = lfdi
				sp.SFDI = sfdi
			}
		}
		doc.DERs[id] = sp
	}

	return cs.SaveTopology(resolvedRel, doc)
}

func parseCertIDs(pemData []byte) (string, string) {
	// Reuse registry's x509 PEM -> LFDI/SFDI helpers via temporary memory parse.
	tmpDir, err := os.MkdirTemp("", "egot_cert_id_")
	if err != nil {
		return "", ""
	}
	defer os.RemoveAll(tmpDir)
	p := filepath.Join(tmpDir, "client-tmp.crt")
	if err := os.WriteFile(p, pemData, 0o600); err != nil {
		return "", ""
	}
	memReg := registry.New(":memory:")
	if err := memReg.Load(); err != nil {
		return "", ""
	}
	defer memReg.Close()
	if err := memReg.PopulateFromCertDir(tmpDir); err != nil {
		return "", ""
	}
	for lfdi, sfdi := range memReg.ListAuthorized() {
		return lfdi, sfdi
	}
	return "", ""
}

// ListLocalFeeders discovers model/*.dss and downloaded feeders/**/*.dss circuits.
func (cs *ConfigStore) ListLocalFeeders() []FeederEntry {
	var out []FeederEntry
	seen := make(map[string]bool)

	addFile := func(absPath, source string) {
		rel, err := filepath.Rel(cs.repoRoot, absPath)
		if err != nil {
			return
		}
		relSlash := filepath.ToSlash(rel)
		if seen[relSlash] {
			return
		}
		seen[relSlash] = true
		name := strings.TrimSuffix(filepath.Base(absPath), filepath.Ext(absPath))
		if strings.EqualFold(name, "Master") {
			name = filepath.Base(filepath.Dir(absPath)) + " (Master.dss)"
		}
		out = append(out, FeederEntry{
			Name:    name,
			RelPath: relSlash,
			AbsPath: absPath,
			Source:  source,
		})
	}

	if builtIns, err := filepath.Glob(filepath.Join(cs.repoRoot, "model", "*.dss")); err == nil {
		sort.Strings(builtIns)
		for _, p := range builtIns {
			addFile(p, "built-in")
		}
	}

	feedersRoot := filepath.Join(cs.repoRoot, "feeders")
	if info, err := os.Stat(feedersRoot); err == nil && info.IsDir() {
		_ = filepath.WalkDir(feedersRoot, func(path string, d os.DirEntry, wErr error) error {
			if wErr != nil {
				return nil
			}
			if d.IsDir() && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			if !d.IsDir() && strings.EqualFold(d.Name(), "Master.dss") {
				addFile(path, "smart-ds")
			}
			return nil
		})
	}

	return out
}

// ResolveFeederDSS validates that dssRelOrAbs resolves strictly inside model/ or feeders/.
func (cs *ConfigStore) ResolveFeederDSS(dssRelOrAbs string) (string, string, error) {
	cleaned := strings.TrimSpace(dssRelOrAbs)
	if cleaned == "" {
		cleaned = "model/IEEE13Nodeckt.dss"
	}
	absRoot, err := filepath.Abs(cs.repoRoot)
	if err != nil {
		return "", "", err
	}
	var absTarget string
	if filepath.IsAbs(cleaned) {
		absTarget = filepath.Clean(cleaned)
	} else {
		absTarget = filepath.Clean(filepath.Join(absRoot, filepath.FromSlash(cleaned)))
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", "", fmt.Errorf("feeder path %q outside repository", dssRelOrAbs)
	}
	relSlash := filepath.ToSlash(rel)
	if !(strings.HasPrefix(relSlash, "model/") || strings.HasPrefix(relSlash, "feeders/")) ||
		!strings.HasSuffix(strings.ToLower(relSlash), ".dss") {
		return "", "", fmt.Errorf("feeder path %q must be a .dss file under model/ or feeders/", dssRelOrAbs)
	}
	if _, err := os.Stat(absTarget); err != nil {
		return "", "", fmt.Errorf("feeder file not found: %s", relSlash)
	}
	return absTarget, relSlash, nil
}

// ExtractFeederGraph invokes scripts/export_feeder_graph.py to obtain bus/branch topology
// and optional solved per-unit voltages from runSummaryPath.
func (cs *ConfigStore) ExtractFeederGraph(ctx context.Context, dssPath, runSummaryPath string) (*FeederGraph, error) {
	absDSS, _, err := cs.ResolveFeederDSS(dssPath)
	if err != nil {
		return nil, err
	}
	scriptPath := filepath.Join(cs.repoRoot, "scripts", "export_feeder_graph.py")
	args := []string{scriptPath, "--dss", absDSS}
	if strings.TrimSpace(runSummaryPath) != "" {
		if _, sErr := os.Stat(runSummaryPath); sErr == nil {
			args = append(args, "--run-summary", runSummaryPath)
		}
	}

	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, cs.python, args...)
	cmd.Dir = cs.repoRoot
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("export_feeder_graph.py failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}

	var graph FeederGraph
	if err := json.Unmarshal(stdout.Bytes(), &graph); err != nil {
		return nil, fmt.Errorf("parse feeder graph JSON: %w", err)
	}
	return &graph, nil
}

// ListScenarioPresets merges built-in presets (config/scenarios/*.json) and user presets (data/scenarios/*.json).
func (cs *ConfigStore) ListScenarioPresets() []ScenarioPreset {
	byID := make(map[string]ScenarioPreset)
	order := make([]string, 0, 8)

	loadDir := func(dir string, builtIn bool) {
		matches, err := filepath.Glob(filepath.Join(dir, "*.json"))
		if err != nil {
			return
		}
		sort.Strings(matches)
		for _, m := range matches {
			data, rErr := os.ReadFile(m)
			if rErr != nil {
				continue
			}
			var p ScenarioPreset
			if json.Unmarshal(data, &p) != nil {
				continue
			}
			if p.ID == "" {
				p.ID = strings.TrimSuffix(filepath.Base(m), ".json")
			}
			p.BuiltIn = builtIn
			if _, exists := byID[p.ID]; !exists {
				order = append(order, p.ID)
			}
			byID[p.ID] = p
		}
	}

	loadDir(filepath.Join(cs.repoRoot, "config", "scenarios"), true)
	loadDir(filepath.Join(cs.repoRoot, "data", "scenarios"), false)

	out := make([]ScenarioPreset, 0, len(order))
	for _, id := range order {
		out = append(out, byID[id])
	}
	return out
}

// SaveScenarioPreset persists a user preset under data/scenarios/<id>.json.
func (cs *ConfigStore) SaveScenarioPreset(p ScenarioPreset) error {
	p.ID = strings.TrimSpace(p.ID)
	if !safeIDPattern.MatchString(p.ID) {
		return fmt.Errorf("invalid preset ID %q", p.ID)
	}
	if p.Label == "" {
		p.Label = p.ID
	}
	if p.StepSeconds <= 0 {
		p.StepSeconds = 300
	}
	if p.Steps <= 0 {
		p.Steps = 12
	}
	if p.Workers <= 0 {
		p.Workers = 4
	}
	p.BuiltIn = false

	dir := filepath.Join(cs.repoRoot, "data", "scenarios")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(filepath.Join(dir, p.ID+".json"), data, 0o644)
}
