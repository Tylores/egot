package operator

import (
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Tylores/egot/sep"
)

type FeederAwareDispatcher struct {
	scheduler      *GreedyScheduler
	drScheduler    *DRScheduler
	nodeCapacities map[string]float64
	deviceToNode   map[string]string
}

// NewFeederAwareDispatcher creates a new dispatcher with the given scheduler and topology.
func NewFeederAwareDispatcher(scheduler *GreedyScheduler, drScheduler *DRScheduler, topology FeederTopology) *FeederAwareDispatcher {
	caps := make(map[string]float64)
	for _, c := range topology.Capacities {
		caps[c.NodeID] = c.CapacityKW
	}

	maps := make(map[string]string)
	for _, m := range topology.Mappings {
		maps[strings.ToUpper(m.DeviceLFDI)] = m.NodeID
	}

	return &FeederAwareDispatcher{
		scheduler:      scheduler,
		drScheduler:    drScheduler,
		nodeCapacities: caps,
		deviceToNode:   maps,
	}
}

// Schedule generates a list of ScheduledEvents while avoiding transformer overloads.
func (d *FeederAwareDispatcher) Schedule(gridReq GridServiceRequest) ([]ScheduledEvent, error) {
	return d.schedule(gridReq, EIMWindow)
}

// ScheduleDR generates a list of ScheduledDREvents while avoiding shedding too much load on one feeder segment.
func (d *FeederAwareDispatcher) ScheduleDR(gridReq GridServiceRequest) ([]ScheduledDREvent, error) {
	if d.drScheduler == nil {
		return nil, fmt.Errorf("DR scheduler is not configured")
	}

	if err := validateDuration(gridReq.Duration); err != nil {
		return nil, err
	}
	// We assume a simple over-voltage risk: don't shed more than 50% of node capacity.
	// In a real scenario, this would be based on minimum load constraints.
	nodeShedLimits := make(map[string]float64)
	for node, cap := range d.nodeCapacities {
		nodeShedLimits[node] = cap * 0.5 // Allow up to 50% of capacity to be shed
	}

	// nodeShedding[nodeID] = amount of load shed scheduled so far in KW
	nodeShedding := make(map[string]float64)

	type deviceAvail struct {
		lfdi string
		lsa  *sep.LoadShedAvailability
	}
	var availList []deviceAvail

	d.drScheduler.mu.RLock()
	for lfdi, lsa := range d.drScheduler.Availability {
		if lsa != nil && lsa.SheddablePower != nil && lsa.SheddablePower.Value > 0 {
			availList = append(availList, deviceAvail{lfdi: lfdi, lsa: lsa})
		}
	}
	d.drScheduler.mu.RUnlock()

	// Sort available devices by SheddablePower (largest first)
	sort.Slice(availList, func(i, j int) bool {
		a, b := activePowerKW(availList[i].lsa.SheddablePower), activePowerKW(availList[j].lsa.SheddablePower)
		if a == b {
			return availList[i].lfdi < availList[j].lfdi
		}
		return a > b
	})

	var scheduled []ScheduledDREvent
	targetShedKW := math.Abs(gridReq.PowerKW)
	shedSoFarKW := 0.0

	nowUnix := sep.TimeType(gridReq.StartTime.Unix())
	durationSec := uint32(gridReq.Duration.Seconds())

	for _, dev := range availList {
		if shedSoFarKW >= targetShedKW {
			break
		}

		if dev.lsa.AvailabilityDuration > 0 && dev.lsa.AvailabilityDuration < durationSec {
			continue
		}

		deviceShedKW := activePowerKW(dev.lsa.SheddablePower)
		nodeID := d.nodeFor(dev.lfdi, d.drScheduler.owners[dev.lfdi], "")
		reduction := targetReduction(deviceShedKW)
		if reduction == nil {
			continue
		}

		// Only count the power representable in the emitted instruction.
		deviceShedKW = float64(reduction.Value)
		if *reduction.Type == 2 {
			deviceShedKW /= 1000
		}

		// Check feeder shed capacity limit
		if nodeID != "" {
			if limit, ok := nodeShedLimits[nodeID]; ok {
				if nodeShedding[nodeID]+deviceShedKW > limit+powerBalanceEpsilon {
					logCapacityLimit(nodeID, "load shed")
					continue
				}
			}
		}

		mrid := sep.NewID()
		devCat := sep.DeviceCategoryType("00000008")
		edc := &sep.EndDeviceControl{
			RandomizableEvent: &sep.RandomizableEvent{
				Event: &sep.Event{
					RespondableSubscribableIdentifiedObject: &sep.RespondableSubscribableIdentifiedObject{
						MRID: sep.NewMRID(mrid),
					},
					CreationTime: &nowUnix,
					EventStatus: &sep.EventStatus{
						CurrentStatus: 0, // Scheduled
						DateTime:      &nowUnix,
					},
					Interval: &sep.DateTimeInterval{
						Start:    &nowUnix,
						Duration: durationSec,
					},
				},
			},
			DeviceCategory:  &devCat,
			TargetReduction: reduction,
		}

		scheduled = append(scheduled, ScheduledDREvent{
			DeviceLFDI: dev.lfdi,
			Control:    edc,
		})

		shedSoFarKW += deviceShedKW
		if nodeID != "" {
			nodeShedding[nodeID] += deviceShedKW
		}
	}

	if shedSoFarKW+powerBalanceEpsilon < targetShedKW {
		return scheduled, fmt.Errorf("insufficient sheddable power to meet target of %.2fkW (shed %.2fkW)", targetShedKW, shedSoFarKW)
	}

	return scheduled, nil
}

var lastLimitLog atomic.Int64

func logCapacityLimit(nodeID, operation string) {
	now := time.Now().Unix()
	prev := lastLimitLog.Load()
	if now > prev && lastLimitLog.CompareAndSwap(prev, now) {
		slog.Debug("feeder capacity limit reached", "node", nodeID, "operation", operation)
	}
}
