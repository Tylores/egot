package main

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"github.com/Tylores/egot/internal/operator"
	"github.com/Tylores/egot/pkg/egotclient"
	"github.com/Tylores/egot/sep"
)

func TestOperatorTopologyContract(t *testing.T) {
	raw, err := os.ReadFile("testdata/topology.json")
	if err != nil {
		t.Fatal(err)
	}
	var topo operator.FeederTopology
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&topo); err != nil {
		t.Fatal(err)
	}
	if len(topo.Capacities) != 1 || len(topo.Mappings) != 1 || topo.Capacities[0].CapacityKW != 10.5 ||
		topo.Mappings[0].NodeID != topo.Capacities[0].NodeID || len(topo.Mappings[0].DeviceLFDI) != 40 {
		t.Fatalf("bad topology: %+v", topo)
	}
}

func TestBidWithdrawalAndDuration(t *testing.T) {
	var cmd workerCommand
	if err := json.Unmarshal([]byte(`{"cmd":"bid","scenario":"reserve","epoch":1,"bids":{"a":{"duration_sec":300,"shed_kw":0},"b":{"duration_sec":300}}}`), &cmd); err != nil {
		t.Fatal(err)
	}
	ids := []string{"a", "b"}
	if err := validateCommand(cmd, ids); err != nil {
		t.Fatal(err)
	}
	a := cmd.Bids["a"]
	if a.ShedKW == nil || *a.ShedKW != 0 || cmd.Bids["b"].ShedKW != nil {
		t.Fatal("lost explicit withdrawal")
	}
	for _, d := range []uint32{0, 600, 86400} {
		a.DurationSec = d
		cmd.Bids["a"] = a
		if validateCommand(cmd, ids) == nil {
			t.Fatalf("accepted invalid duration %d", d)
		}
	}
	a.DurationSec = 300
	a.PowerW = 6000
	a.EnergyWh = 1000
	cmd.Bids["a"] = a
	if validateCommand(cmd, ids) == nil {
		t.Fatal("accepted wrong interval energy")
	}
}

func TestFleetEventIdentity(t *testing.T) {
	start := sep.TimeType(100)
	unit := sep.UnitType(2)
	event := &sep.Event{
		RespondableSubscribableIdentifiedObject: &sep.RespondableSubscribableIdentifiedObject{MRID: sep.NewMRID("AABB")},
		Interval:                                &sep.DateTimeInterval{Start: &start, Duration: 300}, EventStatus: &sep.EventStatus{CurrentStatus: 1},
	}
	dr := &sep.EndDeviceControlList{EndDeviceControl: []*sep.EndDeviceControl{{
		RandomizableEvent: &sep.RandomizableEvent{Event: event},
		TargetReduction:   &sep.TargetReduction{Type: &unit, Value: 1750},
	}}}
	frp := &sep.FlowReservationResponseList{FlowReservationResponse: []*sep.FlowReservationResponse{{
		Event: event, Subject: sep.NewMRID("CCDD"), PowerAvailable: &sep.ActivePower{Value: -2500},
	}}}
	check := func(epoch int64, subject, drID string) egotclient.ControlCommand {
		return egotclient.ExtractFleetControl(frp, nil, dr, nil, epoch, subject, drID)
	}
	got := check(100, "CCDD", "AABB")
	if !got.ShedActive || got.ShedKW != 1.75 || got.ShedEvent.MRID != "AABB" || got.ShedEvent.CurrentStatus != 1 ||
		!got.HasPower || got.PowerKW != -2.5 || got.PowerEvent.Subject != "CCDD" {
		t.Fatalf("bad result %+v", got)
	}
	for _, bad := range []egotclient.ControlCommand{check(400, "CCDD", "AABB"), check(99, "CCDD", "AABB"), check(120, "EEFF", "EEFF")} {
		if bad.ShedActive || bad.HasPower {
			t.Fatalf("unexpected control %+v", bad)
		}
	}
	event.EventStatus.CurrentStatus = 2
	if got := check(110, "CCDD", "AABB"); got.ShedActive || got.HasPower {
		t.Fatal("accepted cancellation")
	}
	event.EventStatus.CurrentStatus = 0
	dr.EndDeviceControl[0].TargetReduction = nil
	if check(110, "CCDD", "AABB").ShedActive {
		t.Fatal("accepted missing magnitude")
	}
}
