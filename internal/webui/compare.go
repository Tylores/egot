package webui

import (
	"bytes"
	"encoding/csv"
	"errors"
	"math"
	"strconv"
)

const (
	ansiMinVoltagePU = 0.95
	ansiMaxVoltagePU = 1.05
)

// AlignedStepRow pairs step-level metrics from Run A (Baseline) and Run B (Grid Service).
type AlignedStepRow struct {
	Step           int     `json:"step"`
	ISOTimeA       string  `json:"iso_time_a"`
	ISOTimeB       string  `json:"iso_time_b"`
	MinPUA         float64 `json:"min_pu_a"`
	MinPUB         float64 `json:"min_pu_b"`
	DeltaMinPU     float64 `json:"delta_min_pu"`
	AvgPUA         float64 `json:"avg_pu_a"`
	AvgPUB         float64 `json:"avg_pu_b"`
	MaxPUA         float64 `json:"max_pu_a"`
	MaxPUB         float64 `json:"max_pu_b"`
	DeltaMaxPU     float64 `json:"delta_max_pu"`
	LossesKWA      float64 `json:"losses_kw_a"`
	LossesKWB      float64 `json:"losses_kw_b"`
	DeltaLossesKW  float64 `json:"delta_losses_kw"`
	ScheduledKWhB  float64 `json:"scheduled_kwh_b"`
	VerifiedKWhB   float64 `json:"verified_kwh_b"`
	VerifiedKVarhB float64 `json:"verified_kvarh_b"`
	HTTPP95MsA     float64 `json:"http_p95_ms_a"`
	HTTPP95MsB     float64 `json:"http_p95_ms_b"`
	CreditUSDA     float64 `json:"credit_usd_a"`
	CreditUSDB     float64 `json:"credit_usd_b"`
}

// ComparisonReport summarizes KPI deltas and aligned time series between Run A (Baseline)
// and Run B (Grid Service).
type ComparisonReport struct {
	RunA RunMeta `json:"run_a"`
	RunB RunMeta `json:"run_b"`

	// Voltage envelope KPIs
	MinPUA              float64 `json:"min_pu_a"`
	MinPUB              float64 `json:"min_pu_b"`
	DeltaMinPU          float64 `json:"delta_min_pu"`
	MaxPUA              float64 `json:"max_pu_a"`
	MaxPUB              float64 `json:"max_pu_b"`
	DeltaMaxPU          float64 `json:"delta_max_pu"`
	MeanPUA             float64 `json:"mean_pu_a"`
	MeanPUB             float64 `json:"mean_pu_b"`
	DeltaMeanPU         float64 `json:"delta_mean_pu"`
	ExcursionStepsA     int     `json:"excursion_steps_a"`
	ExcursionStepsB     int     `json:"excursion_steps_b"`
	DeltaExcursionSteps int     `json:"delta_excursion_steps"`

	// Feeder loss KPIs
	PeakLossKWA          float64 `json:"peak_loss_kw_a"`
	PeakLossKWB          float64 `json:"peak_loss_kw_b"`
	DeltaPeakLossKW      float64 `json:"delta_peak_loss_kw"`
	PeakLossReductionPct float64 `json:"peak_loss_reduction_pct"`
	MeanLossKWA          float64 `json:"mean_loss_kw_a"`
	MeanLossKWB          float64 `json:"mean_loss_kw_b"`
	DeltaMeanLossKW      float64 `json:"delta_mean_loss_kw"`
	MeanLossReductionPct float64 `json:"mean_loss_reduction_pct"`
	TotalLossKWhA        float64 `json:"total_loss_kwh_a"`
	TotalLossKWhB        float64 `json:"total_loss_kwh_b"`
	DeltaLossKWh         float64 `json:"delta_loss_kwh"`

	// Energy, verification, latency & settlement KPIs
	ScheduledKWhA     float64 `json:"scheduled_kwh_a"`
	ScheduledKWhB     float64 `json:"scheduled_kwh_b"`
	VerifiedKWhA      float64 `json:"verified_kwh_a"`
	VerifiedKWhB      float64 `json:"verified_kwh_b"`
	VerifiedKVarhB    float64 `json:"verified_kvarh_b"`
	ComplianceRatioB  float64 `json:"compliance_ratio_b"`
	MeanHTTPP95MsA    float64 `json:"mean_http_p95_ms_a"`
	MeanHTTPP95MsB    float64 `json:"mean_http_p95_ms_b"`
	MaxHTTPP95MsB     float64 `json:"max_http_p95_ms_b"`
	SettledCreditUSDA float64 `json:"settled_credit_usd_a"`
	SettledCreditUSDB float64 `json:"settled_credit_usd_b"`
	SettledPPYUSDB    float64 `json:"settled_ppy_usd_b"`
	DeltaCreditUSD    float64 `json:"delta_credit_usd"`

	AlignedSteps []AlignedStepRow `json:"aligned_steps"`
}

// CompareRuns computes KPI deltas and aligned step rows between runA (Baseline) and runB (Service).
func CompareRuns(runA, runB *RunDetail) (*ComparisonReport, error) {
	if runA == nil || runA.Summary == nil || len(runA.Summary.StepRecords) == 0 {
		return nil, errors.New("Run A has no completed step records")
	}
	if runB == nil || runB.Summary == nil || len(runB.Summary.StepRecords) == 0 {
		return nil, errors.New("Run B has no completed step records")
	}

	stepsA := runA.Summary.StepRecords
	stepsB := runB.Summary.StepRecords
	n := len(stepsA)
	if len(stepsB) < n {
		n = len(stepsB)
	}

	rep := &ComparisonReport{
		RunA:         runA.Meta,
		RunB:         runB.Meta,
		MinPUA:       stepsA[0].BusMinPU,
		MinPUB:       stepsB[0].BusMinPU,
		MaxPUA:       stepsA[0].BusMaxPU,
		MaxPUB:       stepsB[0].BusMaxPU,
		AlignedSteps: make([]AlignedStepRow, 0, n),
	}

	dtHoursA := float64(maxInt(runA.Summary.StepSeconds, 300)) / 3600.0
	dtHoursB := float64(maxInt(runB.Summary.StepSeconds, 300)) / 3600.0

	var sumAvgPUA, sumAvgPUB float64
	var sumLossA, sumLossB float64
	var sumP95A, sumP95B float64
	var absSchedB, absErrB, absVerB float64

	for i := 0; i < n; i++ {
		a := stepsA[i]
		b := stepsB[i]

		if a.BusMinPU < rep.MinPUA {
			rep.MinPUA = a.BusMinPU
		}
		if b.BusMinPU < rep.MinPUB {
			rep.MinPUB = b.BusMinPU
		}
		if a.BusMaxPU > rep.MaxPUA {
			rep.MaxPUA = a.BusMaxPU
		}
		if b.BusMaxPU > rep.MaxPUB {
			rep.MaxPUB = b.BusMaxPU
		}
		if a.BusMinPU < ansiMinVoltagePU || a.BusMaxPU > ansiMaxVoltagePU {
			rep.ExcursionStepsA++
		}
		if b.BusMinPU < ansiMinVoltagePU || b.BusMaxPU > ansiMaxVoltagePU {
			rep.ExcursionStepsB++
		}

		sumAvgPUA += a.BusAvgPU
		sumAvgPUB += b.BusAvgPU

		if a.LossesKW > rep.PeakLossKWA {
			rep.PeakLossKWA = a.LossesKW
		}
		if b.LossesKW > rep.PeakLossKWB {
			rep.PeakLossKWB = b.LossesKW
		}
		sumLossA += a.LossesKW
		sumLossB += b.LossesKW
		rep.TotalLossKWhA += a.LossesKW * dtHoursA
		rep.TotalLossKWhB += b.LossesKW * dtHoursB

		rep.ScheduledKWhA += a.ScheduledKWh
		rep.ScheduledKWhB += b.ScheduledKWh
		rep.VerifiedKWhA += a.VerifiedKWh
		rep.VerifiedKWhB += b.VerifiedKWh
		rep.VerifiedKVarhB += b.VerifiedKVarh

		absSchedB += math.Abs(b.ScheduledKWh)
		absVerB += math.Abs(b.VerifiedKWh)
		absErrB += math.Abs(b.ScheduledKWh - b.VerifiedKWh)

		sumP95A += a.HTTPP95Ms
		sumP95B += b.HTTPP95Ms
		if b.HTTPP95Ms > rep.MaxHTTPP95MsB {
			rep.MaxHTTPP95MsB = b.HTTPP95Ms
		}

		rep.AlignedSteps = append(rep.AlignedSteps, AlignedStepRow{
			Step:           i,
			ISOTimeA:       a.ISOTime,
			ISOTimeB:       b.ISOTime,
			MinPUA:         round5(a.BusMinPU),
			MinPUB:         round5(b.BusMinPU),
			DeltaMinPU:     round5(b.BusMinPU - a.BusMinPU),
			AvgPUA:         round5(a.BusAvgPU),
			AvgPUB:         round5(b.BusAvgPU),
			MaxPUA:         round5(a.BusMaxPU),
			MaxPUB:         round5(b.BusMaxPU),
			DeltaMaxPU:     round5(b.BusMaxPU - a.BusMaxPU),
			LossesKWA:      round4(a.LossesKW),
			LossesKWB:      round4(b.LossesKW),
			DeltaLossesKW:  round4(b.LossesKW - a.LossesKW),
			ScheduledKWhB:  round6(b.ScheduledKWh),
			VerifiedKWhB:   round6(b.VerifiedKWh),
			VerifiedKVarhB: round6(b.VerifiedKVarh),
			HTTPP95MsA:     round3(a.HTTPP95Ms),
			HTTPP95MsB:     round3(b.HTTPP95Ms),
			CreditUSDA:     round4(a.CumulativeBillCreditUSD),
			CreditUSDB:     round4(b.CumulativeBillCreditUSD),
		})
	}

	fn := float64(n)
	rep.MinPUA = round5(rep.MinPUA)
	rep.MinPUB = round5(rep.MinPUB)
	rep.DeltaMinPU = round5(rep.MinPUB - rep.MinPUA)
	rep.MaxPUA = round5(rep.MaxPUA)
	rep.MaxPUB = round5(rep.MaxPUB)
	rep.DeltaMaxPU = round5(rep.MaxPUB - rep.MaxPUA)
	rep.MeanPUA = round5(sumAvgPUA / fn)
	rep.MeanPUB = round5(sumAvgPUB / fn)
	rep.DeltaMeanPU = round5(rep.MeanPUB - rep.MeanPUA)
	rep.DeltaExcursionSteps = rep.ExcursionStepsB - rep.ExcursionStepsA

	rep.PeakLossKWA = round4(rep.PeakLossKWA)
	rep.PeakLossKWB = round4(rep.PeakLossKWB)
	rep.DeltaPeakLossKW = round4(rep.PeakLossKWB - rep.PeakLossKWA)
	if rep.PeakLossKWA > 1e-9 {
		rep.PeakLossReductionPct = round2(((rep.PeakLossKWA - rep.PeakLossKWB) / rep.PeakLossKWA) * 100.0)
	}

	rep.MeanLossKWA = round4(sumLossA / fn)
	rep.MeanLossKWB = round4(sumLossB / fn)
	rep.DeltaMeanLossKW = round4(rep.MeanLossKWB - rep.MeanLossKWA)
	if rep.MeanLossKWA > 1e-9 {
		rep.MeanLossReductionPct = round2(((rep.MeanLossKWA - rep.MeanLossKWB) / rep.MeanLossKWA) * 100.0)
	}

	rep.TotalLossKWhA = round4(rep.TotalLossKWhA)
	rep.TotalLossKWhB = round4(rep.TotalLossKWhB)
	rep.DeltaLossKWh = round4(rep.TotalLossKWhB - rep.TotalLossKWhA)

	rep.ScheduledKWhA = round6(rep.ScheduledKWhA)
	rep.ScheduledKWhB = round6(rep.ScheduledKWhB)
	rep.VerifiedKWhA = round6(rep.VerifiedKWhA)
	rep.VerifiedKWhB = round6(rep.VerifiedKWhB)
	rep.VerifiedKVarhB = round6(rep.VerifiedKVarhB)

	if len(runB.Summary.DERRecords) > 0 {
		var sumComp float64
		for _, dr := range runB.Summary.DERRecords {
			sumComp += dr.ComplianceRatio
		}
		rep.ComplianceRatioB = round4(sumComp / float64(len(runB.Summary.DERRecords)))
	} else if absSchedB > 1e-9 {
		rep.ComplianceRatioB = round4(math.Max(0.0, 1.0-(absErrB/absSchedB)))
	} else if absVerB <= 1e-9 {
		rep.ComplianceRatioB = 1.0
	}

	rep.MeanHTTPP95MsA = round3(sumP95A / fn)
	rep.MeanHTTPP95MsB = round3(sumP95B / fn)
	rep.MaxHTTPP95MsB = round3(rep.MaxHTTPP95MsB)

	lastA := stepsA[len(stepsA)-1]
	lastB := stepsB[len(stepsB)-1]
	rep.SettledCreditUSDA = round4(lastA.CumulativeBillCreditUSD)
	rep.SettledCreditUSDB = round4(lastB.CumulativeBillCreditUSD)
	rep.SettledPPYUSDB = round4(lastB.CumulativePPYCreditUSD)
	rep.DeltaCreditUSD = round4(rep.SettledCreditUSDB - rep.SettledCreditUSDA)

	return rep, nil
}

// ExportComparisonCSV renders the aligned step-by-step comparison diff table as CSV bytes.
func ExportComparisonCSV(rep *ComparisonReport) ([]byte, error) {
	if rep == nil {
		return nil, errors.New("nil comparison report")
	}
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	header := []string{
		"step",
		"iso_time_a",
		"iso_time_b",
		"min_pu_a",
		"min_pu_b",
		"delta_min_pu",
		"avg_pu_a",
		"avg_pu_b",
		"max_pu_a",
		"max_pu_b",
		"delta_max_pu",
		"losses_kw_a",
		"losses_kw_b",
		"delta_losses_kw",
		"scheduled_kwh_b",
		"verified_kwh_b",
		"verified_kvarh_b",
		"http_p95_ms_a",
		"http_p95_ms_b",
		"credit_usd_a",
		"credit_usd_b",
	}
	if err := w.Write(header); err != nil {
		return nil, err
	}
	for _, r := range rep.AlignedSteps {
		row := []string{
			strconv.Itoa(r.Step),
			r.ISOTimeA,
			r.ISOTimeB,
			fmtFloat(r.MinPUA, 5),
			fmtFloat(r.MinPUB, 5),
			fmtFloat(r.DeltaMinPU, 5),
			fmtFloat(r.AvgPUA, 5),
			fmtFloat(r.AvgPUB, 5),
			fmtFloat(r.MaxPUA, 5),
			fmtFloat(r.MaxPUB, 5),
			fmtFloat(r.DeltaMaxPU, 5),
			fmtFloat(r.LossesKWA, 4),
			fmtFloat(r.LossesKWB, 4),
			fmtFloat(r.DeltaLossesKW, 4),
			fmtFloat(r.ScheduledKWhB, 6),
			fmtFloat(r.VerifiedKWhB, 6),
			fmtFloat(r.VerifiedKVarhB, 6),
			fmtFloat(r.HTTPP95MsA, 3),
			fmtFloat(r.HTTPP95MsB, 3),
			fmtFloat(r.CreditUSDA, 4),
			fmtFloat(r.CreditUSDB, 4),
		}
		if err := w.Write(row); err != nil {
			return nil, err
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func fmtFloat(v float64, prec int) string {
	return strconv.FormatFloat(v, 'f', prec, 64)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func round2(v float64) float64 { return math.Round(v*100.0) / 100.0 }
func round3(v float64) float64 { return math.Round(v*1000.0) / 1000.0 }
func round4(v float64) float64 { return math.Round(v*10000.0) / 10000.0 }
func round5(v float64) float64 { return math.Round(v*100000.0) / 100000.0 }
func round6(v float64) float64 { return math.Round(v*1000000.0) / 1000000.0 }
