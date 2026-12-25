package playerself

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"dont/internal/configuration"
	"dont/internal/roomops"
	"github.com/google/uuid"
	"github.com/jinzhu/gorm"
)

const (
	pending     = "pending"
	processing  = "processing"
	approved    = "approved"
	rejected    = "rejected"
	uncertain   = "uncertain"
	maxOpen     = 100
	maxResolved = 100
)

var unresolved = []string{pending, processing, uncertain}

// Apply records a request only. A manually supplied KU ID enables applications
// before joining a whitelist-only server. It never confers proof of ownership.
func (s *Service) Apply(room, actor, playerID, reason string) (Application, error) {
	playerID, reason = strings.TrimSpace(playerID), strings.TrimSpace(reason)
	if !actorPattern.MatchString(actor) || playerID != "" && !playerPattern.MatchString(playerID) ||
		!utf8.ValidString(reason) || utf8.RuneCountInString(reason) > 160 || strings.IndexFunc(reason, unicode.IsControl) >= 0 {
		return Application{}, ErrInvalid
	}
	var row applicationRow
	err := s.db.Transaction(func(tx *gorm.DB) error {
		settings, err := s.settings(tx, room)
		if err != nil {
			return err
		}
		if !settings.Enabled {
			return ErrDisabled
		}
		b, err := s.binding(tx, room, actor)
		if err != nil {
			return err
		}
		if b.ID != "" {
			if playerID != "" && playerID != b.PlayerID {
				return ErrConflict
			}
			playerID = b.PlayerID
		}
		if playerID == "" {
			return ErrUnbound
		}
		var count int
		if err := tx.Table(s.links).Where("room_id = ? AND player_id = ? AND actor <> ?", room, playerID, actor).Count(&count).Error; err != nil {
			return err
		}
		if count != 0 {
			return ErrConflict
		}
		now := s.now().UTC()
		var previous applicationRow
		err = tx.Table(s.requests).Where("room_id = ? AND actor = ?", room, actor).Order("created_at DESC").First(&previous).Error
		if err != nil && !gorm.IsRecordNotFoundError(err) {
			return err
		}
		if previous.ID != "" {
			if slices.Contains(unresolved, previous.Status) {
				if previous.PlayerID == playerID && previous.Reason == reason {
					row = previous
					return nil
				}
				return ErrConflict
			}
			if now.Sub(previous.CreatedAt) < time.Minute {
				return ErrRateLimited
			}
		}
		if err := tx.Table(s.requests).Where("room_id = ? AND status IN (?)", room, unresolved).Count(&count).Error; err != nil {
			return err
		}
		if count >= maxOpen {
			return ErrBusy
		}
		row = applicationRow{ID: uuid.NewString(), RoomID: room, Actor: actor, PlayerID: playerID, BindingID: b.ID, Reason: reason, Status: pending, CreatedAt: now, UpdatedAt: now}
		return tx.Table(s.requests).Create(&row).Error
	})
	if err != nil {
		return Application{}, err
	}
	return row.public(), nil
}

// Review reserves the specific application before contacting any Runtime. No
// SQL transaction remains open while reading, publishing or awaiting an Agent.
func (s *Service) Review(ctx context.Context, room, id string, approve bool) (Application, error) {
	if uuid.Validate(id) != nil {
		return Application{}, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ctx, release, err := roomops.TryAcquire(ctx, room)
	if err != nil {
		return Application{}, ErrBusy
	}
	defer release()
	var row applicationRow
	err = s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Table(s.requests).Where("room_id = ? AND id = ?", room, id).First(&row).Error; err != nil {
			if gorm.IsRecordNotFoundError(err) {
				return ErrNotFound
			}
			return err
		}
		if row.Status == processing {
			// We now hold the same room lease, so no earlier review can still
			// be active. Its final DB commit may have failed after publication.
			// Keep the persisted reservation and only reconcile the disk state.
			row.Status = uncertain
			return nil
		}
		if row.Status != pending && row.Status != uncertain {
			return ErrConflict
		}
		if approve && row.Status == pending {
			p, err := s.settings(tx, room)
			if err != nil {
				return err
			}
			if !p.Enabled {
				return ErrDisabled
			}
			b, err := s.binding(tx, room, row.Actor)
			if err != nil {
				return err
			}
			if row.BindingID != "" && row.BindingID != b.ID || b.ID != "" && b.PlayerID != row.PlayerID {
				return ErrConflict
			}
			var count int
			if err := tx.Table(s.links).Where("room_id = ? AND player_id = ? AND actor <> ?", room, row.PlayerID, row.Actor).Count(&count).Error; err != nil {
				return err
			}
			if count > 0 {
				return ErrConflict
			}
		}
		if !approve && row.Status == pending {
			row.Status, row.UpdatedAt = rejected, s.now().UTC()
			if err := s.change(tx, row, pending, rejected); err != nil {
				return err
			}
			return s.trim(tx, room)
		}
		return s.change(tx, row, row.Status, processing)
	})
	if err != nil {
		return Application{}, err
	}
	if row.Status == rejected {
		return row.public(), nil
	}

	state, resultErr := s.resolve(ctx, row, approve)
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := s.change(tx, row, processing, state); err != nil {
			return err
		}
		return s.trim(tx, room)
	}); err != nil {
		return Application{}, ErrUncertain
	}
	row.Status, row.UpdatedAt = state, s.now().UTC()
	return row.public(), resultErr
}

func (s *Service) change(tx *gorm.DB, row applicationRow, from, to string) error {
	return changed(tx.Table(s.requests).Where("room_id = ? AND id = ? AND status = ?", row.RoomID, row.ID, from).
		UpdateColumns(map[string]any{"status": to, "updated_at": s.now().UTC()}))
}

func (s *Service) resolve(ctx context.Context, row applicationRow, approve bool) (string, error) {
	if s.access == nil {
		return row.Status, ErrUnavailable
	}
	lists, err := s.access.ConsistentAccessListsContext(ctx, row.RoomID)
	if err != nil || lists.Revision == "" || ctx.Err() != nil {
		if row.Status == uncertain {
			return uncertain, ErrUncertain
		}
		return row.Status, ErrUnavailable
	}
	present := slices.Contains(lists.Whitelist, row.PlayerID)
	if approve && slices.Contains(lists.Blocked, row.PlayerID) {
		return row.Status, ErrBlocked
	}
	if row.Status == uncertain {
		// Reconcile previous attempts by reading the actual files. A second
		// click cannot silently repeat a possibly successful publication.
		switch {
		case approve && present:
			return approved, nil
		case !approve && !present:
			return rejected, nil
		default:
			return uncertain, ErrUncertain
		}
	}
	if present {
		return approved, nil
	}
	if len(lists.Whitelist) >= 10000 {
		return pending, ErrConflict
	}
	if !playerPattern.MatchString(row.PlayerID) {
		return pending, ErrInvalid
	}
	// The operation is append-only. Never send a removal confirmation.
	request := configuration.AccessUpdateRequest{ExpectedRevision: lists.Revision,
		Admins: lists.Admins, Blocked: lists.Blocked, Whitelist: append(slices.Clone(lists.Whitelist), row.PlayerID)}
	applied, err := s.access.ApplyAccess(ctx, row.ID, row.RoomID, request)
	if err != nil {
		// Only direct, pre-write validation errors are safe to retry. Errors
		// wrapped during publication or verification may include the same
		// causes after some targets have already persisted the new list.
		switch err.(type) {
		case *configuration.RevisionConflictError, *configuration.FieldError:
			return pending, ErrConflict
		case *configuration.AccessReadError:
			return pending, ErrUnavailable
		}
		if err == configuration.ErrInvalidConfiguration || err == configuration.ErrConfirmationNeeded || err == configuration.ErrNoChanges {
			return pending, ErrConflict
		}
		return uncertain, ErrUncertain
	}
	if applied.Revision == "" || applied.Sync.Status != "synced" || applied.Sync.Stale || applied.Sync.ObservedRevision != applied.Revision {
		return uncertain, ErrUncertain
	}
	observed, err := s.access.ConsistentAccessListsContext(ctx, row.RoomID)
	if err != nil || ctx.Err() != nil || observed.Revision != applied.Revision ||
		!slices.Contains(observed.Whitelist, row.PlayerID) || slices.Contains(observed.Blocked, row.PlayerID) {
		return uncertain, ErrUncertain
	}
	return approved, nil
}

// Keep the recent resolved decisions while preserving every unresolved request.
func (s *Service) trim(tx *gorm.DB, room string) error {
	var previous []applicationRow
	if err := tx.Table(s.requests).Select("id").Where("room_id = ? AND status IN (?)", room, []string{approved, rejected}).
		Order("updated_at DESC, id DESC").Offset(maxResolved).Limit(maxOpen).Find(&previous).Error; err != nil {
		return err
	}
	if len(previous) == 0 {
		return nil
	}
	ids := make([]string, 0, len(previous))
	for _, row := range previous {
		ids = append(ids, row.ID)
	}
	return tx.Table(s.requests).Where("room_id = ? AND id IN (?)", room, ids).Delete(&applicationRow{}).Error
}
