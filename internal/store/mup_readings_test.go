package store_test

import (
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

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
				if err := s.AppendMUPReadings(rows); err != nil {
					errCount.Add(1)
				}
			}
		}(w)
	}
	wg.Wait()

	if errs := errCount.Load(); errs != 0 {
		t.Fatalf("expected 0 append errors under concurrent load, got %d", errs)
	}

	if err := s.FlushMUPReadings(); err != nil {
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
