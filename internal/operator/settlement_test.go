package operator

import (
	"math"
	"testing"
	"time"

	"github.com/Tylores/egot/sep"
)

func almostEqual(a, b, tol float64) bool {
	return math.Abs(a-b) <= tol
}

func TestSettlementEngine_EnergyIntegrationAndSignConventions(t *testing.T) {
	e := &SettlementEngine{}
	start := sep.TimeType(1700000000)

	t.Run("positive injection 5-min EIM dt integration", func(t *testing.T) {
		// 12,000 W for 300 s (5 min) => 12000 * 300 / (3600 * 1000) = 1.0 kWh
		controls := []*sep.DERControl{
			{
				RandomizableEvent: &sep.RandomizableEvent{
					Event: &sep.Event{
						Interval: &sep.DateTimeInterval{Start: &start, Duration: 300},
					},
				},
				DERControlBase: &sep.DERControlBase{
					OpModTargetW: &sep.ActivePowerControlType{
						ActivePower: &sep.ActivePower{Value: 12000},
					},
				},
			},
		}
		readings := []*sep.MirrorUsagePoint{
			{
				MirrorMeterReading: []*sep.MirrorMeterReading{
					{
						Reading: &sep.Reading{
							ReadingBase: &sep.ReadingBase{
								Value:      12000,
								TimePeriod: &sep.DateTimeInterval{Start: &start, Duration: 300},
							},
						},
					},
				},
			},
		}

		rep := e.CalculateSettlement("LFDI-POS", controls, readings, 0.20)
		if !almostEqual(rep.EnergyScheduled, 1.0, 1e-9) {
			t.Errorf("EnergyScheduled = %.6f, want 1.0", rep.EnergyScheduled)
		}
		if !almostEqual(rep.EnergyDelivered, 1.0, 1e-9) {
			t.Errorf("EnergyDelivered = %.6f, want 1.0", rep.EnergyDelivered)
		}
		if !almostEqual(rep.Accuracy, 1.0, 1e-9) {
			t.Errorf("Accuracy = %.6f, want 1.0", rep.Accuracy)
		}
		if !almostEqual(rep.CreditUSD, 0.20, 1e-9) {
			t.Errorf("CreditUSD = %.6f, want 0.20", rep.CreditUSD)
		}
	})

	t.Run("negative power target (load reduction / charging) partial delivery", func(t *testing.T) {
		// Scheduled: -10,000 W for 1800 s (30 min) => -5.0 kWh
		// Delivered: -8,000 W for 1800 s (30 min)  => -4.0 kWh
		// Accuracy: 1 - |-4 - (-5)| / |-5| = 0.8
		// Credit at $0.15/kWh: 4.0 * 0.8 * 0.15 = $0.48
		controls := []*sep.DERControl{
			{
				RandomizableEvent: &sep.RandomizableEvent{
					Event: &sep.Event{
						Interval: &sep.DateTimeInterval{Start: &start, Duration: 1800},
					},
				},
				DERControlBase: &sep.DERControlBase{
					OpModTargetW: &sep.ActivePowerControlType{
						ActivePower: &sep.ActivePower{Value: -10000},
					},
				},
			},
		}
		readings := []*sep.MirrorUsagePoint{
			{
				MirrorMeterReading: []*sep.MirrorMeterReading{
					{
						Reading: &sep.Reading{
							ReadingBase: &sep.ReadingBase{
								Value:      -8000,
								TimePeriod: &sep.DateTimeInterval{Start: &start, Duration: 1800},
							},
						},
					},
				},
			},
		}

		rep := e.CalculateSettlement("LFDI-NEG", controls, readings, 0.15)
		if !almostEqual(rep.EnergyScheduled, -5.0, 1e-9) {
			t.Errorf("EnergyScheduled = %.6f, want -5.0", rep.EnergyScheduled)
		}
		if !almostEqual(rep.EnergyDelivered, -4.0, 1e-9) {
			t.Errorf("EnergyDelivered = %.6f, want -4.0", rep.EnergyDelivered)
		}
		if !almostEqual(rep.Accuracy, 0.8, 1e-9) {
			t.Errorf("Accuracy = %.6f, want 0.8", rep.Accuracy)
		}
		if !almostEqual(rep.CreditUSD, 0.48, 1e-9) {
			t.Errorf("CreditUSD = %.6f, want 0.48", rep.CreditUSD)
		}
	})

	t.Run("opposite sign delivery yields zero accuracy and zero credit", func(t *testing.T) {
		// Scheduled: -10,000 W for 3600 s => -10 kWh; Delivered: +10,000 W => +10 kWh
		// Error = 20 / 10 = 2.0 => accuracy clamped to 0.0 => credit $0.00
		controls := []*sep.DERControl{
			{
				RandomizableEvent: &sep.RandomizableEvent{
					Event: &sep.Event{
						Interval: &sep.DateTimeInterval{Start: &start, Duration: 3600},
					},
				},
				DERControlBase: &sep.DERControlBase{
					OpModTargetW: &sep.ActivePowerControlType{
						ActivePower: &sep.ActivePower{Value: -10000},
					},
				},
			},
		}
		readings := []*sep.MirrorUsagePoint{
			{
				MirrorMeterReading: []*sep.MirrorMeterReading{
					{
						Reading: &sep.Reading{
							ReadingBase: &sep.ReadingBase{
								Value:      10000,
								TimePeriod: &sep.DateTimeInterval{Start: &start, Duration: 3600},
							},
						},
					},
				},
			},
		}

		rep := e.CalculateSettlement("LFDI-WRONG-SIGN", controls, readings, 0.15)
		if rep.Accuracy != 0 {
			t.Errorf("Accuracy = %.6f, want 0", rep.Accuracy)
		}
		if rep.CreditUSD != 0 {
			t.Errorf("CreditUSD = %.6f, want 0", rep.CreditUSD)
		}
	})

	t.Run("multiple MirrorReadingSet intervals integrate accurately", func(t *testing.T) {
		// Two 15-minute (900s) readings of 4000 W each => 2 * (4000*900)/(3600*1000) = 2.0 kWh
		controls := []*sep.DERControl{
			{
				RandomizableEvent: &sep.RandomizableEvent{
					Event: &sep.Event{
						Interval: &sep.DateTimeInterval{Start: &start, Duration: 1800},
					},
				},
				DERControlBase: &sep.DERControlBase{
					OpModTargetW: &sep.ActivePowerControlType{
						ActivePower: &sep.ActivePower{Value: 4000},
					},
				},
			},
		}
		readings := []*sep.MirrorUsagePoint{
			{
				MirrorMeterReading: []*sep.MirrorMeterReading{
					{
						MirrorReadingSet: []*sep.MirrorReadingSet{
							{
								Reading: []*sep.Reading{
									{ReadingBase: &sep.ReadingBase{Value: 4000, TimePeriod: &sep.DateTimeInterval{Duration: 900}}},
									{ReadingBase: &sep.ReadingBase{Value: 4000, TimePeriod: &sep.DateTimeInterval{Duration: 900}}},
								},
							},
						},
					},
				},
			},
		}
		rep := e.CalculatePerformance("LFDI-SET", controls, readings)
		if !almostEqual(rep.EnergyDelivered, 2.0, 1e-9) {
			t.Errorf("EnergyDelivered = %.6f, want 2.0", rep.EnergyDelivered)
		}
		if !almostEqual(rep.Accuracy, 1.0, 1e-9) {
			t.Errorf("Accuracy = %.6f, want 1.0", rep.Accuracy)
		}
	})
}

func TestFeederAwareDispatcher_NegativePowerTarget(t *testing.T) {
	now := time.Now().Truncate(time.Hour)
	nowUnix := sep.TimeType(now.Unix())
	mridPos := "mrid-pos"
	mridNeg1 := "mrid-neg-1"
	mridNeg2 := "mrid-neg-2"

	requests := []*sep.FlowReservationRequest{
		{
			IdentifiedObject:  &sep.IdentifiedObject{MRID: &sep.MRIDType{HexBinary128: &mridPos}},
			PowerRequested:    &sep.ActivePower{Value: 10000}, // +10 kW (wrong sign, must be ignored)
			IntervalRequested: &sep.DateTimeInterval{Start: &nowUnix, Duration: 300},
		},
		{
			IdentifiedObject:  &sep.IdentifiedObject{MRID: &sep.MRIDType{HexBinary128: &mridNeg1}},
			PowerRequested:    &sep.ActivePower{Value: -10000}, // -10 kW
			IntervalRequested: &sep.DateTimeInterval{Start: &nowUnix, Duration: 300},
		},
		{
			IdentifiedObject:  &sep.IdentifiedObject{MRID: &sep.MRIDType{HexBinary128: &mridNeg2}},
			PowerRequested:    &sep.ActivePower{Value: -10000}, // -10 kW (would push nodeA to |-20| > 15)
			IntervalRequested: &sep.DateTimeInterval{Start: &nowUnix, Duration: 300},
		},
	}

	topology := FeederTopology{
		Capacities: []NodeCapacity{{NodeID: "nodeA", CapacityKW: 15.0}},
		Mappings: []DeviceMapping{
			{DeviceLFDI: mridNeg1, NodeID: "nodeA"},
			{DeviceLFDI: mridNeg2, NodeID: "nodeA"},
		},
	}

	dispatcher := NewFeederAwareDispatcher(NewScheduler(requests), nil, topology)
	scheduled, err := dispatcher.Schedule(GridServiceRequest{
		StartTime: now,
		Duration:  5 * time.Minute,
		PowerKW:   -20.0,
	})
	if err == nil {
		t.Fatal("expected feeder capacity error for -20kW on 15kW node, got nil")
	}
	if len(scheduled) != 1 {
		t.Fatalf("expected 1 negative-power DER scheduled within 15kW node limit, got %d", len(scheduled))
	}
	if scheduled[0].Control.DERControlBase.OpModTargetW.Value != -10000 {
		t.Errorf("scheduled power = %d, want -10000", scheduled[0].Control.DERControlBase.OpModTargetW.Value)
	}
}

func TestDRScheduler_NegativePowerTargetAndShortLFDI(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	avail := map[string]*sep.LoadShedAvailability{
		"dev1": {
			SheddablePower:       &sep.ActivePower{Value: 8000}, // 8 kW
			AvailabilityDuration: 3600,
		},
		"dev2": {
			SheddablePower:       &sep.ActivePower{Value: 6000}, // 6 kW
			AvailabilityDuration: 3600,
		},
	}
	dr := NewDRScheduler(avail)

	// Negative PowerKW indicates load reduction (-12 kW) and short LFDIs must not panic.
	scheduled, err := dr.ScheduleDR(GridServiceRequest{
		StartTime: now,
		Duration:  30 * time.Minute,
		PowerKW:   -12.0,
	})
	if err != nil {
		t.Fatalf("ScheduleDR error: %v", err)
	}
	if len(scheduled) != 2 {
		t.Fatalf("expected 2 DR events for -12kW shed, got %d", len(scheduled))
	}
}

func TestSettlementEngine_FlowDirectionAndUom(t *testing.T) {
	e := &SettlementEngine{}
	start := sep.TimeType(1700000000)
	dirFwd := FlowDirectionForward // 1: grid -> premises (load/absorption) => negative in operator convention
	dirRev := FlowDirectionReverse // 19: DER -> grid (generation/injection) => positive in operator convention
	dirNet := FlowDirectionNet     // 4: |Forward| - |Reverse| => negated in operator convention
	uomW := UomRealPowerW          // 38
	uomWh := UomRealEnergyWh       // 72
	uomVarh := UomReactiveVarh     // 73
	uomV := UomVoltage             // 29

	t.Run("reverse flowDirection (19) represents positive generation/injection in W and Wh", func(t *testing.T) {
		// Scheduled: +10 kW for 300s (5m) = +0.8333... kWh
		// Delivered via Wh (Uom=72, FlowDirection=19): +833.33... -> 833 Wh = 0.833 kWh
		// Also include VARh (Uom=73) and Voltage (Uom=29) readings that must be ignored for active kWh.
		controls := []*sep.DERControl{
			{
				RandomizableEvent: &sep.RandomizableEvent{
					Event: &sep.Event{
						Interval: &sep.DateTimeInterval{Start: &start, Duration: 3600},
					},
				},
				DERControlBase: &sep.DERControlBase{
					OpModTargetW: &sep.ActivePowerControlType{
						ActivePower: &sep.ActivePower{Value: 10000}, // +10 kWh
					},
				},
			},
		}
		readings := []*sep.MirrorUsagePoint{
			{
				MirrorMeterReading: []*sep.MirrorMeterReading{
					{
						ReadingType: &sep.ReadingType{FlowDirection: &dirRev, Uom: &uomWh},
						Reading: &sep.Reading{
							ReadingBase: &sep.ReadingBase{
								Value:      10000, // 10,000 Wh reverse = +10.0 kWh injection
								TimePeriod: &sep.DateTimeInterval{Start: &start, Duration: 3600},
							},
						},
					},
					{
						ReadingType: &sep.ReadingType{FlowDirection: &dirRev, Uom: &uomVarh},
						Reading: &sep.Reading{
							ReadingBase: &sep.ReadingBase{
								Value:      5000, // reactive varh must NOT be added to active kWh
								TimePeriod: &sep.DateTimeInterval{Start: &start, Duration: 3600},
							},
						},
					},
					{
						ReadingType: &sep.ReadingType{Uom: &uomV},
						Reading: &sep.Reading{
							ReadingBase: &sep.ReadingBase{
								Value:      240, // voltage V must NOT be added to active kWh
								TimePeriod: &sep.DateTimeInterval{Start: &start, Duration: 3600},
							},
						},
					},
				},
			},
		}

		rep := e.CalculateSettlement("LFDI-REV", controls, readings, 0.15)
		if !almostEqual(rep.EnergyDelivered, 10.0, 1e-9) {
			t.Errorf("EnergyDelivered = %.6f, want 10.0", rep.EnergyDelivered)
		}
		if !almostEqual(rep.Accuracy, 1.0, 1e-9) {
			t.Errorf("Accuracy = %.6f, want 1.0", rep.Accuracy)
		}
		if !almostEqual(rep.CreditUSD, 1.50, 1e-9) {
			t.Errorf("CreditUSD = %.6f, want 1.50", rep.CreditUSD)
		}
	})

	t.Run("forward flowDirection (1) represents negative load/absorption in W and Wh", func(t *testing.T) {
		// Scheduled: -6,000 W for 1800s (30m) = -3.0 kWh (load / charging commitment)
		// Delivered via Forward (FlowDirection=1, Uom=38): positive 6,000 W => -3.0 kWh
		controls := []*sep.DERControl{
			{
				RandomizableEvent: &sep.RandomizableEvent{
					Event: &sep.Event{
						Interval: &sep.DateTimeInterval{Start: &start, Duration: 1800},
					},
				},
				DERControlBase: &sep.DERControlBase{
					OpModTargetW: &sep.ActivePowerControlType{
						ActivePower: &sep.ActivePower{Value: -6000},
					},
				},
			},
		}
		readings := []*sep.MirrorUsagePoint{
			{
				MirrorMeterReading: []*sep.MirrorMeterReading{
					{
						ReadingType: &sep.ReadingType{FlowDirection: &dirFwd, Uom: &uomW},
						Reading: &sep.Reading{
							ReadingBase: &sep.ReadingBase{
								Value:      6000, // positive per IEEE 2030.5 Forward rule -> -3.0 kWh in operator frame
								TimePeriod: &sep.DateTimeInterval{Start: &start, Duration: 1800},
							},
						},
					},
				},
			},
		}

		rep := e.CalculateSettlement("LFDI-FWD", controls, readings, 0.20)
		if !almostEqual(rep.EnergyScheduled, -3.0, 1e-9) {
			t.Errorf("EnergyScheduled = %.6f, want -3.0", rep.EnergyScheduled)
		}
		if !almostEqual(rep.EnergyDelivered, -3.0, 1e-9) {
			t.Errorf("EnergyDelivered = %.6f, want -3.0", rep.EnergyDelivered)
		}
		if !almostEqual(rep.Accuracy, 1.0, 1e-9) {
			t.Errorf("Accuracy = %.6f, want 1.0", rep.Accuracy)
		}
		if !almostEqual(rep.CreditUSD, 0.60, 1e-9) {
			t.Errorf("CreditUSD = %.6f, want 0.60", rep.CreditUSD)
		}
	})

	t.Run("net flowDirection (4) negates grid-to-premises net load into operator convention", func(t *testing.T) {
		// Net = -2000 Wh (net export of 2 kWh) => +2.0 kWh injection
		controls := []*sep.DERControl{
			{
				RandomizableEvent: &sep.RandomizableEvent{
					Event: &sep.Event{
						Interval: &sep.DateTimeInterval{Start: &start, Duration: 3600},
					},
				},
				DERControlBase: &sep.DERControlBase{
					OpModTargetW: &sep.ActivePowerControlType{
						ActivePower: &sep.ActivePower{Value: 2000},
					},
				},
			},
		}
		readings := []*sep.MirrorUsagePoint{
			{
				MirrorMeterReading: []*sep.MirrorMeterReading{
					{
						ReadingType: &sep.ReadingType{FlowDirection: &dirNet, Uom: &uomWh},
						Reading: &sep.Reading{
							ReadingBase: &sep.ReadingBase{
								Value:      -2000,
								TimePeriod: &sep.DateTimeInterval{Start: &start, Duration: 3600},
							},
						},
					},
				},
			},
		}
		rep := e.CalculatePerformance("LFDI-NET", controls, readings)
		if !almostEqual(rep.EnergyDelivered, 2.0, 1e-9) {
			t.Errorf("EnergyDelivered = %.6f, want 2.0", rep.EnergyDelivered)
		}
		if !almostEqual(rep.Accuracy, 1.0, 1e-9) {
			t.Errorf("Accuracy = %.6f, want 1.0", rep.Accuracy)
		}
	})
}

