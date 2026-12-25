package playerself

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strings"
	"time"
	"unicode"

	"dont/internal/chatlogs"
	"github.com/google/uuid"
	"github.com/jinzhu/gorm"
)

const (
	maxBindings  = 512
	maxAttempts  = 256
	attemptTTL   = 5 * time.Minute
	newCodeDelay = 10 * time.Second
	verifyDelay  = 2 * time.Second
)

type identity struct{ room, actor string }

type attempt struct {
	Challenge
	epoch               string
	issuedAt, checkedAt time.Time
}

func (a *attempt) active(epoch string, now time.Time) bool {
	return a.epoch == epoch && a.Code != "" && now.Before(a.ExpiresAt)
}

// A fresh random code is never written to the self-service database. Only
// the private response contains it. Issue time and expiry use the controller
// clock, independent of each shard's simulated or paused log clock.
func (s *Service) Challenge(room, actor string) (Challenge, error) {
	if !actorPattern.MatchString(actor) {
		return Challenge{}, ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	settings, err := s.settings(s.db, room)
	if err != nil {
		return Challenge{}, err
	}
	if !settings.Enabled {
		return Challenge{}, ErrDisabled
	}
	b, err := s.binding(s.db, room, actor)
	if err != nil {
		return Challenge{}, err
	}
	if b.ID != "" {
		return Challenge{}, ErrConflict
	}
	now := s.now().UTC()
	for k, a := range s.codes {
		if !now.Before(a.ExpiresAt) {
			delete(s.codes, k)
		}
	}
	key := identity{room, actor}
	previous := s.codes[key]
	if previous != nil && previous.epoch == settings.Epoch && now.Sub(previous.issuedAt) < newCodeDelay {
		return Challenge{}, ErrRateLimited
	}
	if previous == nil && len(s.codes) >= maxAttempts {
		return Challenge{}, ErrBusy
	}
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return Challenge{}, ErrUnavailable
	}
	value := Challenge{Code: "DSTB-" + strings.ToUpper(hex.EncodeToString(raw[:])), ExpiresAt: now.Add(attemptTTL)}
	s.codes[key] = &attempt{Challenge: value, epoch: settings.Epoch, issuedAt: now}
	return value, nil
}

func (s *Service) Cancel(room, actor string) error {
	if !actorPattern.MatchString(actor) {
		return ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if a := s.codes[identity{room, actor}]; a != nil {
		a.Code = "" // Keep the short issue cooldown even if delivery failed.
		a.ExpiresAt = a.issuedAt.Add(newCodeDelay)
	}
	return nil
}

func (s *Service) Verify(ctx context.Context, room, actor string) (Binding, error) {
	if !actorPattern.MatchString(actor) {
		return Binding{}, ErrInvalid
	}
	p, err := s.settings(s.db, room)
	if err != nil {
		return Binding{}, err
	}
	if !p.Enabled {
		return Binding{}, ErrDisabled
	}
	b, err := s.binding(s.db, room, actor)
	if err != nil {
		return Binding{}, err
	}
	if b.ID != "" {
		return b.public(), nil
	}
	if s.rooms == nil || s.chat == nil {
		return Binding{}, ErrUnavailable
	}

	select {
	case s.permits <- struct{}{}:
		defer func() { <-s.permits }()
	default:
		return Binding{}, ErrBusy
	}

	key := identity{room, actor}
	s.mu.Lock()
	current := s.codes[key]
	now := s.now().UTC()
	if current == nil || !current.active(p.Epoch, now) {
		s.mu.Unlock()
		return Binding{}, ErrNotFound
	}
	if !current.checkedAt.IsZero() && now.Sub(current.checkedAt) < verifyDelay {
		s.mu.Unlock()
		return Binding{}, ErrRateLimited
	}
	current.checkedAt = now
	code := current.Code
	s.mu.Unlock()

	target, err := s.rooms.Room(room)
	if err != nil || target.ID != room || !target.Managed || target.WorldCount > 16 {
		return Binding{}, ErrUnavailable
	}
	read, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	list, err := s.chat.List(read, room, chatlogs.Filter{Kind: chatlogs.KindSay, Query: code, Limit: 50})
	if err != nil || read.Err() != nil || !sufficientChatEvidence(list) {
		return Binding{}, ErrUnavailable
	}
	// A truncated page could hide a second player quoting this same code.
	// Truncated log tails, unlike filtered result pages, are expected.
	var match chatlogs.Entry
	ambiguous := list.Total > len(list.Items)
	for _, e := range list.Items {
		if e.Kind != chatlogs.KindSay || e.Content != code || !playerPattern.MatchString(e.PlayerID) {
			continue
		}
		if match.PlayerID != "" && match.PlayerID != e.PlayerID {
			ambiguous = true
			break
		}
		match = e
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.codes[key] != current || !current.active(p.Epoch, s.now()) {
		return Binding{}, ErrNotFound
	}
	if ambiguous {
		delete(s.codes, key)
		return Binding{}, ErrAmbiguous
	}
	if match.PlayerID == "" {
		return Binding{}, ErrNoEvidence
	}
	// The code has appeared in public. Consume it even on conflict or DB
	// failure. A new attempt will require a different private challenge.
	delete(s.codes, key)
	row := bindingRow{ID: uuid.NewString(), RoomID: room, Actor: actor, PlayerID: match.PlayerID,
		PlayerName: displayName(match.PlayerName), BoundAt: s.now().UTC()}
	err = s.db.Transaction(func(tx *gorm.DB) error {
		latest, e := s.settings(tx, room)
		if e != nil {
			return e
		}
		if !latest.Enabled || latest.Epoch != p.Epoch {
			return ErrConflict
		}
		var count int
		if e := tx.Table(s.links).Where("room_id = ? AND (actor = ? OR player_id = ?)", room, actor, row.PlayerID).Count(&count).Error; e != nil {
			return e
		}
		if count != 0 {
			return ErrConflict
		}
		if e := tx.Table(s.links).Where("room_id = ?", room).Count(&count).Error; e != nil {
			return e
		}
		if count >= maxBindings {
			return ErrBusy
		}
		return tx.Table(s.links).Create(&row).Error
	})
	if err != nil {
		return Binding{}, err
	}
	return row.public(), nil
}

func displayName(s string) string {
	out := make([]rune, 0, 64)
	for _, r := range s {
		if !unicode.IsControl(r) {
			out = append(out, r)
		}
		if len(out) == cap(out) {
			break
		}
	}
	return strings.TrimSpace(string(out))
}

func (s *Service) Unlink(room, actor, bindingID string) error {
	if !actorPattern.MatchString(actor) {
		return ErrInvalid
	}
	return s.removeBinding(room, actor, bindingID)
}

func (s *Service) Revoke(room, bindingID string) error {
	return s.removeBinding(room, "", bindingID)
}

func (s *Service) removeBinding(room, actor, bindingID string) error {
	if uuid.Validate(bindingID) != nil {
		return ErrInvalid
	}
	return s.db.Transaction(func(tx *gorm.DB) error {
		q := tx.Table(s.links).Where("room_id = ? AND id = ?", room, bindingID)
		if actor != "" {
			q = q.Where("actor = ?", actor)
		}
		var row bindingRow
		if err := q.First(&row).Error; err != nil {
			if gorm.IsRecordNotFoundError(err) {
				return ErrNotFound
			}
			return err
		}
		// In-flight publications are settled separately. Removing a link
		// never edits the room's existing game access lists.
		var count int
		if err := tx.Table(s.requests).Where("room_id = ? AND actor = ? AND status = ?", room, row.Actor, processing).Count(&count).Error; err != nil {
			return err
		}
		if count != 0 {
			return ErrBusy
		}
		if err := changed(tx.Table(s.links).Where("id = ? AND actor = ?", row.ID, row.Actor).Delete(&bindingRow{})); err != nil {
			return err
		}
		if err := tx.Table(s.requests).Where("room_id = ? AND actor = ? AND status = ?", room, row.Actor, pending).UpdateColumns(map[string]any{"status": rejected, "updated_at": s.now().UTC()}).Error; err != nil {
			return err
		}
		return s.trim(tx, room)
	})
}

// A never-used shard can legitimately have no chat file. This is different
// from a failed or partial read that could conceal a conflicting sender.
func sufficientChatEvidence(list chatlogs.List) bool {
	if !list.Partial && list.UnavailableWorlds == 0 && len(list.Problems) == 0 {
		return true
	}
	if list.AvailableWorlds < 1 || list.UnavailableWorlds < 1 || len(list.Problems) != list.UnavailableWorlds {
		return false
	}
	for _, problem := range list.Problems {
		if problem.Code != "LOG_NOT_FOUND" {
			return false
		}
	}
	return true
}
