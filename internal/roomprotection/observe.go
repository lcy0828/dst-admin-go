package roomprotection

import (
	"context"
	"fmt"
	"strings"
	"time"

	"dont/internal/jobs"
	"dont/internal/rooms"
	"dont/internal/servicelogs"
	"dont/internal/shards"
	"dont/shared"
)

const stableWindow = 10 * time.Minute

var retryDelays = [...]time.Duration{15 * time.Second, time.Minute, 3 * time.Minute}

func stopped(st shards.RuntimeStatus) bool {
	if st.SessionExists || paused(st) {
		return false
	}
	switch st.State {
	case shards.RuntimeStopped:
		return st.Code == ""
	case shards.RuntimeFailed:
		switch st.Code {
		case "CONTAINER_EXIT_NONZERO", "CONTAINER_OOM_KILLED", "CONTAINER_SIGKILL":
			return true
		}
	}
	return false
}

// A clean container exit can be the normal result of host shutdown. On
// the same boot it never grants permission to revive a stopped container.
func eligibleStop(w tracking, st shards.RuntimeStatus) bool {
	if stopped(st) {
		return true
	}
	if st.State != shards.RuntimeStopped || st.Code != "CONTAINER_EXIT_CLEAN" || st.SessionExists || paused(st) ||
		w.Placement == "" || w.Placement != st.PlacementKey || w.Boot == "" || st.HostBoot == "" {
		return false
	}
	if w.State == "pending" || w.State == "recovering" {
		return w.Reboot && w.Boot == st.HostBoot
	}
	return w.Armed && w.Boot != st.HostBoot
}

func paused(st shards.RuntimeStatus) bool { return st.Paused != nil && *st.Paused }
func running(st shards.RuntimeStatus) bool {
	return st.State == shards.RuntimeRunning && st.SessionExists
}

// Observe runs on the audit worker, never inside a database transaction. A
// lifecycle change invalidates the whole observation before it can be applied.
func (s *Service) Observe(ctx context.Context, room rooms.Room, worlds []rooms.World, samples map[string]shards.RuntimeStatus, revision uint64) {
	s.mu.Lock()
	if cur := s.entries[room.ID]; cur == nil || cur.Settings == (Settings{}) || cur.revision != revision {
		s.mu.Unlock()
		return
	}
	e := s.copyLocked(room.ID)
	busy := s.inflight[room.ID]
	s.mu.Unlock()
	now := s.now().UTC()
	waitForMaster := false
	seen := make(map[string]bool, len(worlds))
	var notices []Notice
	var due []string
	for _, world := range worlds {
		seen[world.ID] = true
		w := e.Worlds[world.ID]
		// The runner verifies its own targets. Continue observing sibling
		// worlds even while a slow launch holds the room operation lock.
		if busy && w.Claim != 0 {
			continue
		}
		last := e.lastSeen[world.ID]
		continuous := !last.IsZero() && now.Sub(last) >= 0 && now.Sub(last) <= time.Minute
		e.lastSeen[world.ID] = now
		w.WorldID, w.WorldName = world.ID, world.Name
		if w.State == "" {
			w.State = "idle"
		}
		st, ok := samples[world.ID]
		available := ok && st.State != "" && st.State != shards.RuntimeUnknown
		if e.Alerts {
			if !continuous {
				w.MissingSince, w.UnresponsiveSince = time.Time{}, time.Time{}
			}
			notices = append(notices, e.observeAvailability(room.ID, &w, now, available, st)...)
		}
		if !available {
			// Transport loss, unknown ownership and an unavailable node are never
			// evidence of process death. Keep only the boot baseline across a gap.
			w.HealthySince = time.Time{}
			if w.State == "pending" || w.State == "recovering" {
				w.set("blocked", "uncertain", "暂时无法确认世界状态，已停止自动尝试。请检查运行机器。")
				w.Armed = false
				notices = append(notices, w.notice(room.ID, now, "自动恢复已暂停", "warning"))
			}
			if w.Armed {
				w.State = "blocked"
				w.Reason = "uncertain"
				w.Message = "未能确认世界状态，等待机器重新连接。"
			}
		} else {
			if n := s.observeWorld(ctx, room.ID, e.Settings, &w, st, continuous, now); n != nil {
				notices = append(notices, *n)
			}
			if w.State == "pending" && w.NextAttemptAt != nil && !w.NextAttemptAt.After(now) && eligibleStop(w, st) {
				due = append(due, world.ID)
			}
		}
		if world.IsMaster || world.Role == rooms.WorldRoleMaster {
			// Never add a stopped master to a recovery implicitly. If its own
			// authorized boot is pending, submit both worlds together when it is due.
			waitForMaster = !available || (w.State == "pending" && w.NextAttemptAt != nil && w.NextAttemptAt.After(now))
		}
		e.Worlds[world.ID] = w
	}
	for id := range e.Worlds {
		if !seen[id] {
			delete(e.Worlds, id)
			delete(e.lastSeen, id)
		}
	}
	for key, a := range e.Active {
		if a.WorldID != "" && !seen[a.WorldID] {
			delete(e.Active, key)
		}
	}
	if e.Alerts && s.health != nil && !now.Before(e.nextHealth) {
		e.nextHealth = now.Add(5 * time.Minute)
		check, cancel := context.WithTimeout(ctx, 5*time.Second)
		statuses := make(map[string]shards.RuntimeStatus, len(worlds))
		for _, world := range worlds {
			statuses[world.ID] = samples[world.ID]
		}
		report, _ := s.health.Check(check, room.ID, statuses)
		cancel()
		notices = append(notices, e.healthNotices(room.ID, now, report)...)
	}
	if ctx.Err() != nil || !s.write(room.ID, e, revision, notices...) {
		return
	}
	s.flushNotices(room.ID)
	if !busy && len(due) > 0 && !waitForMaster && (room.ControlState == "" || room.ControlAvailable) {
		s.schedule(ctx, room.ID, due, e.revision)
	}
}

func (s *Service) observeWorld(ctx context.Context, id string, cfg Settings, w *tracking, st shards.RuntimeStatus, continuous bool, now time.Time) *Notice {
	if running(st) {
		if w.Stopping {
			// A canceled countdown or a rejected stop must not leave the
			// still-running world unguarded. Never expire an active countdown.
			// Job failure alone cannot disprove delivery. The driver clears
			// its marker only on a confirmed rejection before dispatch.
			if w.StopJob == "" || w.DriverStopID != "" {
				return nil
			}
			job, err := s.jobs.Get(w.StopJob)
			if err != nil || (job.Status != jobs.StatusCanceled && job.Status != jobs.StatusFailed) {
				return nil
			}
			s.audit.WithdrawExit(id, w.WorldID, w.StopJob, "")
			w.clearStop()
		}
		if w.Placement != st.PlacementKey {
			w.LastMode = ""
		}
		if mode, ok := shared.NormalizeRuntimePerformanceMode(st.RuntimeMode); ok && st.RuntimeMode != "" {
			w.LastMode = mode
		}
		w.Placement, w.Boot = st.PlacementKey, st.HostBoot
		w.Armed, w.Paused = true, paused(st)
		if w.State == "pending" || w.State == "recovering" {
			w.HealthySince = now
			w.set("recovered", "recovered", "已确认世界加载完成。")
			n := w.notice(id, now, "世界已恢复", "info")
			return &n
		}
		if w.HealthySince.IsZero() || !continuous {
			w.HealthySince = now
		}
		if now.Sub(w.HealthySince) >= stableWindow {
			w.Attempts = 0
		}
		if w.State != "recovered" {
			w.set("watching", "", "")
		}
		return nil
	}
	w.HealthySince = time.Time{}
	if !eligibleStop(*w, st) {
		if st.State == shards.RuntimeStarting && w.State == "recovering" && continuous {
			return nil
		}
		// E.g. a clean container exit, replacement, remaining process or explicit
		// pause: do not infer permission to start from a failure label.
		w.Armed = false
		if w.State != "exhausted" && w.State != "blocked" {
			w.set("idle", "", "")
		}
		if !st.SessionExists {
			w.clearStop()
		}
		return nil
	}
	if w.Stopping {
		w.clearStop()
		w.Armed = false
		w.set("idle", "", "")
		return nil
	}
	if w.State == "exhausted" || (!w.Armed && w.State != "pending" && w.State != "recovering") {
		return nil
	}
	block := func(code, msg string) *Notice {
		w.Armed = false
		w.set("blocked", code, msg)
		n := w.notice(id, now, "未自动启动世界", "warning")
		return &n
	}
	if w.Placement == "" || w.Placement != st.PlacementKey {
		return block("placement_changed", "运行位置已变化，请确认世界状态后手动启动。")
	}
	booted := w.Boot != "" && st.HostBoot != "" && w.Boot != st.HostBoot
	if w.State == "pending" || w.State == "recovering" {
		if !continuous || booted || st.HostBoot != w.Boot {
			return block("interrupted", "恢复过程中断，请检查世界状态后手动启动。")
		}
		if w.State == "pending" {
			return nil
		}
		// A queued start persisted its intent but did not finish normally.
		return block("interrupted", "上次启动结果未确认，请检查世界状态后手动启动。")
	}
	w.Armed = false
	w.Reboot = booted
	// An empty paused server still belongs to the boot restore set. Pause
	// alone is not an exit. Explicit crash evidence (e.g. OOM) takes
	// precedence over a previous pause, unlike an unexplained disappearance.
	if w.Paused && !booted && st.State != shards.RuntimeFailed {
		w.set("idle", "", "")
		return nil
	}
	if !booted && (!continuous || w.State == "blocked" || st.HostBoot != w.Boot) {
		return block("uncertain", "监测曾中断，无法确认停止原因。请检查世界状态。")
	}
	if !permitted(cfg, *w) {
		w.set("idle", "", "")
		if !cfg.Alerts || booted {
			return nil
		}
		w.set("blocked", "unexpected_exit", "检测到世界意外退出，请检查日志后手动启动。")
		n := w.notice(id, now, "世界异常停止", "error")
		return &n
	}
	if w.Attempts == 0 {
		w.LastIncidentAt = &now
		w.FirstError = ""
		if !booted {
			w.FirstError = s.firstError(ctx, id, w.WorldID)
		}
	}
	w.Boot = st.HostBoot
	if w.Attempts >= len(retryDelays) {
		return w.exhausted(id, now)
	}
	w.queue(now)
	n := w.notice(id, now, "准备自动恢复", "warning")
	return &n
}

func (w *tracking) queue(now time.Time) {
	reason, msg := "unexpected_exit", "世界意外退出"
	if w.Reboot {
		reason, msg = "host_reboot", "运行机器已重启"
	}
	if w.Attempts > 0 {
		reason, msg = "start_failed", "世界未能保持运行"
	}
	delay := retryDelays[w.Attempts]
	next := now.Add(delay)
	w.set("pending", reason, fmt.Sprintf("%s，%d 秒后再次检查并尝试启动（第 %d/3 次）。", msg, int(delay.Seconds()), w.Attempts+1))
	w.NextAttemptAt = &next
}

func (w *tracking) exhausted(id string, now time.Time) *Notice {
	w.set("exhausted", "attempts_exhausted", "已尝试 3 次，仍未稳定运行。请检查首次出错记录和模组，再手动启动。")
	w.Armed = false
	n := w.notice(id, now, "已停止自动恢复", "error")
	return &n
}

// Capture only error lines from the first exit, before the subsequent launch
// rotates the log. Never forward raw lines to subscriptions or chat.
func (s *Service) firstError(ctx context.Context, id, world string) string {
	if s.logs == nil {
		return ""
	}
	read, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	snapshot, err := s.logs.SnapshotContext(read, id, world, 160, "")
	if err != nil {
		return ""
	}
	var lines []string
	for _, line := range snapshot.Lines {
		if len(line.Text) > 4096 {
			continue
		}
		text := strings.ToLower(line.Text)
		if !strings.Contains(text, "error") && !strings.Contains(text, "fatal") && !strings.Contains(text, "stack traceback") && !strings.Contains(text, "assertion failed") {
			continue
		}
		lines = append(lines, servicelogs.Redact(line.Text))
		if len(lines) >= 5 {
			break
		}
	}
	result := []rune(strings.Join(lines, "\n"))
	return string(result[:min(len(result), 2048)])
}
