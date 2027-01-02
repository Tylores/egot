package webui

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Tylores/egot/sep"
)

const (
	SpatialModeUniform   = "uniform"
	SpatialModeClustered = "clustered"

	RatingModeAverage      = "average"
	RatingModeDistribution = "distribution"

	MTLSModePerDER = "per_der"

	PresetRECSBaseline = "recs_baseline"
	PresetMid2030      = "mid_2030"
	PresetHigh2040     = "high_2040"
	PresetCustom       = "custom"
)

// OrderedDistributorDeviceKeys is the canonical processing order for the 6 residential DER categories.
// PV is evaluated before BESS so BESS-with-PV pairing can prioritize PV-adopting homes.
var OrderedDistributorDeviceKeys = []string{"pv", "bess", "hvac", "ev", "wh", "appliances"}

// DeviceDistributionSpec configures adoption penetration and nameplate rating sampling
// for one residential DER category in the House-Centric Statistical DER Fleet Distributor.
type DeviceDistributionSpec struct {
	PenetrationPct float64 `json:"penetration_pct"`
	RatingMode     string  `json:"rating_mode"` // "average" | "distribution"
	MeanKW         float64 `json:"mean_kw"`
	MinKW          float64 `json:"min_kw"`
	MaxKW          float64 `json:"max_kw"`
	MeanKWh        float64 `json:"mean_kwh,omitempty"`
	MinKWh         float64 `json:"min_kwh,omitempty"`
	MaxKWh         float64 `json:"max_kwh,omitempty"`
}

// FleetDistributionConfig captures the statistical fleet distribution studio configuration
// persisted inside TopologyDoc.Distribution and mirrored by scripts/gen_topology.py.
type FleetDistributionConfig struct {
	Preset          string                            `json:"preset"`
	FeederDSS       string                            `json:"feeder_dss,omitempty"`
	SpatialMode     string                            `json:"spatial_mode"`      // "uniform" | "clustered"
	PeerAlpha       float64                           `json:"peer_alpha"`        // 0.0..1.0
	PairBESSWithPV  bool                              `json:"pair_bess_with_pv"` // default true
	EnforceAllDHW   bool                              `json:"enforce_all_dhw"`
	MTLSMode        string                            `json:"mtls_mode"`
	Seed            int64                             `json:"seed"`                       // reproducible RNG seed
	ClimateLocation string                            `json:"climate_location,omitempty"` // default "Denver Intl AP, CO"
	StartDay        int                               `json:"start_day,omitempty"`        // default 180
	Devices         map[string]DeviceDistributionSpec `json:"devices"`
}

// DistributionSummary reports fleet KPIs computed from a TopologyDoc or distribution run.
type DistributionSummary struct {
	Categories      map[string]CategoryStats `json:"categories"`
	FeederHomes     int                      `json:"feeder_homes"`
	DHWHomes        int                      `json:"dhw_homes"`
	DistributedDERs int                      `json:"distributed_ders"`
	MTLSClients     int                      `json:"mtls_clients"`
	MTLSMode        string                   `json:"mtls_mode"`
	TotalRatedKW    float64                  `json:"total_rated_kw"`
	TotalRatedKVar  float64                  `json:"total_rated_kvar"`
	TotalBESSKWh    float64                  `json:"total_bess_kwh"`
	BESSCount       int                      `json:"bess_count"`
	BESSPairedPV    int                      `json:"bess_paired_pv"`
	PVCount         int                      `json:"pv_count"`
	LateralCount    int                      `json:"lateral_count"`
	SpatialMode     string                   `json:"spatial_mode"`
	PeerAlpha       float64                  `json:"peer_alpha"`
	DeviceCounts    map[string]int           `json:"device_counts"`
}

// LiteratureDeviceDefaults returns literature-backed residential DER nameplate rating defaults
// (EIA RECS 2020, LBNL Tracking the Sun 2025, NREL Electrification Futures Study).
func LiteratureDeviceDefaults() map[string]DeviceDistributionSpec {
	return map[string]DeviceDistributionSpec{
		"pv": {
			PenetrationPct: 20,
			RatingMode:     RatingModeDistribution,
			MeanKW:         7.2,
			MinKW:          4.0,
			MaxKW:          11.0,
		},
		"bess": {
			PenetrationPct: 10,
			RatingMode:     RatingModeDistribution,
			MeanKW:         5.0,
			MinKW:          3.5,
			MaxKW:          7.6,
			MeanKWh:        13.5,
			MinKWh:         10.0,
			MaxKWh:         20.0,
		},
		"hvac": {
			PenetrationPct: 80,
			RatingMode:     RatingModeDistribution,
			MeanKW:         3.5,
			MinKW:          2.5,
			MaxKW:          5.0,
		},
		"ev": {
			PenetrationPct: 25,
			RatingMode:     RatingModeDistribution,
			MeanKW:         7.2,
			MinKW:          3.6,
			MaxKW:          11.5,
		},
		"wh": {
			PenetrationPct: 60,
			RatingMode:     RatingModeDistribution,
			MeanKW:         4.5,
			MinKW:          0.55,
			MaxKW:          4.5,
		},
		"appliances": {
			PenetrationPct: 45,
			RatingMode:     RatingModeDistribution,
			MeanKW:         3.0,
			MinKW:          1.5,
			MaxKW:          4.5,
		},
	}
}

// FleetPresetConfig returns one of the 3 literature-backed adoption horizon presets.
func FleetPresetConfig(preset string) FleetDistributionConfig {
	devs := LiteratureDeviceDefaults()
	p := strings.ToLower(strings.TrimSpace(preset))
	switch p {
	case PresetRECSBaseline:
		setPct := func(k string, pct float64) {
			d := devs[k]
			d.PenetrationPct = pct
			devs[k] = d
		}
		setPct("pv", 6)
		setPct("bess", 2)
		setPct("ev", 5)
		setPct("wh", 45)
		setPct("hvac", 70)
		setPct("appliances", 20)
	case PresetHigh2040:
		setPct := func(k string, pct float64) {
			d := devs[k]
			d.PenetrationPct = pct
			devs[k] = d
		}
		setPct("pv", 45)
		setPct("bess", 30)
		setPct("ev", 60)
		setPct("wh", 85)
		setPct("hvac", 92)
		setPct("appliances", 75)
	default:
		p = PresetMid2030
	}
	return FleetDistributionConfig{
		Preset:          p,
		SpatialMode:     SpatialModeClustered,
		PeerAlpha:       0.70,
		PairBESSWithPV:  true,
		EnforceAllDHW:   true,
		MTLSMode:        MTLSModePerDER,
		Seed:            20305,
		ClimateLocation: "Denver Intl AP, CO",
		StartDay:        180,
		Devices:         devs,
	}
}

// DefaultFleetDistributionConfig returns the default 2030 Mid-Electrification studio config.
func DefaultFleetDistributionConfig() FleetDistributionConfig {
	return FleetPresetConfig(PresetMid2030)
}

// NormalizeAndValidateFleetDistributionConfig fills missing device defaults and validates ranges.
func NormalizeAndValidateFleetDistributionConfig(cfg *FleetDistributionConfig) error {
	if cfg == nil {
		return errors.New("fleet distribution config is required")
	}
	def := DefaultFleetDistributionConfig()

	cfg.Preset = strings.ToLower(strings.TrimSpace(cfg.Preset))
	if cfg.Preset == "" {
		cfg.Preset = PresetCustom
	}
	cfg.SpatialMode = strings.ToLower(strings.TrimSpace(cfg.SpatialMode))
	if cfg.SpatialMode == "" {
		cfg.SpatialMode = SpatialModeClustered
	}
	if cfg.SpatialMode != SpatialModeUniform && cfg.SpatialMode != SpatialModeClustered {
		return fmt.Errorf("invalid spatial_mode %q (allowed: uniform, clustered)", cfg.SpatialMode)
	}
	if math.IsNaN(cfg.PeerAlpha) || cfg.PeerAlpha < 0.0 || cfg.PeerAlpha > 1.0 {
		return fmt.Errorf("peer_alpha must be in [0.0, 1.0], got %v", cfg.PeerAlpha)
	}
	cfg.MTLSMode = strings.ToLower(strings.TrimSpace(cfg.MTLSMode))
	if cfg.MTLSMode == "" {
		cfg.MTLSMode = MTLSModePerDER
	}
	if cfg.MTLSMode != MTLSModePerDER {
		return fmt.Errorf("invalid mtls_mode %q (expected per_der)", cfg.MTLSMode)
	}
	cfg.ClimateLocation = strings.TrimSpace(cfg.ClimateLocation)
	if cfg.ClimateLocation == "" {
		cfg.ClimateLocation = def.ClimateLocation
	}
	if cfg.StartDay <= 0 {
		cfg.StartDay = def.StartDay
	}
	if cfg.StartDay < 1 || cfg.StartDay > 365 {
		return fmt.Errorf("start_day must be between 1 and 365, got %d", cfg.StartDay)
	}
	for key := range cfg.Devices {
		if _, ok := def.Devices[key]; !ok {
			return fmt.Errorf("unknown device category %q", key)
		}
	}

	if cfg.Devices == nil {
		cfg.Devices = make(map[string]DeviceDistributionSpec, len(OrderedDistributorDeviceKeys))
	}
	for _, key := range OrderedDistributorDeviceKeys {
		dDef := def.Devices[key]
		spec, ok := cfg.Devices[key]
		if !ok {
			cfg.Devices[key] = dDef
			continue
		}
		if math.IsNaN(spec.PenetrationPct) || spec.PenetrationPct < 0 || spec.PenetrationPct > 100 {
			return fmt.Errorf("device %q penetration_pct must be in [0, 100], got %v", key, spec.PenetrationPct)
		}
		spec.RatingMode = strings.ToLower(strings.TrimSpace(spec.RatingMode))
		if spec.RatingMode == "" {
			spec.RatingMode = dDef.RatingMode
		}
		if spec.RatingMode != RatingModeAverage && spec.RatingMode != RatingModeDistribution {
			return fmt.Errorf("device %q invalid rating_mode %q (allowed: average, distribution)", key, spec.RatingMode)
		}
		if !validRating(spec.MeanKW, spec.MinKW, spec.MaxKW) {
			return fmt.Errorf("%s: require finite 0 < min ≤ mean ≤ max kW", key)
		}
		if key == "bess" && !validRating(spec.MeanKWh, spec.MinKWh, spec.MaxKWh) {
			return errors.New("bess: require finite 0 < min ≤ mean ≤ max kWh")
		}
		cfg.Devices[key] = spec
	}
	return nil
}

func validRating(mean, lo, hi float64) bool {
	return lo > 0 && lo <= mean && mean <= hi && !math.IsInf(hi, 0)
}

// CountMTLSClients counts required clients. ValidateManifest checks provisioning.
func CountMTLSClients(doc *TopologyDoc) int {
	if doc == nil {
		return 0
	}
	return len(doc.DERs)
}

type CategoryStats struct {
	ConfiguredPct float64 `json:"configured_pct"`
	Count         int     `json:"count"`
	RealizedPct   float64 `json:"realized_pct"`
	MeanKW        float64 `json:"mean_kw"`
	TotalKW       float64 `json:"total_kw"`
	MeanKWh       float64 `json:"mean_kwh"`
	TotalKWh      float64 `json:"total_kwh"`
}

// ComputeFleetSummary summarizes residential homes, DER breakdown, BESS-PV pairing,
// mTLS clients, and nameplate capacity for /ui/ders KPIs.
func ComputeFleetSummary(doc *TopologyDoc) DistributionSummary {
	s := DistributionSummary{
		Categories:   make(map[string]CategoryStats),
		MTLSMode:     MTLSModePerDER,
		SpatialMode:  SpatialModeClustered,
		PeerAlpha:    0.70,
		DeviceCounts: map[string]int{"pv": 0, "bess": 0, "hvac": 0, "ev": 0, "wh": 0, "appliances": 0},
	}
	if doc == nil {
		return s
	}
	if doc.Distribution != nil {
		if doc.Distribution.SpatialMode != "" {
			s.SpatialMode = doc.Distribution.SpatialMode
		}
		s.PeerAlpha = doc.Distribution.PeerAlpha
	}

	houseSet := make(map[string]struct{}, len(doc.Houses))
	for hid, h := range doc.Houses {
		houseSet[hid] = struct{}{}
		if h.DHWProfile != nil && h.DHWProfile.Enabled {
			s.DHWHomes++
		}
	}

	pvHomes := make(map[string]bool)
	bessHomes := make(map[string]bool)

	for _, sp := range doc.DERs {
		s.DistributedDERs++
		s.TotalRatedKW += sp.RatedKW
		s.TotalRatedKVar += sp.RatedKVar
		hid := EffectiveDERHouseID(sp)
		if hid != "" {
			houseSet[hid] = struct{}{}
		}
		cat := classifyDistributorCategory(sp)
		if cat != "" {
			s.DeviceCounts[cat]++
			stats := s.Categories[cat]
			stats.Count++
			stats.TotalKW += sp.RatedKW
			stats.TotalKWh += sp.CapacityKWh
			s.Categories[cat] = stats
		}
		switch cat {
		case "pv":
			if hid != "" {
				pvHomes[hid] = true
			}
		case "bess":
			s.TotalBESSKWh += sp.CapacityKWh
			if hid != "" {
				bessHomes[hid] = true
			}
		}
	}

	s.FeederHomes = len(houseSet)
	for _, k := range OrderedDistributorDeviceKeys {
		v := s.Categories[k]
		if doc.Distribution != nil {
			v.ConfiguredPct = doc.Distribution.Devices[k].PenetrationPct
		}
		if v.Count > 0 {
			v.RealizedPct = 100 * float64(v.Count) / float64(s.FeederHomes)
			v.MeanKW = v.TotalKW / float64(v.Count)
			v.MeanKWh = v.TotalKWh / float64(v.Count)
		}
		s.Categories[k] = v
	}
	s.PVCount = len(pvHomes)
	s.BESSCount = len(bessHomes)
	for hid := range bessHomes {
		if pvHomes[hid] {
			s.BESSPairedPV++
		}
	}
	s.MTLSClients = CountMTLSClients(doc)
	s.TotalRatedKW = round2(s.TotalRatedKW)
	s.TotalRatedKVar = round2(s.TotalRatedKVar)
	s.TotalBESSKWh = round2(s.TotalBESSKWh)
	return s
}

func classifyDistributorCategory(sp DERSpec) string {
	dt := strings.ToLower(strings.TrimSpace(sp.DERType))
	role := strings.ToLower(strings.TrimSpace(sp.ApplianceRole))
	switch {
	case dt == "pv" || role == "pv":
		return "pv"
	case dt == "battery" || dt == "bess" || role == "battery":
		return "bess"
	case dt == "hvac" || role == "hvac":
		return "hvac"
	case dt == "ev" || role == "ev":
		return "ev"
	case dt == "water_heater" || dt == "wh" || role == "water_heater":
		return "wh"
	case dt == "appliance" || role == "cw" || role == "dw" || role == "dryer":
		return "appliances"
	default:
		return ""
	}
}

func sanitizeBusIDForIdentifier(bus string) string {
	var b strings.Builder
	b.Grow(len(bus))
	for i := 0; i < len(bus); i++ {
		c := bus[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" {
		return "bus"
	}
	return out
}

type graphEdge struct {
	to   string
	kind string
	name string
}

// resolveResidentialBuses picks all secondary buses (IsSecondary == true), falling back
// gracefully to non-source distribution buses on primary-only circuits like IEEE13Nodeckt.
func resolveResidentialBuses(graph *FeederGraph) []FeederBus {
	if graph == nil || len(graph.Buses) == 0 {
		return nil
	}
	var sec []FeederBus
	for _, b := range graph.Buses {
		if b.IsSecondary {
			sec = append(sec, b)
		}
	}
	if len(sec) > 0 {
		sort.Slice(sec, func(i, j int) bool {
			return strings.ToLower(sec[i].ID) < strings.ToLower(sec[j].ID)
		})
		return sec
	}

	// Primary-only fallback: exclude sourcebus / transmission buses (>= 30 kV).
	var fallback []FeederBus
	for _, b := range graph.Buses {
		low := strings.ToLower(strings.TrimSpace(b.ID))
		if low == "" || low == "sourcebus" || b.KVBase >= 30.0 {
			continue
		}
		fallback = append(fallback, b)
	}
	if len(fallback) == 0 {
		fallback = append(fallback, graph.Buses...)
	}
	sort.Slice(fallback, func(i, j int) bool {
		return strings.ToLower(fallback[i].ID) < strings.ToLower(fallback[j].ID)
	})
	return fallback
}

// lateralMembership propagates upstream assignments in BFS order. Canvas
// enrichment only needs membership, never a spatial index.
func lateralMembership(graph *FeederGraph, resBuses []FeederBus) map[string]string {
	busLateral := make(map[string]string, len(resBuses))
	if graph == nil || len(graph.Buses) == 0 || len(resBuses) == 0 {
		return busLateral
	}

	resSet := make(map[string]FeederBus, len(resBuses))
	for _, b := range resBuses {
		resSet[strings.ToLower(b.ID)] = b
	}

	adj := make(map[string][]graphEdge, len(graph.Buses))
	busMap := make(map[string]FeederBus, len(graph.Buses))
	for _, b := range graph.Buses {
		low := strings.ToLower(b.ID)
		busMap[low] = b
	}
	for _, br := range graph.Branches {
		u := strings.ToLower(br.From)
		v := strings.ToLower(br.To)
		if u == "" || v == "" || u == v {
			continue
		}
		adj[u] = append(adj[u], graphEdge{to: v, kind: strings.ToLower(br.Kind), name: br.Name})
		adj[v] = append(adj[v], graphEdge{to: u, kind: strings.ToLower(br.Kind), name: br.Name})
	}
	for k := range adj {
		sort.Slice(adj[k], func(i, j int) bool {
			return adj[k][i].to < adj[k][j].to
		})
	}

	// Pick root: "sourcebus" or highest kVBase bus.
	root := strings.ToLower(graph.Buses[0].ID)
	bestKV := -1.0
	for _, b := range graph.Buses {
		low := strings.ToLower(b.ID)
		if low == "sourcebus" {
			root = low
			break
		}
		if b.KVBase > bestKV {
			bestKV = b.KVBase
			root = low
		}
	}

	// BFS records each parent before its children.
	parent := make(map[string]string, len(busMap))
	parentEdge := make(map[string]graphEdge, len(busMap))
	bfsOrder := make([]string, 0, len(busMap))
	visited := make(map[string]bool, len(busMap))

	bfsFrom := func(start string) {
		visited[start] = true
		queue := []string{start}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			bfsOrder = append(bfsOrder, cur)
			for _, e := range adj[cur] {
				if !visited[e.to] {
					visited[e.to] = true
					parent[e.to] = cur
					parentEdge[e.to] = e
					queue = append(queue, e.to)
				}
			}
		}
	}
	bfsFrom(root)
	// Cover any disconnected components deterministically.
	allKeys := make([]string, 0, len(busMap))
	for k := range busMap {
		allKeys = append(allKeys, k)
	}
	sort.Strings(allKeys)
	for _, k := range allKeys {
		if !visited[k] {
			bfsFrom(k)
		}
	}

	// Advance down single-child substation stem (e.g. sourcebus -> sub -> trunk) to find main branching bus.
	children := make(map[string][]string, len(busMap))
	for node, par := range parent {
		children[par] = append(children[par], node)
	}
	branchRoot := root
	for {
		kids := children[branchRoot]
		if len(kids) != 1 {
			break
		}
		if _, isRes := resSet[kids[0]]; isRes {
			break
		}
		branchRoot = kids[0]
	}

	transformer, branch := map[string]string{}, map[string]string{}
	txIDs := map[string]bool{}
	for _, id := range bfsOrder {
		par := parent[id]
		edge := parentEdge[id]
		transformer[id] = transformer[par]
		if edge.kind == "transformer" && par != root && busMap[par].KVBase < 30 {
			name := strings.ToLower(edge.name)
			if name == "" {
				name = par
			}
			transformer[id] = "tx:" + name
		}
		branch[id] = branch[par]
		if par == "" || par == branchRoot || id == branchRoot {
			branch[id] = "lat:" + id
		}
		if _, res := resSet[id]; res && transformer[id] != "" {
			busLateral[id] = transformer[id]
			txIDs[transformer[id]] = true
		}
	}
	if len(busLateral) != len(resSet) || len(txIDs) < 2 || len(txIDs)*2 > len(resSet) {
		latCounts := map[string]int{}
		for low := range resSet {
			busLateral[low] = branch[low]
			latCounts[branch[low]]++
		}
		// If every residential bus fell into a single lateral (or 1 bus per lateral when N >= 8),
		// partition deterministically along BFS/spatial order into neighborhood clusters.
		if len(resBuses) >= 4 && (len(latCounts) < 2 || len(latCounts) == len(resBuses)) {
			numClusters := int(math.Round(math.Sqrt(float64(len(resBuses)))))
			if numClusters < 2 {
				numClusters = 2
			}
			if numClusters > 24 {
				numClusters = 24
			}
			// Order residential buses by BFS order (or spatial x,y if all have coords).
			ordered := make([]string, 0, len(resBuses))
			for _, id := range bfsOrder {
				if _, ok := resSet[id]; ok {
					ordered = append(ordered, id)
				}
			}
			chunkSize := int(math.Ceil(float64(len(ordered)) / float64(numClusters)))
			if chunkSize < 1 {
				chunkSize = 1
			}
			for i, id := range ordered {
				busLateral[id] = fmt.Sprintf("lat_%02d", i/chunkSize+1)
			}
		}
	}

	return busLateral
}

// LateralPoints stores one centroid per group, or an ordinal coordinate
// for every group when only part of the feeder is georeferenced.
type LateralPoints map[string][2]float64

func AssignBusLaterals(graph *FeederGraph, resBuses []FeederBus) (map[string]string, []string, LateralPoints) {
	membership := lateralMembership(graph, resBuses)
	points := LateralPoints{}
	counts := map[string]int{}
	var order []string
	for _, b := range resBuses {
		id, ok := membership[strings.ToLower(b.ID)]
		if !ok {
			continue
		}
		pt, seen := points[id]
		if !seen {
			order = append(order, id)
		}
		if b.HasCoord && b.X != nil && b.Y != nil {
			pt[0] += *b.X
			pt[1] += *b.Y
			counts[id]++
		}
		points[id] = pt
	}
	sort.Strings(order)
	for i, id := range order {
		p, n := points[id], float64(counts[id])
		if len(counts) == len(order) {
			points[id] = [2]float64{p[0] / n, p[1] / n}
		} else {
			points[id] = [2]float64{float64(i), 0}
		}
	}
	return membership, order, points
}

// Diameter returns the greatest inter-lateral distance, preserving the
// clustering kernel even for non-rectangular feeders. Build the convex hull
// with monotone chains, then visit antipodal pairs using rotating calipers.
// This takes O(L log L) time and O(L) space, independent of feeder density.
func (points LateralPoints) Diameter() float64 {
	type point = [2]float64
	pts := make([]point, 0, len(points))
	for _, p := range points {
		pts = append(pts, p)
	}
	if len(pts) < 2 {
		return 0
	}
	sort.Slice(pts, func(i, j int) bool {
		if pts[i][0] == pts[j][0] {
			return pts[i][1] < pts[j][1]
		}
		return pts[i][0] < pts[j][0]
	})
	cross := func(a, b, c point) float64 {
		return (b[0]-a[0])*(c[1]-a[1]) - (b[1]-a[1])*(c[0]-a[0])
	}
	hull := make([]point, 0, len(pts)+1)
	chain := func(start, end, inc int) {
		base := len(hull)
		for i := start; i != end; i += inc {
			for len(hull) >= base+2 && cross(hull[len(hull)-2], hull[len(hull)-1], pts[i]) <= 0 {
				hull = hull[:len(hull)-1]
			}
			hull = append(hull, pts[i])
		}
		hull = hull[:len(hull)-1] // next chain includes this endpoint
	}
	chain(0, len(pts), 1)
	chain(len(pts)-1, -1, -1)
	n, j := len(hull), 1
	var diameter float64
	for i, a := range hull {
		b := hull[(i+1)%n]
		for cross(a, b, hull[(j+1)%n]) > cross(a, b, hull[j]) {
			j = (j + 1) % n
		}
		p := hull[j]
		diameter = max(diameter, math.Hypot(a[0]-p[0], a[1]-p[1]), math.Hypot(b[0]-p[0], b[1]-p[1]))
	}
	return diameter
}

// A median-split k-d tree bounds memory to the adopter set. For ordinal
// coordinates split only along the non-degenerate axis.
type seedTree struct {
	point       [2]float64
	axis        int
	left, right *seedTree
}

func indexSeeds(pts [][2]float64) *seedTree {
	if len(pts) == 0 {
		return nil
	}
	lo, hi := pts[0], pts[0]
	for _, p := range pts {
		for i, v := range p {
			lo[i] = math.Min(lo[i], v)
			hi[i] = math.Max(hi[i], v)
		}
	}
	axis := 0
	if hi[1]-lo[1] > hi[0]-lo[0] {
		axis = 1
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i][axis] < pts[j][axis] })
	m := len(pts) / 2
	return &seedTree{pts[m], axis, indexSeeds(pts[:m]), indexSeeds(pts[m+1:])}
}

func (t *seedTree) nearest(p [2]float64, best float64) float64 {
	if t == nil {
		return best
	}
	best = math.Min(best, math.Hypot(t.point[0]-p[0], t.point[1]-p[1]))
	d := p[t.axis] - t.point[t.axis]
	first, other := t.left, t.right
	if d > 0 {
		first, other = other, first
	}
	best = first.nearest(p, best)
	if math.Abs(d) < best {
		best = other.nearest(p, best)
	}
	return best
}

// Sample a clipped Gaussian and solve for a common shift that makes the
// realized batch mean equal to the requested mean. Endpoint means imply a
// point mass. Independent rating streams keep paired placements comparable.
func ratings(rng *rand.Rand, n int, mode string, mean, lo, hi float64) []float64 {
	values := make([]float64, n)
	if n < 2 || mode == RatingModeAverage || mean == lo || mean == hi {
		for i := range values {
			values[i] = mean
		}
		return values
	}
	for i := range values {
		values[i] = rng.NormFloat64() / 4
	}
	target := (mean - lo) / (hi - lo)
	a, b := -10.0, 10.0
	for range 60 {
		mid := (a + b) / 2
		sum := 0.0
		for _, x := range values {
			sum += min(1, max(0, x+mid))
		}
		if sum < float64(n)*target {
			a = mid
		} else {
			b = mid
		}
	}
	for i, x := range values {
		values[i] = min(hi, max(lo, lo+(hi-lo)*min(1, max(0, x+a))))
	}
	return values
}

// weightedSelectWithoutReplacement picks exact targetK indices from candidateIndices
// using Efraimidis-Spirakis weighted sampling (key_i = u_i^(1 / weight_i)).
func weightedSelectWithoutReplacement(rng *rand.Rand, candidateIndices []int, weights []float64, targetK int) []int {
	if targetK <= 0 || len(candidateIndices) == 0 {
		return nil
	}
	if targetK >= len(candidateIndices) {
		out := make([]int, len(candidateIndices))
		copy(out, candidateIndices)
		return out
	}

	type scored struct {
		idx int
		key float64
	}
	items := make([]scored, len(candidateIndices))
	for i, idx := range candidateIndices {
		w := weights[idx]
		if w <= 1e-9 {
			w = 1e-9
		}
		u := rng.Float64()
		if u < 1e-12 {
			u = 1e-12
		}
		// log(u) / w is strictly monotonic with u^(1/w) and avoids underflow.
		items[i] = scored{idx: idx, key: math.Log(u) / w}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].key == items[j].key {
			return items[i].idx < items[j].idx
		}
		return items[i].key > items[j].key
	})
	out := make([]int, targetK)
	for i := 0; i < targetK; i++ {
		out[i] = items[i].idx
	}
	return out
}

// buildClusteredWeights generates per-home adoption weights using peer-effect lateral clustering
// scaled by alpha in [0, 1] (Bollinger & Gillingham 2012 spatial peer effects).
func buildClusteredWeights(
	rng *rand.Rand,
	homeLaterals []string,
	lateralOrder []string,
	points LateralPoints,
	penetrationFrac float64,
	alpha float64,
) []float64 {
	n := len(homeLaterals)
	weights := make([]float64, n)
	numLat := len(lateralOrder)
	if numLat <= 1 || alpha <= 1e-9 {
		for i := range weights {
			weights[i] = 1.0
		}
		return weights
	}

	// Pick deterministic seed adopter laterals.
	perm := rng.Perm(numLat)
	seedFrac := math.Max(0.12, math.Min(0.60, penetrationFrac*0.65))
	numSeeds := int(math.Round(float64(numLat) * seedFrac))
	if numSeeds < 1 {
		numSeeds = 1
	}
	if numSeeds >= numLat {
		numSeeds = numLat - 1
	}
	seeds := make([][2]float64, numSeeds)
	for i := range seeds {
		seeds[i] = points[lateralOrder[perm[i]]]
	}
	index := indexSeeds(seeds)
	sigma := points.Diameter() * 0.22
	if sigma <= 1e-9 {
		sigma = 1
	}
	latWeight := make(map[string]float64, numLat)
	for _, lat := range lateralOrder {
		minD := index.nearest(points[lat], math.Inf(1))
		prox := math.Exp(-minD / sigma)
		// Smoothly interpolate from uniform (alpha=0 -> 1.0) to strong lateral hotspots (alpha=1).
		latWeight[lat] = (1.0 - alpha) + alpha*(0.03+25.0*prox*prox)
	}

	for i, lat := range homeLaterals {
		w := latWeight[lat]
		if w <= 0 {
			w = 1.0
		}
		weights[i] = w
	}
	return weights
}

func (svc FeederService) terminal(bus string) (string, error) {
	expected := svc.Phases + 1
	if svc.Conn == "delta" {
		expected = min(3, expected)
	}
	if svc.LoadName == "" || svc.Phases < 1 || svc.Phases > 3 || (svc.Conn != "wye" && svc.Conn != "delta") ||
		!(svc.KV > 0) || math.IsInf(svc.KV, 0) || len(svc.Conductors) != expected {
		return "", fmt.Errorf("invalid service metadata for Load.%s at %s", svc.LoadName, bus)
	}
	seen := map[int]bool{}
	for i, node := range svc.Conductors {
		if seen[node] || node < 0 || node == 0 && (svc.Conn == "delta" || i < svc.Phases) {
			return "", fmt.Errorf("invalid conductors for Load.%s", svc.LoadName)
		}
		seen[node] = true
		bus += fmt.Sprintf(".%d", node)
	}
	return bus, nil
}

func (g *FeederGraph) confirmLoad(bus, load string) error {
	base, _, qualified := strings.Cut(bus, ".")
	for _, b := range g.Buses {
		if !strings.EqualFold(b.ID, base) {
			continue
		}
		for _, svc := range b.Services {
			if strings.EqualFold(svc.LoadName, strings.TrimPrefix(load, "Load.")) {
				terminal, err := svc.terminal(b.ID)
				if err != nil {
					return err
				}
				if !qualified || strings.EqualFold(bus, terminal) || strings.EqualFold(bus, strings.TrimSuffix(terminal, ".0")) {
					return nil
				}
			}
		}
	}
	return fmt.Errorf("Option B requires a confirmed load at %s, could not match %q", bus, load)
}

// DistributeFleetOnGraph deterministically populates a TopologyDoc across all residential buses
// of graph according to cfg, using existingCerts (map["ssl/client-NNNN.crt"] -> [2]{lfdi, sfdi})
// when certificates are already minted on disk.
func DistributeFleetOnGraph(
	graph *FeederGraph,
	cfg FleetDistributionConfig,
	existingCerts map[string][2]string,
) (*TopologyDoc, DistributionSummary, error) {
	if err := NormalizeAndValidateFleetDistributionConfig(&cfg); err != nil {
		return nil, DistributionSummary{}, err
	}
	resBuses := resolveResidentialBuses(graph)
	if len(resBuses) == 0 {
		return nil, DistributionSummary{}, errors.New("feeder graph contains no buses to distribute DERs onto")
	}

	rng := rand.New(rand.NewSource(cfg.Seed))
	// Each load is a separate dwelling, including services sharing a bus.
	var homes []FeederBus
	var services []FeederService
	for _, b := range resBuses {
		for _, svc := range b.Services {
			homes = append(homes, b)
			services = append(services, svc)
		}
	}
	nHomes := len(homes)
	if nHomes == 0 {
		return nil, DistributionSummary{}, errors.New("no confirmed OpenDSS load services on residential buses")
	}

	busLateral, lateralOrder, points := AssignBusLaterals(graph, resBuses)
	homeIDs := make([]string, nHomes)
	homeLaterals := make([]string, nHomes)
	houses := make(map[string]HouseSpec, nHomes)
	nodeCapacities := make(map[string]float64, nHomes)

	baseSeed := int(cfg.Seed % 1000000)
	if baseSeed < 0 {
		baseSeed = -baseSeed
	}
	terminals := make([]string, nHomes)
	for i, b := range homes {
		svc := services[i]
		terminal, err := svc.terminal(b.ID)
		if err != nil {
			return nil, DistributionSummary{}, err
		}
		terminals[i] = terminal
		hid := "house_" + sanitizeBusIDForIdentifier(b.ID)
		if len(b.Services) > 1 {
			hid += "_" + sanitizeBusIDForIdentifier(svc.LoadName)
		}
		if _, exists := houses[hid]; exists {
			return nil, DistributionSummary{}, fmt.Errorf("duplicate house ID %s", hid)
		}
		homeIDs[i] = hid
		homeLaterals[i] = busLateral[strings.ToLower(b.ID)]
		// Sample residential bedroom count (2..4, centered at 3) deterministically per house.
		bedrooms := 2 + rng.Intn(3)
		dhw := DefaultDHWProfileSpec()
		dhw.Enabled = cfg.EnforceAllDHW
		dhw.Bedrooms = bedrooms
		dhw.ClimateLocation = cfg.ClimateLocation
		dhw.StartDay = cfg.StartDay
		dhw.Seed = baseSeed + i + 1
		houses[hid] = HouseSpec{
			Bus:        b.ID,
			LoadName:   svc.LoadName,
			DHWProfile: &dhw,
		}
		nodeCapacities[b.ID] = 50.0
	}

	allIdx := make([]int, nHomes)
	for i := 0; i < nHomes; i++ {
		allIdx[i] = i
	}

	adoptedByCat := make(map[string][]bool, len(OrderedDistributorDeviceKeys))
	for _, key := range OrderedDistributorDeviceKeys {
		spec := cfg.Devices[key]
		p := spec.PenetrationPct / 100.0
		adopted := make([]bool, nHomes)

		if key == "bess" && cfg.PairBESSWithPV {
			pvMask := adoptedByCat["pv"]
			var pvIdx, nonPVIdx []int
			for i := 0; i < nHomes; i++ {
				if pvMask != nil && pvMask[i] {
					pvIdx = append(pvIdx, i)
				} else {
					nonPVIdx = append(nonPVIdx, i)
				}
			}
			targetK := int(math.Round(float64(nHomes) * p))
			var weights []float64
			if cfg.SpatialMode == SpatialModeClustered {
				weights = buildClusteredWeights(rng, homeLaterals, lateralOrder, points, p, cfg.PeerAlpha)
			} else {
				weights = make([]float64, nHomes)
				for i := range weights {
					weights[i] = 1.0
				}
			}

			onPV := targetK
			if onPV > len(pvIdx) {
				onPV = len(pvIdx)
			}
			for _, idx := range weightedSelectWithoutReplacement(rng, pvIdx, weights, onPV) {
				adopted[idx] = true
			}
			spill := targetK - onPV
			if spill > 0 && len(nonPVIdx) > 0 {
				for _, idx := range weightedSelectWithoutReplacement(rng, nonPVIdx, weights, spill) {
					adopted[idx] = true
				}
			}
			adoptedByCat[key] = adopted
			continue
		}

		targetK := int(math.Round(float64(nHomes) * p))
		if cfg.SpatialMode == SpatialModeUniform {
			for _, idx := range rng.Perm(nHomes)[:targetK] {
				adopted[idx] = true
			}
		} else {
			weights := buildClusteredWeights(rng, homeLaterals, lateralOrder, points, p, cfg.PeerAlpha)
			for _, idx := range weightedSelectWithoutReplacement(rng, allIdx, weights, targetK) {
				adopted[idx] = true
			}
		}
		adoptedByCat[key] = adopted
	}

	ders := make(map[string]DERSpec)
	nextCertIdx := 1
	used := make(map[string]bool)
	for category, key := range OrderedDistributorDeviceKeys {
		spec := cfg.Devices[key]
		n := 0
		for _, chosen := range adoptedByCat[key] {
			if chosen {
				n++
			}
		}
		rr := rand.New(rand.NewSource(cfg.Seed + int64(category+1)*104729))
		powers := ratings(rr, n, spec.RatingMode, spec.MeanKW, spec.MinKW, spec.MaxKW)
		var energies []float64
		if key == "bess" {
			energies = ratings(rr, n, spec.RatingMode, spec.MeanKWh, spec.MinKWh, spec.MaxKWh)
		}
		j := 0
		for i, chosen := range adoptedByCat[key] {
			if !chosen {
				continue
			}
			hid := homeIDs[i]
			safeBus := strings.TrimPrefix(hid, "house_")
			kw := powers[j]
			var kvar, capKWh float64
			var derType, role, suffix string

			switch key {
			case "pv":
				derType = "pv"
				role = "pv"
				suffix = "pv"
				kvar = round2(0.44 * kw)
			case "bess":
				derType = "battery"
				role = "battery"
				suffix = "bess"
				kvar = round2(0.44 * kw)
				capKWh = energies[j]
			case "hvac":
				derType = "hvac"
				role = "hvac"
				suffix = "hvac"
			case "ev":
				derType = "ev"
				role = "ev"
				suffix = "ev"
			case "wh":
				derType = "water_heater"
				role = "water_heater"
				suffix = "wh"
			case "appliances":
				derType = "appliance"
				role = "dryer"
				suffix = "app"
			}

			j++
			certRel := fmt.Sprintf("ssl/client-%04d.crt", nextCertIdx)
			keyRel := fmt.Sprintf("ssl/client-%04d.key", nextCertIdx)
			nextCertIdx++
			pair := existingCerts[certRel]
			lfdi, sfdi := strings.ToUpper(pair[0]), pair[1]
			if lfdi != "" || sfdi != "" {
				if lfdi == "" || sfdi == "" || used[lfdi] || used[sfdi] {
					return nil, DistributionSummary{}, fmt.Errorf("invalid or duplicate client identity at %s", certRel)
				}
				used[lfdi], used[sfdi] = true, true
			}
			derID := fmt.Sprintf("der_%s_%s", safeBus, suffix)
			ders[derID] = DERSpec{
				Bus:           terminals[i],
				HouseID:       hid,
				KV:            services[i].KV,
				Conn:          services[i].Conn,
				Phases:        services[i].Phases,
				DERType:       derType,
				ApplianceRole: role,
				RatedKW:       kw,
				RatedKVar:     kvar,
				CapacityKWh:   capKWh,
				Cert:          certRel,
				Key:           keyRel,
				LFDI:          lfdi,
				SFDI:          sfdi,
			}
		}
	}

	cfgCopy := cfg
	feederName := graph.Feeder
	if strings.TrimSpace(feederName) == "" {
		feederName = "unknown-feeder"
	}
	doc := &TopologyDoc{
		Feeder:          feederName,
		LastClientIndex: nextCertIdx - 1,
		MTLSMode:        cfg.MTLSMode,
		Distribution:    &cfgCopy,
		NodeCapacities:  nodeCapacities,
		Houses:          houses,
		DERs:            ders,
	}
	summary := ComputeFleetSummary(doc)
	summary.LateralCount = len(lateralOrder)
	return doc, summary, nil
}

// EnrichFeederGraphWithTopology annotates every FeederBus with its distributed DER count,
// aggregate rated kW, house count, and lateral/transformer cluster ID.
func EnrichFeederGraphWithTopology(graph *FeederGraph, doc *TopologyDoc) {
	if graph == nil {
		return
	}
	resBuses := resolveResidentialBuses(graph)
	busLateral := lateralMembership(graph, resBuses)

	derCountByBus := make(map[string]int)
	derKWByBus := make(map[string]float64)
	houseSetByBus := make(map[string]map[string]struct{})

	if doc != nil {
		for hid, h := range doc.Houses {
			bKey := strings.ToLower(strings.Split(strings.TrimSpace(h.Bus), ".")[0])
			if bKey == "" {
				continue
			}
			if houseSetByBus[bKey] == nil {
				houseSetByBus[bKey] = make(map[string]struct{})
			}
			houseSetByBus[bKey][hid] = struct{}{}
		}
		for _, sp := range doc.DERs {
			bKey := strings.ToLower(strings.Split(strings.TrimSpace(sp.Bus), ".")[0])
			if bKey == "" {
				continue
			}
			derCountByBus[bKey]++
			derKWByBus[bKey] += sp.RatedKW
			hid := EffectiveDERHouseID(sp)
			if hid != "" {
				if houseSetByBus[bKey] == nil {
					houseSetByBus[bKey] = make(map[string]struct{})
				}
				houseSetByBus[bKey][hid] = struct{}{}
			}
		}
	}

	for i := range graph.Buses {
		bKey := strings.ToLower(strings.TrimSpace(graph.Buses[i].ID))
		graph.Buses[i].DERCount = derCountByBus[bKey]
		graph.Buses[i].DERKW = round2(derKWByBus[bKey])
		graph.Buses[i].HouseCount = len(houseSetByBus[bKey])
		if lat, ok := busLateral[bKey]; ok {
			graph.Buses[i].LateralID = lat
		}
	}
}

// scanClientCertIDs reads existing ssl/client-*.crt files in memory and returns
// a map from "ssl/<filename>" to {LFDI, SFDI} without touching SQLite or temp files.
func (cs *ConfigStore) scanClientCertIDs() map[string][2]string {
	out := make(map[string][2]string)
	entries, err := os.ReadDir(cs.sslDir)
	if err != nil {
		return out
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".crt") || !strings.HasPrefix(entry.Name(), "client-") {
			continue
		}
		raw, rErr := os.ReadFile(filepath.Join(cs.sslDir, entry.Name()))
		if rErr != nil {
			continue
		}
		block, _ := pem.Decode(raw)
		if block == nil {
			continue
		}
		cert, pErr := x509.ParseCertificate(block.Bytes)
		if pErr != nil {
			continue
		}
		lfdi := sep.ComputeLFDI(cert.Raw)
		sfdi := sep.SFDIFromCert(cert.Raw)
		out["ssl/"+entry.Name()] = [2]string{lfdi, sfdi}
	}
	return out
}

// DistributeFleet resolves the feeder graph for cfg.FeederDSS, runs DistributeFleetOnGraph,
// and saves the resulting TopologyDoc to relPath.
func (cs *ConfigStore) DistributeFleet(
	ctx context.Context,
	relPath string,
	cfg FleetDistributionConfig,
) (string, *TopologyDoc, DistributionSummary, error) {
	if err := NormalizeAndValidateFleetDistributionConfig(&cfg); err != nil {
		return "", nil, DistributionSummary{}, err
	}
	dssPath := strings.TrimSpace(cfg.FeederDSS)
	if dssPath == "" {
		feeders := cs.ListLocalFeeders()
		if len(feeders) > 0 {
			dssPath = feeders[0].RelPath
		} else {
			dssPath = "model/IEEE13Nodeckt.dss"
		}
		cfg.FeederDSS = dssPath
	}

	graph, err := cs.ExtractFeederGraph(ctx, dssPath, "")
	if err != nil {
		return "", nil, DistributionSummary{}, fmt.Errorf("extract feeder graph %s: %w", dssPath, err)
	}
	cs.edits.Lock()
	defer cs.edits.Unlock()
	previous, resolved, err := cs.LoadTopology(relPath)
	if err != nil {
		return "", nil, DistributionSummary{}, err
	}
	doc, summary, err := DistributeFleetOnGraph(graph, cfg, nil)
	if err != nil {
		return "", nil, DistributionSummary{}, err
	}
	// Distribution replaces the placement. Keep stable asset identities and
	// reserve monotonically increasing slots for new assets, even after deletes.
	doc.Extra, doc.Notes = previous.Extra, previous.Notes
	next, err := cs.nextClientIndex(previous)
	if err != nil {
		return "", nil, DistributionSummary{}, err
	}
	ids := make([]string, 0, len(doc.DERs))
	for id := range doc.DERs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		d := doc.DERs[id]
		if old, ok := previous.DERs[id]; ok && previous.Feeder == doc.Feeder && old.Cert != "" {
			d.Cert, d.Key, d.LFDI, d.SFDI = old.Cert, old.Key, old.LFDI, old.SFDI
			d.Extra = old.Extra
		} else {
			d.Cert, d.Key = cs.clientPaths(next)
			next++
		}
		doc.DERs[id] = d
	}
	doc.LastClientIndex = next - 1
	savedRel, err := cs.SaveTopology(resolved, doc)
	if err != nil {
		return "", nil, DistributionSummary{}, err
	}
	return savedRel, doc, summary, nil
}
