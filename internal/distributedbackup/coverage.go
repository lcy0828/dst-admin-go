package distributedbackup

import (
	"context"
	"time"

	"github.com/jinzhu/gorm"
)

type RoomCoverage struct {
	SetID                             string
	VerifiedAt, RestoredAt, StartedAt *time.Time
}

// Coverage returns persisted evidence without reopening archives or polling a
// Runtime on every dashboard refresh. A deleted set no longer counts locally.
func (s *Store) Coverage(roomID string) (RoomCoverage, error) {
	var result RoomCoverage
	var set setRecord
	err := s.db.Table(s.setTable).Select("id,verified_at").
		Where("room_id = ? AND status = ? AND restorable = ? AND verified_at IS NOT NULL", roomID, StatusVerified, true).
		Order("verified_at DESC,created_at DESC,id DESC").First(&set).Error
	if err != nil && !gorm.IsRecordNotFoundError(err) {
		return result, err
	}
	result.SetID, result.VerifiedAt = set.ID, set.VerifiedAt
	var op operationRecord
	err = s.db.Table(s.operationTable).Select("updated_at,started_at").
		Where("room_id = ? AND kind = ? AND status = ? AND phase = ?", roomID, "restore", OperationSucceeded, "completed").
		Order("updated_at DESC").First(&op).Error
	if gorm.IsRecordNotFoundError(err) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	result.RestoredAt, result.StartedAt = &op.UpdatedAt, op.StartedAt
	return result, nil
}

// RoomArchive is intentionally independent of the live room catalog, which
// may be empty immediately after restoring a machine to a fresh host.
type RoomArchive struct {
	ID         string    `json:"id"`
	RoomID     string    `json:"roomId"`
	RoomName   string    `json:"roomName"`
	Name       string    `json:"name"`
	VerifiedAt time.Time `json:"verifiedAt"`
}

func (s *Store) RecoverableRooms() ([]RoomArchive, error) {
	// Select just the latest restorable save per room in one metadata query.
	// Export re-verifies the contents before staging a new-room import.
	var items = []RoomArchive{}
	query := s.db.Table(s.setTable).Select("id, room_id, room_name, name, verified_at, ROW_NUMBER() OVER (PARTITION BY room_id ORDER BY created_at DESC,id DESC) AS pos").Where("status = ? AND restorable = ? AND verified_at IS NOT NULL", StatusVerified, true)
	err := s.db.Raw("SELECT id,room_id,room_name,name,verified_at FROM ? AS recent WHERE pos=1 ORDER BY verified_at DESC,room_id", query.SubQuery()).Scan(&items).Error
	return items, err
}

func (s *Store) cacheClassification(v Set) error {
	return s.db.Table(s.setTable).Where("id = ? AND status = ? AND restorable = ? AND content_kind IN (?,?)", v.ID, StatusVerified, false, "unknown", "").Updates(map[string]any{"content_kind": v.ContentKind, "restorable": v.Restorable}).Error
}

// InspectLegacy upgrades only a verified legacy index entry. Do not write
// to the database from ordinary list, download or dashboard requests.
func (c *Coordinator) InspectLegacy(ctx context.Context, id string) (Set, error) {
	v, err := c.store.GetSet(id)
	if err != nil {
		return Set{}, err
	}
	if v.Status == StatusVerified && !v.Restorable && (v.ContentKind == "unknown" || v.ContentKind == "") {
		v = c.classifySetContext(ctx, v)
		if err := ctx.Err(); err != nil {
			return Set{}, err
		}
		if v.ArtifactState == "available" {
			// Keep the original manifest intact. A damaged or unavailable file
			// stays unclassified and can be checked again on a fresh scan.
			if err := c.store.cacheClassification(v); err != nil {
				return Set{}, err
			}
		}
	}
	return v, ctx.Err()
}

// LegacyBatch walks by a stable creation time and ID. Offsets would skip
// records when earlier entries get classified, and a damaged first batch
// would otherwise prevent a user from ever reaching the next one.
func (s *Store) LegacyBatch(beforeID string) ([]string, string, error) {
	const limit = 8
	// Ignore old saves once we have a more recent usable set for that room.
	rows := s.db.Table(s.setTable).
		Select("id,created_at,MAX(restorable) OVER (PARTITION BY room_id ORDER BY created_at DESC,id DESC) AS found").
		Where("status = ? AND verified_at IS NOT NULL AND (restorable = ? OR content_kind IN (?,?))", StatusVerified, true, "unknown", "")
	query := "SELECT id FROM ? AS pending WHERE found=0"
	args := []any{rows.SubQuery()}
	if beforeID != "" {
		var anchor setRecord
		err := s.db.Table(s.setTable).Select("id,created_at").Where("id = ?", beforeID).First(&anchor).Error
		if gorm.IsRecordNotFoundError(err) {
			return nil, "", ErrNotFound
		}
		if err != nil {
			return nil, "", err
		}
		query += " AND (created_at,id) < (?,?)"
		args = append(args, anchor.CreatedAt, anchor.ID)
	}
	args = append(args, limit+1)
	var candidates []struct{ ID string }
	if err := s.db.Raw(query+" ORDER BY created_at DESC,id DESC LIMIT ?", args...).Scan(&candidates).Error; err != nil {
		return nil, "", err
	}
	var ids []string
	for i, v := range candidates {
		if i == limit {
			return ids, ids[limit-1], nil
		}
		ids = append(ids, v.ID)
	}
	return ids, "", nil
}
