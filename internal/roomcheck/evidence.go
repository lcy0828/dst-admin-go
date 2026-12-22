package roomcheck

import (
	"context"
	"regexp"
	"strings"
	"time"

	"dont/internal/dsttime"
	"dont/internal/runtimeaudit"
	"dont/internal/runtimefiles"
)

var peerEvent = regexp.MustCompile(`^World [0-9]+\(([^()]{1,128})\) is now (connected|disconnected)$`)

type evidence struct {
	registered bool
	connected  bool
	joined     bool
	joinedAt   time.Time
}

// Audit events arrive newest first. A restart has one request and can have
// an observed exit between that request and the new session. Only cross that
// exit when the request matches and a later session was actually observed.
func logStartBoundary(w world, events []runtimeaudit.Event) time.Time {
	var exit *runtimeaudit.Event
	var started bool
	for i := range events {
		e := &events[i]
		if e.WorldID != w.ID || e.TargetID != "" && e.TargetID != w.target.TargetID || e.TopologyRevision != "" && e.TopologyRevision != w.target.TopologyRevision {
			continue
		}
		switch e.Type {
		case runtimeaudit.EventRunning, runtimeaudit.EventSessionStarted:
			started = true
		case runtimeaudit.EventUnexpectedExit:
			return time.Time{}
		case runtimeaudit.EventStopped:
			if !started || exit != nil || e.Action != "restart" || e.ReasonCode != "EXPECTED_EXIT" {
				return time.Time{}
			}
			exit = e
		case runtimeaudit.EventStartRequested, runtimeaudit.EventRestartRequested:
			if exit == nil {
				return e.OccurredAt
			}
			if e.Type != runtimeaudit.EventRestartRequested {
				return time.Time{}
			}
			sameJob := e.JobID != "" && e.JobID == exit.JobID
			sameRequest := e.JobID == "" && exit.JobID == "" && e.RequestID != "" && e.RequestID == exit.RequestID
			if sameJob || sameRequest {
				return exit.OccurredAt
			}
			return time.Time{}
		}
	}
	return time.Time{}
}

func (s *Service) readLog(ctx context.Context, roomID string, w world, primary *world) evidence {
	var out evidence
	if ctx.Err() != nil || s.Logs == nil || s.Events == nil || w.state.State != "running" {
		return out
	}
	events, err := s.Events.List(roomID, runtimeaudit.ListFilter{WorldID: w.ID, Limit: 100})
	if err != nil {
		return out
	}
	start := logStartBoundary(w, events.Items)
	if start.IsZero() {
		return out
	}
	log, err := s.Logs.SnapshotContext(ctx, roomID, w.ID, 1000, "")
	if err != nil || log.StartedAt.Before(start.Add(-time.Second)) || log.StartedAt.After(start.Add(3*time.Minute)) || log.StartedAt.After(time.Now().Add(time.Second)) {
		return out
	}
	var clock dsttime.LogClock
	for _, line := range log.Lines {
		// Only accept known server line prefixes. Chat and submitted commands
		// can contain arbitrary copies of these messages.
		at, text := clock.ReadLine(line.Text)
		switch {
		case strings.HasPrefix(text, "Server registered via geo DNS"):
			out.registered = true
		case primary != nil && strings.HasPrefix(text, "World "):
			if match := peerEvent.FindStringSubmatch(text); match != nil && (match[1] == primary.Name || match[1] == primary.DirectoryName) {
				out.connected = match[2] == "connected"
			}
		case strings.HasPrefix(text, "Connected to master"), strings.HasPrefix(text, "Master connection established"), strings.HasPrefix(text, "[Shard] Connected to master"):
			out.connected = true
		case strings.HasPrefix(text, "Disconnected from master"), strings.HasPrefix(text, "[Shard] Disconnected from master"), strings.HasPrefix(text, "Master connection lost"):
			out.connected = false
		case runtimefiles.IsPlayerJoinLine(text):
			out.joined = true
			// A tail may span a midnight wrap. Never infer wall time from
			// elapsed HH:MM:SS when not all lines were available.
			if !log.Truncated && !at.Before(log.StartedAt) && !at.After(time.Now()) {
				out.joinedAt = at
			}
		}
	}
	return out
}

func addJoin(r *Report, worlds []world) {
	var latest time.Time
	joined := false
	for _, w := range worlds {
		if w.installation != nil && w.log.joined {
			joined = true
			if w.log.joinedAt.After(latest) {
				latest = w.log.joinedAt
			}
		}
	}
	item := Item{Code: "player_join", Title: "玩家加入", Status: Unknown, Message: "本次读取的日志里还没有可确认的玩家加入记录。", Advice: "可邀请朋友尝试加入，再查看日志。", Action: "logs"}
	if joined {
		item = Item{Code: "player_join", Title: "玩家加入", Status: Pass, Message: "本次启动后有玩家通过连接认证。连接来源可能是局域网。"}
		if !latest.IsZero() {
			item.ObservedAt = &latest
		}
	}
	r.Add(item)
}
