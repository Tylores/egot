package operator

import (
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/sep"
)

// IEEE 2030.5 FlowDirection & Sign-Convention Conversion Table
// ============================================================
// IEEE 2030.5 uses IEC 61968-9 FlowDirectionType (see sep/sep.go lines 2694–2720)
// in the Generator/Producer frame of reference. At the utility-to-premises PCC
// meter boundary, "Forward" is power delivered from the grid to the premises
// (load / absorption), and "Reverse" is power backfed from the premises/DER to
// the grid (generation / injection):
//
//	| IEEE 2030.5 MUP (ReadingType.FlowDirection) | Meaning (Grid->Premises PCC) | Reading.value | internal/operator (+ = inject, - = load) | OpenDSS Generator.kW |
//	|---------------------------------------------|------------------------------|---------------|------------------------------------------|----------------------|
//	| 1  (Forward)                                | Delivered to premises (load) | >= 0 (|val|)  | Negative (-|val|)                        | < 0 (load/charging)  |
//	| 19 (Reverse)                                | Received from DER (inject)   | >= 0 (|val|)  | Positive (+|val|)                        | > 0 (injection)      |
//	| 4  (Net = |Forward| - |Reverse|)            | Net load (+load, -inject)    | Signed        | Negated (-val)                           | -val                 |
//	| 0 / omitted (Not Applicable)                | Legacy signed convention     | Signed        | Direct (+val: +inject, -load)            | +val                 |
//
// Supported ReadingType.Uom values (IEC 61968-9, sep/sep.go lines 2902–2935):
//   - 38 (W) or 0 / omitted: Average real power in Watts over Reading.timePeriod.duration
//     -> kWh = (signedW * dt) / (3600 * 1000)
//   - 72 (Wh): Real energy in Watt-hours (already integrated over interval)
//     -> kWh = signedWh / 1000
//   - Other UOMs (e.g., 29 = V, 63 = var, 73 = varh, 33 = Hz): Ignored for active-energy
//     kWh settlement so reactive power and voltage telemetry do not corrupt active kWh.
const (
	FlowDirectionNotApplicable sep.FlowDirectionType = 0
	FlowDirectionForward       sep.FlowDirectionType = 1
	FlowDirectionNet           sep.FlowDirectionType = 4
	FlowDirectionReverse       sep.FlowDirectionType = 19

	UomNotApplicable sep.UomType = 0
	UomVoltage       sep.UomType = 29
	UomRealPowerW    sep.UomType = 38
	UomReactiveVar   sep.UomType = 63
	UomRealEnergyWh  sep.UomType = 72
	UomReactiveVarh  sep.UomType = 73
)

// PerformanceReport summarizes how well a DER followed its instructions
// and the resulting monetary settlement credit.
type PerformanceReport struct {
	DeviceLFDI        string  `json:"device_lfdi"`
	DeviceSFDI        string  `json:"device_sfdi,omitempty"`
	Accuracy          float64 `json:"accuracy"`         // 0.0 to 1.0
	EnergyDelivered   float64 `json:"energy_delivered"` // kWh (signed: + injection, - load reduction)
	EnergyScheduled   float64 `json:"energy_scheduled"` // kWh (signed: + injection, - load reduction)
	GrossDeliveredKWh float64 `json:"gross_delivered_kwh"`
	GrossScheduledKWh float64 `json:"gross_scheduled_kwh"`
	RateUSDPerKWh     float64 `json:"rate_usd_per_kwh,omitempty"`
	CreditUSD         float64 `json:"credit_usd,omitempty"`
}

// SettlementEngine compares schedules against actual telemetry.
type SettlementEngine struct{}

// applyFlowDirection converts a raw scaled Reading.value into the internal/operator
// sign convention (+ = injection/generation, - = load/absorption) based on
// ReadingType.FlowDirection.
func applyFlowDirection(raw float64, rt *sep.ReadingType) float64 {
	if rt == nil || rt.FlowDirection == nil {
		return raw
	}
	switch *rt.FlowDirection {
	case FlowDirectionForward:
		// Forward (grid -> premises) values are positive magnitudes representing load/absorption.
		return -math.Abs(raw)
	case FlowDirectionReverse:
		// Reverse (DER -> grid) values are positive magnitudes representing generation/injection.
		return math.Abs(raw)
	case FlowDirectionNet:
		// Net = |Forward| - |Reverse| (positive = net load), so negate for injection-positive convention.
		return -raw
	default:
		// 0 (Not Applicable) or unspecified: preserve legacy signed convention.
		return raw
	}
}

type commitment struct {
	start, end, created int64
	kw                  float64
	service             string
}

func activePeriod(e *sep.RandomizableEvent) (int64, int64, bool) {
	if e == nil || e.Event == nil || e.Interval == nil || e.Interval.Start == nil || e.Interval.Duration == 0 || (e.EventStatus != nil && e.EventStatus.CurrentStatus >= 2) {
		return 0, 0, false
	}
	start := *e.Interval.Start
	end := start + int64(e.Interval.Duration)
	return start, end, start >= 0 && end > start
}

func controlWindow(v any) (commitment, bool) {
	var e *sep.RandomizableEvent
	var c commitment
	switch x := v.(type) {
	case *sep.DERControl:
		if x == nil || x.DERControlBase == nil || x.DERControlBase.OpModTargetW == nil {
			return c, false
		}
		target := x.DERControlBase.OpModTargetW
		if target.DisabledAttr != nil && *target.DisabledAttr {
			return c, false
		}
		e = x.RandomizableEvent
		c.kw = activePowerKW(target.ActivePower)
		c.service = "der"
	case *sep.EndDeviceControl:
		if x == nil || x.TargetReduction == nil || x.TargetReduction.Type == nil {
			return c, false
		}
		e = x.RandomizableEvent
		c.service = "dr"
		// The simulator reports shed load as positive grid support.
		c.kw = float64(x.TargetReduction.Value)
		switch *x.TargetReduction.Type {
		case 0:
			if e == nil || e.Event == nil || e.Interval == nil || e.Interval.Duration == 0 {
				return c, false
			}
			c.kw *= 3600 / float64(e.Interval.Duration)
		case 1:
		case 2:
			c.kw /= 1000
		default:
			return c, false
		}
	default:
		return c, false
	}
	var ok bool
	c.start, c.end, ok = activePeriod(e)
	if !ok || c.kw == 0 {
		return c, false
	}
	if e.CreationTime != nil {
		c.created = *e.CreationTime
	}
	return c, true
}

// timeline tracks changes in measured power. A Wh measurement represents
// average power over its own period, so partial overlaps earn only their share.
type timeline map[int64]float64

func (t timeline) addMeter(samples []store.EnergySample, step uint32, windows []commitment) {
	hasWh := false
	for _, s := range samples {
		if s.Wh {
			hasWh = true
			break
		}
	}
	active := samples[:0]
	for _, s := range samples {
		if s.Wh == hasWh {
			active = append(active, s)
		}
	}
	sort.SliceStable(active, func(i, j int) bool { return active[i].Start < active[j].Start })
	var previous int64
	for i, s := range active {
		if i > 0 && s.Start > active[i-1].Start {
			previous = s.Start - active[i-1].Start
		}
		duration := int64(s.Duration)
		if duration == 0 {
			duration = int64(step)
			if duration == 0 && i+1 < len(active) {
				duration = active[i+1].Start - s.Start
			}
			if duration == 0 {
				duration = previous
			}
			if duration == 0 {
				for _, c := range windows {
					if c.start <= s.Start && s.Start < c.end && (duration == 0 || duration > c.end-s.Start) {
						duration = c.end - s.Start
					}
				}
			}
		}
		if duration <= 0 || s.Start < 0 || s.Start > math.MaxInt64-duration {
			continue
		}
		kw := s.Value / 1000
		if s.Wh {
			kw *= 3600 / float64(duration)
		}
		t[s.Start] += kw
		t[s.Start+duration] -= kw
	}
}

func inlineSamples(m *sep.MirrorUsagePoint, start int64) []store.EnergySample {
	var samples []store.EnergySample
	for _, meter := range m.MirrorMeterReading {
		if meter == nil {
			continue
		}
		rt := meter.ReadingType
		var uom sep.UomType
		scale := 1.0
		if rt != nil {
			if rt.Uom != nil {
				uom = *rt.Uom
			}
			if rt.PowerOfTenMultiplier != nil {
				scale = math.Pow10(int(*rt.PowerOfTenMultiplier))
			}
		}
		if uom != 0 && uom != UomRealEnergyWh && uom != UomRealPowerW {
			continue
		}
		add := func(r *sep.Reading, cursor int64, dt uint32) int64 {
			if r == nil || r.ReadingBase == nil {
				return cursor
			}
			if p := r.TimePeriod; p != nil {
				if p.Start != nil {
					cursor = *p.Start
				}
				if p.Duration != 0 {
					dt = p.Duration
				}
			}
			if dt == 0 && rt != nil && rt.IntervalLength != nil {
				dt = *rt.IntervalLength
			}
			samples = append(samples, store.EnergySample{Start: cursor, Duration: dt, Wh: uom == UomRealEnergyWh, Value: applyFlowDirection(float64(r.Value)*scale, rt)})
			return cursor + int64(dt)
		}
		add(meter.Reading, start, 0)
		cursor := start
		for _, set := range meter.MirrorReadingSet {
			if set == nil || len(set.Reading) == 0 {
				continue
			}
			var dt uint32
			if set.ReadingSetBase != nil && set.TimePeriod != nil {
				if set.TimePeriod.Start != nil {
					cursor = *set.TimePeriod.Start
				}
				dt = set.TimePeriod.Duration / uint32(len(set.Reading))
			}
			if rt != nil && rt.IntervalLength != nil && *rt.IntervalLength > 0 {
				dt = *rt.IntervalLength
			}
			for _, r := range set.Reading {
				cursor = add(r, cursor, dt)
			}
		}
	}
	return samples
}

// Split at every control, price and sample boundary. Adjacent periods share
// an endpoint but never share energy. A replacement instruction takes
// precedence over an older one, with DER winning simultaneous DR ties.
func (e *SettlementEngine) evaluate(lfdi string, windows []commitment, measured timeline, rates pricing) PerformanceReport {
	report := PerformanceReport{DeviceLFDI: lfdi, RateUSDPerKWh: rates.base, Accuracy: 1}
	if len(windows) == 0 {
		return report
	}
	sort.SliceStable(windows, func(i, j int) bool { return windows[i].start < windows[j].start })
	points := make([]int64, 0, len(measured)+2*len(windows))
	for at := range measured {
		points = append(points, at)
	}
	for _, w := range windows {
		points = append(points, w.start, w.end)
	}
	points = append(points, rates.boundaries...)
	slices.Sort(points)
	points = slices.Compact(points)
	var active []commitment
	var power, matched float64
	for i, at := range points[:len(points)-1] {
		power += measured[at]
		for len(windows) > 0 && windows[0].start <= at {
			active = append(active, windows[0])
			windows = windows[1:]
		}
		live := active[:0]
		var chosen commitment
		for _, w := range active {
			if w.end <= at {
				continue
			}
			live = append(live, w)
			if chosen.end == 0 || w.created > chosen.created || w.created == chosen.created && (w.start > chosen.start || w.start == chosen.start && w.service == "der") {
				chosen = w
			}
		}
		active = live
		if len(active) == 0 {
			continue
		}
		hours := float64(points[i+1]-at) / 3600
		target, actual := chosen.kw*hours, power*hours
		accuracy := max(0, 1-math.Abs(actual-target)/math.Abs(target))
		matched += math.Abs(target) * accuracy
		report.EnergyScheduled += target
		report.EnergyDelivered += actual
		report.GrossScheduledKWh += math.Abs(target)
		report.GrossDeliveredKWh += math.Abs(actual)
		report.CreditUSD += min(math.Abs(target), math.Abs(actual)) * accuracy * rates.at(chosen.service, at)
	}
	if report.GrossScheduledKWh > 0 {
		report.Accuracy = matched / report.GrossScheduledKWh
	}
	return report
}

func (e *SettlementEngine) CalculatePerformance(lfdi string, controls []*sep.DERControl, readings []*sep.MirrorUsagePoint) PerformanceReport {
	return e.CalculateSettlement(lfdi, controls, readings, 0)
}

func (e *SettlementEngine) CalculateSettlement(lfdi string, controls []*sep.DERControl, readings []*sep.MirrorUsagePoint, rate float64) PerformanceReport {
	var windows []commitment
	start := int64(math.MaxInt64)
	for _, ctrl := range controls {
		if c, ok := controlWindow(ctrl); ok {
			windows = append(windows, c)
			start = min(start, c.start)
		}
	}
	measured := make(timeline)
	if len(windows) > 0 {
		for _, m := range readings {
			if m != nil && (lfdi == "" || m.DeviceLFDI == "" || strings.EqualFold(lfdi, string(m.DeviceLFDI))) {
				measured.addMeter(inlineSamples(m, start), 0, windows)
			}
		}
	}
	if !validRate(rate) {
		rate = 0
	}
	return e.evaluate(lfdi, windows, measured, pricing{base: rate})
}
