package egotclient

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/Tylores/egot/sep"
)

// ControlCommand encapsulates grid-service control instructions received over
// IEEE 2030.5-2023 (FlowReservationResponse, DERControl, EndDeviceControl, and
// active Volt-Var DERCurve points) to be applied by a physical or simulated DER.
type ControlCommand struct {
	PowerEvent        *EventIdentity
	ShedEvent         *EventIdentity
	PowerKW           float64
	HasPower          bool
	ReactiveKvar      float64
	HasReactive       bool
	ShedKW            float64
	ShedActive        bool
	VoltVarCurve      [][2]float64
	DERControls       []*sep.DERControl
	EndDeviceControls []*sep.EndDeviceControl
	FlowResponses     []*sep.FlowReservationResponse
}

// TelemetrySample represents one discrete measurement interval (default 300s)
// sampled from a DER hardware device or co-simulator.
//
// Sign convention matches internal/operator and OpenDSS:
//   - PowerW > 0 / EnergyWh > 0: injection (generation/discharge -> FlowDirection=19 Reverse)
//   - PowerW < 0 / EnergyWh < 0: absorption (load/charge -> FlowDirection=1 Forward)
type TelemetrySample struct {
	Timestamp    int64   `json:"timestamp"`
	DurationSec  uint32  `json:"duration_sec"`
	PowerW       float64 `json:"power_w"`
	ReactiveVar  float64 `json:"reactive_var"`
	EnergyWh     float64 `json:"energy_wh"`
	ReactiveVarh float64 `json:"reactive_varh"`
	VoltagePu    float64 `json:"voltage_pu"`
}

// DeviceDriver abstracts local DER actuation and metering so pkg/egotclient can
// drive either simulated fleets or real field hardware (SunSpec Modbus,
// CTA-2045, local REST/MQTT inverters) without modifying IEEE 2030.5 protocol code.
type DeviceDriver interface {
	ApplyControls(ctx context.Context, cmd ControlCommand) error
	ReadTelemetry(ctx context.Context) (TelemetrySample, error)
}

// MockDriver is a thread-safe in-memory DeviceDriver suitable for standalone
// smoke testing and serving as a reference template for hardware drivers.
type MockDriver struct {
	mu          sync.Mutex
	RatedKW     float64
	DurationSec uint32
	lastCmd     ControlCommand
	voltagePu   float64
}

// NewMockDriver returns a MockDriver with sensible residential defaults.
func NewMockDriver(ratedKW float64, durationSec uint32) *MockDriver {
	if durationSec == 0 {
		durationSec = 300
	}
	return &MockDriver{
		RatedKW:     ratedKW,
		DurationSec: durationSec,
		voltagePu:   1.0,
	}
}

// ApplyControls records the latest received IEEE 2030.5 control command.
func (d *MockDriver) ApplyControls(_ context.Context, cmd ControlCommand) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lastCmd = cmd
	return nil
}

// ReadTelemetry returns a synthetic TelemetrySample reflecting the last applied setpoint.
func (d *MockDriver) ReadTelemetry(_ context.Context) (TelemetrySample, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	powerW := d.RatedKW * 1000.0
	if d.lastCmd.HasPower {
		powerW = d.lastCmd.PowerKW * 1000.0
	} else if d.lastCmd.ShedActive {
		powerW = 0
	}
	reactiveVar := 0.0
	if d.lastCmd.HasReactive {
		reactiveVar = d.lastCmd.ReactiveKvar * 1000.0
	}
	dur := d.DurationSec
	if dur == 0 {
		dur = 300
	}
	energyWh := powerW * float64(dur) / 3600.0
	varh := reactiveVar * float64(dur) / 3600.0
	return TelemetrySample{
		Timestamp:    time.Now().Unix(),
		DurationSec:  dur,
		PowerW:       powerW,
		ReactiveVar:  reactiveVar,
		EnergyWh:     energyWh,
		ReactiveVarh: varh,
		VoltagePu:    d.voltagePu,
	}, nil
}

// LastCommand returns the most recent ControlCommand applied to the MockDriver.
func (d *MockDriver) LastCommand() ControlCommand {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastCmd
}

// EventIdentity identifies the accepted control on the authenticated client's resource.
type EventIdentity struct {
	MRID          string `json:"mrid"`
	Subject       string `json:"subject"`
	CurrentStatus uint8  `json:"current_status"`
	Start         int64  `json:"start"`
	DurationSec   uint32 `json:"duration_sec"`
}

func activeIdentity(e *sep.Event, epoch int64) *EventIdentity {
	if e == nil || e.RespondableSubscribableIdentifiedObject == nil || e.MRID == nil ||
		e.MRID.HexBinary128 == nil || *e.MRID.HexBinary128 == "" || e.EventStatus == nil ||
		e.EventStatus.CurrentStatus >= 2 || e.Interval == nil || e.Interval.Start == nil {
		return nil
	}
	start := int64(*e.Interval.Start)
	if start < 0 || epoch < start || epoch-start >= int64(e.Interval.Duration) {
		return nil
	}
	id := *e.MRID.HexBinary128
	return &EventIdentity{id, id, e.EventStatus.CurrentStatus, start, e.Interval.Duration}
}

// ExtractFleetControl matches only the current operator awards for this DER.
// A missing award means that a prior event must not be reused.
func ExtractFleetControl(frps *sep.FlowReservationResponseList, dercs *sep.DERControlList,
	edcs *sep.EndDeviceControlList, curves *sep.DERCurveList, epoch int64, subject, drID string) ControlCommand {
	cmd := ExtractControlCommand(nil, nil, nil, curves)
	setPower := func(id *EventIdentity, power *sep.ActivePower) {
		if power == nil || id == nil || id.Subject != subject {
			return
		}
		cmd.HasPower = true
		cmd.PowerEvent = id
		cmd.PowerKW = float64(power.Value) * math.Pow10(int(power.Multiplier)) / 1000
	}
	if frps != nil && subject != "" {
		for _, r := range frps.FlowReservationResponse {
			if r == nil || r.Subject == nil || r.Subject.HexBinary128 == nil {
				continue
			}
			if id := activeIdentity(r.Event, epoch); id != nil {
				id.Subject = *r.Subject.HexBinary128
				setPower(id, r.PowerAvailable)
			}
		}
	}
	if dercs != nil && subject != "" {
		for _, c := range dercs.DERControl {
			if c != nil && c.RandomizableEvent != nil && c.DERControlBase != nil && c.DERControlBase.OpModTargetW != nil {
				setPower(activeIdentity(c.Event, epoch), c.DERControlBase.OpModTargetW.ActivePower)
			}
		}
	}
	if edcs != nil && drID != "" {
		for _, c := range edcs.EndDeviceControl {
			if c == nil || c.RandomizableEvent == nil || c.TargetReduction == nil ||
				c.TargetReduction.Type == nil || c.TargetReduction.Value == 0 {
				continue
			}
			id := activeIdentity(c.Event, epoch)
			if id == nil || id.MRID != drID {
				continue
			}
			kw := float64(c.TargetReduction.Value)
			switch *c.TargetReduction.Type {
			case 1:
			case 2:
				kw /= 1000
			default:
				continue
			}
			cmd.ShedActive, cmd.ShedKW, cmd.ShedEvent = true, kw, id
		}
	}
	return cmd
}
