package roomprotection

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"dont/internal/automation"
	"dont/internal/distributedbackup"
	"dont/internal/jobs"
	"dont/internal/modupdates"

	"github.com/robfig/cron/v3"
)

// Use bounded, read-only projections. The general list APIs also load task
// arguments, backup manifests, per-world files or complete job histories.
func (h *HealthChecker) table(name string) string {
	return `"` + strings.ReplaceAll(h.prefix+name, `"`, `""`) + `"`
}

type healthTask struct {
	id             string
	action         automation.Action
	schedule, zone string
	timeout        int
	changed        time.Time
	lastRun        sql.NullTime
	status         automation.RunStatus
	allWorlds      bool
}

func (h *HealthChecker) tasks(ctx context.Context, roomID string) ([]healthTask, error) {
	const limit = 32
	rows, err := h.db.QueryContext(ctx, `
		SELECT t.id, t.action, t.schedule, t.timezone, t.timeout_seconds,
			t.updated_at, g.updated_at, t.last_run_at, COALESCE(t.last_status, ''),
			t.world_ids IN ('[]', 'null')
		FROM `+h.table("automation_task")+` t
		JOIN `+h.table("automation_group")+` g ON t.group_id = g.id AND t.room_id = g.room_id
		WHERE t.room_id = ? AND t.enabled = 1 AND g.enabled = 1 AND t.action IN (?, ?, ?, ?)
		ORDER BY t.id LIMIT ?`, roomID, automation.ActionBackupCreate, automation.ActionGameUpdateEmpty,
		automation.ActionPlayerRefresh, automation.ActionWorldStateRefresh, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tasks []healthTask
	for rows.Next() {
		if len(tasks) == limit {
			return nil, errors.New("too many maintenance tasks for a single health check")
		}
		var task healthTask
		var groupChanged time.Time
		if err := rows.Scan(&task.id, &task.action, &task.schedule, &task.zone, &task.timeout, &task.changed,
			&groupChanged, &task.lastRun, &task.status, &task.allWorlds); err != nil {
			return nil, err
		}
		if groupChanged.After(task.changed) {
			task.changed = groupChanged
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

func (h *HealthChecker) checkTasks(ctx context.Context, roomID string, now time.Time, running bool, result *healthResult) error {
	tasks, err := h.tasks(ctx, roomID)
	if err != nil {
		return err
	}
	var plans []healthTask
	var incomplete error
	gameOK, collectionOK := true, true
	var gameSeen, collectionSeen, gameFailed bool
	for _, task := range tasks {
		last := task.lastRun.Time
		current := task.lastRun.Valid && !last.Before(task.changed) && !last.After(now)
		switch task.action {
		case automation.ActionBackupCreate:
			plans = append(plans, task)
		case automation.ActionGameUpdateEmpty:
			gameSeen = true
			if !current || task.status != automation.RunSucceeded {
				gameOK = false
			}
			if current && task.status == automation.RunFailed && !gameFailed {
				gameFailed, err = h.failedGameUpdates(ctx, roomID, task)
				incomplete = errors.Join(incomplete, err)
			}
		case automation.ActionPlayerRefresh, automation.ActionWorldStateRefresh:
			if !running || !task.allWorlds {
				continue
			}
			collectionSeen = true
			// An unchanged old failure, a skipped run or a pause does not
			// confirm recovery. Do not suppress independent health checks.
			if !current || now.Sub(last) > 6*time.Minute || task.status != automation.RunSucceeded {
				collectionOK = false
			}
			if !current || task.status != automation.RunFailed {
				continue
			}
			if now.Sub(last) > 6*time.Minute {
				result.waiting = true
				continue
			}
			result.samples = append(result.samples, healthSample{
				key: "collection/" + task.id, at: last,
				alert: Alert{Code: "collection_failed", Message: "多次检查发现玩家或世界数据采集失败，请查看定时任务记录和世界日志。"},
			})
		}
	}
	if gameFailed {
		result.alerts = append(result.alerts, Alert{Code: "game_update_failed", Message: "连续两次无人更新游戏任务失败，请查看游戏更新记录。"})
	} else if gameSeen && gameOK {
		result.confirmHealthy("game_update_failed", "")
	}
	if collectionSeen && collectionOK {
		result.confirmHealthy("collection_failed", "")
	}
	if running {
		incomplete = errors.Join(incomplete, h.checkBackups(ctx, roomID, now, plans, result))
	}
	return incomplete
}

var healthCron = cron.NewParser(cron.SecondOptional | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

func (h *HealthChecker) checkBackups(ctx context.Context, roomID string, now time.Time, plans []healthTask, result *healthResult) error {
	// Re-verifying an old snapshot does not make its contents newer.
	var last time.Time
	err := h.db.QueryRowContext(ctx, `
		SELECT created_at FROM `+h.table("backup_set")+`
		WHERE room_id = ? AND status = ? AND restorable = 1 AND verified_at >= created_at
		ORDER BY created_at DESC LIMIT 1`, roomID, distributedbackup.StatusVerified).Scan(&last)
	if errors.Is(err, sql.ErrNoRows) {
		err = h.db.QueryRowContext(ctx, "SELECT adopted_at FROM "+h.table("managed_room")+" WHERE room_id = ?", roomID).Scan(&last)
	}
	if err != nil {
		return err
	}
	if last.IsZero() || last.After(now) {
		return errors.New("unconfirmed last backup time")
	}

	// Respect explicit weekly/monthly schedules. Count a manual snapshot
	// too: the question here is whether the room has a recent recovery point.
	for _, plan := range plans {
		schedule, err := healthCron.Parse("CRON_TZ=" + plan.zone + " " + plan.schedule)
		if err != nil {
			return err
		}
		start := last
		if plan.changed.After(start) {
			start = plan.changed
		}
		due := schedule.Next(start)
		if due.IsZero() {
			return errors.New("backup task has no next scheduled time")
		}
		grace := max(15*time.Minute, time.Duration(plan.timeout)*time.Second)
		if now.After(due.Add(grace)) {
			result.alerts = append(result.alerts, Alert{
				Code: "backup_missed", Since: due.Add(grace),
				Message: "已过计划备份时间，还没有新的可恢复备份。请检查备份记录和剩余空间。",
			})
			return nil
		}
	}
	result.confirmHealthy("backup_missed", "")
	if len(plans) == 0 && now.Sub(last) > 24*time.Hour {
		result.alerts = append(result.alerts, Alert{
			Code: "backup_overdue", Since: last.Add(24 * time.Hour),
			Message: "最近 24 小时没有通过校验的可恢复房间备份，建议在备份管理中创建备份或设置计划。",
		})
	} else {
		result.confirmHealthy("backup_overdue", "")
	}
	return nil
}

func (h *HealthChecker) failedGameUpdates(ctx context.Context, roomID string, task healthTask) (bool, error) {
	var count int
	err := h.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM (
			SELECT status, "trigger" FROM `+h.table("automation_run")+`
			WHERE room_id = ? AND task_id = ? AND action = ? AND created_at >= ?
			ORDER BY created_at DESC, id DESC LIMIT 2
		) WHERE status = ? AND "trigger" = ?`, roomID, task.id, task.action, task.changed.UTC(),
		automation.RunFailed, automation.TriggerSchedule).Scan(&count)
	return count == 2, err
}

func (h *HealthChecker) checkMods(ctx context.Context, roomID string, result *healthResult) error {
	// Manual and scheduled mod jobs share job kinds. Require an enabled
	// policy AND a currently blocked state, and describe only observed jobs.
	var since time.Time
	var status modupdates.Status
	var code string
	err := h.db.QueryRowContext(ctx, `
		SELECT p.updated_at, s.status, COALESCE(s.error_code, '') FROM `+h.table("mod_update_policy")+` p
		JOIN `+h.table("mod_update_state")+` s ON p.room_id = s.room_id
		WHERE p.room_id = ? AND p.auto_check = 1`, roomID).Scan(&since, &status, &code)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	switch status {
	case modupdates.StatusBlocked:
		switch code {
		case "", "PLAYER_PRESENCE_STALE", "PLAYER_PRESENCE_CHECK_FAILED", "ROOM_BUSY":
			return nil
		}
	case modupdates.StatusIdle, modupdates.StatusLoaded, modupdates.StatusAvailable, modupdates.StatusPrepared:
		// Confirm a successful job as well. A transition out of blocked
		// while a new check is running is not a successful terminal result.
	default:
		return nil
	}
	rows, err := h.db.QueryContext(ctx, `
		SELECT status FROM `+h.table("job")+`
		WHERE room_id = ? AND kind IN ('mod.update.check', 'mod.update.activate') AND created_at >= ?
		ORDER BY created_at DESC, id DESC LIMIT 2`, roomID, since.UTC())
	if err != nil {
		return err
	}
	defer rows.Close()
	var recent []jobs.Status
	for rows.Next() {
		var state jobs.Status
		if err := rows.Scan(&state); err != nil {
			return err
		}
		recent = append(recent, state)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if status == modupdates.StatusBlocked && len(recent) == 2 && recent[0] == jobs.StatusFailed && recent[1] == jobs.StatusFailed {
		result.alerts = append(result.alerts, Alert{Code: "mod_update_failed", Message: "连续两次模组更新任务失败，请在模组管理中查看原因。"})
	} else if status != modupdates.StatusBlocked && len(recent) > 0 && recent[0] == jobs.StatusSucceeded {
		result.confirmHealthy("mod_update_failed", "")
	}
	return nil
}
