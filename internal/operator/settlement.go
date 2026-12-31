package operator

import (
	"math"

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
//   | IEEE 2030.5 MUP (ReadingType.FlowDirection) | Meaning (Grid->Premises PCC) | Reading.value | internal/operator (+ = inject, - = load) | OpenDSS Generator.kW |
//   |---------------------------------------------|------------------------------|---------------|------------------------------------------|----------------------|
//   | 1  (Forward)                                | Delivered to premises (load) | >= 0 (|val|)  | Negative (-|val|)                        | < 0 (load/charging)  |
//   | 19 (Reverse)                                | Received from DER (inject)   | >= 0 (|val|)  | Positive (+|val|)                        | > 0 (injection)      |
//   | 4  (Net = |Forward| - |Reverse|)            | Net load (+load, -inject)    | Signed        | Negated (-val)                           | -val                 |
//   | 0 / omitted (Not Applicable)                | Legacy signed convention     | Signed        | Direct (+val: +inject, -load)            | +val                 |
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
	DeviceLFDI      string  `json:"device_lfdi"`
	DeviceSFDI      string  `json:"device_sfdi,omitempty"`
	Accuracy        float64 `json:"accuracy"`         // 0.0 to 1.0
	EnergyDelivered float64 `json:"energy_delivered"` // kWh (signed: + injection, - load reduction)
	EnergyScheduled float64 `json:"energy_scheduled"` // kWh (signed: + injection, - load reduction)
	RateUSDPerKWh   float64 `json:"rate_usd_per_kwh,omitempty"`
	CreditUSD       float64 `json:"credit_usd,omitempty"`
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

// readingEnergyKWh converts a MirrorMeterReading sample into signed active energy (kWh)
// in internal/operator sign convention (+ = injection, - = load).
// Returns (0, false) for non-active-energy UOMs (such as voltage V or reactive var/varh).
func readingEnergyKWh(rb *sep.ReadingBase, rt *sep.ReadingType) (float64, bool) {
	if rb == nil {
		return 0, false
	}

	uom := UomNotApplicable
	if rt != nil && rt.Uom != nil {
		uom = *rt.Uom
	}
	if uom != UomNotApplicable && uom != UomRealPowerW && uom != UomRealEnergyWh {
		return 0, false
	}

	scale := 1.0
	if rt != nil && rt.PowerOfTenMultiplier != nil {
		scale = math.Pow10(int(*rt.PowerOfTenMultiplier))
	}
	scaled := applyFlowDirection(float64(rb.Value)*scale, rt)

	if uom == UomRealEnergyWh {
		return scaled / 1000.0, true
	}

	dt := 3600.0 // default to 1 hour (3600 seconds) if missing
	if rb.TimePeriod != nil && rb.TimePeriod.Duration > 0 {
		dt = float64(rb.TimePeriod.Duration)
	}
	return (scaled * dt) / (3600.0 * 1000.0), true
}

// CalculatePerformance compares a list of controls against usage telemetry.
func (e *SettlementEngine) CalculatePerformance(lfdi string, controls []*sep.DERControl, readings []*sep.MirrorUsagePoint) PerformanceReport {
	totalDelivered := 0.0
	totalScheduled := 0.0

	// When a MirrorUsagePoint provides authoritative real-energy (Uom=72 Wh)
	// readings alongside instantaneous/average power (Uom=38 W), integrate only
	// the Wh register so active energy is never double-counted.
	hasWhChannel := false
	for _, r := range readings {
		if r == nil {
			continue
		}
		for _, mmr := range r.MirrorMeterReading {
			if mmr != nil && mmr.ReadingType != nil && mmr.ReadingType.Uom != nil && *mmr.ReadingType.Uom == UomRealEnergyWh {
				hasWhChannel = true
				break
			}
		}
		if hasWhChannel {
			break
		}
	}

	for _, r := range readings {
		if r == nil {
			continue
		}
		for _, mmr := range r.MirrorMeterReading {
			if mmr == nil {
				continue
			}
			if hasWhChannel {
				if mmr.ReadingType == nil || mmr.ReadingType.Uom == nil || *mmr.ReadingType.Uom != UomRealEnergyWh {
					continue
				}
			}
			if mmr.Reading != nil && mmr.Reading.ReadingBase != nil {
				if kwh, ok := readingEnergyKWh(mmr.Reading.ReadingBase, mmr.ReadingType); ok {
					totalDelivered += kwh
				}
			}
			for _, rs := range mmr.MirrorReadingSet {
				if rs == nil {
					continue
				}
				for _, rd := range rs.Reading {
					if rd != nil && rd.ReadingBase != nil {
						if kwh, ok := readingEnergyKWh(rd.ReadingBase, mmr.ReadingType); ok {
							totalDelivered += kwh
						}
					}
				}
			}
		}
	}

	for _, c := range controls {
		if c != nil && c.DERControlBase != nil && c.DERControlBase.OpModTargetW != nil && c.DERControlBase.OpModTargetW.ActivePower != nil {
			dt := 3600.0 // default to 1 hour if missing
			if c.RandomizableEvent != nil &&
				c.RandomizableEvent.Event != nil &&
				c.RandomizableEvent.Event.Interval != nil &&
				c.RandomizableEvent.Event.Interval.Duration > 0 {
				dt = float64(c.RandomizableEvent.Event.Interval.Duration)
			}
			scale := math.Pow10(int(c.DERControlBase.OpModTargetW.Multiplier))
			watts := float64(c.DERControlBase.OpModTargetW.Value) * scale
			energyKWh := (watts * dt) / (3600.0 * 1000.0)
			totalScheduled += energyKWh
		}
	}

	accuracy := 1.0
	if totalScheduled != 0 {
		accuracy = 1.0 - math.Abs(totalDelivered-totalScheduled)/math.Abs(totalScheduled)
	} else if totalDelivered != 0 {
		accuracy = 0.0
	}
	if accuracy < 0 {
		accuracy = 0
	}

	return PerformanceReport{
		DeviceLFDI:      lfdi,
		Accuracy:        accuracy,
		EnergyDelivered: totalDelivered,
		EnergyScheduled: totalScheduled,
	}
}

// CalculateSettlement evaluates performance and computes the monetary settlement credit
// in USD using the provided tariff rate ($/kWh). Both positive injection and negative
// load-reduction commitments earn positive credit proportional to verified delivery
// and tracking accuracy.
func (e *SettlementEngine) CalculateSettlement(lfdi string, controls []*sep.DERControl, readings []*sep.MirrorUsagePoint, rateUSDPerKWh float64) PerformanceReport {
	report := e.CalculatePerformance(lfdi, controls, readings)
	report.RateUSDPerKWh = rateUSDPerKWh
	if rateUSDPerKWh > 0 && report.Accuracy > 0 {
		// Cap credited energy at the magnitude of the scheduled commitment when scheduled != 0.
		creditedKWh := math.Abs(report.EnergyDelivered)
		if report.EnergyScheduled != 0 && creditedKWh > math.Abs(report.EnergyScheduled) {
			creditedKWh = math.Abs(report.EnergyScheduled)
		}
		report.CreditUSD = creditedKWh * report.Accuracy * rateUSDPerKWh
	}
	return report
}
