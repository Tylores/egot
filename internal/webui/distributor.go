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

	MTLSModeHEMSPerHome = "hems_per_home"
	MTLSModePerDER      = "per_der"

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
	SpatialMode     string                            `json:"spatial_mode"`               // "uniform" | "clustered"
	PeerAlpha       float64                           `json:"peer_alpha"`                 // 0.0..1.0
	PairBESSWithPV  bool                              `json:"pair_bess_with_pv"`          // default true
	EnforceAllDHW   bool                              `json:"enforce_all_dhw"`            // always true (100% Option B dhw-event-gen)
	MTLSMode        string                            `json:"mtls_mode"`                  // "hems_per_home" | "per_der"
	Seed            int64                             `json:"seed"`                       // reproducible RNG seed
	ClimateLocation string                            `json:"climate_location,omitempty"` // default "Denver Intl AP, CO"
	StartDay        int                               `json:"start_day,omitempty"`        // default 180
	Devices         map[string]DeviceDistributionSpec `json:"devices"`
}

// DistributionSummary reports fleet KPIs computed from a TopologyDoc or distribution run.
type DistributionSummary struct {
	FeederHomes     int            `json:"feeder_homes"`
	DHWHomes        int            `json:"dhw_homes"`
	DistributedDERs int            `json:"distributed_ders"`
	MTLSClients     int            `json:"mtls_clients"`
	MTLSMode        string         `json:"mtls_mode"`
	TotalRatedKW    float64        `json:"total_rated_kw"`
	TotalRatedKVar  float64        `json:"total_rated_kvar"`
	TotalBESSKWh    float64        `json:"total_bess_kwh"`
	BESSCount       int            `json:"bess_count"`
	BESSPairedPV    int            `json:"bess_paired_pv"`
	PVCount         int            `json:"pv_count"`
	LateralCount    int            `json:"lateral_count"`
	SpatialMode     string         `json:"spatial_mode"`
	PeerAlpha       float64        `json:"peer_alpha"`
	DeviceCounts    map[string]int `json:"device_counts"`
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
		MTLSMode:        MTLSModeHEMSPerHome,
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
		cfg.MTLSMode = MTLSModeHEMSPerHome
	}
	if cfg.MTLSMode != MTLSModeHEMSPerHome && cfg.MTLSMode != MTLSModePerDER {
		return fmt.Errorf("invalid mtls_mode %q (allowed: hems_per_home, per_der)", cfg.MTLSMode)
	}
	// Always enforce 100% dhw-event-gen Option B disaggregated base load across residential homes.
	cfg.EnforceAllDHW = true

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
	if cfg.Seed == 0 {
		cfg.Seed = def.Seed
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
		if spec.MeanKW <= 0 {
			spec.MeanKW = dDef.MeanKW
		}
		if spec.MinKW <= 0 {
			spec.MinKW = dDef.MinKW
		}
		if spec.MaxKW <= 0 {
			spec.MaxKW = dDef.MaxKW
		}
		if spec.MinKW > spec.MaxKW {
			spec.MinKW, spec.MaxKW = spec.MaxKW, spec.MinKW
		}
		if spec.MeanKW < spec.MinKW {
			spec.MeanKW = spec.MinKW
		}
		if spec.MeanKW > spec.MaxKW {
			spec.MeanKW = spec.MaxKW
		}
		if key == "bess" {
			if spec.MeanKWh <= 0 {
				spec.MeanKWh = dDef.MeanKWh
			}
			if spec.MinKWh <= 0 {
				spec.MinKWh = dDef.MinKWh
			}
			if spec.MaxKWh <= 0 {
				spec.MaxKWh = dDef.MaxKWh
			}
			if spec.MinKWh > spec.MaxKWh {
				spec.MinKWh, spec.MaxKWh = spec.MaxKWh, spec.MinKWh
			}
			if spec.MeanKWh < spec.MinKWh {
				spec.MeanKWh = spec.MinKWh
			}
			if spec.MeanKWh > spec.MaxKWh {
				spec.MeanKWh = spec.MaxKWh
			}
		}
		cfg.Devices[key] = spec
	}
	return nil
}

func effectiveMTLSMode(doc *TopologyDoc) string {
	if doc != nil {
		if m := strings.ToLower(strings.TrimSpace(doc.MTLSMode)); m == MTLSModeHEMSPerHome || m == MTLSModePerDER {
			return m
		}
		if doc.Distribution != nil {
			if m := strings.ToLower(strings.TrimSpace(doc.Distribution.MTLSMode)); m == MTLSModeHEMSPerHome || m == MTLSModePerDER {
				return m
			}
		}
	}
	return MTLSModePerDER
}

// CountMTLSClients returns the unique IEEE 2030.5 mTLS client count for doc,
// reflecting hems_per_home (1 gateway per active house) vs. per_der (1 client per DER).
func CountMTLSClients(doc *TopologyDoc) int {
	if doc == nil || len(doc.DERs) == 0 {
		return 0
	}
	if effectiveMTLSMode(doc) == MTLSModeHEMSPerHome {
		homes := make(map[string]struct{}, len(doc.Houses))
		for _, sp := range doc.DERs {
			hid := EffectiveDERHouseID(sp)
			if hid != "" {
				homes[hid] = struct{}{}
			}
		}
		return len(homes)
	}
	return len(doc.DERs)
}

// ComputeFleetSummary summarizes residential homes, DER breakdown, BESS-PV pairing,
// mTLS clients, and nameplate capacity for /ui/ders KPIs.
func ComputeFleetSummary(doc *TopologyDoc) DistributionSummary {
	s := DistributionSummary{
		MTLSMode:     effectiveMTLSMode(doc),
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

// AssignBusLaterals deterministically partitions residential buses into feeder lateral /
// distribution-transformer clusters in O(V + E) time and returns:
//   - busLateral: lowercase bus ID -> lateral cluster ID
//   - lateralOrder: sorted unique lateral cluster IDs
//   - lateralCentroids: optional (x, y) centroid per lateral when coordinates exist
//   - lateralDistMatrix: pairwise lateral distance (Euclidean when coords exist, else hop distance)
func AssignBusLaterals(graph *FeederGraph, resBuses []FeederBus) (map[string]string, []string, map[string]map[string]float64) {
	busLateral := make(map[string]string, len(resBuses))
	if graph == nil || len(resBuses) == 0 {
		return busLateral, nil, nil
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

	// BFS from root to compute parent, depth, and parent edge.
	parent := make(map[string]string, len(busMap))
	parentEdge := make(map[string]graphEdge, len(busMap))
	depth := make(map[string]int, len(busMap))
	bfsOrder := make([]string, 0, len(busMap))
	visited := make(map[string]bool, len(busMap))

	bfsFrom := func(start string) {
		visited[start] = true
		depth[start] = 0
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
					depth[e.to] = depth[cur] + 1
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

	// Candidate 1: Nearest upstream non-substation service transformer per residential bus.
	txCandidate := make(map[string]string, len(resBuses))
	txCounts := make(map[string]int)
	for _, b := range resBuses {
		low := strings.ToLower(b.ID)
		cur := low
		found := ""
		for cur != "" && cur != root {
			e, ok := parentEdge[cur]
			if !ok {
				break
			}
			par := parent[cur]
			if e.kind == "transformer" && par != root && busMap[par].KVBase < 30.0 {
				if e.name != "" {
					found = "tx:" + strings.ToLower(e.name)
				} else {
					found = "tx:" + par
				}
				break
			}
			cur = par
		}
		if found != "" {
			txCandidate[low] = found
			txCounts[found]++
		}
	}

	// Check if transformer grouping yields multi-home clusters (average >= 2 homes per transformer and >= 2 groups).
	useTx := false
	if len(txCandidate) == len(resBuses) && len(txCounts) >= 2 && float64(len(resBuses))/float64(len(txCounts)) >= 2.0 {
		useTx = true
	}

	// Candidate 2: Subtree branch under branchRoot (primary lateral).
	if useTx {
		for k, lat := range txCandidate {
			busLateral[k] = lat
		}
	} else {
		// Assign each node the child of branchRoot that is its ancestor.
		latCounts := make(map[string]int)
		for _, b := range resBuses {
			low := strings.ToLower(b.ID)
			cur := low
			lat := ""
			for cur != "" && cur != branchRoot {
				par, ok := parent[cur]
				if !ok {
					lat = "lat:" + cur
					break
				}
				if par == branchRoot {
					lat = "lat:" + cur
					break
				}
				cur = par
			}
			if lat == "" {
				lat = "lat:" + low
			}
			busLateral[low] = lat
			latCounts[lat]++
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

	// Collect unique sorted lateral IDs and compute pairwise lateral distance.
	latMembers := make(map[string][]string)
	for low, lat := range busLateral {
		latMembers[lat] = append(latMembers[lat], low)
	}
	lateralOrder := make([]string, 0, len(latMembers))
	for lat := range latMembers {
		lateralOrder = append(lateralOrder, lat)
	}
	sort.Strings(lateralOrder)

	// Compute centroids when coordinates are available; otherwise use index distance along lateralOrder.
	type pt struct {
		x, y float64
		ok   bool
	}
	centroids := make(map[string]pt, len(lateralOrder))
	allCoords := true
	for _, lat := range lateralOrder {
		var sx, sy float64
		cnt := 0
		for _, low := range latMembers[lat] {
			b := resSet[low]
			if b.HasCoord && b.X != nil && b.Y != nil {
				sx += *b.X
				sy += *b.Y
				cnt++
			}
		}
		if cnt > 0 {
			centroids[lat] = pt{x: sx / float64(cnt), y: sy / float64(cnt), ok: true}
		} else {
			allCoords = false
		}
	}

	distMat := make(map[string]map[string]float64, len(lateralOrder))
	for i, a := range lateralOrder {
		distMat[a] = make(map[string]float64, len(lateralOrder))
		for j, b := range lateralOrder {
			if i == j {
				distMat[a][b] = 0
				continue
			}
			if allCoords && centroids[a].ok && centroids[b].ok {
				dx := centroids[a].x - centroids[b].x
				dy := centroids[a].y - centroids[b].y
				distMat[a][b] = math.Hypot(dx, dy)
			} else {
				distMat[a][b] = math.Abs(float64(i - j))
			}
		}
	}

	return busLateral, lateralOrder, distMat
}

// sampleRating samples a nameplate rating according to RatingMode ("average" vs "distribution").
func sampleRating(rng *rand.Rand, mode string, mean, minV, maxV float64) float64 {
	if mode == RatingModeAverage || maxV <= minV+1e-9 {
		return round2(mean)
	}
	sigma := (maxV - minV) / 4.0
	if sigma <= 0 {
		return round2(mean)
	}
	val := mean + rng.NormFloat64()*sigma
	if val < minV {
		val = minV
	}
	if val > maxV {
		val = maxV
	}
	return round2(val)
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
	distMat map[string]map[string]float64,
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
	seeds := make([]string, numSeeds)
	for i := 0; i < numSeeds; i++ {
		seeds[i] = lateralOrder[perm[i]]
	}

	// Characteristic distance scale for exponential proximity decay.
	var maxDist float64
	for _, a := range lateralOrder {
		for _, b := range lateralOrder {
			if d := distMat[a][b]; d > maxDist {
				maxDist = d
			}
		}
	}
	sigma := maxDist * 0.22
	if sigma <= 1e-9 {
		sigma = 1.0
	}

	latWeight := make(map[string]float64, numLat)
	for _, lat := range lateralOrder {
		minD := math.Inf(1)
		for _, sd := range seeds {
			if d := distMat[lat][sd]; d < minD {
				minD = d
			}
		}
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
	nHomes := len(resBuses)

	busLateral, lateralOrder, distMat := AssignBusLaterals(graph, resBuses)
	homeIDs := make([]string, nHomes)
	homeLaterals := make([]string, nHomes)
	houses := make(map[string]HouseSpec, nHomes)
	nodeCapacities := make(map[string]float64, nHomes)

	baseSeed := int(cfg.Seed % 1000000)
	if baseSeed < 0 {
		baseSeed = -baseSeed
	}
	if baseSeed == 0 {
		baseSeed = 42
	}

	// Every residential home gets an explicit HouseSpec with 100% dhw-event-gen enabled (Option B).
	for i, b := range resBuses {
		safeBus := sanitizeBusIDForIdentifier(b.ID)
		hid := "house_" + safeBus
		homeIDs[i] = hid
		homeLaterals[i] = busLateral[strings.ToLower(b.ID)]
		// Sample residential bedroom count (2..4, centered at 3) deterministically per house.
		bedrooms := 2 + rng.Intn(3)
		dhw := DefaultDHWProfileSpec()
		dhw.Enabled = true
		dhw.Bedrooms = bedrooms
		dhw.ClimateLocation = cfg.ClimateLocation
		dhw.StartDay = cfg.StartDay
		dhw.Seed = baseSeed + i + 1
		houses[hid] = HouseSpec{
			Bus:        b.ID,
			LoadName:   b.ID,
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
			var targetK int
			if cfg.SpatialMode == SpatialModeUniform {
				for i := 0; i < nHomes; i++ {
					if rng.Float64() < p {
						targetK++
					}
				}
			} else {
				targetK = int(math.Round(float64(nHomes) * p))
			}
			if targetK > nHomes {
				targetK = nHomes
			}

			var weights []float64
			if cfg.SpatialMode == SpatialModeClustered {
				weights = buildClusteredWeights(rng, homeLaterals, lateralOrder, distMat, p, cfg.PeerAlpha)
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

		if cfg.SpatialMode == SpatialModeUniform {
			for i := 0; i < nHomes; i++ {
				if rng.Float64() < p {
					adopted[i] = true
				}
			}
		} else {
			targetK := int(math.Round(float64(nHomes) * p))
			if targetK > nHomes {
				targetK = nHomes
			}
			weights := buildClusteredWeights(rng, homeLaterals, lateralOrder, distMat, p, cfg.PeerAlpha)
			for _, idx := range weightedSelectWithoutReplacement(rng, allIdx, weights, targetK) {
				adopted[idx] = true
			}
		}
		adoptedByCat[key] = adopted
	}

	ders := make(map[string]DERSpec)
	homeCertIdx := make(map[string]int, nHomes)
	nextCertIdx := 1

	assignCert := func(hid string) (string, string, string, string) {
		var idx int
		if cfg.MTLSMode == MTLSModeHEMSPerHome {
			var ok bool
			idx, ok = homeCertIdx[hid]
			if !ok {
				idx = nextCertIdx
				homeCertIdx[hid] = idx
				nextCertIdx++
			}
		} else {
			idx = nextCertIdx
			nextCertIdx++
		}
		certRel := fmt.Sprintf("ssl/client-%04d.crt", idx)
		keyRel := fmt.Sprintf("ssl/client-%04d.key", idx)
		var lfdi, sfdi string
		if existingCerts != nil {
			if pair, ok := existingCerts[certRel]; ok {
				lfdi, sfdi = pair[0], pair[1]
			}
		}
		return certRel, keyRel, lfdi, sfdi
	}

	for i, b := range resBuses {
		hid := homeIDs[i]
		safeBus := sanitizeBusIDForIdentifier(b.ID)

		for _, key := range OrderedDistributorDeviceKeys {
			if !adoptedByCat[key][i] {
				continue
			}
			spec := cfg.Devices[key]
			kw := sampleRating(rng, spec.RatingMode, spec.MeanKW, spec.MinKW, spec.MaxKW)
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
				capKWh = sampleRating(rng, spec.RatingMode, spec.MeanKWh, spec.MinKWh, spec.MaxKWh)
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

			certRel, keyRel, lfdi, sfdi := assignCert(hid)
			derID := fmt.Sprintf("der_%s_%s", safeBus, suffix)
			ders[derID] = DERSpec{
				Bus:           b.ID,
				HouseID:       hid,
				KV:            0.24,
				Phases:        1,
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
		Feeder:         feederName,
		DefaultKV:      0.24,
		MTLSMode:       cfg.MTLSMode,
		Distribution:   &cfgCopy,
		NodeCapacities: nodeCapacities,
		Houses:         houses,
		DERs:           ders,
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
	busLateral, _, _ := AssignBusLaterals(graph, resBuses)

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
	certIDs := cs.scanClientCertIDs()
	doc, summary, err := DistributeFleetOnGraph(graph, cfg, certIDs)
	if err != nil {
		return "", nil, DistributionSummary{}, err
	}
	savedRel, err := cs.SaveTopology(relPath, doc)
	if err != nil {
		return "", nil, DistributionSummary{}, err
	}
	return savedRel, doc, summary, nil
}
