package operator

import (
	"math"

	"github.com/Tylores/egot/sep"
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

func readingEnergyKWh(rb *sep.ReadingBase, rt *sep.ReadingType) float64 {
	if rb == nil {
		return 0
	}
	dt := 3600.0 // default to 1 hour (3600 seconds) if missing
	if rb.TimePeriod != nil && rb.TimePeriod.Duration > 0 {
		dt = float64(rb.TimePeriod.Duration)
	}
	scale := 1.0
	if rt != nil && rt.PowerOfTenMultiplier != nil {
		scale = math.Pow10(int(*rt.PowerOfTenMultiplier))
	}
	watts := float64(rb.Value) * scale
	return (watts * dt) / (3600.0 * 1000.0)
}

// CalculatePerformance compares a list of controls against usage telemetry.
func (e *SettlementEngine) CalculatePerformance(lfdi string, controls []*sep.DERControl, readings []*sep.MirrorUsagePoint) PerformanceReport {
	totalDelivered := 0.0
	totalScheduled := 0.0

	for _, r := range readings {
		if r == nil {
			continue
		}
		for _, mmr := range r.MirrorMeterReading {
			if mmr == nil {
				continue
			}
			if mmr.Reading != nil && mmr.Reading.ReadingBase != nil {
				totalDelivered += readingEnergyKWh(mmr.Reading.ReadingBase, mmr.ReadingType)
			}
			for _, rs := range mmr.MirrorReadingSet {
				if rs == nil {
					continue
				}
				for _, rd := range rs.Reading {
					if rd != nil && rd.ReadingBase != nil {
						totalDelivered += readingEnergyKWh(rd.ReadingBase, mmr.ReadingType)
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
			scale := 1.0
			if c.DERControlBase.OpModTargetW.Multiplier != nil {
				scale = math.Pow10(int(*c.DERControlBase.OpModTargetW.Multiplier))
			}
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
