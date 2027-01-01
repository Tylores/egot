package store_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tylores/egot/internal/MUP/handler"
	"github.com/Tylores/egot/internal/egotserver/identity"
	"github.com/Tylores/egot/internal/registry"
	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/sep"
)

func TestMUPReadingsConcurrentBatchedWritesZeroBusy(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "concurrent_mup.db")
	s := store.New(dbPath)
	if err := s.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	defer s.Close()

	const numWriters = 64
	const batchesPerWriter = 10
	const readingsPerBatch = 12 // 1 hour of 5-min readings

	var errCount atomic.Int64
	var wg sync.WaitGroup

	for w := 0; w < numWriters; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			owner := fmt.Sprintf("100000%06d", workerID)
			mupID := fmt.Sprintf("mup-%04d", workerID)
			for b := 0; b < batchesPerWriter; b++ {
				rows := make([]store.MUPReadingRow, 0, readingsPerBatch)
				rsMRID := sep.NormalizeMRID(fmt.Sprintf("rs-%d-%d", workerID, b))
				mmrMRID := sep.NormalizeMRID(fmt.Sprintf("mmr-wh-%d", workerID))
				for i := 0; i < readingsPerBatch; i++ {
					rows = append(rows, store.MUPReadingRow{
						OwnerID:        owner,
						MUPID:          mupID,
						MMRMID:         mmrMRID,
						ReadingSetMRID: rsMRID,
						StartTime:      1700000000 + int64((b*readingsPerBatch+i)*300),
						Duration:       300,
						Value:          int64(250 + i),
						Uom:            72, // Wh
						FlowDirection:  19, // Reverse (injection)
						Multiplier:     0,
						HasReadingType: true,
					})
				}
				if err := s.AppendMUPReadings(t.Context(), rows); err != nil {
					errCount.Add(1)
				}
			}
		}(w)
	}
	wg.Wait()

	if errs := errCount.Load(); errs != 0 {
		t.Fatalf("expected 0 append errors under concurrent load, got %d", errs)
	}

	if err := s.FlushMUPReadings(t.Context()); err != nil {
		t.Fatalf("FlushMUPReadings: %v", err)
	}

	wantRows := int64(numWriters * batchesPerWriter * readingsPerBatch)
	gotRows, err := s.CountMUPReadings()
	if err != nil {
		t.Fatalf("CountMUPReadings: %v", err)
	}
	if gotRows != wantRows {
		t.Fatalf("CountMUPReadings = %d, want %d", gotRows, wantRows)
	}

	// Verify reconstruction into IEEE 2030.5-2023 MirrorReadingSet for one DER.
	rows, err := s.GetMUPReadings("100000000000", "mup-0000")
	if err != nil {
		t.Fatalf("GetMUPReadings: %v", err)
	}
	if len(rows) != batchesPerWriter*readingsPerBatch {
		t.Fatalf("got %d rows for mup-0000, want %d", len(rows), batchesPerWriter*readingsPerBatch)
	}
	mmrs := store.ReconstructMirrorMeterReadings(rows)
	if len(mmrs) != 1 {
		t.Fatalf("expected 1 reconstructed MirrorMeterReading channel, got %d", len(mmrs))
	}
	if len(mmrs[0].MirrorReadingSet) != batchesPerWriter {
		t.Fatalf("expected %d MirrorReadingSets, got %d", batchesPerWriter, len(mmrs[0].MirrorReadingSet))
	}
	if len(mmrs[0].MirrorReadingSet[0].Reading) != readingsPerBatch {
		t.Fatalf("expected %d Readings in first MirrorReadingSet, got %d", readingsPerBatch, len(mmrs[0].MirrorReadingSet[0].Reading))
	}
	if mmrs[0].MirrorReadingSet[0].TimePeriod == nil || mmrs[0].MirrorReadingSet[0].TimePeriod.Duration != 3600 {
		t.Fatalf("unexpected reading set duration: %+v", mmrs[0].MirrorReadingSet[0].TimePeriod)
	}

	// Verify Clear removes mup_readings cleanly.
	if err := s.Clear(); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	afterClear, err := s.CountMUPReadings()
	if err != nil {
		t.Fatalf("CountMUPReadings after Clear: %v", err)
	}
	if afterClear != 0 {
		t.Fatalf("expected 0 rows after Clear, got %d", afterClear)
	}
}

func TestMUPGroupCommitErrors(t *testing.T) {
	s := store.New(filepath.Join(t.TempDir(), "batch.db"))
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// A deferred constraint lets the INSERTs succeed and fails COMMIT.
	if _, err := s.DB().Exec(`PRAGMA foreign_keys=ON;
		CREATE TABLE valid_values (value INTEGER PRIMARY KEY);
		CREATE TABLE checked_values (value INTEGER REFERENCES valid_values(value) DEFERRABLE INITIALLY DEFERRED);
		CREATE TRIGGER reject_bad AFTER INSERT ON mup_readings WHEN NEW.value < 0
		BEGIN INSERT INTO checked_values VALUES (NEW.value); END`); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Go(func() {
			<-start
			row := store.MUPReadingRow{OwnerID: fmt.Sprint(i), StartTime: 1, Value: 1}
			rows := []store.MUPReadingRow{row}
			if i == 0 {
				row.StartTime = 2
				row.Value = -1
				rows = append(rows, row)
			}
			err := s.AppendMUPReadings(t.Context(), rows)
			if (i == 0) != (err != nil) {
				t.Errorf("client %d error = %v", i, err)
			}
			var n int
			if err := s.ReadDB().QueryRow("SELECT count(*) FROM mup_readings WHERE owner_id=?", row.OwnerID).Scan(&n); err != nil || n != 1 {
				t.Errorf("client %d has %d committed rows on return, err=%v", i, n, err)
			}
		})
	}
	close(start)
	wg.Wait()
}

func TestMUPRepeatedPOSTAndPUT(t *testing.T) {
	s := store.New(":memory:")
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r := registry.NewWithDB(s.DB(), s.ReadDB())
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	cert := &x509.Certificate{Raw: []byte("test certificate")}
	if err := r.RegisterLFDI(sep.ComputeLFDI(cert.Raw), sep.SFDIFromCert(cert.Raw), "test"); err != nil {
		t.Fatal(err)
	}
	h := handler.NewHandler(s)
	send := func(method string, value int, want int) {
		t.Helper()
		body := fmt.Sprintf(`<MirrorMeterReading><Reading><timePeriod><duration>300</duration><start>42</start></timePeriod><value>%d</value></Reading></MirrorMeterReading>`, value)
		path := "/mup/test/mr"
		if method == http.MethodPut {
			body = "<MirrorUsagePoint>" + body + "</MirrorUsagePoint>"
			path = "/mup/test"
		}
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.SetPathValue("id1", "test")
		req.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{cert}}}
		w := httptest.NewRecorder()
		if method == http.MethodPut {
			identity.Authenticate(r, http.HandlerFunc(h.PUTMirrorUsagePoint)).ServeHTTP(w, req)
		} else {
			identity.Authenticate(r, http.HandlerFunc(h.POSTMirrorMeterReadingList)).ServeHTTP(w, req)
		}
		if w.Code != want {
			t.Fatalf("%s returned %d, want %d", method, w.Code, want)
		}
	}
	send(http.MethodPost, 1, 201)
	send(http.MethodPost, 1, 201)
	send(http.MethodPost, 2, 201)
	send(http.MethodPut, 3, 204)
	send(http.MethodPut, 3, 204)
	if _, err := s.DB().Exec(`CREATE TRIGGER reject_update BEFORE UPDATE ON mup_readings BEGIN SELECT RAISE(ABORT,'failed update'); END`); err != nil {
		t.Fatal(err)
	}
	send(http.MethodPost, 4, 500)
	var n, value int
	if err := s.DB().QueryRow("SELECT count(*),max(value) FROM mup_readings").Scan(&n, &value); err != nil || n != 1 || value != 3 {
		t.Fatalf("rows=%d value=%d err=%v", n, value, err)
	}
}

func TestMUPAtomicClearAndDelete(t *testing.T) {
	s := store.New(":memory:")
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Set("kv", 1); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendMUPReadings(t.Context(), []store.MUPReadingRow{{OwnerID: "a", MUPID: "m"}, {OwnerID: "b", MUPID: "m"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteMUPReadings("a", "m"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`CREATE TRIGGER fail_delete BEFORE DELETE ON mup_readings BEGIN SELECT RAISE(ABORT,'delete failed'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.Clear(); err == nil {
		t.Fatal("expected failed clear")
	}
	if rows, err := s.GetMUPReadings("b", "m"); err != nil || len(rows) != 1 || !s.HasKey("kv") {
		t.Fatalf("partial clear: %v %v", rows, err)
	}
	if n, err := s.CountMUPReadings(); n != 1 || err != nil {
		t.Fatalf("count=%d err=%v", n, err)
	}
}

func TestMUPShutdownDrain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "drain.db")
	s := store.New(path)
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	conn, err := s.DB().Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	rows := make([]store.MUPReadingRow, 401)
	for i := range rows {
		rows[i].StartTime = int64(i)
	}
	go func() { result <- s.AppendMUPReadings(ctx, rows) }()
	deadline := time.Now().Add(3 * time.Second)
	for s.DB().Stats().WaitCount == 0 {
		if time.Now().After(deadline) {
			t.Fatal("writer did not reach transaction")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("append error: %v", err)
	}
	if err := s.FlushMUPReadings(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("flush error: %v", err)
	}
	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	flushed := make(chan error, 1)
	go func() { flushed <- s.FlushMUPReadings(t.Context()) }()
	select {
	case err := <-flushed:
		t.Fatalf("flush returned before writer drained: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	conn.Close()
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if err := <-flushed; err != nil {
		t.Fatal(err)
	}
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	if n, err := s.CountMUPReadings(); n != 401 || err != nil {
		t.Fatalf("count=%d err=%v", n, err)
	}
}

func TestMUPLegacyMigration(t *testing.T) {
	s := store.New(filepath.Join(t.TempDir(), "legacy.db"))
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var ddl string
	if err := s.DB().QueryRow("SELECT sql FROM sqlite_schema WHERE name='mup_readings'").Scan(&ddl); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec("DROP TABLE mup_readings;" + strings.Replace(ddl, "INTEGER PRIMARY KEY", "INTEGER PRIMARY KEY AUTOINCREMENT", 1)); err != nil {
		t.Fatal(err)
	}
	// Pre-migration databases had neither reading_type nor the unique index.
	if _, err := s.DB().Exec("ALTER TABLE mup_readings DROP COLUMN reading_type"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`INSERT INTO mup_readings(owner_id,mup_id,mmr_mrid,start_time,duration,value)
 VALUES('o','m','r',1,300,1),('o','m','r',1,300,2),('o','m','r',2,300,3)`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	rows, err := s.GetMUPReadings("o", "m")
	if err != nil || len(rows) != 2 || rows[0].Value != 2 || rows[1].Value != 3 {
		t.Fatalf("migrated rows=%+v err=%v", rows, err)
	}
}

func TestReadingTypePersistence(t *testing.T) {
	s := store.New(filepath.Join(t.TempDir(), "metadata.db"))
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rt := &sep.ReadingType{
		Resource:              sep.NewResource("/rt/1"),
		AccumulationBehaviour: new(sep.AccumulationBehaviourType),
		CalorificValue:        &sep.UnitValueType{Unit: new(sep.UomType), Value: 12},
		Commodity:             new(sep.CommodityType), ConversionFactor: &sep.UnitValueType{Unit: new(sep.UomType), Value: 5},
		DataQualifier: new(sep.DataQualifierType), FlowDirection: new(sep.FlowDirectionType),
		IntervalLength: new(uint32), Kind: new(sep.KindType), MaxNumberOfIntervals: new(uint8),
		NumberOfConsumptionBlocks: new(uint8), NumberOfTouTiers: new(uint8), Phase: new(sep.PhaseCode),
		PowerOfTenMultiplier: new(sep.PowerOfTenMultiplierType), SubIntervalLength: new(uint32),
		SupplyLimit: new(uint64), TieredConsumptionBlocks: sep.Bool(false), Uom: new(sep.UomType),
	}
	reading := &sep.Reading{ReadingBase: &sep.ReadingBase{Value: 13}}
	mmr := &sep.MirrorMeterReading{ReadingType: rt, Reading: reading}
	rows := store.ExtractMUPReadingRows("o", "m", []*sep.MirrorMeterReading{mmr})
	if err := s.AppendMUPReadings(context.Background(), rows); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	saved, err := s.GetMUPReadings("o", "m")
	if err != nil {
		t.Fatal(err)
	}
	got := store.ReconstructMirrorMeterReadings(saved)
	if len(got) != 1 || !reflect.DeepEqual(got[0].ReadingType, rt) {
		t.Fatalf("metadata changed: %+v", got)
	}
}

func TestExtractMUPReadingPeriods(t *testing.T) {
	start := int64(100)
	set := &sep.MirrorReadingSet{
		ReadingSetBase: &sep.ReadingSetBase{TimePeriod: &sep.DateTimeInterval{Start: &start, Duration: 600}},
		Reading:        []*sep.Reading{{ReadingBase: &sep.ReadingBase{}}, {ReadingBase: &sep.ReadingBase{}}},
	}
	meter := &sep.MirrorMeterReading{MirrorReadingSet: []*sep.MirrorReadingSet{set}}
	rows := store.ExtractMUPReadingRows("1", "1", []*sep.MirrorMeterReading{meter})
	if len(rows) != 2 || rows[0].StartTime != 100 || rows[1].StartTime != 400 || rows[0].Duration != 300 || rows[1].Duration != 300 {
		t.Fatal(rows)
	}
	step := uint32(60)
	meter.ReadingType = &sep.ReadingType{IntervalLength: &step}
	meter.Reading = &sep.Reading{ReadingBase: &sep.ReadingBase{}}
	rows = store.ExtractMUPReadingRows("1", "1", []*sep.MirrorMeterReading{meter})
	if len(rows) != 3 || rows[0].Duration != 60 || rows[2].StartTime != 160 || rows[2].Duration != 60 {
		t.Fatal(rows)
	}
}
