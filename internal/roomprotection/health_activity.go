package roomprotection

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"dont/internal/players"
	"dont/internal/shards"
)

// Missing pause markers are common when the server has never paused. Check
// existing, recent shard-local evidence only for running worlds whose pause
// state is unknown. Never start a collector or probe a paused/stopped world.
func (h *HealthChecker) roomActive(ctx context.Context, roomID string, statuses map[string]shards.RuntimeStatus, now time.Time) (bool, error) {
	var unknown []string
	for world, st := range statuses {
		if !running(st) || paused(st) {
			continue
		}
		if st.Paused != nil {
			return true, nil
		}
		if world != "" && st.PlacementKey != "" {
			unknown = append(unknown, world)
		}
	}
	if len(unknown) > 32 {
		return false, errors.New("too many worlds for activity check")
	}
	var incomplete error
	for _, world := range unknown {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		active, err := h.livePlayer(ctx, roomID, world, now)
		if active {
			return true, nil
		}
		moving, clockErr := h.advancingClock(ctx, roomID, world, now)
		if moving {
			return true, nil
		}
		incomplete = errors.Join(incomplete, err, clockErr)
	}
	return false, incomplete
}

func (h *HealthChecker) livePlayer(ctx context.Context, roomID, world string, now time.Time) (bool, error) {
	// Match the passive player's 20s freshness bound. An online flag alone
	// can outlive failed telemetry or reflect another shard's global list.
	cutoff := now.Add(-20 * time.Second)
	rows, err := h.db.QueryContext(ctx, `
		SELECT field_states FROM `+h.table("player")+`
		WHERE room_id = ? AND world_id = ? AND presence_world_id = ?
		  AND online = 1 AND local_entity = 1 AND presence_conflict = 0
		  AND last_refreshed_at BETWEEN ? AND ? LIMIT 32`, roomID, world, world, cutoff, now)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return false, err
		}
		var fields struct {
			Online players.FieldState `json:"online"`
		}
		if json.Unmarshal(raw, &fields) != nil {
			continue
		}
		at := fields.Online.ObservedAt
		if fields.Online.Source == players.SourceRuntime && fields.Online.Status == players.FreshnessLive &&
			at != nil && !at.Before(cutoff) && !at.After(now) {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (h *HealthChecker) advancingClock(ctx context.Context, roomID, world string, now time.Time) (bool, error) {
	// A newer read of the same paused game time cannot establish activity.
	rows, err := h.db.QueryContext(ctx, `
		SELECT session_id, cycles, day_progress, observed_at FROM `+h.table("world_state_snapshot")+`
		WHERE room_id = ? AND world_id = ? AND observed_at BETWEEN ? AND ?
		ORDER BY observed_at DESC, id DESC LIMIT 2`, roomID, world, now.Add(-2*time.Minute), now)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	type sample struct {
		id       sql.NullString
		cycles   sql.NullInt64
		progress sql.NullFloat64
		at       time.Time
	}
	var after, before sample
	for _, s := range []*sample{&after, &before} {
		if !rows.Next() {
			return false, rows.Err()
		}
		if err := rows.Scan(&s.id, &s.cycles, &s.progress, &s.at); err != nil {
			return false, err
		}
	}
	if after.id.String == "" || before.id.String != after.id.String || !after.at.After(before.at) ||
		!before.cycles.Valid || !after.cycles.Valid {
		return false, nil
	}
	return after.cycles.Int64 > before.cycles.Int64 ||
		after.cycles.Int64 == before.cycles.Int64 && after.progress.Valid && before.progress.Valid &&
			after.progress.Float64 > before.progress.Float64, nil
}
