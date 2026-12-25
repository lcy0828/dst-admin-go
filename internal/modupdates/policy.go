package modupdates

import (
	"time"

	"github.com/jinzhu/gorm"
)

func (p Policy) canDownload() bool { return p.AutoCheck && p.AutoPrepare }
func (p Policy) canApply() bool    { return p.canDownload() && p.ApplyWhenEmpty && !p.RestartWithPlayers }

// Reconcile the worker's result with the operator's latest selection.
// A download can still finish after the operator turns off automatic restarts.
func (v *State) reconcile(p Policy) {
	if !p.AutoCheck {
		v.NextCheckAt = nil
	}
	if p.canApply() {
		return
	}
	v.NextActionAt, v.EmptySince = nil, nil
	// Download-only mode can wait for players before fetching files.
	if v.Status == StatusScheduled || v.Status == StatusWaitingForPlayers && (!p.canDownload() || v.PreparedAt != nil) {
		v.Status = StatusAvailable
		if v.PreparedAt != nil {
			v.Status = StatusPrepared
		}
	}
}

// Policy changes and worker checkpoints share short SQLite transactions.
// No network calls, notifications or waits for room leases run in them.
func (s *Store) write(fn func(*Store) error) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		store := *s
		store.db = tx
		return fn(&store)
	})
}

func (s *Store) updatePolicy(roomID string, input PolicyInput, now time.Time) (Overview, error) {
	var view Overview
	err := s.write(func(tx *Store) error {
		previous, err := tx.Policy(roomID)
		if err != nil {
			return err
		}
		p, err := tx.SavePolicy(roomID, input)
		if err != nil {
			return err
		}
		state, err := tx.State(roomID)
		if err != nil {
			return err
		}
		if p.AutoCheck && (!previous.AutoCheck || state.NextCheckAt == nil || previous.CheckIntervalMinutes != p.CheckIntervalMinutes) {
			state.NextCheckAt = &now
		}
		if p.canApply() && pendingApplyStatus(state.Status) && state.PreparedAt != nil {
			state.NextActionAt = &now
		}
		if p.ApplyWhenEmpty != previous.ApplyWhenEmpty || !p.GameAnnouncement || !p.canDownload() {
			state.AnnouncementPlanHash = ""
		}
		state.reconcile(p)
		view.Policy = p
		view.State, err = tx.SaveState(state)
		return err
	})
	if err != nil {
		return Overview{}, err
	}
	return view, nil
}

func (s *Store) saveProgress(state State) (State, error) {
	var saved State
	err := s.write(func(tx *Store) error {
		p, err := tx.Policy(state.RoomID)
		if err != nil {
			return err
		}
		if p.Revision != state.policyRevision {
			// Keep the new check interval and discard time counted under a
			// previous policy, even if auto-apply was quickly re-enabled.
			current, err := tx.State(state.RoomID)
			if err != nil {
				return err
			}
			state.NextCheckAt = current.NextCheckAt
			state.EmptySince, state.NextActionAt = nil, nil
			state.AnnouncementPlanHash = current.AnnouncementPlanHash
			if p.canApply() && state.PreparedAt != nil && pendingApplyStatus(state.Status) && state.Status != StatusBlocked {
				state.NextActionAt = timePointer(s.now())
			}
		}
		state.reconcile(p)
		saved, err = tx.SaveState(state)
		saved.policyRevision = p.Revision
		return err
	})
	if err != nil {
		return State{}, err
	}
	return saved, nil
}
