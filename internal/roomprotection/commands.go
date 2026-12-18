package roomprotection

import (
	"log"
	"strings"
	"time"

	"dont/internal/console"
	"dont/internal/runtimeaudit"
)

type consoleMiss struct {
	ID string
	At time.Time
}

// Command is invoked by the command store after validation and before delivery,
// then again with the actual receipt. Match only known stop operations, never
// attempt to classify arbitrary scripts.
func (s *Service) Command(run console.Run) {
	shutdown := run.Mode == "builtin" && run.CommandID == "shutdown"
	if run.Mode == "raw" {
		switch strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(run.RawCommand), ";")) {
		case "c_shutdown()", "c_shutdown(true)", "c_shutdown(false)":
			shutdown = true
		}
	}
	timeout := run.Status == console.RunUncertain && run.ReceiptTimedOut && run.MayHaveExecuted &&
		run.TransportOutcome == "sent" && run.ExecutionOutcome == "unknown" && run.ID != "" && !run.CreatedAt.IsZero()
	probeFailed := run.Status == console.RunUnresponsive && run.RecoveryOutcome == "failed"
	answered := run.Status == console.RunSucceeded ||
		run.ObservedAt != nil && (run.ExecutionOutcome == "rejected" || run.RecoveryOutcome == "succeeded")
	if !shutdown && !timeout && !probeFailed && !answered {
		return
	}
	s.mu.Lock()
	current := s.entries[run.RoomID]
	if current == nil || current.Settings == (Settings{}) {
		s.mu.Unlock()
		return
	}
	if shutdown && run.Status == console.RunSending {
		s.mu.Unlock()
		if err := s.audit.RecordAction(runtimeaudit.ActionRequest{RoomID: run.RoomID, WorldIDs: []string{run.WorldID}, Action: "stop", Source: runtimeaudit.SourceAPI, RequestID: run.ID}); err != nil {
			s.Lifecycle(run.RoomID, run.WorldID, true)
			log.Printf("[RoomProtection] record console stop: %v", err)
		}
		return
	}
	if shutdown {
		w := current.Worlds[run.WorldID]
		if w.Stopping && w.DriverStopID == "" && w.StopCommand == run.ID && run.Status == console.RunFailed && !run.MayHaveExecuted && (run.ExecutionOutcome == "none" || run.ExecutionOutcome == "rejected") {
			s.audit.WithdrawExit(run.RoomID, run.WorldID, "", run.ID)
			e := s.copyLocked(run.RoomID)
			w.clearStop()
			e.Worlds[run.WorldID] = w
			if err := s.saveLocked(run.RoomID, e); err != nil {
				log.Printf("[RoomProtection] release rejected shutdown: %v", err)
			}
		}
		s.mu.Unlock()
		return
	}
	// Never dispatch another command to test responsiveness. Two separate
	// requests within one window, or the existing legacy probe, supply evidence.
	a := Alert{Code: "console_unresponsive", WorldID: run.WorldID, Message: "连续两条游戏指令未能及时收到结果。请查看游戏日志，避免重复操作。"}
	prev, active := current.Active[alertKey(a)]
	w := current.Worlds[run.WorldID]
	last := w.ConsoleMiss
	if !current.Alerts || w.Stopping || run.CreatedAt.Before(last.At) ||
		timeout && last.ID == run.ID ||
		answered && last.ID == "" && (!active || run.CreatedAt.Before(prev.Since)) {
		s.mu.Unlock()
		return
	}
	now := s.now().UTC()
	e := s.copyLocked(run.RoomID)
	var notes []Notice
	switch {
	case answered:
		w.ConsoleMiss = consoleMiss{}
		notes = e.changeAlert(run.RoomID, now, a, false)
	case timeout:
		w.ConsoleMiss = consoleMiss{ID: run.ID, At: run.CreatedAt.UTC()}
		if last.ID != "" && run.CreatedAt.Sub(last.At) <= 5*time.Minute {
			a.Since = last.At
			notes = e.changeAlert(run.RoomID, now, a, true)
		}
	case probeFailed:
		a.Message = "游戏指令未收到结果，后续检查也未确认控制台可用。请查看游戏日志，避免重复操作。"
		notes = e.changeAlert(run.RoomID, now, a, true)
	}
	e.Worlds[run.WorldID] = w
	if err := s.saveLocked(run.RoomID, e, notes...); err != nil {
		log.Printf("[RoomProtection] save console status: %v", err)
	}
	s.mu.Unlock()
	s.flushNotices(run.RoomID)
}
