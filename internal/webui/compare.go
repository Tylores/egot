package webui

import (
	"bytes"
	"cmp"
	"encoding/csv"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	ansiMinVoltagePU = 0.95
	ansiMaxVoltagePU = 1.05
)

// AlignedStepRow pairs step-level metrics from Run A (Baseline) and Run B (Grid Service).
type AlignedStepRow struct {
	DurationSeconds int      `json:"duration_seconds"`
	Step            int      `json:"step"`
	ISOTimeA        string   `json:"iso_time_a"`
	ISOTimeB        string   `json:"iso_time_b"`
	MinPUA          *float64 `json:"min_pu_a"`
	MinPUB          *float64 `json:"min_pu_b"`
	DeltaMinPU      *float64 `json:"delta_min_pu"`
	AvgPUA          *float64 `json:"avg_pu_a"`
	AvgPUB          *float64 `json:"avg_pu_b"`
	MaxPUA          *float64 `json:"max_pu_a"`
	MaxPUB          *float64 `json:"max_pu_b"`
	DeltaMaxPU      *float64 `json:"delta_max_pu"`
	LossesKWA       float64  `json:"losses_kw_a"`
	LossesKWB       float64  `json:"losses_kw_b"`
	DeltaLossesKW   float64  `json:"delta_losses_kw"`
	ScheduledKWhB   float64  `json:"scheduled_kwh_b"`
	VerifiedKWhB    float64  `json:"verified_kwh_b"`
	VerifiedKVarhB  float64  `json:"verified_kvarh_b"`
	HTTPP95MsA      *float64 `json:"http_p95_ms_a"`
	HTTPP95MsB      *float64 `json:"http_p95_ms_b"`
	CreditUSDA      *float64 `json:"credit_usd_a"`
	CreditUSDB      *float64 `json:"credit_usd_b"`
}

// ComparisonReport summarizes KPI deltas and aligned time series between Run A (Baseline)
// and Run B (Grid Service).
type ComparisonReport struct {
	VoltageObservations    int                 `json:"voltage_observations"`
	ComplianceObservations int                 `json:"compliance_observations"`
	LatencyA               LatencyDistribution `json:"latency_a"`
	LatencyB               LatencyDistribution `json:"latency_b"`
	RequestsA              int                 `json:"requests_a"`
	RequestsB              int                 `json:"requests_b"`
	RunA                   RunMeta             `json:"run_a"`
	RunB                   RunMeta             `json:"run_b"`

	// Voltage envelope KPIs
	MinPUA              *float64 `json:"min_pu_a"`
	MinPUB              *float64 `json:"min_pu_b"`
	DeltaMinPU          *float64 `json:"delta_min_pu"`
	MaxPUA              *float64 `json:"max_pu_a"`
	MaxPUB              *float64 `json:"max_pu_b"`
	DeltaMaxPU          *float64 `json:"delta_max_pu"`
	MeanPUA             *float64 `json:"mean_pu_a"`
	MeanPUB             *float64 `json:"mean_pu_b"`
	DeltaMeanPU         *float64 `json:"delta_mean_pu"`
	ExcursionStepsA     *int     `json:"excursion_steps_a"`
	ExcursionStepsB     *int     `json:"excursion_steps_b"`
	DeltaExcursionSteps *int     `json:"delta_excursion_steps"`

	// Feeder loss KPIs
	PeakLossKWA          float64  `json:"peak_loss_kw_a"`
	PeakLossKWB          float64  `json:"peak_loss_kw_b"`
	DeltaPeakLossKW      float64  `json:"delta_peak_loss_kw"`
	PeakLossReductionPct *float64 `json:"peak_loss_reduction_pct"`
	MeanLossKWA          float64  `json:"mean_loss_kw_a"`
	MeanLossKWB          float64  `json:"mean_loss_kw_b"`
	DeltaMeanLossKW      float64  `json:"delta_mean_loss_kw"`
	MeanLossReductionPct *float64 `json:"mean_loss_reduction_pct"`
	TotalLossKWhA        float64  `json:"total_loss_kwh_a"`
	TotalLossKWhB        float64  `json:"total_loss_kwh_b"`
	DeltaLossKWh         float64  `json:"delta_loss_kwh"`

	// Energy, verification, latency & settlement KPIs
	ScheduledKWhA     float64  `json:"scheduled_kwh_a"`
	ScheduledKWhB     float64  `json:"scheduled_kwh_b"`
	VerifiedKWhA      float64  `json:"verified_kwh_a"`
	VerifiedKWhB      float64  `json:"verified_kwh_b"`
	VerifiedKVarhB    float64  `json:"verified_kvarh_b"`
	ComplianceRatioB  *float64 `json:"compliance_ratio_b"`
	SettledCreditUSDA *float64 `json:"settled_credit_usd_a"`
	SettledCreditUSDB *float64 `json:"settled_credit_usd_b"`
	SettledPPYUSDB    *float64 `json:"settled_ppy_usd_b"`
	DeltaCreditUSD    *float64 `json:"delta_credit_usd"`

	AlignedSteps []AlignedStepRow `json:"aligned_steps"`
}

func compatible(a, b *RunDetail) error {
	for _, d := range []*RunDetail{a, b} {
		if d == nil || d.Summary == nil || len(d.Summary.StepRecords) == 0 {
			return errors.New("both runs need step records")
		}
		m, s := d.Meta, d.Summary
		if m.Status != "" && m.Status != "completed" {
			return fmt.Errorf("run %s is not completed", m.RunID)
		}
		if s.StepSeconds <= 0 || m.StepSeconds != 0 && m.StepSeconds != s.StepSeconds {
			return errors.New("missing or inconsistent timestep")
		}
		if s.Feeder != "" && m.Feeder != "" && s.Feeder != m.Feeder {
			return errors.New("inconsistent feeder metadata")
		}
		if s.DERCount != 0 && s.DERCount != len(s.DERRecords) {
			return errors.New("incomplete DER cohort")
		}
	}
	x, y := a.Summary, b.Summary
	if a.Meta.RunID != "" && a.Meta.RunID == b.Meta.RunID {
		return errors.New("select two different runs")
	}
	if a.Meta.Scenario != "" && a.Meta.Scenario != "baseline" || b.Meta.Scenario == "baseline" {
		return errors.New("select a baseline for Run A and a service for Run B")
	}
	if a.Meta.Feeder != b.Meta.Feeder || a.Meta.FeederDSS != b.Meta.FeederDSS || x.Feeder != y.Feeder || x.DSSFile != y.DSSFile {
		return errors.New("feeder mismatch: choose runs on the same circuit")
	}
	if x.StepSeconds != y.StepSeconds {
		return errors.New("timestep mismatch: choose runs with equal interval lengths")
	}
	if a.Meta.MockDSS != b.Meta.MockDSS || x.Mode != y.Mode || x.ClientBackend != y.ClientBackend || x.Backend != y.Backend {
		return errors.New("backend mismatch: circuit and client backends must match")
	}
	if a.TopologyHash != b.TopologyHash || a.TopologyHash == "" && a.Meta.TopologyPath != b.Meta.TopologyPath || x.DefaultKV != y.DefaultKV {
		return errors.New("topology mismatch: choose runs with matching topology snapshots")
	}
	// Compare identities, membership, terminals and nameplates independent
	// of row ordering. Output telemetry and settlement are not cohort keys.
	type member struct {
		lfdi, sfdi, house, bus, terminal, kind, role string
		kv, kw, kvar                                 float64
	}
	cohort := func(rows []DERRecord) (map[string]member, error) {
		members := make(map[string]member, len(rows))
		for _, d := range rows {
			if _, dup := members[d.DERID]; dup || d.DERID == "" {
				return nil, errors.New("duplicate or missing DER cohort ID")
			}
			members[d.DERID] = member{strings.ToUpper(d.LFDI), d.SFDI, d.HouseID, d.Bus, d.Terminal, d.DERType, d.ApplianceRole, d.KV, d.RatedKW, d.RatedKVar}
		}
		return members, nil
	}
	left, err := cohort(x.DERRecords)
	if err != nil {
		return err
	}
	right, err := cohort(y.DERRecords)
	if err != nil {
		return err
	}
	if !maps.Equal(left, right) {
		return errors.New("DER cohort mismatch: check device identities, households and ratings")
	}
	return nil
}

type interval struct {
	StepRecord
	seconds   int
	bill, ppy float64
}

func intervals(s *RunSummary) ([]interval, error) {
	rows := make([]interval, 0, len(s.StepRecords))
	for _, step := range s.StepRecords {
		if step.ISOTime != "" {
			ts, err := time.Parse(time.RFC3339, step.ISOTime)
			if err != nil || ts.Nanosecond() != 0 || step.Epoch != 0 && ts.Unix() != step.Epoch {
				return nil, fmt.Errorf("invalid or conflicting timestamp at step %d", step.Step)
			}
			step.Epoch = ts.Unix()
		} else if step.Epoch == 0 && !step.epochPresent {
			return nil, fmt.Errorf("missing timestamp at step %d", step.Step)
		}
		step.ISOTime = time.Unix(step.Epoch, 0).UTC().Format(time.RFC3339)
		duration := s.StepSeconds
		if step.DurationSeconds != nil {
			duration = *step.DurationSeconds
		}
		if duration <= 0 {
			return nil, errors.New("invalid interval duration")
		}
		rows = append(rows, interval{StepRecord: step, seconds: duration})
	}
	slices.SortFunc(rows, func(x, y interval) int { return cmp.Compare(x.Epoch, y.Epoch) })
	for i := range rows {
		cur := &rows[i]
		cur.bill, cur.ppy = cur.CumulativeBillCreditUSD, cur.CumulativePPYCreditUSD
		if i > 0 {
			prev := rows[i-1]
			if cur.Epoch < prev.Epoch+int64(prev.seconds) {
				return nil, errors.New("duplicate or overlapping interval timestamps")
			}
			cur.bill -= prev.CumulativeBillCreditUSD
			cur.ppy -= prev.CumulativePPYCreditUSD
		}
	}
	return rows, nil
}

func validVoltage(s StepRecord) bool {
	return s.BusMinPU > 0 && s.BusMinPU <= s.BusAvgPU && s.BusAvgPU <= s.BusMaxPU && !math.IsInf(s.BusMaxPU, 0)
}

func stepP95(s StepRecord) *float64 {
	if s.missingLatency || s.HTTPRequests == 0 && s.HTTPP95Ms == 0 {
		return nil
	}
	return &s.HTTPP95Ms
}

// CompareRuns intersects timestamps, retaining cumulative ledger changes only
// for matched intervals. HTTP distributions are explicitly run-wide.
func CompareRuns(a, b *RunDetail) (*ComparisonReport, error) {
	if err := compatible(a, b); err != nil {
		return nil, err
	}
	left, err := intervals(a.Summary)
	if err != nil {
		return nil, err
	}
	right, err := intervals(b.Summary)
	if err != nil {
		return nil, err
	}
	rep := &ComparisonReport{RunA: a.Meta, RunB: b.Meta}
	for _, pair := range []struct {
		run   *RunDetail
		dest  *LatencyDistribution
		count *int
	}{{a, &rep.LatencyA, &rep.RequestsA}, {b, &rep.LatencyB, &rep.RequestsB}} {
		if pair.run.Traffic != nil {
			stats := *pair.run.Traffic
			stats.summarize()
			*pair.dest = stats.LatencyDistribution
			*pair.count = stats.TotalRequests
		}
	}
	byTime := make(map[int64]interval, len(left))
	for _, x := range left {
		byTime[x.Epoch] = x
	}
	var duration, scheduled, absoluteError, meanA, meanB float64
	var countA, countB int
	var billA, billB, ppyB float64
	for _, y := range right {
		x, ok := byTime[y.Epoch]
		if !ok {
			continue
		}
		if x.seconds != y.seconds {
			return nil, fmt.Errorf("duration mismatch at %s", y.ISOTime)
		}
		dt := float64(x.seconds) / 3600
		duration += dt
		rep.TotalLossKWhA += x.LossesKW * dt
		rep.TotalLossKWhB += y.LossesKW * dt
		rep.PeakLossKWA = max(rep.PeakLossKWA, x.LossesKW)
		rep.PeakLossKWB = max(rep.PeakLossKWB, y.LossesKW)
		rep.ScheduledKWhA += x.ScheduledKWh
		rep.ScheduledKWhB += y.ScheduledKWh
		rep.VerifiedKWhA += x.VerifiedKWh
		rep.VerifiedKWhB += y.VerifiedKWh
		rep.VerifiedKVarhB += y.VerifiedKVarh
		billA += x.bill
		billB += y.bill
		ppyB += y.ppy
		if !y.missingEnergy && math.Abs(y.ScheduledKWh) > 1e-9 {
			scheduled += math.Abs(y.ScheduledKWh)
			absoluteError += math.Abs(y.ScheduledKWh - y.VerifiedKWh)
			rep.ComplianceObservations++
		}
		row := AlignedStepRow{Step: len(rep.AlignedSteps), ISOTimeA: x.ISOTime, ISOTimeB: y.ISOTime, DurationSeconds: x.seconds,
			LossesKWA: x.LossesKW, LossesKWB: y.LossesKW, DeltaLossesKW: y.LossesKW - x.LossesKW,
			ScheduledKWhB: y.ScheduledKWh, VerifiedKWhB: y.VerifiedKWh, VerifiedKVarhB: y.VerifiedKVarh,
			HTTPP95MsA: stepP95(x.StepRecord), HTTPP95MsB: stepP95(y.StepRecord),
			CreditUSDA: ptr(billA), CreditUSDB: ptr(billB)}
		if validVoltage(x.StepRecord) && validVoltage(y.StepRecord) {
			row.MinPUA, row.MinPUB = &x.BusMinPU, &y.BusMinPU
			row.MaxPUA, row.MaxPUB = &x.BusMaxPU, &y.BusMaxPU
			row.AvgPUA, row.AvgPUB = &x.BusAvgPU, &y.BusAvgPU
			row.DeltaMinPU, row.DeltaMaxPU = difference(row.MinPUB, row.MinPUA), difference(row.MaxPUB, row.MaxPUA)
			if rep.MinPUA == nil || x.BusMinPU < *rep.MinPUA {
				rep.MinPUA = row.MinPUA
			}
			if rep.MinPUB == nil || y.BusMinPU < *rep.MinPUB {
				rep.MinPUB = row.MinPUB
			}
			if rep.MaxPUA == nil || x.BusMaxPU > *rep.MaxPUA {
				rep.MaxPUA = row.MaxPUA
			}
			if rep.MaxPUB == nil || y.BusMaxPU > *rep.MaxPUB {
				rep.MaxPUB = row.MaxPUB
			}
			if x.BusMinPU < ansiMinVoltagePU || x.BusMaxPU > ansiMaxVoltagePU {
				countA++
			}
			if y.BusMinPU < ansiMinVoltagePU || y.BusMaxPU > ansiMaxVoltagePU {
				countB++
			}
			meanA += x.BusAvgPU
			meanB += y.BusAvgPU
			rep.VoltageObservations++
		}
		rep.AlignedSteps = append(rep.AlignedSteps, row)
	}
	if len(rep.AlignedSteps) == 0 {
		return nil, errors.New("no overlapping interval timestamps")
	}
	if n := rep.VoltageObservations; n > 0 {
		rep.MeanPUA, rep.MeanPUB = ptr(meanA/float64(n)), ptr(meanB/float64(n))
		rep.DeltaMinPU = difference(rep.MinPUB, rep.MinPUA)
		rep.DeltaMaxPU = difference(rep.MaxPUB, rep.MaxPUA)
		rep.DeltaMeanPU = difference(rep.MeanPUB, rep.MeanPUA)
		rep.ExcursionStepsA, rep.ExcursionStepsB = &countA, &countB
		delta := countB - countA
		rep.DeltaExcursionSteps = &delta
	}
	rep.MeanLossKWA = rep.TotalLossKWhA / duration
	rep.MeanLossKWB = rep.TotalLossKWhB / duration
	rep.DeltaMeanLossKW = rep.MeanLossKWB - rep.MeanLossKWA
	rep.DeltaLossKWh = rep.TotalLossKWhB - rep.TotalLossKWhA
	rep.DeltaPeakLossKW = rep.PeakLossKWB - rep.PeakLossKWA
	// The simulator posts settlement only at the end of a batched run.
	// A partial intersection cannot attribute that lump sum to individual steps.
	eligible := func(run *RunDetail, steps int) bool {
		rate := max(run.Summary.MUPPostRate, run.Meta.MUPPostRate)
		return run.Meta.Scenario == "baseline" || rate <= run.Summary.StepSeconds || len(rep.AlignedSteps) == steps
	}
	if eligible(a, len(left)) {
		rep.SettledCreditUSDA = &billA
	} else {
		for i := range rep.AlignedSteps {
			rep.AlignedSteps[i].CreditUSDA = nil
		}
	}
	if eligible(b, len(right)) {
		rep.SettledCreditUSDB, rep.SettledPPYUSDB = &billB, &ppyB
	} else {
		for i := range rep.AlignedSteps {
			rep.AlignedSteps[i].CreditUSDB = nil
		}
	}
	if rep.SettledCreditUSDA != nil && rep.SettledCreditUSDB != nil {
		rep.DeltaCreditUSD = ptr(billB - billA)
	}
	if rep.PeakLossKWA > 0 {
		rep.PeakLossReductionPct = ptr(-100 * rep.DeltaPeakLossKW / rep.PeakLossKWA)
	}
	if rep.MeanLossKWA > 0 {
		rep.MeanLossReductionPct = ptr(-100 * rep.DeltaMeanLossKW / rep.MeanLossKWA)
	}
	if scheduled > 0 {
		rep.ComplianceRatioB = ptr(max(0, 1-absoluteError/scheduled))
	}
	return rep, nil
}

func ptr(v float64) *float64            { return &v }
func difference(a, b *float64) *float64 { return ptr(*a - *b) }
func optionalFloat(v *float64, prec int) string {
	if v == nil {
		return "N/A"
	}
	return fmtFloat(*v, prec)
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
		"duration_seconds",
	}
	if err := w.Write(header); err != nil {
		return nil, err
	}
	for _, r := range rep.AlignedSteps {
		row := []string{
			strconv.Itoa(r.Step),
			r.ISOTimeA,
			r.ISOTimeB,
			optionalFloat(r.MinPUA, 5),
			optionalFloat(r.MinPUB, 5),
			optionalFloat(r.DeltaMinPU, 5),
			optionalFloat(r.AvgPUA, 5),
			optionalFloat(r.AvgPUB, 5),
			optionalFloat(r.MaxPUA, 5),
			optionalFloat(r.MaxPUB, 5),
			optionalFloat(r.DeltaMaxPU, 5),
			fmtFloat(r.LossesKWA, 4),
			fmtFloat(r.LossesKWB, 4),
			fmtFloat(r.DeltaLossesKW, 4),
			fmtFloat(r.ScheduledKWhB, 6),
			fmtFloat(r.VerifiedKWhB, 6),
			fmtFloat(r.VerifiedKVarhB, 6),
			optionalFloat(r.HTTPP95MsA, 3),
			optionalFloat(r.HTTPP95MsB, 3),
			optionalFloat(r.CreditUSDA, 4),
			optionalFloat(r.CreditUSDB, 4),
			strconv.Itoa(r.DurationSeconds),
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

func round2(v float64) float64 { return math.Round(v*100.0) / 100.0 }
