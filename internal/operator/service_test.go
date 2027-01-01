package operator

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/sep"
)

func operatorFixture(t *testing.T) *Service {
	t.Helper()
	db := store.New(":memory:")
	if err := db.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return NewService(db, nil)
}

func runRequest(s *Service, method, path, body string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	s.RegisterRoutes(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(method, "/operator/"+path, strings.NewReader(body)))
	return w
}

func putResource(t *testing.T, s *Service, owner, key string, v any) {
	t.Helper()
	if err := s.repo.SetWithOwner(key, v, owner); err != nil {
		t.Fatal(err)
	}
}

func eventAt(start int64, duration uint32) *sep.RandomizableEvent {
	return &sep.RandomizableEvent{Event: &sep.Event{Interval: &sep.DateTimeInterval{Start: &start, Duration: duration}, EventStatus: &sep.EventStatus{}}}
}

func targetAt(start int64, watts int16) *sep.DERControl {
	return &sep.DERControl{RandomizableEvent: eventAt(start, 3600), DERControlBase: &sep.DERControlBase{OpModTargetW: &sep.ActivePowerControlType{ActivePower: &sep.ActivePower{Value: watts}}}}
}

func settleRequest(t *testing.T, s *Service, body string) SettlementResponse {
	t.Helper()
	w := runRequest(s, "POST", "settlement", body)
	var result SettlementResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil {
		t.Fatalf("settle %d: %s", w.Code, w.Body)
	}
	return result
}

func TestEndOfRunSettlement(t *testing.T) {
	s := operatorFixture(t)
	putResource(t, s, "1", "derc:1:AA", targetAt(100, -10000))
	putResource(t, s, "1", "derc:1:BB", targetAt(3700, 10000))
	cancelled := targetAt(7300, 10000)
	cancelled.EventStatus.CurrentStatus = 2
	putResource(t, s, "1", "derc:1:CC", cancelled)
	putResource(t, s, "1", "mup:1:01", &sep.MirrorUsagePoint{DeviceLFDI: "abcd"})
	var rows []store.MUPReadingRow
	for i, value := range []int64{-10000, 10000, 10000, 10000} {
		rows = append(rows, store.MUPReadingRow{OwnerID: "1", MUPID: "01", MMRMID: "01", StartTime: 100 + int64(i*3600), Duration: 3600, Uom: 72, Value: value})
	}
	if err := s.repo.AppendMUPReadings(t.Context(), rows); err != nil {
		t.Fatal(err)
	}
	const body = `{"run_id":"winter","interval_rates":[{"start":100,"duration":3600,"rate_usd_per_kwh":0.1},{"start":3700,"duration":3600,"rate_usd_per_kwh":0.3}]}`
	r := settleRequest(t, s, body)
	if len(r.Records) != 1 {
		t.Fatal(r)
	}
	got := r.Records[0]
	if got.DeviceLFDI != "ABCD" || got.Accuracy != 1 || got.GrossDeliveredKWh != 20 || got.EnergyDelivered != 0 || got.CreditMilliUSD != 4000 {
		t.Fatalf("%+v", got)
	}
	snapshot := func() string {
		entries, err := s.repo.GetAllEntriesWithError()
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(entries)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	initial := snapshot()
	s.Clock().SetUnix(2000000)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			w := runRequest(s, "POST", "settlement", body)
			if w.Code != 200 {
				t.Errorf("concurrent POST %d: %s", w.Code, w.Body)
			}
		})
	}
	wg.Wait()
	if snapshot() != initial || len(s.repo.GetByPrefix("ppy:1:cr:")) != 1 || len(s.repo.GetByPrefix("bill:1:ca:1:ver:")) != 1 {
		t.Fatal("repeat POST changed billing state")
	}
	changes := func() int64 {
		var n int64
		if err := s.repo.DB().QueryRow("select total_changes()").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := changes()
	w := runRequest(NewService(s.repo, nil), "GET", "settlement", "")
	want, _ := json.Marshal(r)
	if w.Code != 200 || w.Body.String() != string(want) || changes() != before {
		t.Fatalf("GET changed or recomputed settlement: %s", w.Body)
	}
	if _, err := s.repo.DB().Exec(`CREATE TRIGGER fail_credit BEFORE INSERT ON kv WHEN NEW.key LIKE 'ppy:%:cr:%' BEGIN SELECT RAISE(ABORT,'reject'); END`); err != nil {
		t.Fatal(err)
	}
	if w := runRequest(s, "POST", "settlement", `{"rate_usd_per_kwh":1}`); w.Code != 500 || snapshot() != initial {
		t.Fatal("failed run left partial writes", w.Code)
	}
}

func TestServiceTariffAndDR(t *testing.T) {
	s := operatorFixture(t)
	putResource(t, s, "1", "lsa:1:01", &sep.LoadShedAvailability{SheddablePower: &sep.ActivePower{Value: 5, Multiplier: 3}})
	const body = `{"start_time":"1970-01-01T01:00:00Z","duration_seconds":3600,"power_kw":6}`
	for range 2 {
		w := runRequest(s, "POST", "dr", body)
		var response DRResponse
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.Warning == "" || response.ScheduledCount != 1 {
			t.Fatal(w.Body)
		}
		reduction := response.Events[0].Control.TargetReduction
		if reduction == nil || *reduction.Type != 2 || reduction.Value != 5000 {
			t.Fatalf("invalid reduction %+v", reduction)
		}
	}
	if len(s.repo.GetByPrefix("edc:1:")) != 2 {
		t.Fatal("DR event overwritten")
	}
	putResource(t, s, "global", "tp:1:rc:1:tti:2", &sep.TimeTariffInterval{RandomizableEvent: eventAt(3600, 1800)})
	putResource(t, s, "global", "tp:1:rc:1:tti:2:cti:1", &sep.ConsumptionTariffInterval{Price: 250})
	if err := s.repo.AppendMUPReadings(t.Context(), []store.MUPReadingRow{{OwnerID: "1", MUPID: "01", StartTime: 3600, Duration: 3600, Value: 5000, Uom: 38}}); err != nil {
		t.Fatal(err)
	}
	if r := settleRequest(t, s, "{}").Records[0]; r.CreditMilliUSD != 1000 || r.GrossScheduledKWh != 5 {
		t.Fatal(r)
	}
	if r := settleRequest(t, s, `{"service_rates":{"dr":0.4}}`).Records[0]; r.CreditMilliUSD != 2000 {
		t.Fatal(r)
	}
}

func TestCompositeScheduling(t *testing.T) {
	s := operatorFixture(t)
	start := int64(3600)
	for _, id := range []string{"1", "2"} {
		putResource(t, s, id, "frq:"+id+":AA", &sep.FlowReservationRequest{IdentifiedObject: &sep.IdentifiedObject{MRID: sep.NewMRID("AA")}, IntervalRequested: &sep.DateTimeInterval{Start: &start, Duration: 3600}, PowerRequested: &sep.ActivePower{Value: 5000}})
	}
	if _, err := s.repo.DB().Exec("INSERT INTO kv VALUES('other',x'00','1')"); err != nil {
		t.Fatal(err)
	}
	for _, opts := range []string{`"power_kw":10`, `"window":"day_ahead","topology":{"capacities":[{"node_id":"a","capacity_kw":5},{"node_id":"b","capacity_kw":5}],"mappings":[{"device_lfdi":"1","node_id":"a"},{"device_lfdi":"2","node_id":"b"}]}`} {
		w := runRequest(s, "POST", "schedule", `{"start_time":"1970-01-01T01:00:00Z",`+opts+"}")
		var r ScheduleResponse
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &r) != nil || r.ScheduledCount != 2 {
			t.Fatal(w.Code, w.Body)
		}
		for _, key := range []string{"derc:1:AA", "derc:2:AA", "frp:1:AA", "frp:2:AA"} {
			if !s.repo.HasKey(key) {
				t.Error("missing", key)
			}
		}
	}
}

func TestInvalidOperatorInputs(t *testing.T) {
	s := operatorFixture(t)
	for _, path := range []string{"schedule", "dr"} {
		for _, body := range []string{`{"duration":0}`, `{"duration_seconds":0}`, `{"duration":-1}`, `{"duration_seconds":-1}`, `{"duration_seconds":9223372036854775807}`} {
			if w := runRequest(s, "POST", path, body); w.Code != 400 {
				t.Errorf("%s accepted %s", path, body)
			}
		}
	}
	for _, rate := range []string{"0", "-1", "NaN", "Infinity", "1e400", "null"} {
		if w := runRequest(s, "POST", "settlement", fmt.Sprintf(`{"rate_usd_per_kwh":%s}`, rate)); w.Code != 400 {
			t.Errorf("accepted %s", rate)
		}
	}
	if _, err := NewScheduler(nil).Schedule(GridServiceRequest{Duration: time.Duration(math.MaxInt64)}); err == nil {
		t.Fatal("accepted huge duration")
	}
}

func TestSharedAccountMeters(t *testing.T) {
	s := operatorFixture(t)
	putResource(t, s, "1", "derc:1:AA", targetAt(100, 10000))
	// A's Wh meter and W meter both contribute, even with an empty Wh
	// channel on the W meter. B's reading must only appear on B's report.
	wh := UomRealEnergyWh
	for id, device := range map[string]string{"01": "aa", "02": "AA", "03": "bb"} {
		putResource(t, s, "1", "mup:1:"+id, &sep.MirrorUsagePoint{DeviceLFDI: sep.HexBinary160(device), MirrorMeterReading: []*sep.MirrorMeterReading{{ReadingType: &sep.ReadingType{Uom: &wh}}}})
	}
	rows := []store.MUPReadingRow{
		{OwnerID: "1", MUPID: "01", MMRMID: "01", StartTime: 100, Duration: 3600, Value: 6000, Uom: 72},
		{OwnerID: "1", MUPID: "01", MMRMID: "02", StartTime: 100, Duration: 3600, Value: 6000, Uom: 38},
		{OwnerID: "1", MUPID: "02", MMRMID: "01", StartTime: 100, Value: 4000, Uom: 38},
		{OwnerID: "1", MUPID: "02", MMRMID: "01", StartTime: 1900, Value: 4000, Uom: 38},
		{OwnerID: "1", MUPID: "03", MMRMID: "01", StartTime: 100, Duration: 3600, Value: 5000, Uom: 38},
	}
	if err := s.repo.AppendMUPReadings(t.Context(), rows); err != nil {
		t.Fatal(err)
	}
	r := settleRequest(t, s, `{"rate_usd_per_kwh":1}`)
	if len(r.Records) != 2 || r.Records[0].DeviceLFDI != "AA" || r.Records[0].CreditMilliUSD != 10000 || r.Records[1].DeviceLFDI != "BB" || r.Records[1].EnergyDelivered != 5 {
		t.Fatal(r)
	}
	bCredit := r.Records[1].CreditMilliUSD
	r = settleRequest(t, s, `{"device_lfdi":"aa","rate_usd_per_kwh":0.5}`)
	if len(r.Records) != 1 || r.Records[0].CreditMilliUSD != 5000 {
		t.Fatal(r)
	}
	ab, ok := s.repo.Get("ppy:1:ab")
	cr, exists := s.repo.Get("ppy:1:cr:" + settlementID("default", "1", "BB"))
	if !ok || !exists || int64(ab.(*sep.AccountBalance).AvailableCredit.Value) != 5000+bCredit || int64(cr.(*sep.CreditRegister).CreditAmount.Value) != bCredit {
		t.Fatal("other device was repriced")
	}
}

func TestDRMultiplierAndTopology(t *testing.T) {
	d := NewDRScheduler(map[string]*sep.LoadShedAvailability{"abc": {SheddablePower: &sep.ActivePower{Value: 7, Multiplier: 3}}})
	req := GridServiceRequest{StartTime: time.Unix(100, 0), Duration: time.Hour, PowerKW: 8}
	var last string
	for range 2 {
		ev, err := d.ScheduleDR(req)
		if err == nil || len(ev) != 1 || ev[0].Control.TargetReduction.Value != 7000 {
			t.Fatal(ev, err)
		}
		id := *ev[0].Control.MRID.HexBinary128
		if id == last || id != sep.NormalizeMRID(id) {
			t.Fatal(id)
		}
		last = id
	}
	topology := FeederTopology{Capacities: []NodeCapacity{{NodeID: "a", CapacityKW: 10}}, Mappings: []DeviceMapping{{DeviceLFDI: "AbC", NodeID: "a"}}}
	if ev, err := NewFeederAwareDispatcher(nil, d, topology).ScheduleDR(req); err == nil || len(ev) != 0 {
		t.Fatal("ignored node capacity", ev, err)
	}
}
