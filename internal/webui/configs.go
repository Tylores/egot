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

// ValidApplianceRoles enumerates allowed per-DER appliance_role identifiers.
var ValidApplianceRoles = map[string]bool{
	"water_heater": true,
	"cw":           true,
	"dw":           true,
	"dryer":        true,
	"pv":           true,
	"battery":      true,
	"hvac":         true,
	"ev":           true,
}

// uvPythonCommand builds an *exec.Cmd executing `uv run python <scriptAndArgs...>`
// rooted at repoRoot, honoring optional EGOT_UV_BIN (defaulting to "uv").
func uvPythonCommand(ctx context.Context, repoRoot string, scriptAndArgs ...string) *exec.Cmd {
	uvBin := strings.TrimSpace(os.Getenv("EGOT_UV_BIN"))
	if uvBin == "" {
		uvBin = "uv"
	}
	fullArgs := make([]string, 0, 2+len(scriptAndArgs))
	fullArgs = append(fullArgs, "run", "python")
	fullArgs = append(fullArgs, scriptAndArgs...)
	cmd := exec.CommandContext(ctx, uvBin, fullArgs...)
	cmd.Dir = repoRoot
	return cmd
}

// DHWProfileSpec configures house-level NREL/Building America DHW & appliance
// schedule generation via Tylores/dhw-event-gen.
type DHWProfileSpec struct {
	Enabled          bool    `json:"enabled"`
	Bedrooms         int     `json:"bedrooms"`
	ClimateLocation  string  `json:"climate_location"`
	TankTempF        float64 `json:"tank_temp_f"`
	MixedTempF       float64 `json:"mixed_temp_f"`
	StartDay         int     `json:"start_day"`
	NumDays          int     `json:"num_days"`
	Seed             int     `json:"seed"`
	IncludeDryer     bool    `json:"include_dryer"`
	DryerDelayMin    float64 `json:"dryer_delay_min"`
	DryerDurationMin float64 `json:"dryer_duration_min"`
}

// DefaultDHWProfileSpec returns a validated residential 3-bedroom Denver default.
func DefaultDHWProfileSpec() DHWProfileSpec {
	return DHWProfileSpec{
		Enabled:          true,
		Bedrooms:         3,
		ClimateLocation:  "Denver Intl AP, CO",
		TankTempF:        130.0,
		MixedTempF:       110.0,
		StartDay:         180,
		NumDays:          1,
		Seed:             42,
		IncludeDryer:     true,
		DryerDelayMin:    10.0,
		DryerDurationMin: 45.0,
	}
}

// NormalizeAndValidateDHWProfile fills sensible defaults for zero fields and validates
// bounds matching dhw_event_gen.GeneratorConfig.
func NormalizeAndValidateDHWProfile(p *DHWProfileSpec) error {
	if p == nil {
		return nil
	}
	if p.Bedrooms == 0 {
		p.Bedrooms = 3
	}
	if p.Bedrooms < 1 || p.Bedrooms > 6 {
		return fmt.Errorf("dhw_profile.bedrooms must be between 1 and 6, got %d", p.Bedrooms)
	}
	p.ClimateLocation = strings.TrimSpace(p.ClimateLocation)
	if p.ClimateLocation == "" {
		p.ClimateLocation = "Denver Intl AP, CO"
	}
	if p.TankTempF == 0 {
		p.TankTempF = 130.0
	}
	if p.MixedTempF == 0 {
		p.MixedTempF = 110.0
	}
	if p.TankTempF <= p.MixedTempF {
		return fmt.Errorf("dhw_profile.tank_temp_f (%.1f) must exceed mixed_temp_f (%.1f)", p.TankTempF, p.MixedTempF)
	}
	if p.StartDay == 0 {
		p.StartDay = 180
	}
	if p.StartDay < 1 || p.StartDay > 365 {
		return fmt.Errorf("dhw_profile.start_day must be between 1 and 365, got %d", p.StartDay)
	}
	if p.NumDays == 0 {
		p.NumDays = 1
	}
	if p.NumDays < 1 || p.StartDay+p.NumDays-1 > 365 {
		return fmt.Errorf("dhw_profile.num_days (%d) from start_day %d exceeds 365-day year", p.NumDays, p.StartDay)
	}
	if p.DryerDelayMin < 0 {
		return fmt.Errorf("dhw_profile.dryer_delay_min must be non-negative, got %.2f", p.DryerDelayMin)
	}
	if p.DryerDurationMin == 0 {
		p.DryerDurationMin = 45.0
	}
	if p.DryerDurationMin < 0 {
		return fmt.Errorf("dhw_profile.dryer_duration_min must be positive, got %.2f", p.DryerDurationMin)
	}
	return nil
}

// HouseSpec groups DERs sharing one physical house, OpenDSS Load, and coherent dhw-event-gen schedule.
type HouseSpec struct {
	Bus        string          `json:"bus"`
	LoadName   string          `json:"load_name,omitempty"`
	DHWProfile *DHWProfileSpec `json:"dhw_profile,omitempty"`
}

// HouseView enriches HouseSpec with effective DHW settings and linked DER IDs for /ui/ders.
type HouseView struct {
	ID           string         `json:"id"`
	Spec         HouseSpec      `json:"spec"`
	EffectiveDHW DHWProfileSpec `json:"effective_dhw"`
	HasExplicit  bool           `json:"has_explicit"`
	MemberDERs   []string       `json:"member_ders"`
}

// HouseApplianceEvent describes one generated cw, dw, or dryer cycle window in a 24h preview.
type HouseApplianceEvent struct {
	LoadID       string  `json:"load_id"`
	Device       string  `json:"device"`
	StartStep    int     `json:"start_step"`
	EndStep      int     `json:"end_step"`
	StartTime    string  `json:"start_time"`
	EndTime      string  `json:"end_time,omitempty"`
	DurationMin  float64 `json:"duration_min"`
	HotVolumeGal float64 `json:"hot_volume_gal"`
}

// HouseProfileSummary holds 24h energy, water, and clamping KPIs for a house preview.
type HouseProfileSummary struct {
	OrigKWh          float64 `json:"orig_kwh"`
	DisaggBaseKWh    float64 `json:"disagg_base_kwh"`
	DERUncoordKWh    float64 `json:"der_uncoord_kwh"`
	SubtractedKWh    float64 `json:"subtracted_kwh"`
	TotalHotGal      float64 `json:"total_hot_gal"`
	MeanMainsTempF   float64 `json:"mean_mains_temp_f"`
	MinTankTempC     float64 `json:"min_tank_temp_c"`
	MaxTankTempC     float64 `json:"max_tank_temp_c"`
	ClampedStepCount int     `json:"clamped_count"`
}

// HouseProfilePreview mirrors the JSON payload returned by scripts/preview_house_profile.py.
type HouseProfilePreview struct {
	HouseID         string                `json:"house_id"`
	Bus             string                `json:"bus"`
	LoadName        string                `json:"load_name"`
	LoadSource      string                `json:"load_source"`
	LoadNote        string                `json:"load_note,omitempty"`
	StepSeconds     int                   `json:"step_seconds"`
	Steps           int                   `json:"steps"`
	DHWProfile      DHWProfileSpec        `json:"dhw_profile"`
	Timestamps      []string              `json:"timestamps"`
	OrigKW          []float64             `json:"orig_kw"`
	DisaggBaseKW    []float64             `json:"disagg_base_kw"`
	DERUncoordKW    []float64             `json:"der_uncoord_kw"`
	ModifiedNetKW   []float64             `json:"modified_net_kw"`
	DeltaKW         []float64             `json:"delta_kw"`
	DeviceKW        map[string][]float64  `json:"device_kw"`
	ClampedSteps    []int                 `json:"clamped_steps"`
	HotVolumeGal    []float64             `json:"hot_volume_gal"`
	MainsTempF      []float64             `json:"mains_temp_f"`
	TankTempC       []float64             `json:"tank_temp_c,omitempty"`
	ApplianceEvents []HouseApplianceEvent `json:"appliance_events"`
	Summary         HouseProfileSummary   `json:"summary"`
}

// HousePreviewRequest captures arguments for generating a house profile preview.
type HousePreviewRequest struct {
	DSSPath      string
	TopologyPath string
	HouseID      string
	StepSeconds  int
	Steps        int
}

// ProfilePreviewRunnerFunc allows unit tests to mock house profile preview subprocess calls.
type ProfilePreviewRunnerFunc func(ctx context.Context, req HousePreviewRequest) (*HouseProfilePreview, error)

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
	Bus           string               `json:"bus"`
	HouseID       string               `json:"house_id,omitempty"`
	KV            float64              `json:"kv"`
	Phases        int                  `json:"phases"`
	DERType       string               `json:"der_type,omitempty"`
	ApplianceRole string               `json:"appliance_role,omitempty"`
	RatedKW       float64              `json:"rated_kw"`
	RatedKVar     float64              `json:"rated_kvar"`
	CapacityKWh   float64              `json:"capacity_kwh,omitempty"`
	Cert          string               `json:"cert"`
	Key           string               `json:"key"`
	LFDI          string               `json:"lfdi"`
	SFDI          string               `json:"sfdi"`
	VoltVarCurve  [][2]float64         `json:"volt_var_curve,omitempty"`
	Schedule      []ScheduleWindowSpec `json:"schedule,omitempty"`
}

// DERView augments DERSpec with runtime certificate/registry authorization status for the UI.
type DERView struct {
	ID               string  `json:"id"`
	Spec             DERSpec `json:"spec"`
	EffectiveHouseID string  `json:"effective_house_id"`
	CertExists       bool    `json:"cert_exists"`
	KeyExists        bool    `json:"key_exists"`
	Authorized       bool    `json:"authorized"`
	ScheduleText     string  `json:"schedule_text"`
	VoltVarText      string  `json:"volt_var_text"`
}

// TopologyDoc models the shared DER & house topology JSON schema (compatible with
// scripts/gen_topology.py, scripts/egot_sim.py, and scripts/preview_house_profile.py).
type TopologyDoc struct {
	Notes          string                   `json:"_notes,omitempty"`
	Feeder         string                   `json:"feeder"`
	DefaultKV      float64                  `json:"default_kv"`
	MTLSMode       string                   `json:"mtls_mode,omitempty"` // "hems_per_home" | "per_der"
	Distribution   *FleetDistributionConfig `json:"distribution,omitempty"`
	NodeCapacities map[string]float64       `json:"node_capacities"`
	Houses         map[string]HouseSpec     `json:"houses,omitempty"`
	DERs           map[string]DERSpec       `json:"ders"`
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
	DERCount    int      `json:"der_count,omitempty"`
	DERKW       float64  `json:"der_kw,omitempty"`
	HouseCount  int      `json:"house_count,omitempty"`
	LateralID   string   `json:"lateral_id,omitempty"`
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
	MUPPostRate  int      `json:"mup_post_rate,omitempty"`
	Steps        int      `json:"steps"`
	Workers      int      `json:"workers"`
	MockDSS      bool     `json:"mock_dss"`
	ResetDB      bool     `json:"reset_db"`
	PowerKW      *float64 `json:"power_kw,omitempty"`
	BuiltIn      bool     `json:"built_in,omitempty"`
}

// GraphExtractorFunc allows unit tests to supply synthetic FeederGraphs (e.g. 2,000-home SMART-DS) without OpenDSS.
type GraphExtractorFunc func(ctx context.Context, dssPath, runSummaryPath string) (*FeederGraph, error)

// ConfigStore manages local OpenDSS feeders, DER/house topology JSONs, SSL client certificate
// regeneration, house DHW profile previews, and scenario presets.
type ConfigStore struct {
	mu             sync.Mutex
	repoRoot       string
	sslDir         string
	reg            *registry.Registry
	previewRunner  ProfilePreviewRunnerFunc
	graphExtractor GraphExtractorFunc
}

// NewConfigStore constructs a ConfigStore rooted at repoRoot.
func NewConfigStore(repoRoot, sslDir string, reg *registry.Registry) *ConfigStore {
	return &ConfigStore{
		repoRoot: repoRoot,
		sslDir:   sslDir,
		reg:      reg,
	}
}

// SetProfilePreviewRunner overrides the uv subprocess runner for unit tests.
func (cs *ConfigStore) SetProfilePreviewRunner(fn ProfilePreviewRunnerFunc) {
	cs.mu.Lock()
	cs.previewRunner = fn
	cs.mu.Unlock()
}

// SetGraphExtractor overrides ExtractFeederGraph for unit tests.
func (cs *ConfigStore) SetGraphExtractor(fn GraphExtractorFunc) {
	cs.mu.Lock()
	cs.graphExtractor = fn
	cs.mu.Unlock()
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
	for hid, h := range doc.Houses {
		if h.DHWProfile != nil {
			cp := *h.DHWProfile
			if err := NormalizeAndValidateDHWProfile(&cp); err != nil {
				return nil, "", fmt.Errorf("house %q: %w", hid, err)
			}
			h.DHWProfile = &cp
			doc.Houses[hid] = h
		}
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
	for hid, h := range doc.Houses {
		if !safeIDPattern.MatchString(hid) {
			return "", fmt.Errorf("invalid house ID %q", hid)
		}
		if h.DHWProfile != nil {
			cp := *h.DHWProfile
			if err := NormalizeAndValidateDHWProfile(&cp); err != nil {
				return "", fmt.Errorf("house %q: %w", hid, err)
			}
			h.DHWProfile = &cp
			doc.Houses[hid] = h
		}
		if h.Bus != "" {
			if _, ok := doc.NodeCapacities[h.Bus]; !ok {
				doc.NodeCapacities[h.Bus] = 50.0
			}
		}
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

// EffectiveDERHouseID returns sp.HouseID when explicitly set, or falls back to sp.Bus.
func EffectiveDERHouseID(sp DERSpec) string {
	if h := strings.TrimSpace(sp.HouseID); h != "" {
		return h
	}
	return strings.TrimSpace(sp.Bus)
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
			ID:               id,
			Spec:             sp,
			EffectiveHouseID: EffectiveDERHouseID(sp),
			CertExists:       certErr == nil,
			KeyExists:        keyErr == nil,
			Authorized:       auth,
			ScheduleText:     schedText,
			VoltVarText:      vvText,
		})
	}
	return views
}

// BuildHouseViews returns sorted HouseView records combining explicit doc.Houses entries
// and implicit bus-derived house groups from doc.DERs.
func (cs *ConfigStore) BuildHouseViews(doc *TopologyDoc) []HouseView {
	if doc == nil {
		return nil
	}
	membersByHouse := make(map[string][]string)
	busByHouse := make(map[string]string)

	derIDs := make([]string, 0, len(doc.DERs))
	for id := range doc.DERs {
		derIDs = append(derIDs, id)
	}
	sort.Strings(derIDs)
	for _, id := range derIDs {
		sp := doc.DERs[id]
		hid := EffectiveDERHouseID(sp)
		if hid == "" {
			continue
		}
		membersByHouse[hid] = append(membersByHouse[hid], id)
		if busByHouse[hid] == "" {
			busByHouse[hid] = sp.Bus
		}
	}

	houseIDSet := make(map[string]bool)
	for hid := range doc.Houses {
		houseIDSet[hid] = true
	}
	for hid := range membersByHouse {
		houseIDSet[hid] = true
	}
	houseIDs := make([]string, 0, len(houseIDSet))
	for hid := range houseIDSet {
		houseIDs = append(houseIDs, hid)
	}
	sort.Strings(houseIDs)

	out := make([]HouseView, 0, len(houseIDs))
	for _, hid := range houseIDs {
		spec, explicit := doc.Houses[hid]
		if !explicit {
			b := busByHouse[hid]
			spec = HouseSpec{
				Bus:      b,
				LoadName: b,
			}
		}
		if spec.Bus == "" {
			spec.Bus = busByHouse[hid]
		}
		if spec.LoadName == "" {
			spec.LoadName = spec.Bus
		}
		eff := DefaultDHWProfileSpec()
		if !explicit {
			eff.Enabled = false
		}
		if spec.DHWProfile != nil {
			eff = *spec.DHWProfile
			_ = NormalizeAndValidateDHWProfile(&eff)
		}
		out = append(out, HouseView{
			ID:           hid,
			Spec:         spec,
			EffectiveDHW: eff,
			HasExplicit:  explicit,
			MemberDERs:   membersByHouse[hid],
		})
	}
	return out
}

// UpsertHouse adds or updates a house entry and its dhw_profile in relPath.
func (cs *ConfigStore) UpsertHouse(relPath, houseID string, spec HouseSpec) (string, error) {
	houseID = strings.TrimSpace(houseID)
	if !safeIDPattern.MatchString(houseID) {
		return "", fmt.Errorf("invalid house ID %q (use letters, digits, '_', '-', '.')", houseID)
	}
	spec.Bus = strings.TrimSpace(spec.Bus)
	if spec.Bus == "" {
		return "", errors.New("house bus is required")
	}
	spec.LoadName = strings.TrimSpace(spec.LoadName)
	if spec.LoadName == "" {
		spec.LoadName = spec.Bus
	}
	if spec.DHWProfile != nil {
		cp := *spec.DHWProfile
		if err := NormalizeAndValidateDHWProfile(&cp); err != nil {
			return "", err
		}
		spec.DHWProfile = &cp
	}

	doc, resolvedRel, err := cs.LoadTopology(relPath)
	if err != nil {
		return "", err
	}
	if doc.Houses == nil {
		doc.Houses = make(map[string]HouseSpec)
	}
	doc.Houses[houseID] = spec
	return cs.SaveTopology(resolvedRel, doc)
}

// DeleteHouse removes houseID from doc.Houses and clears house_id references on matching DERs.
func (cs *ConfigStore) DeleteHouse(relPath, houseID string) (string, error) {
	houseID = strings.TrimSpace(houseID)
	doc, resolvedRel, err := cs.LoadTopology(relPath)
	if err != nil {
		return "", err
	}
	if doc.Houses != nil {
		delete(doc.Houses, houseID)
		if len(doc.Houses) == 0 {
			doc.Houses = nil
		}
	}
	for id, sp := range doc.DERs {
		if sp.HouseID == houseID {
			sp.HouseID = ""
			doc.DERs[id] = sp
		}
	}
	return cs.SaveTopology(resolvedRel, doc)
}

// UpsertDER adds or updates a DER entry in relPath (auto-assigning an available client cert if omitted).
func (cs *ConfigStore) UpsertDER(relPath, derID string, spec DERSpec) (string, error) {
	derID = strings.TrimSpace(derID)
	if !safeIDPattern.MatchString(derID) {
		return "", fmt.Errorf("invalid DER ID %q (use letters, digits, '_', '-', '.')", derID)
	}
	spec.Bus = strings.TrimSpace(spec.Bus)
	if spec.Bus == "" {
		return "", errors.New("DER bus is required")
	}
	spec.HouseID = strings.TrimSpace(spec.HouseID)
	if spec.HouseID != "" && !safeIDPattern.MatchString(spec.HouseID) {
		return "", fmt.Errorf("invalid house_id %q", spec.HouseID)
	}
	spec.DERType = strings.ToLower(strings.TrimSpace(spec.DERType))
	spec.ApplianceRole = strings.ToLower(strings.TrimSpace(spec.ApplianceRole))
	if spec.ApplianceRole != "" && !ValidApplianceRoles[spec.ApplianceRole] {
		return "", fmt.Errorf("invalid appliance_role %q (allowed: water_heater, cw, dw, dryer, pv, battery, hvac, ev)", spec.ApplianceRole)
	}
	if spec.DERType == "" && spec.ApplianceRole != "" {
		switch spec.ApplianceRole {
		case "cw", "dw", "dryer":
			spec.DERType = "appliance"
		default:
			spec.DERType = spec.ApplianceRole
		}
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
	if spec.RatedKVar == 0 && spec.DERType == "" {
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
	mtlsMode := effectiveMTLSMode(doc)
	if clientCount <= 0 {
		clientCount = CountMTLSClients(doc)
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

	certCache := cs.scanClientCertIDs()

	ids := make([]string, 0, len(doc.DERs))
	for id := range doc.DERs {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	houseCertIdx := make(map[string]int)
	nextHouseIdx := 1
	for i, id := range ids {
		sp := doc.DERs[id]
		if mtlsMode == MTLSModeHEMSPerHome {
			hid := EffectiveDERHouseID(sp)
			idx, ok := houseCertIdx[hid]
			if !ok {
				idx = nextHouseIdx
				houseCertIdx[hid] = idx
				nextHouseIdx++
			}
			sp.Cert = fmt.Sprintf("ssl/client-%04d.crt", idx)
			sp.Key = fmt.Sprintf("ssl/client-%04d.key", idx)
		} else {
			if sp.Cert == "" {
				sp.Cert = fmt.Sprintf("ssl/client-%04d.crt", i+1)
				sp.Key = fmt.Sprintf("ssl/client-%04d.key", i+1)
			}
		}
		if pair, ok := certCache[filepath.ToSlash(sp.Cert)]; ok {
			sp.LFDI = pair[0]
			sp.SFDI = pair[1]
		} else {
			certAbs := sp.Cert
			if !filepath.IsAbs(certAbs) {
				certAbs = filepath.Join(cs.repoRoot, filepath.FromSlash(sp.Cert))
			}
			if data, rErr := os.ReadFile(certAbs); rErr == nil {
				if lfdi, sfdi := parseCertIDs(data); lfdi != "" {
					sp.LFDI = lfdi
					sp.SFDI = sfdi
					certCache[filepath.ToSlash(sp.Cert)] = [2]string{lfdi, sfdi}
				}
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

// ExtractFeederGraph invokes `uv run python scripts/export_feeder_graph.py` to obtain
// bus/branch topology and optional solved per-unit voltages from runSummaryPath.
func (cs *ConfigStore) ExtractFeederGraph(ctx context.Context, dssPath, runSummaryPath string) (*FeederGraph, error) {
	cs.mu.Lock()
	extractor := cs.graphExtractor
	cs.mu.Unlock()
	if extractor != nil {
		return extractor(ctx, dssPath, runSummaryPath)
	}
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

	cctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := uvPythonCommand(cctx, cs.repoRoot, args...)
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

// PreviewHouseProfile invokes `uv run python scripts/preview_house_profile.py` (or an injected
// unit-test mock runner) to generate a 24h Original vs. Disaggregated Base Load preview.
// If override is non-nil, a temporary topology snapshot with override applied to houseID is used
// so users can preview parameter tweaks or new seeds without mutating tracked files.
func (cs *ConfigStore) PreviewHouseProfile(
	ctx context.Context,
	dssPath string,
	topoRel string,
	houseID string,
	stepSeconds int,
	steps int,
	override *HouseSpec,
) (*HouseProfilePreview, error) {
	houseID = strings.TrimSpace(houseID)
	if !safeIDPattern.MatchString(houseID) {
		return nil, fmt.Errorf("invalid house ID %q", houseID)
	}
	if stepSeconds <= 0 {
		stepSeconds = 300
	}
	if steps <= 0 {
		steps = 288
	}

	absDSS, _, err := cs.ResolveFeederDSS(dssPath)
	if err != nil {
		return nil, err
	}
	doc, resolvedRel, err := cs.LoadTopology(topoRel)
	if err != nil {
		return nil, err
	}
	absTopo, err := cs.resolveTopologyPath(resolvedRel)
	if err != nil {
		return nil, err
	}

	targetTopoPath := absTopo
	if override != nil {
		cpSpec := *override
		if cpSpec.DHWProfile != nil {
			cpDHW := *cpSpec.DHWProfile
			if err := NormalizeAndValidateDHWProfile(&cpDHW); err != nil {
				return nil, err
			}
			cpSpec.DHWProfile = &cpDHW
		}
		tmpDoc := *doc
		tmpDoc.Houses = make(map[string]HouseSpec, len(doc.Houses)+1)
		for k, v := range doc.Houses {
			tmpDoc.Houses[k] = v
		}
		tmpDoc.Houses[houseID] = cpSpec

		tmpFile, tErr := os.CreateTemp("", "egot_house_preview_*.json")
		if tErr != nil {
			return nil, fmt.Errorf("create preview snapshot: %w", tErr)
		}
		tmpName := tmpFile.Name()
		defer os.Remove(tmpName)
		enc, _ := json.MarshalIndent(tmpDoc, "", "  ")
		if _, wErr := tmpFile.Write(enc); wErr != nil {
			_ = tmpFile.Close()
			return nil, wErr
		}
		_ = tmpFile.Close()
		targetTopoPath = tmpName
	}

	req := HousePreviewRequest{
		DSSPath:      absDSS,
		TopologyPath: targetTopoPath,
		HouseID:      houseID,
		StepSeconds:  stepSeconds,
		Steps:        steps,
	}

	cs.mu.Lock()
	runner := cs.previewRunner
	cs.mu.Unlock()
	if runner != nil {
		return runner(ctx, req)
	}

	scriptPath := filepath.Join(cs.repoRoot, "scripts", "preview_house_profile.py")
	cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := uvPythonCommand(
		cctx,
		cs.repoRoot,
		scriptPath,
		"--dss", absDSS,
		"--topology", targetTopoPath,
		"--house-id", houseID,
		"--step-seconds", fmt.Sprintf("%d", stepSeconds),
		"--steps", fmt.Sprintf("%d", steps),
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("preview_house_profile.py failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}

	var preview HouseProfilePreview
	if err := json.Unmarshal(stdout.Bytes(), &preview); err != nil {
		return nil, fmt.Errorf("parse house profile preview JSON: %w", err)
	}
	return &preview, nil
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
	if p.MUPPostRate <= 0 {
		p.MUPPostRate = 3600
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
