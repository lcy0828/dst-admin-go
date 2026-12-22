package roomcheck

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"dont/internal/chatlogs"
	"dont/internal/logstream"
	"dont/internal/rooms"
)

type trialLogs struct {
	calls int
	lines []logstream.Line
	count int
}

func (f *trialLogs) Room(id string) (rooms.Room, error) {
	return rooms.Room{ID: id, Managed: true, WorldCount: f.count}, nil
}
func (f *trialLogs) RoomChatSnapshot(_ context.Context, id string, _ int, _ string) (logstream.RoomSnapshot, error) {
	f.calls++
	return logstream.RoomSnapshot{RoomID: id, Available: 1, Worlds: []logstream.WorldSnapshot{{
		WorldID: "main", WorldRole: rooms.WorldRoleMaster, Snapshot: &logstream.Snapshot{FileName: "server_chat_log.txt", Lines: f.lines},
	}}}, nil
}

func TestTrialAcceptsOnlyCurrentPublicPlayerChat(t *testing.T) {
	logs := &trialLogs{}
	chat, err := chatlogs.NewService(logs, logs)
	if err != nil {
		t.Fatal(err)
	}
	s := NewInvitations(logs, chat)
	now := time.Now().UTC()
	s.now = func() time.Time { return now }
	ctx := t.Context()
	if item := s.External(ctx, "a"); item.Status != Unknown || logs.calls != 0 {
		t.Fatal("read chat without an invitation")
	}
	old, err := s.Create("a")
	if err != nil {
		t.Fatal(err)
	}
	current, err := s.Create("a")
	if err != nil || current.Code == old.Code || current.AttemptID == "" || current.AttemptID == old.AttemptID || len(current.Code) != 16 || current.ExpiresAt.Sub(now) != 10*time.Minute {
		t.Fatal("challenge not rotated")
	}
	other, err := s.Create("b")
	if err != nil || current.Code == other.Code {
		t.Fatal("challenge reused")
	}
	for i, body := range []string{
		"[Say] (KU_TEST) Guest: " + old.Code,
		"[Say] (KU_TEST) Guest: " + other.Code,
		"[Whisper] (KU_TEST) Guest: " + current.Code,
		"[Announcement] " + current.Code,
		"[Say] (system) Server: " + current.Code,
		"[Say] (KU_TEST) Guest: hello " + current.Code,
	} {
		logs.lines = append(logs.lines, logstream.Line{Cursor: int64(i + 1), Text: "[00:00:01]: " + body})
	}
	if item := s.External(ctx, "a"); item.Status != Unknown || item.AttemptID != current.AttemptID {
		t.Fatal("wrong room, stale code, whisper or announcement accepted")
	}
	logs.lines = append(logs.lines, logstream.Line{Cursor: 7, Text: "[00:00:02]: [Say] (KU_TEST) Guest: " + current.Code})
	result := s.External(ctx, "a")
	if result.Status != Pass || result.AttemptID != current.AttemptID || result.ObservedAt == nil || !result.ObservedAt.Equal(now) || result.Action != "share" {
		t.Fatal("valid chat not confirmed")
	}
	raw, _ := json.Marshal(result)
	if strings.Contains(string(raw), current.Code) || strings.Contains(string(raw), "KU_") {
		t.Fatal("private information in diagnostic result")
	}
	if s.External(ctx, "a").Status != Pass || logs.calls != 2 {
		t.Fatal("unnecessary re-read")
	}
	now = current.ExpiresAt
	if item := s.External(ctx, "a"); item.Status != Unknown || item.AttemptID != "" || logs.calls != 2 {
		t.Fatal("expired challenge retained")
	}
	if _, err = s.Create("a"); err != nil {
		t.Fatal(err)
	}
	s.ForgetRoom("a")
	if item := s.External(ctx, "a"); item.Status != Unknown || item.AttemptID != "" || logs.calls != 2 {
		t.Fatal("removed room kept invitation")
	}
	logs.count = maxWorlds + 1
	if _, err = s.Create("a"); !errors.Is(err, ErrInvitationLimit) {
		t.Fatal("oversized room allowed")
	}
}
