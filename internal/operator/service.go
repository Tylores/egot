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
	"time"

	"github.com/Tylores/egot/internal/registry"
	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/sep"
)

func init() {
	gob.Register(&sep.FlowReservationRequest{})
	gob.Register(&sep.FlowReservationResponse{})
	gob.Register(&sep.DERControl{})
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

// Service wires the operator scheduler and settlement engine directly onto the
// unified SQLite store and device registry.
type Service struct {
	repo       *store.Store
	reg        *registry.Registry
	settlement *SettlementEngine
}

// NewService constructs a live operator Service backed by repo and reg.
func NewService(repo *store.Store, reg *registry.Registry) *Service {
	return &Service{
		repo:       repo,
		reg:        reg,
		settlement: &SettlementEngine{},
	}
}

// RegisterRoutes attaches the operator orchestration endpoints onto mux.
func (s *Service) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /operator/schedule", s.HandleSchedule)
	mux.HandleFunc("POST /operator/settlement", s.HandleSettlement)
	mux.HandleFunc("GET /operator/settlement", s.HandleSettlement)
}

// SeedDefaultTariff ensures a default TariffProfile (/tp/1) and
// ConsumptionTariffInterval (/tp/1/rc/1/tti/1/cti/1) exist in the store.
func (s *Service) SeedDefaultTariff() error {
	if _, ok := s.repo.Get("tp:1"); !ok {
		mrid := "tp-1"
		currency := sep.CurrencyCode(840)
		mult := sep.PowerOfTenMultiplierType(-3)
		primacy := sep.PrimacyType(1)
		svcKind := sep.ServiceKind(0)
		tp := &sep.TariffProfile{
			IdentifiedObject: &sep.IdentifiedObject{
				Resource:    &sep.Resource{HrefAttr: "/tp/1"},
				MRID:        &sep.MRIDType{HexBinary128: &mrid},
				Description: "EGoT Default Grid Service Tariff ($0.15/kWh)",
			},
			Currency:                  &currency,
			PricePowerOfTenMultiplier: &mult,
			Primacy:                   &primacy,
			RateCode:                  "EGOT-GRID-SVC",
			RateComponentListLink: &sep.RateComponentListLink{
				ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/tp/1/rc"}},
			},
			ServiceCategoryKind: &svcKind,
		}
		if err := s.repo.SetWithOwner("tp:1", tp, "global"); err != nil {
			return err
		}
	}
	if _, ok := s.repo.Get("tp:1:rc:1:tti:1:cti:1"); !ok {
		cti := &sep.ConsumptionTariffInterval{
			Resource:   &sep.Resource{HrefAttr: "/tp/1/rc/1/tti/1/cti/1"},
			Price:      150, // 150 * 10^-3 USD = $0.150/kWh
			StartValue: 0,
		}
		if err := s.repo.SetWithOwner("tp:1:rc:1:tti:1:cti:1", cti, "global"); err != nil {
			return err
		}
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
		req.StartTime = time.Now().Truncate(time.Minute)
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

	for _, entry := range s.repo.GetAllEntries() {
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
		dispatcher := NewFeederAwareDispatcher(scheduler, nil, *req.Topology)
		events, schedErr = dispatcher.Schedule(gridReq)
	case req.Window == "day_ahead":
		events, schedErr = scheduler.ScheduleDayAhead(req.StartTime)
	default:
		events, schedErr = scheduler.Schedule(gridReq)
	}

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
		}

		dercKey := fmt.Sprintf("derc:%s:%s", ownerSFDI, mrid)
		if err := s.repo.SetWithOwner(dercKey, ev.Control, ownerSFDI); err != nil {
			log.Printf("operator: failed to persist DERControl %s: %v", dercKey, err)
			http.Error(w, "failed to persist scheduled DERControl", http.StatusInternalServerError)
			return
		}

		// Build and persist matching FlowReservationResponse (/frp/<mrid>).
		frq := mridToReq[mrid]
		respMRID := "frp-" + mrid
		subjMRID := mrid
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
		now := sep.TimeType(time.Now().Unix())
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

	// Group live DERControls and MirrorUsagePoints by owner SFDI.
	controlsByOwner := make(map[string][]*sep.DERControl)
	mupsByOwner := make(map[string][]*sep.MirrorUsagePoint)
	ownersSet := make(map[string]struct{})

	for _, entry := range s.repo.GetAllEntries() {
		if entry.OwnerID == "" || entry.OwnerID == "global" {
			continue
		}
		switch v := entry.Value.(type) {
		case *sep.DERControl:
			controlsByOwner[entry.OwnerID] = append(controlsByOwner[entry.OwnerID], v)
			ownersSet[entry.OwnerID] = struct{}{}
		case *sep.MirrorUsagePoint:
			mupsByOwner[entry.OwnerID] = append(mupsByOwner[entry.OwnerID], v)
			ownersSet[entry.OwnerID] = struct{}{}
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

	now := sep.TimeType(time.Now().Unix())
	records := make([]SettlementRecord, 0, len(targetOwners))

	for _, ownerSFDI := range targetOwners {
		lfdi := req.DeviceLFDI
		if resolved, ok := s.reg.LookupLFDIBySFDI(ownerSFDI); ok {
			lfdi = resolved
		}
		if lfdi == "" {
			for _, mup := range mupsByOwner[ownerSFDI] {
				if mup != nil && mup.DeviceLFDI != "" {
					lfdi = mup.DeviceLFDI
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
	acctMRID := "bill-" + ownerSFDI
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
	caMRID := "ca-" + ownerSFDI + "-1"
	ca := &sep.CustomerAgreement{
		IdentifiedObject: &sep.IdentifiedObject{
			Resource:    &sep.Resource{HrefAttr: caHref},
			MRID:        &sep.MRIDType{HexBinary128: &caMRID},
			Description: "Grid Service Settlement Agreement",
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
	existingVer := s.repo.GetByOwnerAndPrefix(ownerSFDI, fmt.Sprintf("bill:%s:ca:1:ver:", ownerSFDI))
	verID := strconv.Itoa(len(existingVer) + 1)
	verHref := verListHref + "/" + verID
	verMRID := fmt.Sprintf("settle-%s-%s", ownerSFDI, verID)
	hr := &sep.HistoricalReading{
		BillingMeterReadingBase: &sep.BillingMeterReadingBase{
			MeterReadingBase: &sep.MeterReadingBase{
				IdentifiedObject: &sep.IdentifiedObject{
					Resource: &sep.Resource{HrefAttr: verHref},
					MRID:     &sep.MRIDType{HexBinary128: &verMRID},
					Description: fmt.Sprintf(
						"delivered_kwh=%.4f scheduled_kwh=%.4f accuracy=%.4f rate_usd_kwh=%.4f credit_usd=%.4f credit_milli_usd=%d",
						report.EnergyDelivered, report.EnergyScheduled, report.Accuracy, report.RateUSDPerKWh, report.CreditUSD, creditMilliUSD,
					),
				},
			},
		},
	}
	if err := s.repo.SetWithOwner(fmt.Sprintf("bill:%s:ca:1:ver:%s", ownerSFDI, verID), hr, ownerSFDI); err != nil {
		return SettlementRecord{}, err
	}

	// 5. Prepayment (/ppy/<sfdi>), AccountBalance (/ppy/<sfdi>/ab), CreditRegister (/ppy/<sfdi>/cr/<idx>)
	ppyMRID := "ppy-" + ownerSFDI
	ppyMode := sep.PrepayModeType(1) // Credit / ESI wallet
	ppy := &sep.Prepayment{
		IdentifiedObject: &sep.IdentifiedObject{
			Resource:    &sep.Resource{HrefAttr: ppyHref},
			MRID:        &sep.MRIDType{HexBinary128: &ppyMRID},
			Description: "EGoT DER Settlement Credit Wallet",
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
			Multiplier:   &mult,
			Value:        int(creditMilliUSD),
		},
		CreditStatus: &creditStatus,
	}
	if err := s.repo.SetWithOwner(fmt.Sprintf("ppy:%s:ab", ownerSFDI), ab, ownerSFDI); err != nil {
		return SettlementRecord{}, err
	}

	crMRID := fmt.Sprintf("cr-%s-%s", ownerSFDI, verID)
	cr := &sep.CreditRegister{
		IdentifiedObject: &sep.IdentifiedObject{
			Resource:    &sep.Resource{HrefAttr: crListHref + "/" + verID},
			MRID:        &sep.MRIDType{HexBinary128: &crMRID},
			Description: fmt.Sprintf("Settlement credit $%.4f", report.CreditUSD),
		},
		CreditAmount: &sep.AccountingUnit{
			MonetaryUnit: &currency,
			Multiplier:   &mult,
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
