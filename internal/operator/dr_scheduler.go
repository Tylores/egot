package operator

import (
	"math"
	"sync"

	"github.com/Tylores/egot/sep"
)

// ScheduledDREvent represents a Demand Response event (EndDeviceControl) that has been assigned to a device.
type ScheduledDREvent struct {
	DeviceLFDI string
	Control    *sep.EndDeviceControl
}

// DRScheduler picks devices to shed load to satisfy a GridServiceRequest during Blackstart or emergencies.
type DRScheduler struct {
	mu           sync.RWMutex
	owners       map[string]string
	Availability map[string]*sep.LoadShedAvailability // Map of LFDI to their availability
}

// NewDRScheduler creates a new DRScheduler with the given available load shed resources.
func NewDRScheduler(availability map[string]*sep.LoadShedAvailability) *DRScheduler {
	return &DRScheduler{Availability: availability}
}

// UpdateAvailability updates the availability map in a thread-safe manner.
func (s *DRScheduler) UpdateAvailability(lfdi string, lsa *sep.LoadShedAvailability) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Availability == nil {
		s.Availability = make(map[string]*sep.LoadShedAvailability)
	}
	s.Availability[lfdi] = lsa
}

// ScheduleDR generates a list of ScheduledDREvents to shed load to meet the grid request.
// The gridReq.PowerKW here represents the total amount of load (in kW) that needs to be *shed* (removed from the grid).
func (s *DRScheduler) ScheduleDR(gridReq GridServiceRequest) ([]ScheduledDREvent, error) {
	return (&FeederAwareDispatcher{drScheduler: s}).ScheduleDR(gridReq)
}

// SEP UnitType 2 represents watts and 1 represents kW. Use the most
// precise representable instruction without wrapping the uint16 field.
func targetReduction(kw float64) *sep.TargetReduction {
	unit := sep.UnitType(2)
	amount := math.Round(kw * 1000)
	if amount > math.MaxUint16 {
		unit = 1
		amount = math.Floor(kw)
	}
	if amount < 1 || amount > math.MaxUint16 {
		return nil
	}
	return &sep.TargetReduction{Type: &unit, Value: uint16(amount)}
}
