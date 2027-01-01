package operator

import (
	"encoding/gob"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Tylores/egot/internal/registry"
	"github.com/Tylores/egot/internal/simclock"
	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/sep"
)

func init() {
	gob.Register(&sep.FlowReservationRequest{})
	gob.Register(&sep.FlowReservationResponse{})
	gob.Register(&sep.DERControl{})
	gob.Register(&sep.DERCurve{})
	gob.Register(&sep.LoadShedAvailability{})
	gob.Register(&sep.EndDeviceControl{})
	gob.Register(&sep.MirrorUsagePoint{})
	gob.Register(&sep.TariffProfile{})
	gob.Register(&sep.ConsumptionTariffInterval{})
	gob.Register(&sep.CustomerAccount{})
	gob.Register(&sep.CustomerAgreement{})
	gob.Register(&sep.BillingPeriod{})
	gob.Register(&sep.HistoricalReading{})
	gob.Register(&sep.Prepayment{})
	gob.Register(&sep.AccountBalance{})
	gob.Register(&sep.CreditRegister{})
}

const (
	// DefaultTariffRateUSDPerKWh is the fallback service credit rate when no custom
	// TariffProfile/ConsumptionTariffInterval is stored ($0.150/kWh).
	DefaultTariffRateUSDPerKWh = 0.15
)

// ClockRequest is the JSON payload accepted by POST /operator/clock.
type ClockRequest struct {
	EpochSeconds   *int64 `json:"epoch_seconds,omitempty"`
	Unix           *int64 `json:"unix,omitempty"`
	AdvanceSeconds int64  `json:"advance_seconds,omitempty"`
	Reset          bool   `json:"reset,omitempty"`
}

// ClockResponse is returned by GET /operator/clock and POST /operator/clock.
type ClockResponse struct {
	Unix      int64  `json:"unix"`
	ISO8601   string `json:"iso8601"`
	Simulated bool   `json:"simulated"`
}

// ScheduleRequest is the JSON payload accepted by POST /operator/schedule.
type ScheduleRequest struct {
	StartTime       time.Time       `json:"start_time"`
	Duration        time.Duration   `json:"duration"`
	DurationSeconds int64           `json:"duration_seconds,omitempty"`
	PowerKW         float64         `json:"power_kw"`
	Window          string          `json:"window,omitempty"` // "eim" (default) or "day_ahead"
	Topology        *FeederTopology `json:"topology,omitempty"`
}

// ScheduleResponse is returned by POST /operator/schedule.
type ScheduleResponse struct {
	ScheduledCount int              `json:"scheduled_count"`
	Events         []ScheduledEvent `json:"events"`
	Warning        string           `json:"warning,omitempty"`
}

// DRRequest is the JSON payload accepted by POST /operator/dr.
type DRRequest struct {
	StartTime       time.Time       `json:"start_time"`
	Duration        time.Duration   `json:"duration"`
	DurationSeconds int64           `json:"duration_seconds,omitempty"`
	PowerKW         float64         `json:"power_kw"` // Magnitude of load shed in kW (positive or negative)
	Topology        *FeederTopology `json:"topology,omitempty"`
}

// DRResponse is returned by POST /operator/dr.
type DRResponse struct {
	ScheduledCount int                `json:"scheduled_count"`
	Events         []ScheduledDREvent `json:"events"`
	Warning        string             `json:"warning,omitempty"`
}

// SettlementRequest is the optional JSON payload accepted by POST /operator/settlement.
type SettlementRequest struct {
	DeviceLFDI    string  `json:"device_lfdi,omitempty"`
	DeviceSFDI    string  `json:"device_sfdi,omitempty"`
	RateUSDPerKWh float64 `json:"rate_usd_per_kwh,omitempty"`
}

// SettlementRecord describes a settled device and the IEEE 2030.5 resources written.
type SettlementRecord struct {
	PerformanceReport
	BillAccountHref       string `json:"bill_account_href"`
	ActiveBillingHref     string `json:"active_billing_href"`
	HistoricalReadingHref string `json:"historical_reading_href"`
	AccountBalanceHref    string `json:"account_balance_href"`
	CreditMilliUSD        int64  `json:"credit_milli_usd"`
}

// SettlementResponse is returned by POST /operator/settlement.
type SettlementResponse struct {
	RateUSDPerKWh float64            `json:"rate_usd_per_kwh"`
	TariffHref    string             `json:"tariff_href"`
	Records       []SettlementRecord `json:"records"`
}

// Service wires the operator scheduler, DR dispatcher, simulated clock, and
// settlement engine directly onto the unified SQLite store and device registry.
type Service struct {
	repo       *store.Store
	reg        *registry.Registry
	settlement *SettlementEngine
	clock      atomic.Pointer[simclock.Clock]
}

// NewService constructs a live operator Service backed by repo and reg,
// defaulting to real wall-clock time via simclock.New().
func NewService(repo *store.Store, reg *registry.Registry) *Service {
	s := &Service{
		repo:       repo,
		reg:        reg,
		settlement: &SettlementEngine{},
	}
	s.SetClock(simclock.New())
	return s
}

// SetClock attaches a shared simulated clock (typically shared with /tm TimeOfUse).
func (s *Service) SetClock(c *simclock.Clock) {
	if c != nil {
		s.clock.Store(c)
	}
}

// Clock returns the Service's active clock.
func (s *Service) Clock() *simclock.Clock {
	return s.clock.Load()
}

// RegisterRoutes attaches the operator orchestration endpoints onto mux.
func (s *Service) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /operator/clock", s.HandleClock)
	mux.HandleFunc("POST /operator/clock", s.HandleClock)
	mux.HandleFunc("POST /operator/schedule", s.HandleSchedule)
	mux.HandleFunc("POST /operator/dr", s.HandleDR)
	mux.HandleFunc("POST /operator/settlement", s.HandleSettlement)
	mux.HandleFunc("GET /operator/settlement", s.HandleSettlement)
}

// HandleClock reads or mutates the simulated server clock.
//   - GET /operator/clock returns the current time and simulated flag.
//   - POST /operator/clock accepts {"epoch_seconds": N}, {"advance_seconds": N},
//     or {"reset": true}.
func (s *Service) HandleClock(w http.ResponseWriter, r *http.Request) {
	clock := s.Clock()
	if r.Method == http.MethodPost {
		var req ClockRequest
		if r.Body != nil {
			body, err := io.ReadAll(r.Body)
			if err == nil && len(body) > 0 {
				if decErr := json.Unmarshal(body, &req); decErr != nil {
					http.Error(w, fmt.Sprintf("invalid clock request: %v", decErr), http.StatusBadRequest)
					return
				}
			}
		}
		if (req.EpochSeconds != nil && *req.EpochSeconds < 0) || (req.Unix != nil && *req.Unix < 0) {
			http.Error(w, "negative timestamp", 400)
			return
		}
		switch {
		case req.Reset:
			clock.Reset()
		case req.EpochSeconds != nil:
			clock.SetUnix(*req.EpochSeconds)
		case req.Unix != nil:
			clock.SetUnix(*req.Unix)
		}
		if req.AdvanceSeconds != 0 {
			if !clock.AdvanceSeconds(req.AdvanceSeconds) {
				http.Error(w, "invalid clock advance", 400)
				return
			}
		}
	}

	now, simulated := clock.Snapshot()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(ClockResponse{
		Unix:      now.Unix(),
		ISO8601:   now.UTC().Format(time.RFC3339),
		Simulated: simulated,
	})
}

// SeedDefaultTariff ensures a default TariffProfile (/tp/1), ConsumptionTariffInterval,
// and standard IEEE 1547 Category B Volt-Var DERCurve (CurveType=11) exist in the store.
func (s *Service) SeedDefaultTariff() error {
	if _, ok := s.repo.Get("tp:1"); !ok {
		mrid := sep.NormalizeMRID("tp-1")
		currency := sep.CurrencyCode(840)
		mult := sep.PowerOfTenMultiplierType(-3)
		primacy := sep.PrimacyType(1)
		tp := &sep.TariffProfile{
			IdentifiedObject: &sep.IdentifiedObject{
				Resource:    &sep.Resource{HrefAttr: "/tp/1"},
				MRID:        &sep.MRIDType{HexBinary128: &mrid},
				Description: "EGoT Default Tariff ($0.15/kWh)",
			},
			Currency:                  &currency,
			PricePowerOfTenMultiplier: &mult,
			Primacy:                   &primacy,
			RateCode:                  "EGOT-GRID-SVC",
			RateComponentListLink: &sep.RateComponentListLink{
				ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/tp/1/rc"}},
			},
			ServiceCategoryKind: sep.ServiceKind(0),
		}
		if err := s.repo.SetWithOwner("tp:1", tp, "global"); err != nil {
			return err
		}
	}
	if _, ok := s.repo.Get("tp:1:rc:1:tti:1:cti:1"); !ok {
		cti := &sep.ConsumptionTariffInterval{
			ConsumptionBlock: new(sep.ConsumptionBlockType),
			Resource:         &sep.Resource{HrefAttr: "/tp/1/rc/1/tti/1/cti/1"},
			Price:            150, // 150 * 10^-3 USD = $0.150/kWh
			StartValue:       0,
		}
		if err := s.repo.SetWithOwner("tp:1:rc:1:tti:1:cti:1", cti, "global"); err != nil {
			return err
		}
	}
	if _, ok := s.repo.Get("global:dc:volt-var-1"); !ok {
		curveMRID := sep.NormalizeMRID("volt-var-1")
		curveType := sep.DERCurveType(11) // Volt-Var
		yRefType := sep.DERUnitRefType(4) // %setMaxVar
		now := sep.TimeType(s.Clock().Unix())
		// Standard IEEE 1547 Category B Volt-Var curve (% Vnom -> % Qmax):
		//   92% V -> +44% Qmax (inject vars to boost voltage)
		//   98% V ->   0% Qmax (deadband lower edge)
		//  102% V ->   0% Qmax (deadband upper edge)
		//  108% V -> -44% Qmax (absorb vars to reduce voltage)
		vvCurve := &sep.DERCurve{
			IdentifiedObject: &sep.IdentifiedObject{
				Resource:    &sep.Resource{HrefAttr: "/derp/1/dc/volt-var-1"},
				MRID:        &sep.MRIDType{HexBinary128: &curveMRID},
				Description: "IEEE 1547 Cat B Volt-Var Curve",
			},
			CreationTime: &now,
			CurveType:    &curveType,
			XMultiplier:  sep.PowerOfTenMultiplierType(0),
			YMultiplier:  sep.PowerOfTenMultiplierType(0),
			YRefType:     &yRefType,
			CurveData: []*sep.CurveData{
				{Xvalue: 92, Yvalue: 44},
				{Xvalue: 98, Yvalue: 0},
				{Xvalue: 102, Yvalue: 0},
				{Xvalue: 108, Yvalue: -44},
			},
		}
		if err := s.repo.SetWithOwner("global:dc:volt-var-1", vvCurve, "global"); err != nil {
			return err
		}
	}
	return nil
}

// ResetOperationalState performs a clean-slate operational reset between runs:
// it clears all kv rows in the unified SQLite store, resets SimClock to wall
// clock, preserves (and refreshes if sslDir is non-empty) authorized_devices,
// and re-seeds the default TariffProfile and IEEE 1547 Volt-Var DERCurve.
func (s *Service) ResetOperationalState(sslDir string) error {
	if err := s.repo.Clear(); err != nil {
		return fmt.Errorf("clear operational store: %w", err)
	}
	s.Clock().Reset()
	if sslDir != "" && s.reg != nil {
		if err := s.reg.PopulateFromCertDir(sslDir); err != nil {
			log.Printf("operator: warning refreshing certs from %s during reset: %v", sslDir, err)
		}
	}
	if err := s.SeedDefaultTariff(); err != nil {
		return fmt.Errorf("re-seed default tariff: %w", err)
	}
	return nil
}

// ResolveTariffRateUSDPerKWh reads the active rate from TariffProfile (/tp/1) and
// its ConsumptionTariffInterval in the unified store, falling back to DefaultTariffRateUSDPerKWh.
func (s *Service) ResolveTariffRateUSDPerKWh() float64 {
	multExp := -3
	if val, ok := s.repo.Get("tp:1"); ok {
		if tp, ok := val.(*sep.TariffProfile); ok && tp.PricePowerOfTenMultiplier != nil {
			multExp = int(*tp.PricePowerOfTenMultiplier)
		}
	}
	entries := s.repo.GetByPrefix("tp:1:rc:1:tti:1:cti:")
	for _, entry := range entries {
		if cti, ok := entry.Value.(*sep.ConsumptionTariffInterval); ok && cti.Price > 0 {
			return float64(cti.Price) * math.Pow10(multExp)
		}
	}
	return DefaultTariffRateUSDPerKWh
}

// expandTopologyForMRIDs copies topology and ensures FRQ mRIDs inherit the node mapping
// of their owning device's LFDI or SFDI (so FeederAwareDispatcher.Schedule enforces limits
// whether callers map by LFDI, SFDI, or FRQ mRID).
func (s *Service) expandTopologyForMRIDs(topology FeederTopology, mridToOwner map[string]string) FeederTopology {
	nodeByID := make(map[string]string, len(topology.Mappings))
	for _, m := range topology.Mappings {
		nodeByID[m.DeviceLFDI] = m.NodeID
	}

	expanded := FeederTopology{
		Capacities: append([]NodeCapacity(nil), topology.Capacities...),
		Mappings:   append([]DeviceMapping(nil), topology.Mappings...),
	}
	for mrid, ownerSFDI := range mridToOwner {
		if _, exists := nodeByID[mrid]; exists {
			continue
		}
		if node, ok := nodeByID[ownerSFDI]; ok {
			expanded.Mappings = append(expanded.Mappings, DeviceMapping{DeviceLFDI: mrid, NodeID: node})
			continue
		}
		if sfdiVal, err := strconv.ParseUint(ownerSFDI, 10, 64); err == nil {
			padded := sep.FormatSFDIValue(sfdiVal)
			if node, ok := nodeByID[padded]; ok {
				expanded.Mappings = append(expanded.Mappings, DeviceMapping{DeviceLFDI: mrid, NodeID: node})
				continue
			}
		}
		if lfdi, ok := s.reg.LookupLFDIBySFDI(ownerSFDI); ok {
			if node, ok := nodeByID[lfdi]; ok {
				expanded.Mappings = append(expanded.Mappings, DeviceMapping{DeviceLFDI: mrid, NodeID: node})
			}
		}
	}
	return expanded
}

// HandleSchedule runs scheduling over live FlowReservationRequests in the unified store,
// persists FlowReservationResponses (/frp/{id}) and DERControls (/derp/1/derc/{id}),
// and returns the scheduled events as JSON.
func (s *Service) HandleSchedule(w http.ResponseWriter, r *http.Request) {
	var req ScheduleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid schedule request: %v", err), http.StatusBadRequest)
		return
	}

	if req.Duration == 0 && req.DurationSeconds > 0 {
		req.Duration = time.Duration(req.DurationSeconds) * time.Second
	}
	if req.StartTime.IsZero() {
		req.StartTime = s.Clock().Now().Truncate(time.Minute)
	}
	if req.Duration <= 0 {
		if req.Window == "day_ahead" {
			req.Duration = 24 * time.Hour
		} else {
			req.Duration = 5 * time.Minute
		}
	}

	// Collect all live FlowReservationRequests from the unified store, remembering each owner SFDI.
	var requests []*sep.FlowReservationRequest
	mridToOwner := make(map[string]string)
	mridToReq := make(map[string]*sep.FlowReservationRequest)

	entries, err := s.repo.GetAllEntriesWithError()
	if err != nil {
		log.Printf("operator: read operational data: %v", err)
		http.Error(w, "failed to load operational data", http.StatusInternalServerError)
		return
	}
	for _, entry := range entries {
		frq, ok := entry.Value.(*sep.FlowReservationRequest)
		if !ok || frq == nil {
			continue
		}
		requests = append(requests, frq)
		if frq.IdentifiedObject != nil && frq.MRID != nil && frq.MRID.HexBinary128 != nil {
			mrid := *frq.MRID.HexBinary128
			mridToOwner[mrid] = entry.OwnerID
			mridToReq[mrid] = frq
		}
	}

	gridReq := GridServiceRequest{
		StartTime: req.StartTime,
		Duration:  req.Duration,
		PowerKW:   req.PowerKW,
	}

	scheduler := NewScheduler(requests)
	var events []ScheduledEvent
	var schedErr error

	switch {
	case req.Topology != nil:
		expanded := s.expandTopologyForMRIDs(*req.Topology, mridToOwner)
		dispatcher := NewFeederAwareDispatcher(scheduler, nil, expanded)
		events, schedErr = dispatcher.Schedule(gridReq)
	case req.Window == "day_ahead":
		events, schedErr = scheduler.ScheduleDayAhead(req.StartTime)
	default:
		events, schedErr = scheduler.Schedule(gridReq)
	}

	now := sep.TimeType(s.Clock().Unix())

	// Persist corresponding FlowReservationResponse and DERControl records for each scheduled event.
	for i := range events {
		ev := &events[i]
		mrid := ev.DeviceLFDI
		ownerSFDI := mridToOwner[mrid]
		if ownerSFDI == "" {
			continue
		}
		if lfdi, ok := s.reg.LookupLFDIBySFDI(ownerSFDI); ok {
			ev.DeviceLFDI = lfdi
		}

		// Ensure Href and ResponseRequired attributes are populated on DERControl.
		if ev.Control != nil && ev.Control.RandomizableEvent != nil && ev.Control.RandomizableEvent.Event != nil &&
			ev.Control.RandomizableEvent.Event.RespondableSubscribableIdentifiedObject != nil {
			rsio := ev.Control.RandomizableEvent.Event.RespondableSubscribableIdentifiedObject
			if rsio.RespondableResource == nil {
				rsio.RespondableResource = &sep.RespondableResource{}
			}
			if rsio.RespondableResource.Resource == nil {
				rsio.RespondableResource.Resource = &sep.Resource{}
			}
			rsio.RespondableResource.Resource.HrefAttr = "/derp/1/derc/" + mrid
			rsio.RespondableResource.ResponseRequiredAttr = "03"
			ev.Control.RandomizableEvent.Event.CreationTime = &now
			if ev.Control.RandomizableEvent.Event.EventStatus != nil {
				ev.Control.RandomizableEvent.Event.EventStatus.DateTime = &now
			}
		}

		dercKey := fmt.Sprintf("derc:%s:%s", ownerSFDI, mrid)
		if err := s.repo.SetWithOwner(dercKey, ev.Control, ownerSFDI); err != nil {
			log.Printf("operator: failed to persist DERControl %s: %v", dercKey, err)
			http.Error(w, "failed to persist scheduled DERControl", http.StatusInternalServerError)
			return
		}

		// Build and persist matching FlowReservationResponse (/frp/<mrid>).
		frq := mridToReq[mrid]
		respMRID := sep.NormalizeMRID("frp-" + mrid)
		subjMRID := sep.NormalizeMRID(mrid)
		var interval *sep.DateTimeInterval
		var powerAvail *sep.ActivePower
		var energyAvail *sep.SignedRealEnergy
		if frq != nil {
			interval = frq.IntervalRequested
			if frq.PowerRequested != nil {
				powerAvail = &sep.ActivePower{
					Multiplier: frq.PowerRequested.Multiplier,
					Value:      frq.PowerRequested.Value,
				}
			}
			energyAvail = frq.EnergyRequested
		}
		if energyAvail == nil {
			energyAvail = &sep.SignedRealEnergy{}
		}
		frp := &sep.FlowReservationResponse{
			Event: &sep.Event{
				RespondableSubscribableIdentifiedObject: &sep.RespondableSubscribableIdentifiedObject{
					RespondableResource: &sep.RespondableResource{
						Resource: &sep.Resource{HrefAttr: "/frp/" + mrid},
					},
					MRID: &sep.MRIDType{HexBinary128: &respMRID},
				},
				CreationTime: &now,
				EventStatus: &sep.EventStatus{
					CurrentStatus: 0, // Scheduled
					DateTime:      &now,
				},
				Interval: interval,
			},
			EnergyAvailable: energyAvail,
			PowerAvailable:  powerAvail,
			Subject:         &sep.MRIDType{HexBinary128: &subjMRID},
		}

		frpKey := fmt.Sprintf("frp:%s:%s", ownerSFDI, mrid)
		if err := s.repo.SetWithOwner(frpKey, frp, ownerSFDI); err != nil {
			log.Printf("operator: failed to persist FlowReservationResponse %s: %v", frpKey, err)
			http.Error(w, "failed to persist FlowReservationResponse", http.StatusInternalServerError)
			return
		}
	}

	resp := ScheduleResponse{
		ScheduledCount: len(events),
		Events:         events,
	}
	if schedErr != nil {
		resp.Warning = schedErr.Error()
		log.Printf("operator: scheduling warning: %v", schedErr)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// HandleDR reads live LoadShedAvailability (/edev/{id}/lsl) records from the unified store,
// invokes DRScheduler.ScheduleDR (or FeederAwareDispatcher.ScheduleDR when Topology is provided),
// persists scheduled EndDeviceControl records for Blackstart cold-load pickup / Reserve dispatch,
// and returns the scheduled DR events as JSON.
func (s *Service) HandleDR(w http.ResponseWriter, r *http.Request) {
	var req DRRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid DR request: %v", err), http.StatusBadRequest)
		return
	}

	if req.Duration == 0 && req.DurationSeconds > 0 {
		req.Duration = time.Duration(req.DurationSeconds) * time.Second
	}
	if req.StartTime.IsZero() {
		req.StartTime = s.Clock().Now().Truncate(time.Minute)
	}
	if req.Duration <= 0 {
		req.Duration = 15 * time.Minute
	}

	// Collect live LoadShedAvailability records from the unified store.
	availability := make(map[string]*sep.LoadShedAvailability)
	lfdiToOwner := make(map[string]string)

	entries, err := s.repo.GetAllEntriesWithError()
	if err != nil {
		log.Printf("operator: read operational data: %v", err)
		http.Error(w, "failed to load operational data", http.StatusInternalServerError)
		return
	}
	for _, entry := range entries {
		lsa, ok := entry.Value.(*sep.LoadShedAvailability)
		if !ok || lsa == nil || entry.OwnerID == "" {
			continue
		}
		devID := entry.OwnerID
		if lfdi, ok := s.reg.LookupLFDIBySFDI(entry.OwnerID); ok && lfdi != "" {
			devID = lfdi
		}
		availability[devID] = lsa
		lfdiToOwner[devID] = entry.OwnerID
	}

	drSched := NewDRScheduler(availability)
	gridReq := GridServiceRequest{
		StartTime: req.StartTime,
		Duration:  req.Duration,
		PowerKW:   req.PowerKW,
	}

	var events []ScheduledDREvent
	var drErr error
	if req.Topology != nil {
		// Normalize topology mappings so SFDI-keyed entries also resolve by LFDI.
		expanded := FeederTopology{
			Capacities: append([]NodeCapacity(nil), req.Topology.Capacities...),
			Mappings:   append([]DeviceMapping(nil), req.Topology.Mappings...),
		}
		nodeByKey := make(map[string]string, len(req.Topology.Mappings))
		for _, m := range req.Topology.Mappings {
			nodeByKey[m.DeviceLFDI] = m.NodeID
		}
		for lfdi, ownerSFDI := range lfdiToOwner {
			if _, exists := nodeByKey[lfdi]; exists {
				continue
			}
			if node, ok := nodeByKey[ownerSFDI]; ok {
				expanded.Mappings = append(expanded.Mappings, DeviceMapping{DeviceLFDI: lfdi, NodeID: node})
			} else if sfdiVal, err := strconv.ParseUint(ownerSFDI, 10, 64); err == nil {
				if node, ok := nodeByKey[sep.FormatSFDIValue(sfdiVal)]; ok {
					expanded.Mappings = append(expanded.Mappings, DeviceMapping{DeviceLFDI: lfdi, NodeID: node})
				}
			}
		}
		dispatcher := NewFeederAwareDispatcher(nil, drSched, expanded)
		events, drErr = dispatcher.ScheduleDR(gridReq)
	} else {
		events, drErr = drSched.ScheduleDR(gridReq)
	}

	now := sep.TimeType(s.Clock().Unix())
	for i := range events {
		ev := &events[i]
		ownerSFDI := lfdiToOwner[ev.DeviceLFDI]
		if ownerSFDI == "" {
			continue
		}
		mrid := sep.NewID()
		if ev.Control != nil && ev.Control.RandomizableEvent != nil && ev.Control.RandomizableEvent.Event != nil &&
			ev.Control.RandomizableEvent.Event.RespondableSubscribableIdentifiedObject != nil {
			rsio := ev.Control.RandomizableEvent.Event.RespondableSubscribableIdentifiedObject
			if rsio.MRID != nil && rsio.MRID.HexBinary128 != nil && *rsio.MRID.HexBinary128 != "" {
				mrid = sep.NormalizeMRID(*rsio.MRID.HexBinary128)
			}
			rsio.MRID = &sep.MRIDType{HexBinary128: &mrid}
			if rsio.RespondableResource == nil {
				rsio.RespondableResource = &sep.RespondableResource{}
			}
			if rsio.RespondableResource.Resource == nil {
				rsio.RespondableResource.Resource = &sep.Resource{}
			}
			rsio.RespondableResource.Resource.HrefAttr = "/dr/1/edc/" + mrid
			rsio.RespondableResource.ResponseRequiredAttr = "03"
			ev.Control.RandomizableEvent.Event.CreationTime = &now
			ev.Control.RandomizableEvent.Event.EventStatus = &sep.EventStatus{
				CurrentStatus: 0, // Scheduled
				DateTime:      &now,
			}
			if ev.Control.DeviceCategory == nil {
				devCat := sep.DeviceCategoryType("00000008")
				ev.Control.DeviceCategory = &devCat
			}
		}

		// Persist EndDeviceControl so GET /dr/1/edc and GET /dr/1/actedc serve it.
		edcKey := fmt.Sprintf("edc:%s:%s", ownerSFDI, mrid)
		if err := s.repo.SetWithOwner(edcKey, ev.Control, ownerSFDI); err != nil {
			log.Printf("operator: failed to persist EndDeviceControl %s: %v", edcKey, err)
			http.Error(w, "failed to persist scheduled EndDeviceControl", http.StatusInternalServerError)
			return
		}
	}

	resp := DRResponse{
		ScheduledCount: len(events),
		Events:         events,
	}
	if drErr != nil {
		resp.Warning = drErr.Error()
		log.Printf("operator: DR scheduling warning: %v", drErr)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// HandleSettlement evaluates live DERControls against live MirrorUsagePoint readings in the
// unified store using the TariffProfile rate, writes Bill (CustomerAccount, CustomerAgreement,
// BillingPeriod, HistoricalReading) and PPY (Prepayment, AccountBalance, CreditRegister)
// resources back into the store, and returns the settlement summary as JSON.
func (s *Service) HandleSettlement(w http.ResponseWriter, r *http.Request) {
	var req SettlementRequest
	if r.Body != nil {
		body, err := io.ReadAll(r.Body)
		if err == nil && len(body) > 0 {
			if decErr := json.Unmarshal(body, &req); decErr != nil {
				http.Error(w, fmt.Sprintf("invalid settlement request: %v", decErr), http.StatusBadRequest)
				return
			}
		}
	}

	rate := req.RateUSDPerKWh
	if rate <= 0 {
		rate = s.ResolveTariffRateUSDPerKWh()
	}

	// Flush and fetch MUP readings across all owners once for Phase 5 settlement.
	mupRowsByOwner, err := s.repo.GetAllMUPReadingsByOwner()
	if err != nil {
		log.Printf("operator: failed to load mup_readings for settlement: %v", err)
		http.Error(w, "failed to load mup readings", http.StatusInternalServerError)
		return
	}

	// Group live DERControls and MirrorUsagePoints by owner SFDI.
	controlsByOwner := make(map[string][]*sep.DERControl)
	mupsByOwner := make(map[string][]*sep.MirrorUsagePoint)
	ownersSet := make(map[string]struct{})
	attachedMUPs := make(map[string]map[string]bool)

	entries, err := s.repo.GetAllEntriesWithError()
	if err != nil {
		log.Printf("operator: read operational data: %v", err)
		http.Error(w, "failed to load operational data", http.StatusInternalServerError)
		return
	}
	for _, entry := range entries {
		if entry.OwnerID == "" || entry.OwnerID == "global" {
			continue
		}
		switch v := entry.Value.(type) {
		case *sep.DERControl:
			controlsByOwner[entry.OwnerID] = append(controlsByOwner[entry.OwnerID], v)
			ownersSet[entry.OwnerID] = struct{}{}
		case *sep.MirrorUsagePoint:
			clone := *v
			parts := strings.SplitN(entry.Key, ":", 3)
			if len(parts) == 3 {
				mupID := parts[2]
				if ownerMUPs := mupRowsByOwner[entry.OwnerID]; ownerMUPs != nil {
					if rows := ownerMUPs[mupID]; len(rows) > 0 {
						clone.MirrorMeterReading = store.ReconstructMirrorMeterReadings(rows)
						if attachedMUPs[entry.OwnerID] == nil {
							attachedMUPs[entry.OwnerID] = make(map[string]bool)
						}
						attachedMUPs[entry.OwnerID][mupID] = true
					}
				}
			}
			mupsByOwner[entry.OwnerID] = append(mupsByOwner[entry.OwnerID], &clone)
			ownersSet[entry.OwnerID] = struct{}{}
		}
	}

	// Attach any mup_readings whose owner/mupID did not have a kv header entry.
	for ownerID, mupMap := range mupRowsByOwner {
		if ownerID == "" || ownerID == "global" {
			continue
		}
		for mupID, rows := range mupMap {
			if len(rows) == 0 || (attachedMUPs[ownerID] != nil && attachedMUPs[ownerID][mupID]) {
				continue
			}
			mupsByOwner[ownerID] = append(mupsByOwner[ownerID], &sep.MirrorUsagePoint{
				MirrorMeterReading: store.ReconstructMirrorMeterReadings(rows),
			})
			ownersSet[ownerID] = struct{}{}
		}
	}

	// Filter to a specific device if requested.
	targetOwners := make([]string, 0, len(ownersSet))
	if req.DeviceSFDI != "" {
		if sfdiVal, err := strconv.ParseUint(req.DeviceSFDI, 10, 64); err == nil {
			targetOwners = append(targetOwners, strconv.FormatUint(sfdiVal, 10))
		} else {
			targetOwners = append(targetOwners, req.DeviceSFDI)
		}
	} else if req.DeviceLFDI != "" {
		if sfdiVal, err := sep.ToSFDI(req.DeviceLFDI); err == nil {
			targetOwners = append(targetOwners, strconv.FormatUint(sfdiVal, 10))
		}
	} else {
		for owner := range ownersSet {
			targetOwners = append(targetOwners, owner)
		}
		sort.Strings(targetOwners)
	}

	now := sep.TimeType(s.Clock().Unix())
	records := make([]SettlementRecord, 0, len(targetOwners))

	for _, ownerSFDI := range targetOwners {
		lfdi := req.DeviceLFDI
		if resolved, ok := s.reg.LookupLFDIBySFDI(ownerSFDI); ok {
			lfdi = resolved
		}
		if lfdi == "" {
			for _, mup := range mupsByOwner[ownerSFDI] {
				if mup != nil && mup.DeviceLFDI != "" {
					lfdi = string(mup.DeviceLFDI)
					break
				}
			}
		}

		report := s.settlement.CalculateSettlement(lfdi, controlsByOwner[ownerSFDI], mupsByOwner[ownerSFDI], rate)
		if sfdiVal, err := strconv.ParseUint(ownerSFDI, 10, 64); err == nil {
			report.DeviceSFDI = sep.FormatSFDIValue(sfdiVal)
		} else {
			report.DeviceSFDI = ownerSFDI
		}

		creditMilliUSD := int64(math.Round(report.CreditUSD * 1000.0))

		rec, err := s.persistSettlement20305(ownerSFDI, lfdi, report, creditMilliUSD, now)
		if err != nil {
			log.Printf("operator: failed to persist settlement for %s: %v", ownerSFDI, err)
			http.Error(w, "failed to persist settlement records", http.StatusInternalServerError)
			return
		}
		records = append(records, rec)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(SettlementResponse{
		RateUSDPerKWh: rate,
		TariffHref:    "/tp/1",
		Records:       records,
	})
}

func (s *Service) persistSettlement20305(
	ownerSFDI string,
	lfdi string,
	report PerformanceReport,
	creditMilliUSD int64,
	now sep.TimeType,
) (SettlementRecord, error) {
	acctHref := "/bill/" + ownerSFDI
	caHref := acctHref + "/ca/1"
	actBPHref := caHref + "/actbp"
	bpListHref := caHref + "/bp"
	bpHref := bpListHref + "/1"
	verListHref := caHref + "/ver"
	ppyHref := "/ppy/" + ownerSFDI
	abHref := ppyHref + "/ab"
	crListHref := ppyHref + "/cr"

	mult := sep.PowerOfTenMultiplierType(-3) // 10^-3 USD (millidollars)
	currency := sep.CurrencyCode(840)        // USD

	// 1. CustomerAccount (/bill/<sfdi>)
	acctMRID := sep.NormalizeMRID("bill-" + ownerSFDI)
	acct := &sep.CustomerAccount{
		IdentifiedObject: &sep.IdentifiedObject{
			Resource:    &sep.Resource{HrefAttr: acctHref},
			MRID:        &sep.MRIDType{HexBinary128: &acctMRID},
			Description: "EGoT DER Settlement Account",
		},
		Currency:                  840,
		CustomerAccount:           ownerSFDI,
		CustomerName:              lfdi,
		PricePowerOfTenMultiplier: &mult,
		CustomerAgreementListLink: &sep.CustomerAgreementListLink{
			ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: acctHref + "/ca"}},
		},
	}
	if err := s.repo.SetWithOwner(fmt.Sprintf("bill:%s:acct", ownerSFDI), acct, ownerSFDI); err != nil {
		return SettlementRecord{}, err
	}

	// 2. CustomerAgreement (/bill/<sfdi>/ca/1)
	caMRID := sep.NormalizeMRID("ca-" + ownerSFDI + "-1")
	ca := &sep.CustomerAgreement{
		IdentifiedObject: &sep.IdentifiedObject{
			Resource:    &sep.Resource{HrefAttr: caHref},
			MRID:        &sep.MRIDType{HexBinary128: &caMRID},
			Description: "EGoT Settlement Agreement",
		},
		ActiveBillingPeriodListLink: &sep.ActiveBillingPeriodListLink{
			ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: actBPHref}},
		},
		BillingPeriodListLink: &sep.BillingPeriodListLink{
			ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: bpListHref}},
		},
		HistoricalReadingListLink: &sep.HistoricalReadingListLink{
			ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: verListHref}},
		},
		TariffProfileLink: &sep.TariffProfileLink{Link: &sep.Link{HrefAttr: "/tp/1"}},
		PrepaymentLink:    &sep.PrepaymentLink{Link: &sep.Link{HrefAttr: ppyHref}},
		ServiceAccount:    ownerSFDI,
	}
	if err := s.repo.SetWithOwner(fmt.Sprintf("bill:%s:ca:1", ownerSFDI), ca, ownerSFDI); err != nil {
		return SettlementRecord{}, err
	}

	// 3. BillingPeriod (/bill/<sfdi>/ca/1/bp/1, returned on /actbp)
	bp := &sep.BillingPeriod{
		Resource:        &sep.Resource{HrefAttr: bpHref},
		BillToDate:      creditMilliUSD,
		StatusTimeStamp: &now,
		Interval: &sep.DateTimeInterval{
			Start:    &now,
			Duration: 3600,
		},
	}
	if err := s.repo.SetWithOwner(fmt.Sprintf("bill:%s:ca:1:bp:1", ownerSFDI), bp, ownerSFDI); err != nil {
		return SettlementRecord{}, err
	}

	// 4. HistoricalReading (/bill/<sfdi>/ca/1/ver/<idx>)
	verID := sep.NewID()
	verHref := verListHref + "/" + verID
	verMRID := sep.NormalizeMRID(fmt.Sprintf("settle-%s-%s", ownerSFDI, verID))
	verDesc := fmt.Sprintf("kWh=%.2f credit_milli_usd=%d", report.EnergyDelivered, creditMilliUSD)
	if len(verDesc) > 32 {
		verDesc = fmt.Sprintf("credit_milli_usd=%d", creditMilliUSD)
	}
	if len(verDesc) > 32 {
		verDesc = verDesc[:32]
	}
	hr := &sep.HistoricalReading{
		BillingMeterReadingBase: &sep.BillingMeterReadingBase{
			MeterReadingBase: &sep.MeterReadingBase{
				IdentifiedObject: &sep.IdentifiedObject{
					Resource:    &sep.Resource{HrefAttr: verHref},
					MRID:        &sep.MRIDType{HexBinary128: &verMRID},
					Description: verDesc,
				},
			},
		},
	}
	if err := s.repo.SetWithOwner(fmt.Sprintf("bill:%s:ca:1:ver:%s", ownerSFDI, verID), hr, ownerSFDI); err != nil {
		return SettlementRecord{}, err
	}

	// 5. Prepayment (/ppy/<sfdi>), AccountBalance (/ppy/<sfdi>/ab), CreditRegister (/ppy/<sfdi>/cr/<idx>)
	ppyMRID := sep.NormalizeMRID("ppy-" + ownerSFDI)
	ppyMode := sep.PrepayModeType(1) // Credit / ESI wallet
	ppy := &sep.Prepayment{
		PrepayOperationStatusLink:          &sep.PrepayOperationStatusLink{Link: sep.NewLink(ppyHref + "/os")},
		SupplyInterruptionOverrideListLink: &sep.SupplyInterruptionOverrideListLink{ListLink: sep.NewListLink(sep.NewLink(ppyHref+"/si"), 0)},
		IdentifiedObject: &sep.IdentifiedObject{
			Resource:    &sep.Resource{HrefAttr: ppyHref},
			MRID:        &sep.MRIDType{HexBinary128: &ppyMRID},
			Description: "EGoT DER Settlement Wallet",
		},
		AccountBalanceLink:     &sep.AccountBalanceLink{Link: &sep.Link{HrefAttr: abHref}},
		CreditRegisterListLink: &sep.CreditRegisterListLink{ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: crListHref}}},
		PrepayMode:             &ppyMode,
	}
	if err := s.repo.SetWithOwner(fmt.Sprintf("ppy:%s:acct", ownerSFDI), ppy, ownerSFDI); err != nil {
		return SettlementRecord{}, err
	}

	creditStatus := sep.CreditStatusType(0) // OK
	ab := &sep.AccountBalance{
		Resource: &sep.Resource{HrefAttr: abHref},
		AvailableCredit: &sep.AccountingUnit{
			MonetaryUnit: &currency,
			Multiplier:   mult,
			Value:        int(creditMilliUSD),
		},
		CreditStatus: &creditStatus,
	}
	if err := s.repo.SetWithOwner(fmt.Sprintf("ppy:%s:ab", ownerSFDI), ab, ownerSFDI); err != nil {
		return SettlementRecord{}, err
	}

	crMRID := sep.NormalizeMRID(fmt.Sprintf("cr-%s-%s", ownerSFDI, verID))
	crDesc := fmt.Sprintf("Settlement credit $%.4f", report.CreditUSD)
	if len(crDesc) > 32 {
		crDesc = crDesc[:32]
	}
	cr := &sep.CreditRegister{
		IdentifiedObject: &sep.IdentifiedObject{
			Resource:    &sep.Resource{HrefAttr: crListHref + "/" + verID},
			MRID:        &sep.MRIDType{HexBinary128: &crMRID},
			Description: crDesc,
		},
		CreditAmount: &sep.AccountingUnit{
			MonetaryUnit: &currency,
			Multiplier:   mult,
			Value:        int(creditMilliUSD),
		},
		EffectiveTime: &now,
	}
	if err := s.repo.SetWithOwner(fmt.Sprintf("ppy:%s:cr:%s", ownerSFDI, verID), cr, ownerSFDI); err != nil {
		return SettlementRecord{}, err
	}

	return SettlementRecord{
		PerformanceReport:     report,
		BillAccountHref:       acctHref,
		ActiveBillingHref:     actBPHref,
		HistoricalReadingHref: verHref,
		AccountBalanceHref:    abHref,
		CreditMilliUSD:        creditMilliUSD,
	}, nil
}
