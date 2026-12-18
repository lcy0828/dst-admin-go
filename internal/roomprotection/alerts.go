package roomprotection

import (
	"time"

	"dont/internal/shards"
)

func (e *entry) observeAvailability(room string, w *tracking, now time.Time, available bool, st shards.RuntimeStatus) []Notice {
	var notes []Notice
	for _, probe := range []struct {
		code, msg string
		since     *time.Time
		bad       bool
	}{
		{"unresponsive", "进程仍在，但世界状态已持续异常 2 分钟。请检查日志，未自动重启。", &w.UnresponsiveSince, st.SessionExists && !paused(st) && (st.State == shards.RuntimeStopped || st.State == shards.RuntimeFailed || st.State == shards.RuntimeUnknown)},
		{"observation_unavailable", "已持续 2 分钟无法确认运行状态，请检查机器连接。", &w.MissingSince, !available && !st.SessionExists},
	} {
		if probe.bad && probe.since.IsZero() {
			*probe.since = now
		}
		if !probe.bad {
			*probe.since = time.Time{}
		}
		alert := Alert{Code: probe.code, WorldID: w.WorldID, Message: probe.msg, Since: *probe.since}
		if probe.bad && now.Sub(*probe.since) >= 2*time.Minute {
			notes = append(notes, e.changeAlert(room, now, alert, true)...)
		} else if available && !probe.bad && st.State != shards.RuntimeStarting {
			notes = append(notes, e.changeAlert(room, now, alert, false)...)
		}
	}
	return notes
}

func (e *entry) healthNotices(room string, now time.Time, report healthReport) []Notice {
	var notes []Notice
	report.reconcileResourceWorlds(e)
	for _, a := range report.alerts {
		notes = append(notes, e.changeAlert(room, now, a, true)...)
	}
	for key, a := range e.Active {
		if report.healthy[key] {
			notes = append(notes, e.changeAlert(room, now, a, false)...)
		}
	}
	return notes
}

func (e *entry) changeAlert(room string, now time.Time, a Alert, active bool) []Notice {
	key := alertKey(a)
	old, exists := e.Active[key]
	if exists == active {
		if active && old.Message != a.Message {
			// Refresh the displayed reading without announcing the same incident twice.
			a.Since = old.Since
			e.Active[key] = a
		}
		return nil
	}
	n := Notice{RoomID: room, WorldID: a.WorldID, WorldName: e.Worlds[a.WorldID].WorldName, At: now, Code: a.Code}
	if active {
		if a.Since.IsZero() {
			a.Since = now
		}
		e.Active[key] = a
		n.Title, n.Message, n.Severity = "运行提醒", a.Message, "warning"
	} else {
		delete(e.Active, key)
		n.Title, n.Message, n.Severity = "运行提醒已解除", "本次检查未再发现以下问题。此前提醒为「"+old.Message+"」", "info"
		// Old persisted capacity messages may contain a private node name.
		switch a.Code {
		case "disk_low":
			n.Message = "磁盘可用空间已恢复。"
		case "memory_low":
			n.Message = "可用内存已恢复。"
		case "console_unresponsive":
			n.Message = "已收到游戏控制台的响应。此前指令是否生效，请查看对应记录。"
		}
	}
	return []Notice{n}
}
