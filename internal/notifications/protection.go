package notifications

import (
	"fmt"
	"log"

	"dont/internal/roomprotection"
)

// Use the existing durable room feed and alert channels. Never expose log
// excerpts, node identifiers, command strings or credentials to subscribers.
func (s *Service) ObserveProtection(n roomprotection.Notice) {
	if err := s.DeliverProtection(n); err != nil {
		log.Printf("[Notifications] record protection event: %v", err)
	}
}

// DeliverProtection acknowledges only after both the room feed and subscribed
// delivery queues have accepted the same stable event. Both writes are idempotent.
func (s *Service) DeliverProtection(n roomprotection.Notice) error {
	status := "observed"
	switch {
	case n.Severity == "info":
		status = "recovered"
	case n.Severity == "error":
		status = "failed"
	case n.Code == "unexpected_exit" || n.Code == "host_reboot" || n.Code == "start_failed":
		status = "running"
	}
	message := n.Message
	// Capacity text in older records may contain a hostname or a reading
	// that changed while the notification was queued. Keep those in the panel.
	switch n.Code {
	case "disk_low":
		message = "磁盘可用空间持续偏低，请在面板查看最新读数。"
		if status == "recovered" {
			message = "磁盘可用空间已恢复。"
		}
	case "memory_low":
		message = "可用内存持续偏低，请在面板查看最新读数。"
		if status == "recovered" {
			message = "可用内存已恢复。"
		}
	}
	if n.WorldName != "" {
		message = noticeWorldName(n.WorldName) + " · " + message
	}
	id := fmt.Sprintf("protection:%s:%s:%d:%s", worldNoticeKey(n.RoomID, n.WorldID), n.Code, n.At.UnixNano(), status)
	if n.RuntimeExitID != 0 && n.Code == "unexpected_exit" && n.Severity == "error" {
		// Retain both categories in the feed (kind + id), but deliver a single
		// alert per channel (channel + id) even for a dual subscription.
		id = fmt.Sprintf("runtime:%d", n.RuntimeExitID)
	}
	_, err := s.emit(Event{ID: id, SchemaVersion: 1,
		Kind: "runtime.alert", Category: "alerts", RoomID: n.RoomID, Title: n.Title, Message: message, Status: status, Severity: n.Severity, OccurredAt: n.At,
		Facts: &Facts{WorldID: n.WorldID, WorldName: n.WorldName, Source: "runtime_protection", Code: n.Code}}, "", false)
	return err
}
