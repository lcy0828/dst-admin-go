package modupdates

import (
	"context"
	"errors"
	"testing"
	"time"

	"dont/internal/maintenance"
	"dont/internal/mods"
	"dont/internal/players"
	"github.com/jinzhu/gorm"
)

func TestScheduledHistoryIsBoundedAndSeparateFromManualJobs(t *testing.T) {
	f := newUpdateTestFixture(t)
	f.enableAutomatic(t)
	read := func() []AutomationAttempt {
		t.Helper()
		overview, err := f.service.Overview("room")
		if err != nil {
			t.Fatal(err)
		}
		return overview.State.RecentAutomation
	}
	attempt := func(action DueAction, want string) {
		t.Helper()
		f.now = f.now.Add(5 * time.Minute)
		if _, err := f.service.submitChecked("room", action, ApplyRequest{}, true); err != nil {
			t.Fatal(err)
		}
		waitForUpdateJobs(t, f.service.jobs)
		entries := read()
		if len(entries) == 0 || entries[0].Result != want || entries[0].Action != action || !entries[0].FinishedAt.Equal(f.now) {
			t.Fatalf("expected %s, got %+v", want, entries)
		}
	}
	f.presence.values = []players.PresenceSnapshot{{Fresh: true, Online: 2}}
	attempt(DueCheck, "waiting_for_players")
	f.presence.values = []players.PresenceSnapshot{{Fresh: false}}
	attempt(DueCheck, "presence_unknown")
	f.presence.values = nil
	attempt(DueCheck, "scheduled")
	attempt(DueApply, "loaded")
	if f.restarter.calls != 1 {
		t.Fatalf("restarts: %d", f.restarter.calls)
	}
	if _, err := f.service.SubmitCheck("room"); err != nil {
		t.Fatal(err)
	}
	waitForUpdateJobs(t, f.service.jobs)
	entries := read()
	if len(entries) != 3 || entries[0].Result != "loaded" || entries[1].Result != "scheduled" || entries[2].Result != "presence_unknown" {
		t.Fatalf("unexpected history %+v", entries)
	}
	if err := f.store.Migrate(); err != nil {
		t.Fatal(err)
	}
	if state, err := NewStore(f.db, "test_").State("room"); err != nil || len(state.RecentAutomation) != 3 {
		t.Fatal("history not durable", err)
	}
	if state, err := f.store.State("other"); err != nil || len(state.RecentAutomation) != 0 {
		t.Fatal("cross-room history", err)
	}
	f.catalog.checkSummary = &mods.ModUpdateCheck{Complete: true}
	attempt(DueCheck, "up_to_date")
	f.catalog.checkSummary.Complete = false
	attempt(DueCheck, "unconfirmed")
	f.catalog.checkErr = errors.New("upstream error")
	attempt(DueCheck, "failed")
}

func TestAutomationResultDoesNotInferSuccess(t *testing.T) {
	for _, tc := range []struct {
		state State
		err   error
		want  string
	}{
		{State{Status: StatusIdle}, nil, "unconfirmed"},
		{State{Status: StatusLoaded}, context.Canceled, "canceled"},
		{State{Status: StatusBlocked}, maintenance.ErrPlayersOnline, "waiting_for_players"},
		{State{Status: StatusBlocked}, maintenance.ErrPresenceUnavailable, "presence_unknown"},
		{State{Status: StatusPrepared}, nil, "prepared"},
		{State{Status: StatusScheduled}, errors.New("update failed"), "failed"},
	} {
		if result := automaticResult(tc.state, tc.err); result != tc.want {
			t.Fatalf("got %s want %s", result, tc.want)
		}
	}
}

func TestRoomReplacementDiscardsAutomaticStateAndLateResults(t *testing.T) {
	f := newUpdateTestFixture(t)
	f.enableAutomatic(t)
	// Simulate the first read after upgrading a database without room epochs.
	if err := f.db.Table(f.store.stateTable).Where("room_id = ?", "room").UpdateColumn("room_epoch", nil).Error; err != nil {
		t.Fatal(err)
	}
	old, err := f.store.State("room")
	if err != nil {
		t.Fatal(err)
	}
	old.Status = StatusPrepared
	old.PreparedAt = &f.now
	old, err = f.store.SaveState(old)
	if err != nil {
		t.Fatal(err)
	}
	rollback := errors.New("catalog unchanged")
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		if e := f.store.RemoveRoom(tx, "room"); e != nil {
			return e
		}
		return rollback
	}); !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	if view, err := f.service.Overview("room"); err != nil || !view.Policy.AutoCheck || view.State.PreparedAt == nil {
		t.Fatal("room settings lost on rollback")
	}
	if err := f.db.Transaction(func(tx *gorm.DB) error { return f.store.RemoveRoom(tx, "room") }); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.SaveState(old); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("late state accepted: %v", err)
	}
	if view, err := f.service.Overview("room"); err != nil || view.Policy.AutoCheck || view.State.PreparedAt != nil || len(view.State.RecentAutomation) != 0 {
		t.Fatal("retired room settings inherited")
	}
	f.enableAutomatic(t)
	if _, err := f.store.SaveState(old); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("late state accepted after reuse: %v", err)
	}
	if err := f.store.recordAttempt(old, AutomationAttempt{Action: DueApply, Result: "loaded", FinishedAt: f.now}); err == nil {
		t.Fatal("late result written into replacement room")
	}
	if state, err := f.store.State("room"); err != nil || state.PreparedAt != nil || len(state.RecentAutomation) != 0 {
		t.Fatal("old plan restored after reuse")
	}
}

func TestPausingAutomationWhileOnlineDoesNotClaimDownload(t *testing.T) {
	f := newUpdateTestFixture(t)
	f.enableAutomatic(t)
	f.presence.values = []players.PresenceSnapshot{{Fresh: true, Online: 1}}
	if _, err := f.service.check(context.Background(), "room", "job", true); err != nil {
		t.Fatal(err)
	}
	policy, err := f.store.Policy("room")
	if err != nil {
		t.Fatal(err)
	}
	result, err := f.service.UpdatePolicy("room", PolicyInput{AutoCheck: true, AutoPrepare: false, CheckIntervalMinutes: 15, EmptyGraceSeconds: 60, ExpectedRevision: policy.Revision})
	if err != nil || result.State.Status != StatusAvailable || result.State.NextActionAt != nil || result.State.PreparedAt != nil {
		t.Fatalf("unexpected disabled state: %+v, %v", result, err)
	}
}
