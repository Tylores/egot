package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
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
// mup_readings table.
type MUPReadingRow struct {
	OwnerID         string
	MUPID           string
	MMRMID          string
	ReadingSetMRID  string
	StartTime       int64
	Duration        uint32
	Value           int64
	Uom             uint8
	FlowDirection   uint8
	Multiplier      int8
	LocalID         string
	Description     string
	HasReadingType  bool
	ReadingTypeJSON string
}

type mupOperation int

const (
	mupAppend mupOperation = iota
	mupFlush
	mupClear
	mupDelete
)

type mupWriteItem struct {
	op             mupOperation
	ownerID, mupID string
	rows           []MUPReadingRow
	done           chan error
	err            error // first row failure across all chunks of this request
}

func (s *Store) startMUPWriter() {
	s.mupLifecycleMu.Lock()
	defer s.mupLifecycleMu.Unlock()
	s.mupStopped = false
	s.mupCh = make(chan mupWriteItem, mupChannelBuffer)
	s.mupWG.Add(1)
	go s.mupWriterLoop()
}

func (s *Store) stopMUPWriter() {
	s.mupLifecycleMu.Lock()
	if s.mupStopped || s.mupCh == nil {
		s.mupLifecycleMu.Unlock()
		s.mupWG.Wait()
		return
	}
	s.mupStopped = true
	s.mupLifecycleMu.Unlock()

	// No new senders can enter. Let accepted sends finish or cancel before
	// closing the channel, then wait for the last transaction.
	s.mupSenders.Wait()
	close(s.mupCh)
	s.mupWG.Wait()
}

func (s *Store) enqueueMUP(ctx context.Context, item mupWriteItem) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	item.done = make(chan error, 1)
	s.mupLifecycleMu.RLock()
	if s.mupStopped || s.mupCh == nil {
		defer s.mupLifecycleMu.RUnlock()
		if item.op == mupFlush && s.mupStopped {
			s.mupWG.Wait()
			return nil
		}
		return fmt.Errorf("store: mup writer is not running")
	}
	s.mupSenders.Add(1)
	s.mupLifecycleMu.RUnlock()
	select {
	case s.mupCh <- item:
		s.mupSenders.Done()
	case <-ctx.Done():
		s.mupSenders.Done()
		return ctx.Err()
	}
	// Once accepted the writer owns the rows. A canceled client can leave
	// without blocking the writer or aborting other requests in its batch.
	select {
	case err := <-item.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Store) mupWriterLoop() {
	defer s.mupWG.Done()
	ticker := time.NewTicker(mupFlushInterval)
	defer ticker.Stop()
	// Each request may span several transactions. Track its last row in this
	// batch and only acknowledge it when its final chunk has committed.
	type chunk struct {
		item *mupWriteItem
		end  int
	}
	var chunks []chunk
	pending := make([]MUPReadingRow, 0, mupBatchMaxRows)
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		batchErr := s.insertMUPBatch(pending)
		var firstErr error
		start := 0
		for _, c := range chunks {
			if batchErr != nil {
				// Rollback released the transaction. Isolate failures by row.
				err := s.retryMUPRows(pending[start:c.end])
				if c.item.err == nil {
					c.item.err = err
				}
				if firstErr == nil {
					firstErr = err
				}
			}
			if len(c.item.rows) == 0 {
				c.item.done <- c.item.err
			}
			start = c.end
		}
		clear(chunks)
		chunks = chunks[:0]
		clear(pending)
		pending = pending[:0]
		return firstErr
	}
	for {
		select {
		case item, ok := <-s.mupCh:
			if !ok {
				flush()
				return
			}
			if item.op != mupAppend {
				err := flush()
				if item.op == mupClear || item.op == mupDelete {
					err = s.deleteReadings(item)
				}
				item.done <- err
				continue
			}
			for len(item.rows) > 0 {
				n := min(len(item.rows), mupBatchMaxRows-len(pending))
				pending = append(pending, item.rows[:n]...)
				item.rows = item.rows[n:]
				chunks = append(chunks, chunk{&item, len(pending)})
				if len(pending) == mupBatchMaxRows {
					flush()
				}
			}
		case <-ticker.C:
			flush()
		}
	}
}

const upsertReading = `INSERT INTO mup_readings
	(owner_id, mup_id, mmr_mrid, reading_set_mrid, start_time, duration, value,
	 uom, flow_direction, multiplier, local_id, description, has_reading_type, reading_type)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(owner_id, mup_id, mmr_mrid, start_time, duration, uom, flow_direction)
	DO UPDATE SET value = excluded.value, reading_set_mrid = excluded.reading_set_mrid,
		multiplier = excluded.multiplier, local_id = excluded.local_id,
		description = excluded.description, has_reading_type = excluded.has_reading_type, reading_type = excluded.reading_type`

func (r MUPReadingRow) args() []any {
	return []any{r.OwnerID, r.MUPID, r.MMRMID, r.ReadingSetMRID, r.StartTime, r.Duration, r.Value,
		r.Uom, r.FlowDirection, r.Multiplier, r.LocalID, r.Description, r.HasReadingType, r.ReadingTypeJSON}
}

func (s *Store) insertMUPBatch(rows []MUPReadingRow) error {
	tx, err := s.writeDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(upsertReading)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, row := range rows {
		if _, err := stmt.Exec(row.args()...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) retryMUPRows(rows []MUPReadingRow) error {
	var firstErr error
	for _, row := range rows {
		_, err := s.writeDB.Exec(upsertReading, row.args()...)
		if err != nil && firstErr == nil {
			firstErr = fmt.Errorf("store: write MUP reading: %w", err)
		}
	}
	return firstErr
}

func (s *Store) deleteReadings(item mupWriteItem) error {
	tx, err := s.writeDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if item.op == mupClear {
		if _, err = tx.Exec("DELETE FROM kv"); err != nil {
			return err
		}
		_, err = tx.Exec("DELETE FROM mup_readings")
	} else {
		_, err = tx.Exec("DELETE FROM mup_readings WHERE owner_id = ? AND mup_id = ?", item.ownerID, item.mupID)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// AppendMUPReadings waits for the shared batch commit or context cancellation.
func (s *Store) AppendMUPReadings(ctx context.Context, rows []MUPReadingRow) error {
	if len(rows) == 0 {
		return nil
	}
	return s.enqueueMUP(ctx, mupWriteItem{rows: slices.Clone(rows)})
}

// FlushMUPReadings waits for queued writes, including the final shutdown drain.
func (s *Store) FlushMUPReadings(ctx context.Context) error {
	return s.enqueueMUP(ctx, mupWriteItem{op: mupFlush})
}

// DeleteMUPReadings removes the owner's readings in queue order.
func (s *Store) DeleteMUPReadings(ownerID, mupID string) error {
	return s.enqueueMUP(context.Background(), mupWriteItem{op: mupDelete, ownerID: ownerID, mupID: mupID})
}

// GetMUPReadings returns all readings for (ownerID, mupID) ordered
// chronologically by start_time and insertion order.
func (s *Store) GetMUPReadings(ownerID, mupID string) ([]MUPReadingRow, error) {
	if s.readDB == nil {
		return nil, fmt.Errorf("store: database not loaded")
	}
	if err := s.FlushMUPReadings(context.Background()); err != nil {
		return nil, err
	}
	rows, err := s.readDB.Query(`SELECT owner_id, mup_id, mmr_mrid, reading_set_mrid,
		start_time, duration, value, uom, flow_direction, multiplier, local_id, description, has_reading_type, reading_type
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
	if err := s.FlushMUPReadings(context.Background()); err != nil {
		return nil, err
	}
	rows, err := s.readDB.Query(`SELECT owner_id, mup_id, mmr_mrid, reading_set_mrid,
		start_time, duration, value, uom, flow_direction, multiplier, local_id, description, has_reading_type, reading_type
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
	if err := s.FlushMUPReadings(context.Background()); err != nil {
		return nil, err
	}
	rows, err := s.readDB.Query(`SELECT owner_id, mup_id, mmr_mrid, reading_set_mrid,
		start_time, duration, value, uom, flow_direction, multiplier, local_id, description, has_reading_type, reading_type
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
	if err := s.FlushMUPReadings(context.Background()); err != nil {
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
			&hasRT, &r.ReadingTypeJSON,
		); err != nil {
			return nil, err
		}
		r.HasReadingType = hasRT != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// ExtractMUPReadingRows flattens incoming IEEE 2030.5 MirrorMeterReading payloads
// (both single Reading and batched MirrorReadingSet) into SQLite rows.
func ExtractMUPReadingRows(ownerID, mupID string, incoming []*sep.MirrorMeterReading) []MUPReadingRow {
	var out []MUPReadingRow
	for _, mmr := range incoming {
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
		var uom uint8
		var flowDir uint8
		var mult int8
		hasRT := false
		var metadata string
		var interval uint32
		if mmr.ReadingType != nil {
			if mmr.ReadingType.IntervalLength != nil {
				interval = *mmr.ReadingType.IntervalLength
			}
			data, _ := json.Marshal(mmr.ReadingType)
			metadata = string(data)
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

		if rawMRID == "" {
			rawMRID = fmt.Sprintf("%s-mr-%d-%d-%d", mupID, uom, flowDir, mult)
		}
		mmrMRID := sep.NormalizeMRID(rawMRID)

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
			if duration == 0 {
				duration = interval
			}
			out = append(out, MUPReadingRow{
				OwnerID:         ownerID,
				MUPID:           mupID,
				MMRMID:          mmrMRID,
				ReadingSetMRID:  "",
				StartTime:       startTime,
				Duration:        duration,
				Value:           mmr.Reading.Value,
				Uom:             uom,
				FlowDirection:   flowDir,
				Multiplier:      mult,
				LocalID:         string(mmr.Reading.LocalID),
				Description:     desc,
				HasReadingType:  hasRT,
				ReadingTypeJSON: metadata,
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
				rawRSMRID = fmt.Sprintf("%s-rs-%d-%d-%d", mmrMRID, rsStart, rsDur, rsIdx+1)
			}
			rsMRID := sep.NormalizeMRID(rawRSMRID)

			// The set duration covers all samples. Infer each omitted period
			// from the channel cadence or an evenly divided set interval.
			step := interval
			if step == 0 && len(rs.Reading) > 0 {
				step = rsDur / uint32(len(rs.Reading))
			}
			cursor := rsStart
			for _, r := range rs.Reading {
				if r == nil || r.ReadingBase == nil {
					continue
				}
				startTime := cursor
				duration := step
				if r.TimePeriod != nil {
					if r.TimePeriod.Start != nil {
						startTime = int64(*r.TimePeriod.Start)
					}
					if r.TimePeriod.Duration > 0 {
						duration = r.TimePeriod.Duration
					}
				}
				cursor = startTime + int64(duration)
				out = append(out, MUPReadingRow{
					OwnerID:         ownerID,
					MUPID:           mupID,
					MMRMID:          mmrMRID,
					ReadingSetMRID:  rsMRID,
					StartTime:       startTime,
					Duration:        duration,
					Value:           r.Value,
					Uom:             uom,
					FlowDirection:   flowDir,
					Multiplier:      mult,
					LocalID:         string(r.LocalID),
					Description:     desc,
					HasReadingType:  hasRT,
					ReadingTypeJSON: metadata,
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
	metadata       string
}

// ReconstructMirrorMeterReadings rebuilds strict IEEE 2030.5-2023 compliant
// MirrorMeterReading elements (preserving single-Reading vs. batched
// MirrorReadingSet structures) from flat SQLite rows.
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
			metadata:       r.ReadingTypeJSON,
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
			if ch.key.metadata != "" {
				if err := json.Unmarshal([]byte(ch.key.metadata), rt); err != nil {
					slog.Error("decode reading type", "error", err)
				}
			} else {
				// Legacy rows have no presence bits for individual numeric fields.
				fd := sep.FlowDirectionType(ch.key.flowDirection)
				mult := sep.PowerOfTenMultiplierType(ch.key.multiplier)
				u := sep.UomType(ch.key.uom)
				rt.FlowDirection, rt.PowerOfTenMultiplier, rt.Uom = &fd, &mult, &u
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
		LocalID: sep.HexBinary16(r.LocalID),
	}
}
