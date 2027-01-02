package webui

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tylores/egot/internal/registry"
	"github.com/Tylores/egot/sep"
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
	if p.NumDays < 1 || p.NumDays > 366-p.StartDay {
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
	OrigKWh          float64  `json:"orig_kwh"`
	DisaggBaseKWh    float64  `json:"disagg_base_kwh"`
	DERUncoordKWh    float64  `json:"der_uncoord_kwh"`
	SubtractedKWh    float64  `json:"subtracted_kwh"`
	TotalHotGal      float64  `json:"total_hot_gal"`
	MeanMainsTempF   *float64 `json:"mean_mains_temp_f"`
	MinTankTempC     float64  `json:"min_tank_temp_c"`
	MaxTankTempC     float64  `json:"max_tank_temp_c"`
	ClampedStepCount int      `json:"clamped_count"`
}

// HouseProfilePreview mirrors the JSON payload returned by scripts/preview_house_profile.py.
type HouseProfilePreview struct {
	FormRevision    string                `json:"form_revision,omitempty"`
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
	Extra         map[string]json.RawMessage `json:"-"`
	Conn          string                     `json:"conn,omitempty"`
	Bus           string                     `json:"bus"`
	HouseID       string                     `json:"house_id,omitempty"`
	KV            float64                    `json:"kv"`
	Phases        int                        `json:"phases"`
	DERType       string                     `json:"der_type,omitempty"`
	ApplianceRole string                     `json:"appliance_role,omitempty"`
	RatedKW       float64                    `json:"rated_kw"`
	RatedKVar     float64                    `json:"rated_kvar"`
	CapacityKWh   float64                    `json:"capacity_kwh,omitempty"`
	Cert          string                     `json:"cert"`
	Key           string                     `json:"key"`
	LFDI          string                     `json:"lfdi"`
	SFDI          string                     `json:"sfdi"`
	VoltVarCurve  [][2]float64               `json:"volt_var_curve,omitempty"`
	Schedule      []ScheduleWindowSpec       `json:"schedule,omitempty"`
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
	revisionPath    string                     `json:"-"`
	revision        string                     `json:"-"`
	Extra           map[string]json.RawMessage `json:"-"`
	LastClientIndex int                        `json:"last_client_index,omitempty"`
	Notes           string                     `json:"_notes,omitempty"`
	Feeder          string                     `json:"feeder"`
	DefaultKV       float64                    `json:"default_kv"`
	MTLSMode        string                     `json:"mtls_mode,omitempty"`
	Distribution    *FleetDistributionConfig   `json:"distribution,omitempty"`
	NodeCapacities  map[string]float64         `json:"node_capacities"`
	Houses          map[string]HouseSpec       `json:"houses,omitempty"`
	DERs            map[string]DERSpec         `json:"ders"`
}

// FeederEntry describes a selectable local OpenDSS feeder circuit.
type FeederEntry struct {
	Name    string `json:"name"`
	RelPath string `json:"rel_path"`
	AbsPath string `json:"abs_path"`
	Source  string `json:"source"` // "built-in" or "smart-ds"
}

// Keep model-specific fields opaque. Known fields (even omitted ones) belong
// exclusively to the typed document, so a cleared field cannot reappear.
func fieldNames[T any]() []string {
	t := reflect.TypeFor[T]()
	var keys []string
	for i := 0; i < t.NumField(); i++ {
		k, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if k != "-" {
			keys = append(keys, k)
		}
	}
	return keys
}

var topologyKeys = fieldNames[TopologyDoc]()
var derKeys = fieldNames[DERSpec]()

func decodeExtras(data []byte, dst any, keys []string) (map[string]json.RawMessage, error) {
	if err := json.Unmarshal(data, dst); err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, errors.New("expected JSON object")
	}
	for _, k := range keys {
		delete(fields, k)
	}
	if len(fields) == 0 {
		return nil, nil
	}
	return fields, nil
}

func encodeExtras(doc any, extra map[string]json.RawMessage, keys []string) ([]byte, error) {
	b, err := json.Marshal(doc)
	if err != nil || len(extra) == 0 {
		return b, err
	}
	fields := make(map[string]json.RawMessage, len(extra))
	for k, v := range extra {
		fields[k] = v
	}
	for _, k := range keys {
		delete(fields, k)
	}
	if err := json.Unmarshal(b, &fields); err != nil {
		return nil, err
	}
	return json.Marshal(fields)
}

type topologyJSON TopologyDoc
type derJSON DERSpec

func (d *TopologyDoc) UnmarshalJSON(b []byte) error {
	var v topologyJSON
	extra, err := decodeExtras(b, &v, topologyKeys)
	if err == nil {
		*d = TopologyDoc(v)
		d.Extra = extra
	}
	return err
}
func (d TopologyDoc) MarshalJSON() ([]byte, error) {
	return encodeExtras(topologyJSON(d), d.Extra, topologyKeys)
}
func (d *DERSpec) UnmarshalJSON(b []byte) error {
	var v derJSON
	extra, err := decodeExtras(b, &v, derKeys)
	if err == nil {
		*d = DERSpec(v)
		d.Extra = extra
	}
	return err
}
func (d DERSpec) MarshalJSON() ([]byte, error) { return encodeExtras(derJSON(d), d.Extra, derKeys) }

// FeederService is one confirmed OpenDSS Load terminal. KV is the nominal
// generator rating at that terminal, not the bus display voltage.
type FeederService struct {
	LoadName   string  `json:"load_name"`
	Conductors []int   `json:"conductors"`
	Conn       string  `json:"conn"`
	Phases     int     `json:"phases"`
	KV         float64 `json:"kv"`
}

// FeederBus represents one node in the extracted feeder graph JSON.
type FeederBus struct {
	Services    []FeederService `json:"services,omitempty"`
	ID          string          `json:"id"`
	X           *float64        `json:"x"`
	Y           *float64        `json:"y"`
	HasCoord    bool            `json:"has_coord"`
	KVBase      float64         `json:"kv_base"`
	IsSecondary bool            `json:"is_secondary"`
	PU          *float64        `json:"pu"`
	DERCount    int             `json:"der_count,omitempty"`
	DERKW       float64         `json:"der_kw,omitempty"`
	HouseCount  int             `json:"house_count,omitempty"`
	LateralID   string          `json:"lateral_id,omitempty"`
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
	metadataMu sync.Mutex
	metadata   map[string]fileMetadata
	// Lock order: operations (editor request/reset/start), edits (store RMW),
	// mu (file writes and run reservation), then RunManager.mu.
	operations        sync.Mutex
	frozen            bool
	edits             sync.Mutex
	provisioned       atomic.Int64
	provisioningTotal atomic.Int64
	mu                sync.Mutex
	repoRoot          string
	sslDir            string
	reg               *registry.Registry
	previewRunner     ProfilePreviewRunnerFunc
	graphExtractor    GraphExtractorFunc
}

func (cs *ConfigStore) runReserved() bool {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.frozen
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
	cs.mu.Lock()
	defer cs.mu.Unlock()
	rel := cs.DefaultActiveTopologyRel()
	abs, err := cs.resolveTopologyPath(rel)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(abs); err == nil {
		return rel, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}

	examplePath := filepath.Join(cs.repoRoot, "config", "der_topology.example.json")
	data, err := os.ReadFile(examplePath)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if os.IsNotExist(err) {
		// Construct minimal default topology doc if example file is absent.
		doc := TopologyDoc{
			Feeder:         "",
			DefaultKV:      0,
			NodeCapacities: map[string]float64{},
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

func validateTopology(doc *TopologyDoc) error {
	if doc.DefaultKV < 0 || doc.LastClientIndex < 0 {
		return errors.New("invalid topology voltage or certificate index")
	}
	if doc.MTLSMode != "" && doc.MTLSMode != MTLSModePerDER {
		return errors.New("topology requires per_der client identities")
	}
	doc.MTLSMode = MTLSModePerDER
	if doc.Distribution != nil {
		return NormalizeAndValidateFleetDistributionConfig(doc.Distribution)
	}
	return nil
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
	if doc.DERs == nil {
		return nil, "", errors.New("expected a topology with a ders object")
	}
	if err := validateTopology(&doc); err != nil {
		return nil, "", err
	}
	if doc.NodeCapacities == nil {
		doc.NodeCapacities = make(map[string]float64)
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
	// Editing the tracked example redirects writes to the active topology.
	// Include that destination so an older example tab cannot overwrite a
	// more recent edit to the active fleet.
	if filepath.ToSlash(relNorm) == "config/der_topology.example.json" {
		target := filepath.Join(cs.repoRoot, cs.DefaultActiveTopologyRel())
		existing, err := os.ReadFile(target)
		if err != nil && !os.IsNotExist(err) {
			return nil, "", err
		}
		data = append(append(data, 0), existing...)
	}
	doc.revisionPath = abs
	doc.revision = fmt.Sprintf("%x", sha256.Sum256(data))
	return &doc, filepath.ToSlash(relNorm), nil
}

// SaveTopology writes doc atomically to relPath (redirecting writes aimed at
// config/der_topology.example.json into data/topologies/active_topology.json
// so the tracked example config stays clean).
func (cs *ConfigStore) SaveTopology(relPath string, doc *TopologyDoc) (string, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()

	if cs.frozen {
		return "", ErrRunAlreadyActive
	}
	if strings.TrimSpace(relPath) == "" || filepath.ToSlash(filepath.Clean(relPath)) == "config/der_topology.example.json" {
		relPath = cs.DefaultActiveTopologyRel()
	}
	abs, err := cs.resolveTopologyPath(relPath)
	if err != nil {
		return "", err
	}
	// Protect direct LoadTopology/SaveTopology callers too, even if they
	// do not use one of the serialized editor methods.
	if doc != nil && doc.revisionPath == abs {
		current, err := os.ReadFile(abs)
		if err != nil {
			return "", err
		}
		if fmt.Sprintf("%x", sha256.Sum256(current)) != doc.revision {
			return "", errors.New("topology changed since load; reload and retry")
		}
	}
	if err := validateTopology(doc); err != nil {
		return "", err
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
	doc.revisionPath = abs
	doc.revision = fmt.Sprintf("%x", sha256.Sum256(encoded))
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

// Short-lived display metadata only. Run preflight always verifies the files.
type fileMetadata struct {
	exists  bool
	expires time.Time
}

func (cs *ConfigStore) fileExists(path string) bool {
	if path == "" {
		return false
	}
	path = cs.absolute(path)
	cs.metadataMu.Lock()
	defer cs.metadataMu.Unlock()
	now := time.Now()
	if cached, ok := cs.metadata[path]; ok && now.Before(cached.expires) {
		return cached.exists
	}
	info, err := os.Stat(path)
	ok := err == nil && info.Mode().IsRegular()
	if cs.metadata == nil || len(cs.metadata) >= 2048 {
		cs.metadata = make(map[string]fileMetadata)
	}
	cs.metadata[path] = fileMetadata{ok, now.Add(15 * time.Second)}
	return ok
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
	return cs.derViews(doc, ids)
}

func (cs *ConfigStore) derViews(doc *TopologyDoc, ids []string) []DERView {
	views := make([]DERView, 0, len(ids))
	for _, id := range ids {
		sp := doc.DERs[id]
		if sp.Phases <= 0 {
			sp.Phases = 1
		}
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
			CertExists:       cs.fileExists(sp.Cert),
			KeyExists:        cs.fileExists(sp.Key),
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
			spec.Bus = busByHouse[hid]
		}
		if spec.Bus == "" {
			spec.Bus = busByHouse[hid]
		}
		eff := DefaultDHWProfileSpec()
		eff.Enabled = false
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
	cs.edits.Lock()
	defer cs.edits.Unlock()
	houseID = strings.TrimSpace(houseID)
	if !safeIDPattern.MatchString(houseID) {
		return "", fmt.Errorf("invalid house ID %q (use letters, digits, '_', '-', '.')", houseID)
	}
	spec.Bus = strings.TrimSpace(spec.Bus)
	if spec.Bus == "" {
		return "", errors.New("house bus is required")
	}
	spec.LoadName = strings.TrimSpace(spec.LoadName)
	if spec.LoadName == "" && spec.DHWProfile != nil && spec.DHWProfile.Enabled {
		return "", errors.New("Option B requires a confirmed OpenDSS load name")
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
	cs.edits.Lock()
	defer cs.edits.Unlock()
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

// CreateDER never overwrites an existing asset.
func (cs *ConfigStore) CreateDER(relPath, id string, spec DERSpec) (string, error) {
	return cs.editDER(relPath, id, true, func(dst *DERSpec) error { *dst = spec; return nil })
}

// UpdateDER applies only the supplied changes to the stored spec.
func (cs *ConfigStore) UpdateDER(relPath, id string, patch func(*DERSpec) error) (string, error) {
	return cs.editDER(relPath, id, false, patch)
}

func (cs *ConfigStore) editDER(relPath, derID string, create bool, patch func(*DERSpec) error) (string, error) {
	cs.edits.Lock()
	defer cs.edits.Unlock()
	if !safeIDPattern.MatchString(derID) {
		return "", fmt.Errorf("invalid DER ID %q", derID)
	}
	doc, resolvedRel, err := cs.LoadTopology(relPath)
	if err != nil {
		return "", err
	}
	spec, exists := doc.DERs[derID]
	if create && exists {
		return "", fmt.Errorf("DER %q already exists", derID)
	}
	if !create && !exists {
		return "", fmt.Errorf("DER %q does not exist", derID)
	}
	oldCert := spec.Cert
	if err := patch(&spec); err != nil {
		return "", err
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
	if create && spec.DERType == "" && spec.ApplianceRole != "" {
		switch spec.ApplianceRole {
		case "cw", "dw", "dryer":
			spec.DERType = "appliance"
		default:
			spec.DERType = spec.ApplianceRole
		}
	}

	if spec.Phases == 0 {
		spec.Phases = 1
	}
	if spec.Phases < 1 || spec.Phases > 3 || spec.KV < 0 || spec.CapacityKWh < 0 {
		return "", errors.New("invalid phases, voltage or capacity")
	}
	if spec.Conn != "" && spec.Conn != "delta" && spec.Conn != "wye" {
		return "", errors.New("invalid service connection")
	}
	if create || spec.Cert != oldCert || spec.Cert == "" {
		if spec.Cert == "" {
			index, err := cs.nextClientIndex(doc)
			if err != nil {
				return "", err
			}
			doc.LastClientIndex = index
			spec.Cert, spec.Key = cs.clientPaths(index)
		} else {
			if !strings.HasSuffix(spec.Cert, ".crt") {
				return "", errors.New("select a .crt client certificate")
			}
			spec.Key = strings.TrimSuffix(spec.Cert, ".crt") + ".key"
		}
		spec.LFDI, spec.SFDI = "", ""
		data, err := os.ReadFile(cs.absolute(spec.Cert))
		if err == nil {
			leaf, err := decodeCert(data)
			if err != nil {
				return "", err
			}
			spec.LFDI, spec.SFDI = sep.ComputeLFDI(leaf.Raw), sep.SFDIFromCert(leaf.Raw)
		} else if !os.IsNotExist(err) {
			return "", err
		}
	}
	for id, other := range doc.DERs {
		if id != derID && (cs.absolute(spec.Cert) == cs.absolute(other.Cert) || spec.LFDI != "" && strings.EqualFold(spec.LFDI, other.LFDI) || spec.SFDI != "" && spec.SFDI == other.SFDI) {
			return "", fmt.Errorf("duplicate client identity with %s", id)
		}
	}
	doc.DERs[derID] = spec
	return cs.SaveTopology(resolvedRel, doc)
}

// DeleteDER removes derID from relPath.
func (cs *ConfigStore) DeleteDER(relPath, derID string) (string, error) {
	cs.edits.Lock()
	defer cs.edits.Unlock()
	doc, resolvedRel, err := cs.LoadTopology(relPath)
	if err != nil {
		return "", err
	}
	doc.LastClientIndex = max(doc.LastClientIndex, clientIndex(doc.DERs[strings.TrimSpace(derID)].Cert))
	delete(doc.DERs, strings.TrimSpace(derID))
	return cs.SaveTopology(resolvedRel, doc)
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
	if info, err := os.Stat(absTarget); err != nil || !info.Mode().IsRegular() {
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
	// Reuse the simulator's exact terminal resolution on the same compiled
	// circuit. A static graph can be viewed but cannot confirm service loads.
	const extract = `
import json, sys
sys.path.insert(0, "scripts")
from export_feeder_graph import extract_feeder_graph
graph = extract_feeder_graph(sys.argv[1], sys.argv[2] or None)
if graph["source"] == "opendssdirect":
    import opendssdirect as dss
    from egot_sim import _load_services, _resolve_connection
    buses = {b["id"].lower(): b for b in graph["buses"]}
    for name, (terminal, conn, phases) in sorted(_load_services(dss).items()):
        svc = _resolve_connection(dss, terminal, phases, 0, conn)
        buses[svc.bus].setdefault("services", []).append(dict(
            load_name=name, conductors=svc.nodes, conn=svc.conn, phases=svc.phases, kv=svc.kv))
print(json.dumps(graph, allow_nan=False))
`
	args := []string{"-c", extract, absDSS, runSummaryPath}
	cctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	stdout, err := runPython(cctx, cs.repoRoot, args...)
	if err != nil {
		return nil, fmt.Errorf("extract feeder services: %w", err)
	}

	var graph FeederGraph
	if err := json.Unmarshal(stdout, &graph); err != nil {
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
		enc, err := json.MarshalIndent(tmpDoc, "", "  ")
		if err != nil {
			_ = tmpFile.Close()
			return nil, fmt.Errorf("encode preview: %w", err)
		}
		if _, wErr := tmpFile.Write(enc); wErr != nil {
			_ = tmpFile.Close()
			return nil, wErr
		}
		if err := tmpFile.Close(); err != nil {
			return nil, err
		}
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
	stdout, err := runPython(
		cctx,
		cs.repoRoot,
		scriptPath,
		"--dss", absDSS,
		"--topology", targetTopoPath,
		"--house-id", houseID,
		"--step-seconds", fmt.Sprintf("%d", stepSeconds),
		"--steps", fmt.Sprintf("%d", steps),
	)
	if err != nil {
		return nil, fmt.Errorf("preview_house_profile.py failed: %w", err)
	}

	var preview HouseProfilePreview
	if err := json.Unmarshal(stdout, &preview); err != nil {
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
	req := RunRequest{Scenario: p.Scenario, StepSeconds: p.StepSeconds, MUPPostRate: p.MUPPostRate,
		Steps: p.Steps, Workers: p.Workers, PowerKW: p.PowerKW}
	req.defaults()
	if err := req.validate(); err != nil {
		return err
	}
	p.Scenario, p.StepSeconds, p.MUPPostRate, p.Steps, p.Workers = req.Scenario, req.StepSeconds, req.MUPPostRate, req.Steps, req.Workers
	_, feeder, err := cs.ResolveFeederDSS(p.FeederDSS)
	if err != nil {
		return err
	}
	_, topology, err := cs.LoadTopology(p.TopologyPath)
	if err != nil {
		return fmt.Errorf("topology: %w", err)
	}
	p.FeederDSS, p.TopologyPath = feeder, topology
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

func (cs *ConfigStore) absolute(p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(cs.repoRoot, filepath.FromSlash(p))
}

func clientIndex(path string) int {
	base := filepath.Base(path)
	if !strings.HasPrefix(base, "client-") {
		return 0
	}
	i, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(base, "client-"), filepath.Ext(base)))
	return i
}

func (cs *ConfigStore) clientPaths(index int) (string, string) {
	base := filepath.Join(cs.sslDir, fmt.Sprintf("client-%04d", index))
	if rel, err := filepath.Rel(cs.repoRoot, base); err == nil {
		base = filepath.ToSlash(rel)
	}
	return base + ".crt", base + ".key"
}

// Never fill a hole left by deletion, including unprovisioned reservations.
func (cs *ConfigStore) nextClientIndex(doc *TopologyDoc) (int, error) {
	last := doc.LastClientIndex
	for _, sp := range doc.DERs {
		last = max(last, clientIndex(sp.Cert), clientIndex(sp.Key))
	}
	files, err := os.ReadDir(cs.sslDir)
	if err != nil && !os.IsNotExist(err) {
		return 0, err
	}
	for _, f := range files {
		last = max(last, clientIndex(f.Name()))
	}
	if last == int(^uint(0)>>1) {
		return 0, errors.New("client index exhausted")
	}
	return last + 1, nil
}

func decodeCert(data []byte) (*x509.Certificate, error) {
	b, _ := pem.Decode(data)
	if b == nil || b.Type != "CERTIFICATE" {
		return nil, errors.New("expected PEM certificate")
	}
	return x509.ParseCertificate(b.Bytes)
}

func (cs *ConfigStore) ValidateManifest(doc *TopologyDoc) error {
	return cs.validateManifest(context.Background(), doc)
}

func (cs *ConfigStore) validateManifest(ctx context.Context, doc *TopologyDoc) error {
	if doc == nil || len(doc.DERs) == 0 {
		return errors.New("empty DER manifest")
	}
	if doc.MTLSMode != MTLSModePerDER {
		return errors.New("per_der identities required")
	}
	ca, err := os.ReadFile(filepath.Join(cs.sslDir, "ca.crt"))
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return errors.New("invalid client CA")
	}
	opts := x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	// Reject duplicate manifests before incurring a fleet of filesystem reads.
	seen := make(map[string]string, 4*len(doc.DERs))
	for id, d := range doc.DERs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.Cert == "" || d.Key == "" || d.LFDI == "" || d.SFDI == "" {
			return fmt.Errorf("%s: incomplete identity, mint and sync client certificates", id)
		}
		for _, k := range []string{"cert:" + cs.absolute(d.Cert), "key:" + cs.absolute(d.Key), "lfdi:" + strings.ToUpper(d.LFDI), "sfdi:" + d.SFDI} {
			if prev, ok := seen[k]; ok {
				return fmt.Errorf("duplicate client identity: %s and %s", prev, id)
			}
			seen[k] = id
		}
	}
	for id, d := range doc.DERs {
		if err := ctx.Err(); err != nil {
			return err
		}
		pair, err := tls.LoadX509KeyPair(cs.absolute(d.Cert), cs.absolute(d.Key))
		if err != nil {
			return fmt.Errorf("%s: %w", id, err)
		}
		leaf := pair.Leaf
		if leaf == nil {
			leaf, err = x509.ParseCertificate(pair.Certificate[0])
			if err != nil {
				return err
			}
		}
		if leaf.IsCA {
			return fmt.Errorf("%s: expected client leaf", id)
		}
		if _, err := leaf.Verify(opts); err != nil {
			return fmt.Errorf("%s: %w", id, err)
		}
		lfdi, sfdi := sep.ComputeLFDI(leaf.Raw), sep.SFDIFromCert(leaf.Raw)
		if !strings.EqualFold(lfdi, d.LFDI) || sfdi != d.SFDI {
			return fmt.Errorf("%s: certificate identity mismatch", id)
		}
		publicKey := "public:" + string(leaf.RawSubjectPublicKeyInfo)
		if prev, ok := seen[publicKey]; ok {
			return fmt.Errorf("duplicate public key: %s and %s", prev, id)
		}
		seen[publicKey] = id
		if cs.reg != nil {
			owner, ok := cs.reg.LookupLFDIBySFDI(sfdi)
			if !ok || owner != lfdi || !cs.reg.IsAuthorized(lfdi) {
				return fmt.Errorf("%s: client not registered", id)
			}
		}
	}
	return nil
}

func (cs *ConfigStore) CertificateProgress() (int64, int64) {
	return cs.provisioned.Load(), cs.provisioningTotal.Load()
}

// Generate a new batch under unused names. Existing client files remain valid
// for saved runs. Publish the new topology only after every worker has joined.
func (cs *ConfigStore) RegenerateCertsAndSync(ctx context.Context, relPath string, count int) (string, error) {
	defer func() { cs.metadataMu.Lock(); cs.metadata = nil; cs.metadataMu.Unlock() }()
	cs.edits.Lock()
	defer cs.edits.Unlock()
	if cs.runReserved() {
		return "", ErrRunAlreadyActive
	}
	doc, rel, err := cs.LoadTopology(relPath)
	if err != nil {
		return "", err
	}
	if count == 0 {
		count = len(doc.DERs)
	}
	if count < 1 || count < len(doc.DERs) {
		return "", fmt.Errorf("need at least %d clients", max(1, len(doc.DERs)))
	}
	ca, err := tls.LoadX509KeyPair(filepath.Join(cs.sslDir, "ca.crt"), filepath.Join(cs.sslDir, "ca.key"))
	if err != nil {
		return "", fmt.Errorf("load local signing CA: %w", err)
	}
	issuer, err := x509.ParseCertificate(ca.Certificate[0])
	if err != nil {
		return "", err
	}
	now := time.Now()
	if !issuer.IsCA || issuer.KeyUsage != 0 && issuer.KeyUsage&x509.KeyUsageCertSign == 0 || now.Before(issuer.NotBefore) || !now.Before(issuer.NotAfter) {
		return "", errors.New("local CA is not a valid current signing certificate")
	}
	first, err := cs.nextClientIndex(doc)
	if err != nil {
		return "", err
	}
	if first <= 0 || count > int(^uint(0)>>1)-first {
		return "", errors.New("invalid certificate range")
	}
	ids := make([]string, 0, len(doc.DERs))
	occupied := map[string]bool{}
	for id, d := range doc.DERs {
		ids = append(ids, id)
		occupied[strings.ToUpper(d.LFDI)] = true
		occupied[d.SFDI] = true
	}
	for _, pair := range cs.scanClientCertIDs() {
		occupied[pair[0]] = true
		occupied[pair[1]] = true
	}
	if cs.reg != nil {
		for l, s := range cs.reg.ListAuthorized() {
			occupied[l] = true
			occupied[s] = true
		}
	}
	sort.Strings(ids)
	cs.provisioned.Store(0)
	cs.provisioningTotal.Store(int64(count))
	var mu sync.Mutex
	var next int
	var firstErr error
	var created []string
	committed := false
	defer func() {
		if !committed {
			for _, p := range created {
				_ = os.Remove(p)
			}
		}
	}()
	write := func(rel string, b []byte) error {
		path := cs.absolute(rel)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		mu.Lock()
		created = append(created, path)
		mu.Unlock()
		_, err = f.Write(b)
		return errors.Join(err, f.Close())
	}
	mint := func(i int) error {
		crt, keyPath := cs.clientPaths(first + i)
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			if err != nil {
				return err
			}
			tpl := &x509.Certificate{
				Subject:               pkix.Name{CommonName: fmt.Sprintf("client-%04d", first+i)},
				NotBefore:             now.Add(-time.Minute),
				NotAfter:              now.AddDate(1, 0, 0),
				BasicConstraintsValid: true,
				KeyUsage:              x509.KeyUsageDigitalSignature,
				ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
			}
			if issuer.NotAfter.Before(tpl.NotAfter) {
				tpl.NotAfter = issuer.NotAfter
			}
			der, err := x509.CreateCertificate(rand.Reader, tpl, issuer, &key.PublicKey, ca.PrivateKey)
			if err != nil {
				return err
			}
			l, s := sep.ComputeLFDI(der), sep.SFDIFromCert(der)
			mu.Lock()
			if occupied[l] || occupied[s] {
				mu.Unlock()
				continue
			}
			occupied[l], occupied[s] = true, true
			if i < len(ids) {
				d := doc.DERs[ids[i]]
				d.Cert, d.Key, d.LFDI, d.SFDI = crt, keyPath, l, s
				doc.DERs[ids[i]] = d
			}
			mu.Unlock()
			raw, err := x509.MarshalECPrivateKey(key)
			if err != nil {
				return err
			}
			if err := write(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: raw})); err != nil {
				return err
			}
			return write(crt, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
		}
	}
	var wg sync.WaitGroup
	for range min(count, runtime.GOMAXPROCS(0), 16) {
		wg.Go(func() {
			for {
				mu.Lock()
				if firstErr != nil || next == count {
					mu.Unlock()
					return
				}
				i := next
				next++
				mu.Unlock()
				if err := mint(i); err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					return
				}
				cs.provisioned.Add(1)
			}
		})
	}
	wg.Wait()
	if firstErr != nil {
		return "", firstErr
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	doc.LastClientIndex = first + count - 1
	if cs.reg != nil {
		if err := cs.reg.PopulateFromCertDir(cs.sslDir); err != nil {
			return "", err
		}
	}
	saved, err := cs.SaveTopology(rel, doc)
	committed = err == nil
	return saved, err
}
