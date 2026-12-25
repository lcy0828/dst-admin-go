package modupdates

import (
	"context"
	"strings"
	"testing"
	"time"

	"dont/internal/players"
)

func (f *updateTestFixture) changeMode(t *testing.T, prepare, apply bool) Overview {
	t.Helper()
	p, err := f.store.Policy("room")
	if err != nil {
		t.Fatal(err)
	}
	view, err := f.service.UpdatePolicy("room", PolicyInput{
		ExpectedRevision: p.Revision, AutoCheck: true, AutoPrepare: prepare, ApplyWhenEmpty: apply,
		GameAnnouncement: true, CheckIntervalMinutes: 60, EmptyGraceSeconds: 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	return view
}

func TestCheckCompletingAfterPauseCannotRearmAutomaticApply(t *testing.T) {
	for _, action := range []DueAction{DueCheck, DueCheckOnly} {
		t.Run(string(action), func(t *testing.T) {
			f := newUpdateTestFixture(t)
			f.enableAutomatic(t)
			v, err := f.service.check(context.Background(), "room", "setup", true)
			if err != nil || v.Status != StatusScheduled {
				t.Fatal(v, err)
			}
			f.catalog.checkStarted = make(chan struct{})
			f.catalog.checkContinue = make(chan struct{})
			func() {
				defer close(f.catalog.checkContinue)
				if _, err := f.service.submitChecked("room", action, ApplyRequest{}, action == DueCheck); err != nil {
					t.Fatal(err)
				}
				select {
				case <-f.catalog.checkStarted:
				case <-time.After(3 * time.Second):
					t.Fatal("check did not start")
				}
				f.changeMode(t, false, false)
			}()
			waitForUpdateJobs(t, f.service.jobs)
			state, err := f.store.State("room")
			if err != nil || state.Status != StatusPrepared || state.PreparedAt == nil || state.EmptySince != nil || state.NextActionAt != nil {
				t.Fatalf("late check restored a paused restart: %+v %v", state, err)
			}
			// On upgrade, a stale deadline can exist even before the first write.
			state.NextActionAt = &f.now
			if _, err := f.store.SaveState(state); err != nil {
				t.Fatal(err)
			}
			due, next, err := f.store.Schedule(f.now)
			if err != nil || len(due) != 0 || next == nil || !next.Equal(f.now.Add(time.Hour)) {
				t.Fatalf("disabled application scheduled: %+v %v %v", due, next, err)
			}
			due, _, err = f.store.Schedule(*next)
			if err != nil || len(due) != 1 || due[0].Action != DueCheck {
				t.Fatal("expected only the next check", due, err)
			}
		})
	}
}

func TestChangingPolicyDuringPresenceCheckPreventsDownloadAndAnnouncement(t *testing.T) {
	for _, online := range []int{0, 1} {
		f := newUpdateTestFixture(t)
		f.enableAutomatic(t)
		announcer := &updateTestAnnouncer{}
		f.service.ConfigureAnnouncer(announcer)
		f.service.ConfigureOnlineCounter(maintenanceCounter(func(context.Context, string) (int, error) {
			f.changeMode(t, false, false)
			return online, nil
		}))
		state, err := f.service.check(context.Background(), "room", "check", true)
		if err != nil || len(f.catalog.updateCalls) != 0 || announcer.calls != 0 || state.Status != StatusAvailable {
			t.Fatalf("ignored policy change: %+v %v", state, err)
		}
	}
}

func TestAutomaticDownloadRechecksPolicyBeforeRuntimeWrite(t *testing.T) {
	f := newUpdateTestFixture(t)
	f.enableAutomatic(t)
	original, err := f.store.Policy("room")
	if err != nil {
		t.Fatal(err)
	}
	f.service.ConfigureObserver(func(v State) {
		if v.Status == StatusPreparing && v.PendingUpdate != nil {
			f.service.ConfigureObserver(nil)
			f.changeMode(t, false, false)
		}
	})
	state, err := f.service.check(context.Background(), "room", "check", true)
	if err != nil || state.policyRevision == original.Revision || state.PendingUpdate != nil || state.Status != StatusAvailable ||
		len(f.catalog.updateCalls) != 0 || f.restarter.calls != 0 {
		t.Fatal("changed policy allowed download", state, err)
	}
}

func TestDownloadOnlyNoticeAndSwitchingBackToAutomatic(t *testing.T) {
	f := newUpdateTestFixture(t)
	f.changeMode(t, true, false)
	f.presence.values = []players.PresenceSnapshot{{Fresh: true, Online: 1}}
	var messages []string
	f.service.ConfigureAnnouncer(AnnounceFunc(func(_ context.Context, _, message, _ string) error {
		messages = append(messages, message)
		return nil
	}))
	check := func() {
		t.Helper()
		state, err := f.service.check(context.Background(), "room", "check", true)
		if err != nil || state.Status != StatusWaitingForPlayers || len(f.catalog.updateCalls) != 0 || f.restarter.calls != 0 {
			t.Fatal(state, err)
		}
	}
	check()
	check()
	if len(messages) != 1 || !strings.Contains(messages[0], "手动重启") || strings.Contains(messages[0], "更新并重启") {
		t.Fatalf("misleading or repeated download-only notice: %v", messages)
	}
	f.changeMode(t, true, true)
	check()
	if len(messages) != 2 || !strings.Contains(messages[1], "更新并重启") {
		t.Fatalf("missing new restart notice: %v", messages)
	}
}

func TestPolicyAndStateAreCommittedTogether(t *testing.T) {
	f := newUpdateTestFixture(t)
	f.enableAutomatic(t)
	before, err := f.service.Overview("room")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.Exec("CREATE TRIGGER reject_checkpoint BEFORE UPDATE ON " + f.store.stateTable +
		" BEGIN SELECT RAISE(ABORT, 'simulated write failure'); END").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.UpdatePolicy("room", PolicyInput{ExpectedRevision: before.Policy.Revision,
		EmptyGraceSeconds: 60, CheckIntervalMinutes: 5}); err == nil {
		t.Fatal("expected a failed settings write")
	}
	after, err := f.service.Overview("room")
	if err != nil || after.Policy.Revision != before.Policy.Revision || !after.Policy.canApply() || after.State.NextCheckAt == nil {
		t.Fatal("partially saved settings", after, err)
	}
}
