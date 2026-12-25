package playeractivity

import (
	"encoding/base64"
	"encoding/json"
	"math"
	"strings"
	"time"

	"github.com/jinzhu/gorm"
)

type pageCursor struct {
	At     time.Time `json:"at"`
	ID     string    `json:"id"`
	Filter string    `json:"filter"`
}

func (s *Service) validateQuery(room string, q Query) error {
	if err := s.room(room); err != nil {
		return err
	}
	if q.Limit < 0 || q.Limit > 500 || !safeKind(q.Kind) || q.UserID != "" && !actorPattern.MatchString(q.UserID) || len(q.Before) > 1024 || q.Projection != "" && q.Projection != "compact" {
		return ErrInvalid
	}
	if !q.From.IsZero() && !q.To.IsZero() && !q.From.Before(q.To) {
		return ErrInvalid
	}
	if q.WorldID != "" {
		worlds, err := s.rooms.Worlds(room)
		if err != nil {
			return err
		}
		found := false
		for _, w := range worlds {
			if w.ID == q.WorldID {
				found = true
			}
		}
		if !found {
			return ErrNotFound
		}
	}
	return nil
}
func (s *Store) filtered(room string, q Query, c Settings, personal bool) *gorm.DB {
	cutoff := s.now().UTC().Add(-time.Duration(c.RetentionDays) * 24 * time.Hour)
	if q.From.After(cutoff) {
		cutoff = q.From
	}
	db := s.db.Table(s.events).Where("room_id = ? AND occurred_at >= ?", room, cutoff)
	if !q.To.IsZero() {
		db = db.Where("occurred_at <= ?", q.To)
	}
	if personal {
		// Apply before LIMIT, so busy position streams and collection markers
		// never displace meaningful recent activity or affect pagination.
		db = db.Where("user_id = ? AND kind IN (?)", q.UserID, personalKinds)
	} else if q.UserID != "" {
		db = db.Where("(user_id = ? OR kind IN (?))", q.UserID, []string{"collection.gap", "collection.instance"})
	}
	if q.WorldID != "" {
		db = db.Where("world_id = ?", q.WorldID)
	}
	if q.Kind != "" {
		if strings.HasSuffix(q.Kind, ".") {
			db = db.Where("kind LIKE ?", q.Kind+"%")
		} else {
			db = db.Where("kind = ?", q.Kind)
		}
	}
	return db
}
func (s *Service) Events(room string, q Query) (Page, error) {
	return s.eventPage(room, q, false)
}

// PersonalEvents returns the verified player's action summary. The caller
// resolves UserID from the room binding. Coverage remains a per-world signal.
func (s *Service) PersonalEvents(room string, q Query) (Page, error) {
	if q.UserID == "" || q.Projection != "" || q.Kind == "position" || strings.HasPrefix(q.Kind, "collection.") {
		return Page{}, ErrInvalid
	}
	return s.eventPage(room, q, true)
}

var personalKinds = []string{
	"player.joined", "player.left", "player.death", "player.respawned",
	"action.pickup", "action.drop", "action.harvest", "action.eat", "action.build_item", "action.build_structure", "action.work",
	"combat.attack", "combat.received", "combat.kill",
}

func (s *Service) eventPage(room string, q Query, personal bool) (Page, error) {
	result := Page{Items: []Event{}, Limit: q.Limit}
	if result.Limit == 0 {
		result.Limit = 100
	}
	if err := s.validateQuery(room, q); err != nil {
		return result, err
	}
	c, err := s.store.Settings(room)
	if err != nil {
		return result, err
	}
	fingerprint := identity(room, q.UserID, q.WorldID, q.Kind, q.From.UTC().Format(time.RFC3339Nano), q.To.UTC().Format(time.RFC3339Nano))
	if q.Projection != "" {
		fingerprint = identity(fingerprint, q.Projection)
	}
	if personal {
		fingerprint = identity(fingerprint, "personal")
	}
	db := s.store.filtered(room, q, c, personal)
	if q.Projection == "compact" {
		// NULL denotes old rows. Preserve their points without manufacturing
		// continuity metadata or scanning/migrating all history on upgrade.
		db = db.Where("(has_position = ? OR (has_position IS NULL AND value LIKE ?))", true, `%"position":{%`)
	}
	if q.Before != "" {
		raw, err := base64.RawURLEncoding.DecodeString(q.Before)
		if err != nil {
			return result, ErrInvalid
		}
		var cursor pageCursor
		if json.Unmarshal(raw, &cursor) != nil || cursor.At.IsZero() || len(cursor.ID) != 64 || cursor.Filter != fingerprint {
			return result, ErrInvalid
		}
		db = db.Where("(occurred_at < ? OR (occurred_at = ? AND id < ?))", cursor.At, cursor.At, cursor.ID)
	}
	var rows []eventRecord
	if err := db.Order("occurred_at DESC, id DESC").Limit(result.Limit + 1).Find(&rows).Error; err != nil {
		return result, err
	}
	result.HasMore = len(rows) > result.Limit
	if result.HasMore {
		rows = rows[:result.Limit]
	}
	for _, row := range rows {
		var event Event
		if err := json.Unmarshal([]byte(row.Value), &event); err != nil {
			return result, err
		}
		if personal {
			if event.RoomID != room || event.UserID != q.UserID || event.WorldID != row.WorldID || event.Kind != row.Kind || event.ID != row.ID {
				return Page{}, ErrInvalid
			}
			event = personalSummary(event)
		}
		result.Items = append(result.Items, event)
	}
	if result.HasMore && len(rows) > 0 {
		last := rows[len(rows)-1]
		raw, _ := json.Marshal(pageCursor{last.OccurredAt, last.ID, fingerprint})
		result.NextCursor = base64.RawURLEncoding.EncodeToString(raw)
	}
	result.Coverage, err = s.coverage(room, q)
	return result, err
}

// Don't expose coordinates, session identifiers or arbitrary target metadata
// to the self-service channel. A merged action count is not a stack quantity.
func personalSummary(e Event) Event {
	fields := EventFields{}
	if prefab, ok := e.Fields["targetPrefab"].(string); ok && tokenPattern.MatchString(prefab) && !actorPattern.MatchString(prefab) {
		fields["targetPrefab"] = prefab
	}
	var key string
	switch {
	case strings.HasPrefix(e.Kind, "action."):
		key = "count"
	case e.Kind == "combat.attack" || e.Kind == "combat.received":
		key = "hits"
	}
	if n, ok := e.Fields[key].(float64); key != "" && ok && n > 0 && n <= 1e15 && math.Trunc(n) == n {
		fields[key] = n
	}
	return Event{ID: e.ID, RoomID: e.RoomID, UserID: e.UserID, WorldID: e.WorldID, Kind: e.Kind, OccurredAt: e.OccurredAt, Fields: fields}
}

// Trajectory returns sampled positions and collection boundaries. Missing samples
// are not interpolated; consumers must break lines across world/instance/gaps.
func (s *Service) Trajectory(room string, q Query) (Page, error) {
	if q.UserID == "" || q.Kind != "" {
		return Page{}, ErrInvalid
	}
	if err := s.validateQuery(room, q); err != nil {
		return Page{}, err
	}
	// Include action positions as well as periodic samples and explicit gaps.
	return s.Events(room, q)
}
func (s *Service) Combat(room string, q Query) (CombatResult, error) {
	result := CombatResult{Items: []CombatSummary{}}
	if q.Before != "" || q.Kind != "" {
		return result, ErrInvalid
	}
	if err := s.validateQuery(room, q); err != nil {
		return result, err
	}
	c, err := s.store.Settings(room)
	if err != nil {
		return result, err
	}
	q.Kind = "combat."
	var rows []eventRecord
	if err := s.store.filtered(room, q, c, false).Order("occurred_at DESC, id DESC").Limit(2001).Find(&rows).Error; err != nil {
		return result, err
	}
	result.Truncated = len(rows) > 2000
	if result.Truncated {
		rows = rows[:2000]
	}
	result.ScannedEvents = len(rows)
	indices := map[string]int{}
	for _, row := range rows {
		var event Event
		if err := json.Unmarshal([]byte(row.Value), &event); err != nil {
			return result, err
		}
		direction := "outgoing"
		if event.Kind == "combat.received" {
			direction = "incoming"
		}
		target, _ := event.Fields["targetGuid"].(string)
		prefab, _ := event.Fields["targetPrefab"].(string)
		key := identity(event.WorldID, event.ProducerInstanceID, event.UserID, target, prefab, direction)
		i, found := indices[key]
		if !found {
			i = len(result.Items)
			indices[key] = i
			epic, _ := event.Fields["epic"].(bool)
			result.Items = append(result.Items, CombatSummary{UserID: event.UserID, Direction: direction, WorldID: event.WorldID, ProducerInstanceID: event.ProducerInstanceID, TargetGUID: target, TargetPrefab: prefab, Epic: epic, FirstAt: event.OccurredAt, LastAt: event.OccurredAt})
		}
		item := &result.Items[i]
		if event.OccurredAt.Before(item.FirstAt) {
			item.FirstAt = event.OccurredAt
		}
		if event.OccurredAt.After(item.LastAt) {
			item.LastAt = event.OccurredAt
		}
		number := func(k string) float64 {
			n, _ := event.Fields[k].(float64)
			if math.IsNaN(n) || math.IsInf(n, 0) || n < 0 {
				return 0
			}
			return n
		}
		if event.Kind == "combat.kill" {
			item.Kills++
		} else {
			item.Hits += int64(number("hits"))
			item.UnknownDamageHits += int64(number("unknownDamageHits"))
			if number("knownDamageHits") > 0 {
				if item.Damage == nil {
					v := float64(0)
					item.Damage = &v
				}
				*item.Damage += number("damage")
			}
		}
	}
	result.Coverage, err = s.coverage(room, q)
	return result, err
}

// CompactTrajectory is an explicit projection; the legacy trajectory response
// remains unchanged unless requested. Non-coordinate events never consume its page.
func (s *Service) CompactTrajectory(room string, q Query) (TrajectoryPage, error) {
	result := TrajectoryPage{Items: []TrajectoryPoint{}}
	q.Projection = "compact"
	page, err := s.Trajectory(room, q)
	if err != nil {
		return result, err
	}
	result.NextCursor = page.NextCursor
	result.HasMore = page.HasMore
	result.Limit = page.Limit
	result.Coverage = page.Coverage
	for _, e := range page.Items {
		if e.Position == nil {
			continue
		}
		source := "action"
		if e.Kind == "position" {
			source = "sample"
		}
		result.Items = append(result.Items, TrajectoryPoint{ID: e.ID, UserID: e.UserID, WorldID: e.WorldID, ProducerInstanceID: e.ProducerInstanceID, SessionID: e.SessionID, OccurredAt: e.OccurredAt, Position: e.Position, Source: source, ContinuousRangeID: e.ContinuousRangeID})
	}
	return result, nil
}
