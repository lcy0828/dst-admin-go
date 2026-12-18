package roomprotection

import (
	"errors"
	"strings"
	"testing"
	"time"

	"dont/internal/runtimeaudit"
)

func TestProtectionNoticesRetryAcrossRestartAndPauseWhenDisabled(t *testing.T) {
	f := newFixture(t)
	f.setup(Settings{Alerts: true})
	s := f.service
	var failed []Notice
	s.ConfigureDelivery(func(n Notice) error {
		failed = append(failed, n)
		return errors.New("feed temporarily unavailable")
	})
	s.Action(runtimeaudit.Event{RoomID: "r", WorldID: "Caves", ID: 41, Type: runtimeaudit.EventUnexpectedExit, OccurredAt: f.now.Add(time.Second)})
	f.stop("Caves")
	f.tick()
	s.flushNotices("r")
	if len(failed) != 1 || failed[0].RuntimeExitID != 41 || failed[0].Severity != "error" {
		t.Fatalf("expected a single correlated failure before retry delay: %+v", failed)
	}
	f.setup(Settings{})
	f.reload()
	f.service.flushNotices("r")
	if len(f.notices) != 0 {
		t.Fatal("disabled room retried")
	}
	f.setup(Settings{Alerts: true})
	f.tick()
	f.reload()
	f.tick()
	if len(f.notices) != 1 || f.notices[0] != failed[0] {
		t.Fatalf("notice changed, disappeared or was redelivered: %+v", f.notices)
	}
}

func TestProtectionNoticesCommitWithStateAndDoNotCrossRoomReuse(t *testing.T) {
	f := newFixture(t)
	f.setup(Settings{Alerts: true})
	s := f.service
	if err := f.db.Exec("CREATE TRIGGER fail_notice BEFORE INSERT ON " + s.outbox.table + " BEGIN SELECT RAISE(ABORT, 'test failure'); END").Error; err != nil {
		t.Fatal(err)
	}
	f.stop("Caves")
	f.tick()
	if len(f.notices) != 0 || f.world(1).State != "watching" {
		t.Fatal("failed outbox insert committed a transition")
	}
	if err := f.db.Exec("DROP TRIGGER fail_notice").Error; err != nil {
		t.Fatal(err)
	}
	s.ConfigureDelivery(func(Notice) error { return errors.New("offline") })
	f.tick()
	if s.outbox.pending["r"] == nil || f.world(1).State != "blocked" {
		t.Fatal("transition was not recorded for retry")
	}
	s.ForgetRoom("r")
	f.reload()
	f.setup(Settings{Alerts: true})
	if len(f.notices) != 0 || len(f.service.outbox.pending) != 0 {
		t.Fatal("new room inherited an old notice")
	}
}

func TestProtectionNoticesBoundBacklogAndAcknowledgePartialBatch(t *testing.T) {
	f := newFixture(t)
	f.setup(Settings{Alerts: true})
	s := f.service
	notes := make([]Notice, maxPendingNotices+1)
	for i := range notes {
		notes[i] = Notice{RoomID: "r", Code: "memory_low", At: f.now.Add(time.Duration(i) * time.Second)}
	}
	s.mu.Lock()
	err := s.saveLocked("r", s.copyLocked("r"), notes...)
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	var delivered []Notice
	unavailable := true
	s.ConfigureDelivery(func(n Notice) error {
		if len(delivered) == 1 && unavailable {
			unavailable = false
			return errors.New("temporary failure")
		}
		delivered = append(delivered, n)
		return nil
	})
	s.flushNotices("r")
	f.tick()
	if len(delivered) != noticeBatch+1 || delivered[0] != notes[1] || delivered[1] != notes[2] {
		t.Fatalf("wrong retry or batch limit: %+v", delivered)
	}
	for range maxPendingNotices / noticeBatch {
		f.tick()
	}
	if len(delivered) != maxPendingNotices || len(s.outbox.pending) != 0 {
		t.Fatalf("not drained: %d", len(delivered))
	}
}

func TestProtectionReadingUpdatesWithoutRenotifying(t *testing.T) {
	e := newEntry()
	start := time.Now().UTC()
	for _, code := range []string{"memory_low", "disk_low"} {
		a := Alert{WorldID: "Master", Code: code, Message: "128 MiB"}
		if n := e.changeAlert("r", start, a, true); len(n) != 1 {
			t.Fatal(n)
		}
		a.Message = "32 MiB"
		if n := e.changeAlert("r", start.Add(time.Minute), a, true); len(n) != 0 {
			t.Fatal(n)
		}
		got := e.Active[alertKey(a)]
		if got.Message != a.Message || got.Since != start {
			t.Fatalf("stale reading or reset incident: %+v", got)
		}
		got.Message = "private-node.invalid"
		e.Active[alertKey(a)] = got
		if n := e.changeAlert("r", start.Add(2*time.Minute), a, false); len(n) != 1 || strings.Contains(n[0].Message, got.Message) {
			t.Fatalf("legacy name leaked: %+v", n)
		}
	}
}
