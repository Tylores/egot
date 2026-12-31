package store

import (
	"database/sql"
	"fmt"
	"log"
	"sync/atomic"
	"time"

	"github.com/Tylores/egot/sep"
)

const (
	// mupBatchMaxRows is the maximum number of mup_readings rows coalesced
	// into a single SQLite WAL transaction.
	mupBatchMaxRows = 400
	// mupFlushInterval is the maximum delay before flushing partial batches.
	mupFlushInterval = 15 * time.Millisecond
	// mupChannelBuffer bounds queued batches to apply smooth backpressure.
	mupChannelBuffer = 4096
)

// MUPReadingRow represents a single flattened IEEE 2030.5 reading stored in the
// append-only mup_readings table.
type MUPReadingRow struct {
	OwnerID        string
	MUPID          string
	MMRMID         string
	ReadingSetMRID string
	StartTime      int64
	Duration       uint32
	Value          int64
	Uom            uint8
	FlowDirection  uint8
	Multiplier     int8
	LocalID        string
	Description    string
	HasReadingType bool
}

type mupWriteItem struct {
	rows  []MUPReadingRow
	flush chan error
}

var fallbackMMRSeq atomic.Uint64

func (s *Store) startMUPWriter() {
	s.mupLifecycleMu.Lock()
	s.mupStopped = false
	s.mupCh = make(chan mupWriteItem, mupChannelBuffer)
	s.mupWG.Add(1)
	s.mupLifecycleMu.Unlock()

	go s.mupWriterLoop()
}

func (s *Store) stopMUPWriter() {
	s.mupLifecycleMu.Lock()
	if s.mupStopped || s.mupCh == nil {
		s.mupLifecycleMu.Unlock()
		return
	}
	s.mupStopped = true
	close(s.mupCh)
	s.mupLifecycleMu.Unlock()

	s.mupWG.Wait()
}

func (s *Store) mupWriterLoop() {
	defer s.mupWG.Done()

	ticker := time.NewTicker(mupFlushInterval)
	defer ticker.Stop()

	pending := make([]MUPReadingRow, 0, mupBatchMaxRows)

	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		err := s.insertMUPBatch(pending)
		pending = pending[:0]
		if err != nil {
			log.Printf("store: mup_readings batch insert failed: %v", err)
		}
		return err
	}

	for {
		select {
		case item, ok := <-s.mupCh:
			if !ok {
				_ = flush()
				return
			}
			if len(item.rows) > 0 {
				pending = append(pending, item.rows...)
				if len(pending) >= mupBatchMaxRows {
					_ = flush()
				}
			}
			if item.flush != nil {
				item.flush <- flush()
			}
		case <-ticker.C:
			if len(pending) > 0 {
				_ = flush()
			}
		}
	}
}

func (s *Store) insertMUPBatch(rows []MUPReadingRow) error {
	if s.writeDB == nil {
		return fmt.Errorf("store: database not loaded")
	}
	tx, err := s.writeDB.Begin()
	if err != nil {
		return fmt.Errorf("begin mup batch tx: %w", err)
	}

	stmt, err := tx.Prepare(`INSERT INTO mup_readings
		(owner_id, mup_id, mmr_mrid, reading_set_mrid, start_time, duration, value, uom, flow_direction, multiplier, local_id, description, has_reading_type)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("prepare mup batch insert: %w", err)
	}
	defer stmt.Close()

	for _, r := range rows {
		hasRT := 0
		if r.HasReadingType {
			hasRT = 1
		}
		if _, err := stmt.Exec(
			r.OwnerID,
			r.MUPID,
			r.MMRMID,
			r.ReadingSetMRID,
			r.StartTime,
			r.Duration,
			r.Value,
			r.Uom,
			r.FlowDirection,
			r.Multiplier,
			r.LocalID,
			r.Description,
			hasRT,
		); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("exec mup batch insert: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit mup batch tx: %w", err)
	}
	return nil
}

// AppendMUPReadings enqueues rows onto the write-coalescing pipeline for
// batched WAL insertion into mup_readings.
func (s *Store) AppendMUPReadings(rows []MUPReadingRow) error {
	if len(rows) == 0 {
		return nil
	}
	copied := make([]MUPReadingRow, len(rows))
	copy(copied, rows)

	s.mupLifecycleMu.RLock()
	if s.mupStopped || s.mupCh == nil {
		s.mupLifecycleMu.RUnlock()
		return fmt.Errorf("store: mup writer is not running")
	}
	s.mupCh <- mupWriteItem{rows: copied}
	s.mupLifecycleMu.RUnlock()
	return nil
}

// FlushMUPReadings blocks until all previously enqueued MUP reading rows have
// been committed to SQLite.
func (s *Store) FlushMUPReadings() error {
	s.mupLifecycleMu.RLock()
	if s.mupStopped || s.mupCh == nil {
		s.mupLifecycleMu.RUnlock()
		return nil
	}
	done := make(chan error, 1)
	s.mupCh <- mupWriteItem{flush: done}
	s.mupLifecycleMu.RUnlock()
	return <-done
}

// DeleteMUPReadings removes all rows for a given (ownerID, mupID) pair.
func (s *Store) DeleteMUPReadings(ownerID, mupID string) error {
	if s.writeDB == nil {
		return fmt.Errorf("store: database not loaded")
	}
	if err := s.FlushMUPReadings(); err != nil {
		return err
	}
	_, err := s.writeDB.Exec("DELETE FROM mup_readings WHERE owner_id = ? AND mup_id = ?", ownerID, mupID)
	return err
}

// GetMUPReadings returns all append-only readings for (ownerID, mupID) ordered
// chronologically by start_time and insertion order.
func (s *Store) GetMUPReadings(ownerID, mupID string) ([]MUPReadingRow, error) {
	if s.readDB == nil {
		return nil, fmt.Errorf("store: database not loaded")
	}
	if err := s.FlushMUPReadings(); err != nil {
		return nil, err
	}
	rows, err := s.readDB.Query(`SELECT owner_id, mup_id, mmr_mrid, reading_set_mrid,
		start_time, duration, value, uom, flow_direction, multiplier, local_id, description, has_reading_type
		FROM mup_readings
		WHERE owner_id = ? AND mup_id = ?
		ORDER BY start_time ASC, id ASC`, ownerID, mupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMUPReadingRows(rows)
}

// GetMUPReadingsByOwner returns all readings for ownerID grouped by mup_id.
func (s *Store) GetMUPReadingsByOwner(ownerID string) (map[string][]MUPReadingRow, error) {
	if s.readDB == nil {
		return nil, fmt.Errorf("store: database not loaded")
	}
	if err := s.FlushMUPReadings(); err != nil {
		return nil, err
	}
	rows, err := s.readDB.Query(`SELECT owner_id, mup_id, mmr_mrid, reading_set_mrid,
		start_time, duration, value, uom, flow_direction, multiplier, local_id, description, has_reading_type
		FROM mup_readings
		WHERE owner_id = ?
		ORDER BY mup_id ASC, start_time ASC, id ASC`, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	all, err := scanMUPReadingRows(rows)
	if err != nil {
		return nil, err
	}
	byMUP := make(map[string][]MUPReadingRow)
	for _, r := range all {
		byMUP[r.MUPID] = append(byMUP[r.MUPID], r)
	}
	return byMUP, nil
}

// GetAllMUPReadingsByOwner returns all readings across all owners grouped by
// owner_id -> mup_id. Used by Phase 5 settlement.
func (s *Store) GetAllMUPReadingsByOwner() (map[string]map[string][]MUPReadingRow, error) {
	if s.readDB == nil {
		return nil, fmt.Errorf("store: database not loaded")
	}
	if err := s.FlushMUPReadings(); err != nil {
		return nil, err
	}
	rows, err := s.readDB.Query(`SELECT owner_id, mup_id, mmr_mrid, reading_set_mrid,
		start_time, duration, value, uom, flow_direction, multiplier, local_id, description, has_reading_type
		FROM mup_readings
		ORDER BY owner_id ASC, mup_id ASC, start_time ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	all, err := scanMUPReadingRows(rows)
	if err != nil {
		return nil, err
	}
	out := make(map[string]map[string][]MUPReadingRow)
	for _, r := range all {
		if out[r.OwnerID] == nil {
			out[r.OwnerID] = make(map[string][]MUPReadingRow)
		}
		out[r.OwnerID][r.MUPID] = append(out[r.OwnerID][r.MUPID], r)
	}
	return out, nil
}

// CountMUPReadings returns the total number of persisted rows in mup_readings.
func (s *Store) CountMUPReadings() (int64, error) {
	if s.readDB == nil {
		return 0, fmt.Errorf("store: database not loaded")
	}
	if err := s.FlushMUPReadings(); err != nil {
		return 0, err
	}
	var count int64
	if err := s.readDB.QueryRow("SELECT COUNT(*) FROM mup_readings").Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

func scanMUPReadingRows(rows *sql.Rows) ([]MUPReadingRow, error) {
	var out []MUPReadingRow
	for rows.Next() {
		var r MUPReadingRow
		var hasRT int
		if err := rows.Scan(
			&r.OwnerID,
			&r.MUPID,
			&r.MMRMID,
			&r.ReadingSetMRID,
			&r.StartTime,
			&r.Duration,
			&r.Value,
			&r.Uom,
			&r.FlowDirection,
			&r.Multiplier,
			&r.LocalID,
			&r.Description,
			&hasRT,
		); err != nil {
			return nil, err
		}
		r.HasReadingType = hasRT != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// ExtractMUPReadingRows flattens incoming IEEE 2030.5 MirrorMeterReading payloads
// (both single Reading and batched MirrorReadingSet) into append-only SQLite rows.
func ExtractMUPReadingRows(ownerID, mupID string, incoming []*sep.MirrorMeterReading) []MUPReadingRow {
	var out []MUPReadingRow
	for i, mmr := range incoming {
		if mmr == nil {
			continue
		}
		var rawMRID, desc string
		if mmr.MeterReadingBase != nil && mmr.MeterReadingBase.IdentifiedObject != nil {
			if mmr.MeterReadingBase.IdentifiedObject.MRID != nil && mmr.MeterReadingBase.IdentifiedObject.MRID.HexBinary128 != nil {
				rawMRID = *mmr.MeterReadingBase.IdentifiedObject.MRID.HexBinary128
			}
			desc = mmr.MeterReadingBase.IdentifiedObject.Description
		}
		if rawMRID == "" {
			seq := fallbackMMRSeq.Add(1)
			rawMRID = fmt.Sprintf("%s-mr-%d-%d", mupID, seq, i+1)
		}
		mmrMRID := sep.NormalizeMRID(rawMRID)

		var uom uint8
		var flowDir uint8
		var mult int8
		hasRT := false
		if mmr.ReadingType != nil {
			hasRT = true
			if mmr.ReadingType.Uom != nil {
				uom = uint8(*mmr.ReadingType.Uom)
			}
			if mmr.ReadingType.FlowDirection != nil {
				flowDir = uint8(*mmr.ReadingType.FlowDirection)
			}
			if mmr.ReadingType.PowerOfTenMultiplier != nil {
				mult = int8(*mmr.ReadingType.PowerOfTenMultiplier)
			}
		}

		// Single direct Reading under MirrorMeterReading.
		if mmr.Reading != nil && mmr.Reading.ReadingBase != nil {
			var startTime int64
			var duration uint32
			if mmr.Reading.TimePeriod != nil {
				if mmr.Reading.TimePeriod.Start != nil {
					startTime = int64(*mmr.Reading.TimePeriod.Start)
				}
				duration = mmr.Reading.TimePeriod.Duration
			}
			out = append(out, MUPReadingRow{
				OwnerID:        ownerID,
				MUPID:          mupID,
				MMRMID:         mmrMRID,
				ReadingSetMRID: "",
				StartTime:      startTime,
				Duration:       duration,
				Value:          mmr.Reading.Value,
				Uom:            uom,
				FlowDirection:  flowDir,
				Multiplier:     mult,
				LocalID:        mmr.Reading.LocalID,
				Description:    desc,
				HasReadingType: hasRT,
			})
		}

		// Batched MirrorReadingSet(s) under MirrorMeterReading.
		for rsIdx, rs := range mmr.MirrorReadingSet {
			if rs == nil {
				continue
			}
			var rawRSMRID string
			var rsStart int64
			var rsDur uint32
			if rs.ReadingSetBase != nil {
				if rs.ReadingSetBase.IdentifiedObject != nil &&
					rs.ReadingSetBase.IdentifiedObject.MRID != nil &&
					rs.ReadingSetBase.IdentifiedObject.MRID.HexBinary128 != nil {
					rawRSMRID = *rs.ReadingSetBase.IdentifiedObject.MRID.HexBinary128
				}
				if rs.ReadingSetBase.TimePeriod != nil {
					if rs.ReadingSetBase.TimePeriod.Start != nil {
						rsStart = int64(*rs.ReadingSetBase.TimePeriod.Start)
					}
					rsDur = rs.ReadingSetBase.TimePeriod.Duration
				}
			}
			if rawRSMRID == "" {
				seq := fallbackMMRSeq.Add(1)
				rawRSMRID = fmt.Sprintf("%s-rs-%d-%d", mmrMRID, seq, rsIdx+1)
			}
			rsMRID := sep.NormalizeMRID(rawRSMRID)

			for _, r := range rs.Reading {
				if r == nil || r.ReadingBase == nil {
					continue
				}
				startTime := rsStart
				duration := rsDur
				if r.TimePeriod != nil {
					if r.TimePeriod.Start != nil {
						startTime = int64(*r.TimePeriod.Start)
					}
					if r.TimePeriod.Duration > 0 {
						duration = r.TimePeriod.Duration
					}
				}
				out = append(out, MUPReadingRow{
					OwnerID:        ownerID,
					MUPID:          mupID,
					MMRMID:         mmrMRID,
					ReadingSetMRID: rsMRID,
					StartTime:      startTime,
					Duration:       duration,
					Value:          r.Value,
					Uom:            uom,
					FlowDirection:  flowDir,
					Multiplier:     mult,
					LocalID:        r.LocalID,
					Description:    desc,
					HasReadingType: hasRT,
				})
			}
		}
	}
	return out
}

type mmrChannelKey struct {
	mmrMRID        string
	uom            uint8
	flowDirection  uint8
	multiplier     int8
	hasReadingType bool
}

// ReconstructMirrorMeterReadings rebuilds strict IEEE 2030.5-2023 compliant
// MirrorMeterReading elements (preserving single-Reading vs. batched
// MirrorReadingSet structures) from flat append-only SQLite rows.
func ReconstructMirrorMeterReadings(rows []MUPReadingRow) []*sep.MirrorMeterReading {
	if len(rows) == 0 {
		return nil
	}

	type channelGroup struct {
		key  mmrChannelKey
		desc string
		rows []MUPReadingRow
	}

	channelIdx := make(map[mmrChannelKey]int)
	channels := make([]*channelGroup, 0)

	for _, r := range rows {
		k := mmrChannelKey{
			mmrMRID:        r.MMRMID,
			uom:            r.Uom,
			flowDirection:  r.FlowDirection,
			multiplier:     r.Multiplier,
			hasReadingType: r.HasReadingType,
		}
		idx, ok := channelIdx[k]
		if !ok {
			idx = len(channels)
			channelIdx[k] = idx
			channels = append(channels, &channelGroup{key: k, desc: r.Description})
		}
		if channels[idx].desc == "" && r.Description != "" {
			channels[idx].desc = r.Description
		}
		channels[idx].rows = append(channels[idx].rows, r)
	}

	out := make([]*sep.MirrorMeterReading, 0, len(channels))
	for _, ch := range channels {
		mrid := sep.NormalizeMRID(ch.key.mmrMRID)
		mmr := &sep.MirrorMeterReading{
			MeterReadingBase: &sep.MeterReadingBase{
				IdentifiedObject: &sep.IdentifiedObject{
					MRID:        &sep.MRIDType{HexBinary128: &mrid},
					Description: ch.desc,
				},
			},
		}

		if ch.key.hasReadingType || ch.key.uom != 0 || ch.key.flowDirection != 0 || ch.key.multiplier != 0 {
			rt := &sep.ReadingType{}
			if ch.key.flowDirection != 0 {
				fd := sep.FlowDirectionType(ch.key.flowDirection)
				rt.FlowDirection = &fd
			}
			mult := sep.PowerOfTenMultiplierType(ch.key.multiplier)
			rt.PowerOfTenMultiplier = &mult
			if ch.key.uom != 0 {
				u := sep.UomType(ch.key.uom)
				rt.Uom = &u
			}
			mmr.ReadingType = rt
		}

		// Preserve direct <Reading> for single unbatched posts; otherwise group
		// into IEEE 2030.5-2023 <MirrorReadingSet> elements.
		if len(ch.rows) == 1 && ch.rows[0].ReadingSetMRID == "" {
			mmr.Reading = buildSEPReading(ch.rows[0])
		} else {
			rsOrder := make([]string, 0)
			rsBuckets := make(map[string][]MUPReadingRow)
			for _, r := range ch.rows {
				rsID := r.ReadingSetMRID
				if rsID == "" {
					rsID = sep.NormalizeMRID(ch.key.mmrMRID + "-rs")
				}
				if _, exists := rsBuckets[rsID]; !exists {
					rsOrder = append(rsOrder, rsID)
				}
				rsBuckets[rsID] = append(rsBuckets[rsID], r)
			}

			sets := make([]*sep.MirrorReadingSet, 0, len(rsOrder))
			for _, rsID := range rsOrder {
				bucket := rsBuckets[rsID]
				minStart := bucket[0].StartTime
				maxEnd := bucket[0].StartTime + int64(bucket[0].Duration)
				readings := make([]*sep.Reading, 0, len(bucket))
				for _, r := range bucket {
					if r.StartTime < minStart {
						minStart = r.StartTime
					}
					if end := r.StartTime + int64(r.Duration); end > maxEnd {
						maxEnd = end
					}
					readings = append(readings, buildSEPReading(r))
				}
				dur := uint32(0)
				if maxEnd > minStart {
					dur = uint32(maxEnd - minStart)
				} else if len(bucket) > 0 {
					dur = bucket[0].Duration
				}
				normRS := sep.NormalizeMRID(rsID)
				startT := sep.TimeType(minStart)
				sets = append(sets, &sep.MirrorReadingSet{
					ReadingSetBase: &sep.ReadingSetBase{
						IdentifiedObject: &sep.IdentifiedObject{
							MRID: &sep.MRIDType{HexBinary128: &normRS},
						},
						TimePeriod: &sep.DateTimeInterval{
							Duration: dur,
							Start:    &startT,
						},
					},
					Reading: readings,
				})
			}
			mmr.MirrorReadingSet = sets
		}

		out = append(out, mmr)
	}
	return out
}

func buildSEPReading(r MUPReadingRow) *sep.Reading {
	startT := sep.TimeType(r.StartTime)
	return &sep.Reading{
		ReadingBase: &sep.ReadingBase{
			TimePeriod: &sep.DateTimeInterval{
				Duration: r.Duration,
				Start:    &startT,
			},
			Value: r.Value,
		},
		LocalID: r.LocalID,
	}
}
