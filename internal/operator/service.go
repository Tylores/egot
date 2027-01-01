package operator

import (
	"context"
	"encoding/gob"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"strings"
	"sync"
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
	gob.Register(&sep.TimeTariffInterval{})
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
	Duration        time.Duration   `json:"duration,omitempty"`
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
	Duration        time.Duration   `json:"duration,omitempty"`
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
	RunID         string             `json:"run_id,omitempty"`
	StepSeconds   uint32             `json:"step_seconds,omitempty"`
	ServiceRates  map[string]float64 `json:"service_rates,omitempty"`
	IntervalRates []IntervalRate     `json:"interval_rates,omitempty"`
	DeviceLFDI    string             `json:"device_lfdi,omitempty"`
	DeviceSFDI    string             `json:"device_sfdi,omitempty"`
	RateUSDPerKWh float64            `json:"rate_usd_per_kwh,omitempty"`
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
	RunID         string             `json:"run_id,omitempty"`
	RateUSDPerKWh float64            `json:"rate_usd_per_kwh"`
	TariffHref    string             `json:"tariff_href"`
	Records       []SettlementRecord `json:"records"`
}

// Service wires the operator scheduler, DR dispatcher, simulated clock, and
// settlement engine directly onto the unified SQLite store and device registry.
type Service struct {
	mutations  sync.Mutex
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
	s.mutations.Lock()
	defer s.mutations.Unlock()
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

func (s *Service) device(owner string) string {
	if s.reg != nil {
		if id, ok := s.reg.LookupLFDIBySFDI(owner); ok {
			return strings.ToUpper(id)
		}
	}
	return ""
}

// Distinguish an omitted duration (the window default) from an invalid zero.
// Validate seconds before converting to time.Duration to avoid overflow.
type dispatchInput struct {
	StartTime       time.Time       `json:"start_time"`
	Duration        *time.Duration  `json:"duration"`
	DurationSeconds *int64          `json:"duration_seconds"`
	PowerKW         float64         `json:"power_kw"`
	Window          string          `json:"window,omitempty"`
	Topology        *FeederTopology `json:"topology,omitempty"`
}

func (in dispatchInput) duration(fallback time.Duration) (time.Duration, error) {
	d := fallback
	if in.DurationSeconds != nil {
		seconds := *in.DurationSeconds
		if seconds <= 0 || seconds > int64(maxDispatchDuration/time.Second) {
			return 0, fmt.Errorf("duration_seconds must be between 1 and 86400")
		}
		d = time.Duration(seconds) * time.Second
	}
	if in.Duration != nil && (*in.Duration != 0 || in.DurationSeconds == nil) {
		d = *in.Duration
	}
	return d, validateDuration(d)
}

// HandleSchedule runs scheduling over live FlowReservationRequests in the unified store,
// persists FlowReservationResponses (/frp/{id}) and DERControls (/derp/1/derc/{id}),
// and returns the scheduled events as JSON.
func (s *Service) HandleSchedule(w http.ResponseWriter, r *http.Request) {
	var req dispatchInput
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid schedule request: %v", err), http.StatusBadRequest)
		return
	}

	window := EIMWindow
	fallback := 5 * time.Minute
	switch req.Window {
	case "day_ahead":
		window = DayAheadWindow
		fallback = 24 * time.Hour
	case "", "eim":
	default:
		http.Error(w, "invalid scheduling window", 400)
		return
	}
	duration, err := req.duration(fallback)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	resp, err := s.schedule(r.Context(), req, window, duration)
	if err != nil {
		log.Printf("operator: schedule: %v", err)
		http.Error(w, "failed to schedule", 500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Service) schedule(ctx context.Context, req dispatchInput, window ScheduleWindow, duration time.Duration) (ScheduleResponse, error) {
	s.mutations.Lock()
	defer s.mutations.Unlock()
	if req.StartTime.IsZero() {
		req.StartTime = s.Clock().Now().Truncate(time.Minute)
	}
	if window == DayAheadWindow {
		req.StartTime = req.StartTime.Truncate(time.Hour)
	}
	gridReq := GridServiceRequest{StartTime: req.StartTime, Duration: duration, PowerKW: req.PowerKW}
	scheduler := NewScheduler(nil)
	scheduler.owners = make(map[*sep.FlowReservationRequest]string)
	scheduler.devices = make(map[string]string)
	byKey := make(map[requestKey]*sep.FlowReservationRequest)
	err := s.repo.VisitPrefix(ctx, "frq:", func(entry store.Entry) {
		f, ok := entry.Value.(*sep.FlowReservationRequest)
		if !ok || entry.OwnerID == "" || !eligibleBid(f, gridReq) {
			return
		}
		key := requestKey{entry.OwnerID, *f.MRID.HexBinary128}
		scheduler.owners[f] = key.owner
		scheduler.Requests = append(scheduler.Requests, f)
		byKey[key] = f
	})
	if err != nil {
		return ScheduleResponse{}, err
	}
	for key := range byKey {
		scheduler.devices[key.owner] = s.device(key.owner)
	}
	var topology FeederTopology
	if req.Topology != nil {
		topology = *req.Topology
	}
	events, schedErr := NewFeederAwareDispatcher(scheduler, nil, topology).schedule(gridReq, window)
	batch := make([]store.Entry, 0, 2*len(events))
	now := sep.TimeType(s.Clock().Unix())

	// Persist corresponding FlowReservationResponse and DERControl records for each scheduled event.
	for i := range events {
		ev := &events[i]
		mrid, ownerSFDI := ev.key.mrid, ev.key.owner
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
		batch = append(batch, store.Entry{Key: dercKey, OwnerID: ownerSFDI, Value: ev.Control})

		// Build and persist matching FlowReservationResponse (/frp/<mrid>).
		frq := byKey[ev.key]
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
		batch = append(batch, store.Entry{Key: frpKey, OwnerID: ownerSFDI, Value: frp})
	}

	if err := s.repo.WriteBatch(ctx, batch); err != nil {
		return ScheduleResponse{}, err
	}
	resp := ScheduleResponse{
		ScheduledCount: len(events),
		Events:         events,
	}
	if schedErr != nil {
		resp.Warning = schedErr.Error()
		log.Printf("operator: scheduling warning: %v", schedErr)
	}

	return resp, nil
}

// HandleDR reads live LoadShedAvailability (/edev/{id}/lsl) records from the unified store,
// invokes DRScheduler.ScheduleDR (or FeederAwareDispatcher.ScheduleDR when Topology is provided),
// persists scheduled EndDeviceControl records for Blackstart cold-load pickup / Reserve dispatch,
// and returns the scheduled DR events as JSON.
func (s *Service) HandleDR(w http.ResponseWriter, r *http.Request) {
	var req dispatchInput
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid DR request: %v", err), http.StatusBadRequest)
		return
	}

	duration, err := req.duration(15 * time.Minute)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	resp, err := s.dispatchDR(r.Context(), req, duration)
	if err != nil {
		log.Printf("operator: DR: %v", err)
		http.Error(w, "failed to dispatch DR", 500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Service) dispatchDR(ctx context.Context, req dispatchInput, duration time.Duration) (DRResponse, error) {
	s.mutations.Lock()
	defer s.mutations.Unlock()
	if req.StartTime.IsZero() {
		req.StartTime = s.Clock().Now().Truncate(time.Minute)
	}

	// Collect live LoadShedAvailability records from the unified store.
	availability := make(map[string]*sep.LoadShedAvailability)
	lfdiToOwner := make(map[string]string)

	err := s.repo.VisitPrefix(ctx, "lsa:", func(entry store.Entry) {
		lsa, ok := entry.Value.(*sep.LoadShedAvailability)
		if !ok || lsa == nil || entry.OwnerID == "" {
			return
		}
		devID := entry.OwnerID
		if lfdi := s.device(entry.OwnerID); lfdi != "" {
			devID = lfdi
		}
		availability[devID] = lsa
		lfdiToOwner[devID] = entry.OwnerID
	})
	if err != nil {
		return DRResponse{}, err
	}

	drSched := NewDRScheduler(availability)
	gridReq := GridServiceRequest{
		StartTime: req.StartTime,
		Duration:  duration,
		PowerKW:   req.PowerKW,
	}

	drSched.owners = lfdiToOwner
	var topology FeederTopology
	if req.Topology != nil {
		topology = *req.Topology
	}
	events, drErr := NewFeederAwareDispatcher(nil, drSched, topology).ScheduleDR(gridReq)
	batch := make([]store.Entry, 0, len(events))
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
		batch = append(batch, store.Entry{Key: edcKey, OwnerID: ownerSFDI, Value: ev.Control})
	}

	if err := s.repo.WriteBatch(ctx, batch); err != nil {
		return DRResponse{}, err
	}
	resp := DRResponse{
		ScheduledCount: len(events),
		Events:         events,
	}
	if drErr != nil {
		resp.Warning = drErr.Error()
		log.Printf("operator: DR scheduling warning: %v", drErr)
	}

	return resp, nil
}

func settlementID(runID, owner, lfdi string) string {
	return sep.NormalizeMRID("settlement/" + runID + "/" + owner + "/" + lfdi)
}

func settlementResources(batch *[]store.Entry, runID string, period sep.DateTimeInterval, ownerSFDI string, report PerformanceReport, total int64, writeAccount bool) SettlementRecord {
	lfdi := report.DeviceLFDI
	now := *period.Start + int64(period.Duration)
	creditMilliUSD := int64(math.Round(report.CreditUSD * 1000))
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

	if writeAccount {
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
			CustomerName:              ownerSFDI,
			PricePowerOfTenMultiplier: &mult,
			CustomerAgreementListLink: &sep.CustomerAgreementListLink{
				ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: acctHref + "/ca"}},
			},
		}
		*batch = append(*batch, store.Entry{Key: fmt.Sprintf("bill:%s:acct", ownerSFDI), OwnerID: ownerSFDI, Value: acct})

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
		*batch = append(*batch, store.Entry{Key: fmt.Sprintf("bill:%s:ca:1", ownerSFDI), OwnerID: ownerSFDI, Value: ca})

		// 3. BillingPeriod (/bill/<sfdi>/ca/1/bp/1, returned on /actbp)
		bp := &sep.BillingPeriod{
			Resource:        &sep.Resource{HrefAttr: bpHref},
			BillToDate:      total,
			StatusTimeStamp: &now,
			Interval:        &period,
		}
		*batch = append(*batch, store.Entry{Key: fmt.Sprintf("bill:%s:ca:1:bp:1", ownerSFDI), OwnerID: ownerSFDI, Value: bp})

		// 4. Prepayment (/ppy/<sfdi>), AccountBalance (/ppy/<sfdi>/ab), CreditRegister (/ppy/<sfdi>/cr/<idx>)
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
		*batch = append(*batch, store.Entry{Key: fmt.Sprintf("ppy:%s:acct", ownerSFDI), OwnerID: ownerSFDI, Value: ppy})

		creditStatus := sep.CreditStatusType(0) // OK
		ab := &sep.AccountBalance{
			Resource: &sep.Resource{HrefAttr: abHref},
			AvailableCredit: &sep.AccountingUnit{
				MonetaryUnit: &currency,
				Multiplier:   mult,
				Value:        int(total),
			},
			CreditStatus: &creditStatus,
		}
		*batch = append(*batch, store.Entry{Key: fmt.Sprintf("ppy:%s:ab", ownerSFDI), OwnerID: ownerSFDI, Value: ab})

	}
	// 5. HistoricalReading (/bill/<sfdi>/ca/1/ver/<idx>)
	verID := settlementID(runID, ownerSFDI, lfdi)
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
	*batch = append(*batch, store.Entry{Key: fmt.Sprintf("bill:%s:ca:1:ver:%s", ownerSFDI, verID), OwnerID: ownerSFDI, Value: hr})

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
	*batch = append(*batch, store.Entry{Key: fmt.Sprintf("ppy:%s:cr:%s", ownerSFDI, verID), OwnerID: ownerSFDI, Value: cr})

	return SettlementRecord{
		PerformanceReport:     report,
		BillAccountHref:       acctHref,
		ActiveBillingHref:     actBPHref,
		HistoricalReadingHref: verHref,
		AccountBalanceHref:    abHref,
		CreditMilliUSD:        creditMilliUSD,
	}
}
