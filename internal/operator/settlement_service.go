package operator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/sep"
)

const latestSettlement = "settlement:latest"

// GET returns the exact last committed summary, including after restart.
// The default run spans the data since ResetOperationalState.
func (s *Service) HandleSettlement(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		rows, err := s.repo.GetByPrefixWithError(latestSettlement)
		if err != nil {
			http.Error(w, "cannot read settlement", 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if len(rows) == 0 {
			_ = json.NewEncoder(w).Encode(SettlementResponse{Records: []SettlementRecord{}})
			return
		}
		data, ok := rows[0].Value.([]byte)
		if !ok {
			http.Error(w, "invalid settlement summary", 500)
			return
		}
		_, _ = w.Write(data)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, HEAD, POST")
		http.Error(w, "unsupported method", 405)
		return
	}
	var req SettlementRequest
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "invalid request", 400)
		return
	}
	body = bytes.TrimSpace(body)
	if len(body) > 0 {
		// Distinguish an explicit zero or null from an omitted default price.
		var input struct {
			*SettlementRequest
			Rate json.RawMessage `json:"rate_usd_per_kwh"`
		}
		input.SettlementRequest = &req
		if body[0] != '{' || json.Unmarshal(body, &input) != nil {
			http.Error(w, "invalid settlement request", 400)
			return
		}
		if input.Rate != nil && (json.Unmarshal(input.Rate, &req.RateUSDPerKWh) != nil || !validRate(req.RateUSDPerKWh)) {
			http.Error(w, "rate_usd_per_kwh must be finite and positive", 400)
			return
		}
	}
	if req.RunID == "" {
		req.RunID = "default"
	}
	req.DeviceLFDI = strings.ToUpper(strings.TrimSpace(req.DeviceLFDI))
	if req.DeviceSFDI != "" {
		if n, err := strconv.ParseUint(req.DeviceSFDI, 10, 64); err == nil {
			req.DeviceSFDI = strconv.FormatUint(n, 10)
		}
	}
	s.mutations.Lock()
	prices, err := s.tariffPricing()
	if err != nil {
		s.mutations.Unlock()
		log.Printf("operator: read tariff: %v", err)
		http.Error(w, "cannot load active tariff", 500)
		return
	}
	if err := prices.apply(req); err != nil {
		s.mutations.Unlock()
		http.Error(w, err.Error(), 400)
		return
	}
	data, err := s.settle(r.Context(), req, prices)
	s.mutations.Unlock()
	if err != nil {
		log.Printf("operator: settlement: %v", err)
		http.Error(w, "failed to settle run", 500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

func (s *Service) settle(ctx context.Context, req SettlementRequest, prices pricing) ([]byte, error) {
	if err := s.repo.FlushMUPReadings(ctx); err != nil {
		return nil, err
	}
	owners := []string{req.DeviceSFDI}
	if req.DeviceSFDI == "" {
		var err error
		owners, err = s.repo.SettlementOwners(ctx)
		if err != nil {
			return nil, err
		}
	}
	summary := SettlementResponse{RunID: req.RunID, RateUSDPerKWh: prices.base, TariffHref: "/tp/1", Records: make([]SettlementRecord, 0, len(owners))}
	batch := make([]store.Entry, 0, 7*len(owners)+1)
	for _, owner := range owners {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		reports, period, err := s.ownerReports(ctx, owner, req, prices)
		if err != nil {
			return nil, err
		}
		if len(reports) == 0 {
			continue
		}
		var total int64
		var selected []PerformanceReport
		for _, report := range reports {
			amount := math.Round(report.CreditUSD * 1000)
			if req.DeviceLFDI != "" && report.DeviceLFDI != req.DeviceLFDI {
				// Preserve other devices' credits when repricing just one meter.
				key := "ppy:" + owner + ":cr:" + settlementID(req.RunID, owner, report.DeviceLFDI)
				rows, err := s.repo.GetByOwnerAndPrefixWithError(owner, key)
				if err != nil {
					return nil, err
				}
				if len(rows) == 0 {
					continue
				}
				cr, ok := rows[0].Value.(*sep.CreditRegister)
				if !ok || cr.CreditAmount == nil || cr.CreditAmount.Value < 0 {
					return nil, fmt.Errorf("invalid credit %s", key)
				}
				amount = float64(cr.CreditAmount.Value)
			} else {
				selected = append(selected, report)
			}
			if math.IsNaN(amount) || amount >= float64(math.MaxInt64-total) {
				return nil, fmt.Errorf("invalid credit for %s", owner)
			}
			total += int64(amount)
		}
		for i, report := range selected {
			rec := settlementResources(&batch, req.RunID, period, owner, report, total, i == 0)
			summary.Records = append(summary.Records, rec)
		}
	}
	data, err := json.Marshal(summary)
	if err != nil {
		return nil, err
	}
	batch = append(batch, store.Entry{Key: latestSettlement, OwnerID: "global", Value: data})
	if err := s.repo.WriteBatch(ctx, batch); err != nil {
		return nil, err
	}
	return data, nil
}

// Process one owner at a time. MUP IDs are local to the owner, and multiple
// meters for the same physical device share a single measurement timeline.
func (s *Service) ownerReports(ctx context.Context, owner string, req SettlementRequest, prices pricing) ([]PerformanceReport, sep.DateTimeInterval, error) {
	var period sep.DateTimeInterval
	meters, err := s.repo.GetByOwnerAndPrefixWithError(owner, "mup:")
	if err != nil {
		return nil, period, err
	}
	device := s.device(owner)
	if device == "" && req.DeviceLFDI != "" {
		if n, err := sep.ToSFDI(req.DeviceLFDI); err == nil && strconv.FormatUint(n, 10) == owner {
			device = req.DeviceLFDI
		}
	}
	type header struct {
		id, lfdi string
		meter    *sep.MirrorUsagePoint
	}
	var headers []header
	groups := make(map[string]timeline)
	for _, entry := range meters {
		m, ok := entry.Value.(*sep.MirrorUsagePoint)
		if !ok {
			continue
		}
		id := strings.TrimPrefix(entry.Key, "mup:"+owner+":")
		lfdi := strings.ToUpper(strings.TrimSpace(string(m.DeviceLFDI)))
		if lfdi == "" {
			lfdi = device
		}
		headers = append(headers, header{id, lfdi, m})
		groups[lfdi] = make(timeline)
	}
	if len(groups) == 0 {
		groups[device] = make(timeline)
	}
	if req.DeviceLFDI != "" && groups[req.DeviceLFDI] == nil {
		return nil, period, nil
	}
	var windows []commitment
	first, last := int64(math.MaxInt64), int64(0)
	for _, prefix := range []string{"derc:", "edc:"} {
		controls, err := s.repo.GetByOwnerAndPrefixWithError(owner, prefix)
		if err != nil {
			return nil, period, err
		}
		for _, item := range controls {
			if c, ok := controlWindow(item.Value); ok {
				first = min(first, c.start)
				last = max(last, c.end)
				windows = append(windows, c)
			}
		}
	}
	if len(windows) == 0 {
		first = 0
	}
	period = sep.DateTimeInterval{Start: &first, Duration: uint32(min(last-first, math.MaxUint32))}
	if len(windows) > 0 {
		samples, err := s.repo.OwnerEnergy(ctx, owner, first, last)
		if err != nil {
			return nil, period, err
		}
		for _, h := range headers {
			rows, ok := samples[h.id]
			if !ok {
				rows = inlineSamples(h.meter, first)
			}
			groups[h.lfdi].addMeter(rows, req.StepSeconds, windows)
			delete(samples, h.id)
		}
		// Headerless legacy samples can only be attributed to the owner.
		for _, id := range slices.Sorted(maps.Keys(samples)) {
			if groups[device] == nil {
				groups[device] = make(timeline)
			}
			groups[device].addMeter(samples[id], req.StepSeconds, windows)
		}
	}
	var reports []PerformanceReport
	for _, id := range slices.Sorted(maps.Keys(groups)) {
		report := s.settlement.evaluate(id, windows, groups[id], prices)
		report.DeviceSFDI = owner
		if n, err := strconv.ParseUint(owner, 10, 64); err == nil {
			report.DeviceSFDI = sep.FormatSFDIValue(n)
		}
		reports = append(reports, report)
	}
	return reports, period, nil
}
