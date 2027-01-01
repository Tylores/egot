package store

import (
	"context"
	"fmt"
)

// SettlementOwners enumerates IDs without fetching any resource blobs.
// Include metering rows that predate separate MUP headers.
func (s *Store) SettlementOwners(ctx context.Context) ([]string, error) {
	if s.readDB == nil {
		return nil, fmt.Errorf("store: database not loaded")
	}
	rows, err := s.readDB.QueryContext(ctx, `
 SELECT DISTINCT owner_id FROM mup_readings WHERE uom IN (0,38,72)
 UNION SELECT owner_id FROM kv WHERE key >= 'derc:' AND key < 'derc;'
 UNION SELECT owner_id FROM kv WHERE key >= 'edc:' AND key < 'edc;'
 UNION SELECT owner_id FROM kv WHERE key >= 'mup:' AND key < 'mup;'
 ORDER BY owner_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var owners []string
	for rows.Next() {
		var owner string
		if err := rows.Scan(&owner); err != nil {
			return nil, err
		}
		if owner != "" && owner != "global" {
			owners = append(owners, owner)
		}
	}
	return owners, rows.Err()
}

// EnergySample combines channels of the same kind and period in the
// injection-positive convention. Value is in Wh for energy and W for power.
type EnergySample struct {
	Start    int64
	Duration uint32
	Wh       bool
	Value    float64
}

// OwnerEnergy uses the partial covering index to skip unrelated channels
// and large reading metadata. Keep zero durations for spacing inference.
func (s *Store) OwnerEnergy(ctx context.Context, owner string, start, end int64) (map[string][]EnergySample, error) {
	rows, err := s.readDB.QueryContext(ctx, `
 SELECT mup_id,start_time,duration,uom=72,
 total((CASE flow_direction WHEN 1 THEN -abs(CAST(value AS REAL))
 WHEN 19 THEN abs(CAST(value AS REAL)) WHEN 4 THEN -CAST(value AS REAL)
 ELSE value END) * pow(10,multiplier))
 FROM mup_readings
 WHERE owner_id=? AND uom IN (0,38,72) AND start_time < ?
 AND (duration=0 OR start_time+duration>?)
 GROUP BY mup_id,start_time,duration,uom
 ORDER BY mup_id,start_time,duration,uom`, owner, end, start)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string][]EnergySample)
	for rows.Next() {
		var id string
		var sample EnergySample
		if err := rows.Scan(&id, &sample.Start, &sample.Duration, &sample.Wh, &sample.Value); err != nil {
			return nil, err
		}
		result[id] = append(result[id], sample)
	}
	return result, rows.Err()
}
