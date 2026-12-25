package playeractivity

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestPersonalEventsFilterBeforeLimitAndKeepCoverage(t *testing.T) {
	s, _ := testService(t)
	now := time.Now().UTC().Truncate(time.Second)
	cursor, err := s.store.cursor("room", "world")
	if err != nil {
		t.Fatal(err)
	}
	var records []Event
	add := func(room, user, kind string, fields EventFields) {
		records = append(records, Event{
			ID: identity(fmt.Sprint(len(records))), RoomID: room, WorldID: "world",
			UserID: user, Name: "hidden-name", Kind: kind, SessionID: "hidden-session", Position: &Position{X: 100},
			OccurredAt: now.Add(-time.Duration(len(records)) * time.Second), Fields: fields,
		})
	}
	add("room", "", "collection.gap", nil)
	add("room", "", "collection.instance", nil)
	add("room", "KU_TEST", "collection.gap", nil)
	add("room", "KU_TEST", "unknown", nil)
	add("room", "KU_ELSE", "player.death", nil)
	add("other-room", "KU_TEST", "player.death", nil)
	for range 101 {
		add("room", "KU_TEST", "position", nil)
	}
	add("room", "KU_TEST", "action.harvest", EventFields{"count": 3, "quantity": 10, "targetPrefab": "sapling", "targetGuid": "hidden-guid", "targetUserID": "KU_ELSE"})
	add("room", "KU_TEST", "player.death", EventFields{"targetPrefab": "deerclops"})
	add("room", "KU_TEST", "combat.received", EventFields{"hits": 7, "count": 1, "targetPrefab": "KU_ELSE"})
	coverage := []recoveryRecord{
		{ID: identity("local"), RoomID: "room", WorldID: "world", State: "pending"},
		{ID: identity("other"), RoomID: "other-room", WorldID: "world", State: "expired"},
	}
	if err := s.store.ingestRecovery(cursor, records, coverage); err != nil {
		t.Fatal(err)
	}
	q := Query{UserID: "KU_TEST", Limit: 2}
	public, err := s.Events("room", q)
	if err != nil || len(public.Items) != 2 || public.Items[0].Kind != "collection.gap" || public.Items[1].Kind != "collection.instance" {
		t.Fatal(public, err)
	}
	page, err := s.PersonalEvents("room", q)
	if err != nil || len(page.Items) != 2 || !page.HasMore || page.NextCursor == "" || len(page.Coverage) != 1 ||
		page.Coverage[0].Complete || page.Coverage[0].PendingSegments != 1 || page.Coverage[0].UnavailableRanges != 0 {
		t.Fatal(page, err)
	}
	if e := page.Items[0]; e.Kind != "action.harvest" || e.Fields["count"] != float64(3) || e.Fields["targetPrefab"] != "sapling" || len(e.Fields) != 2 || e.Position != nil {
		t.Fatal(e)
	}
	if e := page.Items[1]; e.Kind != "player.death" || e.Fields["targetPrefab"] != "deerclops" || e.RoomID != "room" || e.UserID != q.UserID {
		t.Fatal(e)
	}
	raw, err := json.Marshal(page)
	if err != nil || strings.Contains(string(raw), "hidden") || strings.Contains(string(raw), "KU_ELSE") {
		t.Fatal("personal page contains private metadata", err)
	}
	q.Before = page.NextCursor
	if _, err := s.Events("room", q); err != ErrInvalid {
		t.Fatal("personal cursor accepted in public activity", err)
	}
	second, err := s.PersonalEvents("room", q)
	if err != nil || second.HasMore || len(second.Items) != 1 || second.Items[0].Fields["hits"] != float64(7) || len(second.Items[0].Fields) != 1 {
		t.Fatal(second, err)
	}
	q.UserID = "KU_ELSE"
	if _, err := s.PersonalEvents("room", q); err != ErrInvalid {
		t.Fatal("cross-player cursor accepted", err)
	}
	q = Query{UserID: "KU_TEST", Kind: "player.death", Limit: 1}
	deaths, err := s.PersonalEvents("room", q)
	if err != nil || deaths.HasMore || len(deaths.Items) != 1 || deaths.Items[0].ID != page.Items[1].ID || deaths.Coverage[0].Complete {
		t.Fatal(deaths, err)
	}
	q.From = now.Add(-time.Minute)
	if empty, err := s.PersonalEvents("room", q); err != nil || len(empty.Items) != 0 || len(empty.Coverage) != 1 || empty.Coverage[0].Complete {
		t.Fatal(empty, err)
	}
}

func TestPersonalEventsRequireScopedAndConsistentIdentity(t *testing.T) {
	s, _ := testService(t)
	for _, q := range []Query{{}, {UserID: " "}, {UserID: "KU_TEST", Kind: "position"}, {UserID: "KU_TEST", Kind: "collection."}, {UserID: "KU_TEST", Projection: "compact"}} {
		if _, err := s.PersonalEvents("room", q); err != ErrInvalid {
			t.Fatal(q, err)
		}
	}
	row := eventRecord{ID: identity("row"), RoomID: "room", WorldID: "world", UserID: "KU_TEST", Kind: "player.death", OccurredAt: time.Now().UTC()}
	body := Event{ID: row.ID, RoomID: row.RoomID, WorldID: row.WorldID, UserID: "KU_ELSE", Kind: row.Kind, OccurredAt: row.OccurredAt}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	row.Value = string(raw)
	if err := s.store.db.Table(s.store.events).Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	if page, err := s.PersonalEvents("room", Query{UserID: row.UserID}); err != ErrInvalid || len(page.Items) != 0 {
		t.Fatal(page, err)
	}
}
