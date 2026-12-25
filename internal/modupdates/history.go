package modupdates

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"dont/internal/maintenance"
	"dont/internal/roomops"
)

// AutomationAttempt describes a completed scheduler attempt. A successful job
// can mean "waiting for players", so retain the actual outcome independently
// of the job status. Never copy Workshop or Runtime error text into history.
type AutomationAttempt struct {
	FinishedAt time.Time `json:"finishedAt"`
	Action     DueAction `json:"action"`
	Result     string    `json:"result"`
}

func automaticResult(state State, err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, roomops.ErrBusy):
		return "busy"
	case errors.Is(err, maintenance.ErrPlayersOnline):
		return "waiting_for_players"
	case errors.Is(err, maintenance.ErrPresenceUnavailable), state.ErrorCode == "PLAYER_PRESENCE_STALE",
		state.ErrorCode == "PLAYER_PRESENCE_CHECK_FAILED", state.ErrorCode == "PLAYER_PRESENCE_RECHECK_FAILED":
		return "presence_unknown"
	case err != nil:
		return "failed"
	case state.ErrorCode == "MOD_UPDATE_VERSION_UNCONFIRMED":
		return "unconfirmed"
	}
	switch state.Status {
	case StatusWaitingForPlayers, StatusScheduled, StatusAvailable, StatusPrepared, StatusLoaded, StatusBlocked:
		return string(state.Status)
	case StatusIdle:
		if state.LastCheckedAt != nil && state.CheckSummary != nil && state.CheckSummary.Complete &&
			state.CheckSummary.Unknown == 0 && state.CheckSummary.Outdated == 0 && len(state.AvailableModIDs) == 0 && state.PendingUpdate == nil {
			return "up_to_date"
		}
	}
	return "unconfirmed"
}

const historyLimit = 3

func readAttempts(raw string) []AutomationAttempt {
	var attempts []AutomationAttempt
	// Optional history must never prevent the next check or manual recovery.
	if raw == "" || len(raw) > 2048 || json.Unmarshal([]byte(raw), &attempts) != nil || len(attempts) > historyLimit {
		return nil
	}
	return attempts
}

// submitChecked serializes one worker per room. Only that worker appends to
// this column. Policy changes and ordinary state writes leave it untouched.
func (s *Store) recordAttempt(state State, attempt AutomationAttempt) error {
	if state.roomEpoch == nil {
		return ErrRevisionConflict
	}
	var record stateRecord
	query := s.roomState(state)
	if err := query.Select("recent_automation_json").First(&record).Error; err != nil {
		return err
	}
	values := append([]AutomationAttempt{attempt}, readAttempts(record.RecentAutomationJSON)...)
	data, err := json.Marshal(values[:min(historyLimit, len(values))])
	if err != nil {
		return err
	}
	return query.UpdateColumn("recent_automation_json", string(data)).Error
}
