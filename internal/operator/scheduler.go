package operator

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Tylores/egot/sep"
)

// ScheduleWindow defines the scheduling resolution window.
type ScheduleWindow int

const (
	// EIMWindow schedules in 5-minute slots for Energy Imbalance Market real-time balancing.
	EIMWindow ScheduleWindow = iota
	// DayAheadWindow schedules in 60-minute (hourly) slots for 24-hour day-ahead planning.
	DayAheadWindow
)

// slotDuration returns the interval size for the given window type.
func (w ScheduleWindow) slotDuration() time.Duration {
	switch w {
	case DayAheadWindow:
		return time.Hour
	default:
		return 5 * time.Minute
	}
}

// GridServiceRequest represents a demand from the grid (e.g., "we need 100kW reduction at 4PM").
type GridServiceRequest struct {
	StartTime time.Time
	Duration  time.Duration
	PowerKW   float64 // Positive for injection, negative for load reduction
}

type requestKey struct{ owner, mrid string }

// ScheduledEvent represents a DERControl that has been assigned to a DER.
type ScheduledEvent struct {
	key        requestKey
	DeviceLFDI string
	Control    *sep.DERControl
}

// GreedyScheduler picks DERs to satisfy a GridServiceRequest.
type GreedyScheduler struct {
	Requests []*sep.FlowReservationRequest
	owners   map[*sep.FlowReservationRequest]string
	devices  map[string]string
}

// NewScheduler creates a new GreedyScheduler with the given available requests.
func NewScheduler(requests []*sep.FlowReservationRequest) *GreedyScheduler {
	return &GreedyScheduler{Requests: requests}
}

// Schedule generates a list of ScheduledEvents using the EIM (5-minute) window.
// This is a convenience wrapper for ScheduleWithWindow(gridReq, EIMWindow).
func (s *GreedyScheduler) Schedule(gridReq GridServiceRequest) ([]ScheduledEvent, error) {
	return s.ScheduleWithWindow(gridReq, EIMWindow)
}

// ScheduleDayAhead generates a 24-hour, hourly-slotted schedule for day-ahead planning.
// It expects requests that span multiple hours.
func (s *GreedyScheduler) ScheduleDayAhead(startOfDay time.Time) ([]ScheduledEvent, error) {
	gridReq := GridServiceRequest{
		StartTime: startOfDay.Truncate(time.Hour),
		Duration:  24 * time.Hour,
		PowerKW:   0, // Not a single power target — individual hourly slot balancing
	}
	return s.ScheduleWithWindow(gridReq, DayAheadWindow)
}

const powerBalanceEpsilon = 1e-9

// activePowerKW converts a sep.ActivePower (Watts * 10^Multiplier) to kW,
// preserving sign (positive = injection, negative = load reduction / charging).
func activePowerKW(p *sep.ActivePower) float64 {
	if p == nil {
		return 0
	}
	scale := math.Pow10(int(p.Multiplier))
	return float64(p.Value) * scale * 1e-3
}

// Limit allocations to at most 288 five-minute slots per node.
const maxDispatchDuration = 24 * time.Hour

func validateDuration(d time.Duration) error {
	if d < time.Second || d > maxDispatchDuration || d%time.Second != 0 {
		return fmt.Errorf("duration must be 1 to 86400 whole seconds")
	}
	return nil
}

func (s *GreedyScheduler) ScheduleWithWindow(req GridServiceRequest, window ScheduleWindow) ([]ScheduledEvent, error) {
	return (&FeederAwareDispatcher{scheduler: s}).schedule(req, window)
}

func eligibleBid(f *sep.FlowReservationRequest, req GridServiceRequest) bool {
	if f == nil || f.IdentifiedObject == nil || f.MRID == nil || f.MRID.HexBinary128 == nil || f.PowerRequested == nil || f.IntervalRequested == nil || f.IntervalRequested.Start == nil || f.IntervalRequested.Duration == 0 {
		return false
	}
	start := time.Unix(*f.IntervalRequested.Start, 0)
	end := start.Add(time.Duration(f.IntervalRequested.Duration) * time.Second)
	return start.Before(req.StartTime.Add(req.Duration)) && end.After(req.StartTime)
}

// schedule uses a single selection loop so feeder constraints and deduplication
// apply equally to hourly bids and five-minute balancing requests.
func (d *FeederAwareDispatcher) schedule(req GridServiceRequest, window ScheduleWindow) ([]ScheduledEvent, error) {
	s := d.scheduler
	if s == nil {
		return nil, fmt.Errorf("scheduler is not configured")
	}
	if err := validateDuration(req.Duration); err != nil {
		return nil, err
	}
	slot := window.slotDuration()
	count := int((req.Duration + slot - 1) / slot)
	balance := make([]float64, count)
	for i := range balance {
		balance[i] = req.PowerKW
	}
	loads := make(map[string][]float64)
	used := make(map[requestKey]bool)
	bids := make([]*sep.FlowReservationRequest, 0, len(s.Requests))
	for _, f := range s.Requests {
		if !eligibleBid(f, req) {
			continue
		}
		bids = append(bids, f)
	}
	sort.SliceStable(bids, func(i, j int) bool {
		return math.Abs(activePowerKW(bids[i].PowerRequested)) > math.Abs(activePowerKW(bids[j].PowerRequested))
	})
	var events []ScheduledEvent
	for _, f := range bids {
		key := requestKey{s.owners[f], *f.MRID.HexBinary128}
		if used[key] {
			continue
		}
		start := time.Unix(*f.IntervalRequested.Start, 0)
		end := start.Add(time.Duration(f.IntervalRequested.Duration) * time.Second)
		first := int(max(start.Sub(req.StartTime), 0) / slot)
		last := int((min(end.Sub(req.StartTime), req.Duration) + slot - 1) / slot)
		device := s.devices[key.owner]
		node := d.nodeFor(device, key.owner, key.mrid)
		limit, limited := d.nodeCapacities[node]
		if limited && loads[node] == nil {
			loads[node] = make([]float64, count)
		}
		kw := activePowerKW(f.PowerRequested)
		needed := window == DayAheadWindow
		for i := first; i < last; i++ {
			if limited && math.Abs(loads[node][i]+kw) > limit+powerBalanceEpsilon {
				logCapacityLimit(node, "dispatch")
				needed = false
				break
			}
			if (req.PowerKW > 0 && kw > 0 && balance[i] > powerBalanceEpsilon) || (req.PowerKW < 0 && kw < 0 && balance[i] < -powerBalanceEpsilon) {
				needed = true
			}
		}
		if !needed {
			continue
		}
		for i := first; i < last; i++ {
			balance[i] -= kw
			if limited {
				loads[node][i] += kw
			}
		}
		if device == "" {
			device = key.owner
		}
		if device == "" {
			device = key.mrid
		}
		power := *f.PowerRequested
		control := &sep.DERControl{
			RandomizableEvent: &sep.RandomizableEvent{Event: &sep.Event{
				RespondableSubscribableIdentifiedObject: &sep.RespondableSubscribableIdentifiedObject{MRID: sep.NewMRID(key.mrid)},
				EventStatus:                             &sep.EventStatus{}, Interval: f.IntervalRequested,
			}},
			DERControlBase: &sep.DERControlBase{OpModTargetW: &sep.ActivePowerControlType{ActivePower: &power}},
		}
		events = append(events, ScheduledEvent{key: key, DeviceLFDI: device, Control: control})
		used[key] = true
	}
	if window != DayAheadWindow {
		for i, kw := range balance {
			if (req.PowerKW > 0 && kw > powerBalanceEpsilon) || (req.PowerKW < 0 && kw < -powerBalanceEpsilon) {
				return events, fmt.Errorf("slot %d unsatisfied: %.2f kW remaining", i, kw)
			}
		}
	}
	return events, nil
}

func (d *FeederAwareDispatcher) nodeFor(lfdi, owner, mrid string) string {
	if node := d.deviceToNode[strings.ToUpper(lfdi)]; node != "" {
		return node
	}
	if node := d.deviceToNode[owner]; node != "" {
		return node
	}
	if n, err := strconv.ParseUint(owner, 10, 64); err == nil {
		if node := d.deviceToNode[sep.FormatSFDIValue(n)]; node != "" {
			return node
		}
	}
	return d.deviceToNode[strings.ToUpper(mrid)]
}
