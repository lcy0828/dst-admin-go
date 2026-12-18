package notifications

import (
	"strings"
	"testing"
	"time"

	"dont/internal/roomprotection"
	"dont/internal/runtimeaudit"
)

func TestProtectionFactsUseExistingRoomAlertFeed(t *testing.T) {
	s, _, _ := fixture(t)
	note := roomprotection.Notice{RoomID: "example", WorldID: "cave", WorldName: "Caves", At: time.Now().UTC(), Code: "unexpected_exit", Title: "准备自动恢复", Message: "等待再次检查。", Severity: "warning"}
	s.ObserveProtection(note)
	s.ObserveProtection(note)
	note.Code, note.Severity, note.Message = "recovered", "info", "已确认世界加载完成。"
	s.ObserveProtection(note)
	feed, err := s.RoomFeed("example", "", "runtime.alert", 5, false)
	if err != nil || len(feed.Items) != 2 {
		t.Fatalf("alert facts %+v %v", feed, err)
	}
	start, done := feed.Items[0], feed.Items[1]
	if start.Category != "alerts" || start.Status != "running" || start.Message != "洞穴 · 等待再次检查。" || start.Facts == nil || start.Facts.Code != "unexpected_exit" || done.Status != "recovered" {
		t.Fatalf("bad notification %+v", feed)
	}
	if len(roomNotices(t, s, "other")) != 0 {
		t.Fatal("cross-room notification")
	}
}

func TestProtectionNoticesDoNotForwardStoredNodeNamesOrOldMeasurements(t *testing.T) {
	s, _, _ := fixture(t)
	for _, code := range []string{"memory_low", "disk_low"} {
		for _, severity := range []string{"warning", "info"} {
			n := roomprotection.Notice{RoomID: "example", WorldID: "cave", WorldName: "Caves", Code: code, Severity: severity, At: time.Now().UTC(), Title: "运行提醒", Message: "private-node.invalid · 128 MiB"}
			if err := s.DeliverProtection(n); err != nil {
				t.Fatal(err)
			}
		}
	}
	feed, err := s.RoomFeed("example", "", "runtime.alert", 5, false)
	if err != nil || len(feed.Items) != 4 {
		t.Fatalf("feed: %+v %v", feed, err)
	}
	for _, item := range feed.Items {
		if strings.Contains(item.Message, "private-node") || strings.Contains(item.Message, "128 MiB") || !strings.HasPrefix(item.Message, "洞穴 · ") || (item.Status == "recovered") != strings.Contains(item.Message, "已恢复") {
			t.Fatalf("bad public alert: %+v", item)
		}
	}
}

func TestProtectionRetryRepairsFeedOrDeliveryWithoutDuplicates(t *testing.T) {
	for _, target := range []string{"feed", "delivery"} {
		t.Run(target, func(t *testing.T) {
			s, store, _ := fixture(t)
			if _, err := s.Save("", webhookInput("https://example.com/notice")); err != nil {
				t.Fatal(err)
			}
			table := store.channelsTable + "_event"
			if target == "delivery" {
				table = store.deliveriesTable
			}
			if err := store.db.Exec("CREATE TRIGGER fail_once BEFORE INSERT ON " + table + " BEGIN SELECT RAISE(ABORT, 'test failure'); END").Error; err != nil {
				t.Fatal(err)
			}
			n := roomprotection.Notice{RoomID: "example", WorldID: "Master", Code: "disk_low", At: time.Now().UTC(), Severity: "warning", Title: "运行提醒", Message: "可用磁盘空间不足。"}
			if err := s.DeliverProtection(n); err == nil {
				t.Fatal("failed write incorrectly acknowledged")
			}
			if err := store.db.Exec("DROP TRIGGER fail_once").Error; err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := s.DeliverProtection(n); err != nil {
					t.Fatal(err)
				}
			}
			page, err := s.RoomFeed(n.RoomID, "", "runtime.alert", 10, false)
			if err != nil || len(page.Items) != 1 {
				t.Fatalf("wrong feed after retry: %+v %v", page, err)
			}
			items, total, err := s.History(10, 0)
			if err != nil || total != 1 || items[0].Event.ID != page.Items[0].ID {
				t.Fatalf("wrong deliveries after retry: %+v %v", items, err)
			}
		})
	}
}

func TestProtectionCrashDeliversOncePerChannelAndKeepsBothSubscriptions(t *testing.T) {
	s, _, _ := fixture(t)
	for _, kinds := range [][]string{{"room.operation"}, {"runtime.alert"}, {"room.operation", "runtime.alert"}} {
		in := webhookInput("https://example.com/notice")
		in.Events = kinds
		if _, err := s.Save("", in); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Now().UTC()
	s.ObserveRuntime(runtimeaudit.Event{ID: 42, RoomID: "example", WorldID: "Master", Type: runtimeaudit.EventUnexpectedExit, OccurredAt: at})
	n := roomprotection.Notice{RuntimeExitID: 42, RoomID: "example", WorldID: "Master", Code: "unexpected_exit", At: at.Add(time.Second), Severity: "error", Title: "世界异常停止", Message: "请检查世界状态。"}
	if err := s.DeliverProtection(n); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"room.operation", "runtime.alert"} {
		page, err := s.RoomFeed("example", "", kind, 10, false)
		if err != nil || len(page.Items) != 1 || page.Items[0].ID != "runtime:42" || page.Items[0].Kind != kind {
			t.Fatalf("missing %s: %+v %v", kind, page, err)
		}
	}
	items, total, err := s.History(10, 0)
	if err != nil || total != 3 {
		t.Fatalf("expected one per channel: %+v %v", items, err)
	}
	channels := map[string]bool{}
	for _, item := range items {
		channels[item.ChannelID] = true
	}
	if len(channels) != 3 {
		t.Fatal(items)
	}
	n.Severity = "warning"
	n.Title = "准备自动恢复"
	if err := s.DeliverProtection(n); err != nil {
		t.Fatal(err)
	}
	if _, total, err = s.History(10, 0); err != nil || total != 5 {
		t.Fatal("distinct recovery steps must still be delivered", total, err)
	}
}
