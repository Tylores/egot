package egotclient

import (
	"fmt"
	"hash/fnv"
	"math"
	"slices"
	"sync"

	"github.com/Tylores/egot/sep"
)

const (
	// DefaultStepSeconds is the default 5-minute measurement cadence.
	DefaultStepSeconds uint32 = 300
	// DefaultPostRateSeconds is the default 1-hour MUP batching interval (12 readings/POST).
	DefaultPostRateSeconds uint32 = 3600

	// Bound outage backlogs per DER. At the default cadence this holds
	// over three days of samples, including any in-flight POST.
	maxBufferSamples = 1024
	defaultBatchSize = int(DefaultPostRateSeconds / DefaultStepSeconds)

	uomVoltageV     sep.UomType           = 29
	uomActivePowerW sep.UomType           = 38
	uomReactiveVar  sep.UomType           = 63
	uomRealEnergyWh sep.UomType           = 72
	uomReactiveVarh sep.UomType           = 73
	flowDirNotApp   sep.FlowDirectionType = 0
	flowDirForward  sep.FlowDirectionType = 1  // Load / Absorption
	flowDirReverse  sep.FlowDirectionType = 19 // Generation / Injection
)

// MUPBatcher buffers per-step TelemetrySamples locally on a DER client and emits
// strict IEEE 2030.5-2023 <MirrorMeterReadingList> payloads containing batched
// <MirrorReadingSet> elements at the configured postRate.
//
// Each DER's initial flush step is deterministically staggered by
// fnv32a(derID) % stepsPerPostRate to prevent thundering-herd spikes across
// 10,000+ concurrent clients.
type MUPBatcher struct {
	mu               sync.Mutex
	derID            string
	stepSec          uint32
	postRateSec      uint32
	stepsPerPostRate int
	staggerOffset    int
	buffer           []TelemetrySample
}

// NewMUPBatcher constructs a deterministic staggered MUP batcher for derID.
func NewMUPBatcher(derID string, stepSec, postRateSec uint32) *MUPBatcher {
	if stepSec == 0 {
		stepSec = DefaultStepSeconds
	}
	if postRateSec == 0 {
		postRateSec = DefaultPostRateSeconds
	}
	stepsPerPost := int(postRateSec / stepSec)
	if stepsPerPost < 1 {
		stepsPerPost = 1
	}

	h := fnv.New32a()
	_, _ = h.Write([]byte(derID))
	stagger := int(h.Sum32() % uint32(stepsPerPost))

	return &MUPBatcher{
		derID:            derID,
		stepSec:          stepSec,
		postRateSec:      postRateSec,
		stepsPerPostRate: stepsPerPost,
		staggerOffset:    stagger,
		buffer:           make([]TelemetrySample, 0, min(stepsPerPost, defaultBatchSize)),
	}
}

// PostRateSeconds returns the configured postRate in seconds.
func (b *MUPBatcher) PostRateSeconds() uint32 { return b.postRateSec }

// StepsPerPostRate returns the number of simulation steps per nominal MUP POST.
func (b *MUPBatcher) StepsPerPostRate() int { return b.stepsPerPostRate }

// StaggerOffset returns the deterministic initial flush stagger offset in [0, StepsPerPostRate).
func (b *MUPBatcher) StaggerOffset() int { return b.staggerOffset }

// BufferedCount returns the number of telemetry samples currently queued locally.
func (b *MUPBatcher) BufferedCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.buffer)
}

// Add rejects new samples when full so it never evicts an unacknowledged
// sample. Call FlushMUP before retrying a rejected sample.
func (b *MUPBatcher) Add(sample TelemetrySample) error {
	if sample.DurationSec == 0 {
		sample.DurationSec = b.stepSec
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.buffer) >= maxBufferSamples {
		return fmt.Errorf("egotclient: MUP buffer full for %s (%d samples)", b.derID, maxBufferSamples)
	}
	b.buffer = append(b.buffer, sample)
	return nil
}

// ShouldFlush reports whether the batcher should transmit its buffered readings
// at stepIdx (0-indexed). forceFinal should be set true at the end of a scenario
// right before Phase 5 settlement to ensure zero readings are left unsent.
func (b *MUPBatcher) ShouldFlush(stepIdx int, forceFinal bool) bool {
	b.mu.Lock()
	n := len(b.buffer)
	b.mu.Unlock()
	if n == 0 {
		return false
	}
	if forceFinal || b.stepsPerPostRate <= 1 {
		return true
	}
	if n >= min(b.stepsPerPostRate, maxBufferSamples) {
		return true
	}
	// Deterministic modulo stagger across [0, stepsPerPostRate-1] spreads the
	// initial flush evenly across the first postRate window.
	return ((stepIdx + b.staggerOffset + 1) % b.stepsPerPostRate) == 0
}

// BuildMirrorMeterReadingList builds an IEEE 2030.5-2023 compliant
// MirrorMeterReadingList containing <MirrorReadingSet> elements for all buffered
// samples. Call ClearPrefix with the returned count once the HTTP POST succeeds.
func (b *MUPBatcher) BuildMirrorMeterReadingList(mupID string) (*sep.MirrorMeterReadingList, int) {
	return b.buildPrefix(mupID, maxBufferSamples)
}

func (b *MUPBatcher) buildPrefix(mupID string, limit int) (*sep.MirrorMeterReadingList, int) {
	b.mu.Lock()
	samples := slices.Clone(b.buffer[:min(limit, len(b.buffer))])
	b.mu.Unlock()
	if len(samples) == 0 {
		return nil, 0
	}

	type chanKey struct {
		uom  sep.UomType
		dir  sep.FlowDirectionType
		mult sep.PowerOfTenMultiplierType
	}
	type chanPoint struct {
		start int64
		dur   uint32
		value int64
	}

	order := make([]chanKey, 0, 6)
	buckets := make(map[chanKey][]chanPoint)

	addPoint := func(k chanKey, start int64, dur uint32, val int64) {
		if _, ok := buckets[k]; !ok {
			order = append(order, k)
		}
		buckets[k] = append(buckets[k], chanPoint{start: start, dur: dur, value: val})
	}

	for _, s := range samples {
		dur := s.DurationSec
		if dur == 0 {
			dur = b.stepSec
		}

		// 1. Real Energy (Wh, Uom=72) — used directly by Phase 5 settlement.
		energyWh := s.EnergyWh
		if energyWh == 0 && s.PowerW != 0 {
			energyWh = s.PowerW * float64(dur) / 3600.0
		}
		whDir := flowDirReverse
		if energyWh < 0 {
			whDir = flowDirForward
		}
		addPoint(chanKey{uom: uomRealEnergyWh, dir: whDir, mult: 0}, s.Timestamp, dur, int64(math.Round(math.Abs(energyWh))))

		// 2. Active Power (W, Uom=38).
		wDir := flowDirReverse
		if s.PowerW < 0 {
			wDir = flowDirForward
		}
		addPoint(chanKey{uom: uomActivePowerW, dir: wDir, mult: 0}, s.Timestamp, dur, int64(math.Round(math.Abs(s.PowerW))))

		// 3. Reactive Power (var, Uom=63).
		varDir := flowDirReverse
		if s.ReactiveVar < 0 {
			varDir = flowDirForward
		}
		addPoint(chanKey{uom: uomReactiveVar, dir: varDir, mult: 0}, s.Timestamp, dur, int64(math.Round(math.Abs(s.ReactiveVar))))

		// 4. Optional Reactive Energy (varh, Uom=73) when non-zero.
		if s.ReactiveVarh != 0 {
			varhDir := flowDirReverse
			if s.ReactiveVarh < 0 {
				varhDir = flowDirForward
			}
			addPoint(chanKey{uom: uomReactiveVarh, dir: varhDir, mult: 0}, s.Timestamp, dur, int64(math.Round(math.Abs(s.ReactiveVarh))))
		}

		// 5. Bus voltage (milli-pu / scaled V, Uom=29, multiplier=-3) when present.
		if s.VoltagePu > 0 {
			addPoint(chanKey{uom: uomVoltageV, dir: flowDirNotApp, mult: -3}, s.Timestamp, dur, int64(math.Round(s.VoltagePu*1000.0)))
		}
	}

	mmrs := make([]*sep.MirrorMeterReading, 0, len(order))
	for _, k := range order {
		pts := buckets[k]
		if len(pts) == 0 {
			continue
		}
		minStart := pts[0].start
		maxEnd := pts[0].start + int64(pts[0].dur)
		readings := make([]*sep.Reading, 0, len(pts))
		for _, p := range pts {
			if p.start < minStart {
				minStart = p.start
			}
			if end := p.start + int64(p.dur); end > maxEnd {
				maxEnd = end
			}
			st := sep.TimeType(p.start)
			readings = append(readings, &sep.Reading{
				ReadingBase: &sep.ReadingBase{
					TimePeriod: &sep.DateTimeInterval{
						Duration: p.dur,
						Start:    &st,
					},
					Value: p.value,
				},
			})
		}

		rsDur := uint32(0)
		if maxEnd > minStart {
			rsDur = uint32(maxEnd - minStart)
		} else {
			rsDur = pts[0].dur
		}

		mmrMRID := sep.NormalizeMRID(fmt.Sprintf("%s-u%d-d%d", mupID, k.uom, k.dir))
		rsMRID := sep.NormalizeMRID(fmt.Sprintf("%s-u%d-d%d-rs-%d-%d", mupID, k.uom, k.dir, minStart, maxEnd))
		rsStart := sep.TimeType(minStart)

		fd := k.dir
		mult := k.mult
		u := k.uom
		rt := &sep.ReadingType{
			PowerOfTenMultiplier: &mult,
			Uom:                  &u,
		}
		if fd != flowDirNotApp {
			rt.FlowDirection = &fd
		}

		mmrs = append(mmrs, &sep.MirrorMeterReading{
			MeterReadingBase: &sep.MeterReadingBase{
				IdentifiedObject: &sep.IdentifiedObject{
					MRID: &sep.MRIDType{HexBinary128: &mmrMRID},
				},
			},
			MirrorReadingSet: []*sep.MirrorReadingSet{
				{
					ReadingSetBase: &sep.ReadingSetBase{
						IdentifiedObject: &sep.IdentifiedObject{
							MRID: &sep.MRIDType{HexBinary128: &rsMRID},
						},
						TimePeriod: &sep.DateTimeInterval{
							Duration: rsDur,
							Start:    &rsStart,
						},
					},
					Reading: readings,
				},
			},
			ReadingType: rt,
		})
	}

	list := &sep.MirrorMeterReadingList{
		List: &sep.List{
			Resource:    &sep.Resource{HrefAttr: "/mup/" + mupID + "/mr"},
			AllAttr:     uint32(len(mmrs)),
			ResultsAttr: uint32(len(mmrs)),
		},
		MirrorMeterReading: mmrs,
	}
	return list, len(samples)
}

// ClearPrefix removes only the acknowledged samples. Add may have appended
// more samples while the POST was in flight.
func (b *MUPBatcher) ClearPrefix(n int) {
	if n <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	remaining := b.buffer[min(n, len(b.buffer)):]
	if cap(b.buffer) > 2*max(b.stepsPerPostRate, len(remaining)) {
		b.buffer = slices.Clone(remaining)
		return
	}
	b.buffer = b.buffer[:copy(b.buffer, remaining)]
}
