package roomprotection

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"dont/internal/automation"
	"dont/internal/distributedbackup"
	"dont/internal/jobs"
	"dont/internal/modupdates"
	"dont/internal/players"
	"dont/internal/rooms"
	"dont/internal/shards"
	"dont/internal/systemstatus"
	"dont/internal/worldstate"

	"github.com/jinzhu/gorm"
	_ "github.com/mattn/go-sqlite3"
)

type healthFixture struct {
	t          *testing.T
	now        time.Time
	checker    *HealthChecker
	targets    map[string]string
	nodes      map[string]systemstatus.NodeResource
	calls      []string
	automation *automation.Store
	backups    *distributedbackup.Store
	jobs       *jobs.Store
	mods       *modupdates.Store
	players    *players.Store
	worlds     *worldstate.Store
}

func (f *healthFixture) ObservedResources(_ context.Context, target string) (systemstatus.NodeResource, error) {
	f.calls = append(f.calls, target)
	node, ok := f.nodes[target]
	if !ok {
		return systemstatus.NodeResource{}, errors.New("unknown target")
	}
	if node.ObservedAt == nil {
		now := f.now
		node.ObservedAt = &now
	}
	return node, nil
}

func (f *healthFixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func newHealthFixture(t *testing.T) *healthFixture {
	t.Helper()
	db, err := gorm.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.DB().SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	const prefix = "health_"
	rs := rooms.NewStore(db, prefix)
	f := &healthFixture{
		t: t, now: time.Date(2030, 1, 8, 11, 30, 0, 0, time.UTC),
		automation: automation.NewStore(db, prefix), backups: distributedbackup.NewStore(db, prefix),
		jobs: jobs.NewStore(db, prefix), mods: modupdates.NewStore(db, prefix),
		players: players.NewStore(db, prefix), worlds: worldstate.NewStore(db, prefix),
		targets: map[string]string{"master": "local", "caves": "local"},
		nodes: map[string]systemstatus.NodeResource{"local": {
			TargetID: "local", Online: true,
			Disk:   systemstatus.DiskStatus{Available: true, TotalBytes: 64 << 30, AvailableBytes: 12 << 30},
			Memory: systemstatus.MemoryStatus{Available: true, TotalBytes: 4 << 30, AvailableBytes: 1 << 30},
		}},
	}
	for _, store := range []interface{ Migrate() error }{rs, f.automation, f.backups, f.jobs, f.mods, f.players, f.worlds} {
		f.must(store.Migrate())
	}
	f.must(rs.Adopt(rooms.Room{ID: "room", DirectoryName: "room"}))
	f.must(db.Table(prefix+"managed_room").Where("room_id = ?", "room").Update("adopted_at", f.now.Add(-time.Hour)).Error)
	created := f.now.Add(-48 * time.Hour)
	_, err = f.automation.CreateGroup(automation.Group{ID: "group", Name: "test", RoomID: "room", Enabled: true, CreatedAt: created, UpdatedAt: created})
	f.must(err)
	f.checker = NewHealthChecker(db, prefix, f)
	f.checker.now = func() time.Time { return f.now }
	return f
}

func (f *healthFixture) task(action automation.Action, schedule string, created time.Time) automation.Task {
	f.t.Helper()
	task, err := f.automation.CreateTask(automation.Task{
		ID: string(action), RoomID: "room", GroupID: "group", Name: string(action),
		Action: action, Schedule: schedule, Timezone: "Asia/Shanghai", Enabled: true,
		TimeoutSeconds: 60, CreatedAt: created, UpdatedAt: created,
	})
	f.must(err)
	return task
}

func (f *healthFixture) statuses(active bool) map[string]shards.RuntimeStatus {
	out := map[string]shards.RuntimeStatus{}
	paused := !active
	for world, target := range f.targets {
		out[world] = shards.RuntimeStatus{State: shards.RuntimeRunning, SessionExists: true, Paused: &paused, PlacementKey: target}
	}
	return out
}

func (f *healthFixture) check(ctx context.Context, active bool) ([]Alert, error) {
	report, err := f.checker.Check(ctx, "room", f.statuses(active))
	return report.alerts, err
}

func (f *healthFixture) expect(running bool, codes ...string) []Alert {
	f.t.Helper()
	alerts, err := f.check(context.Background(), running)
	if err != errHealthPending {
		f.must(err)
	}
	var actual []string
	for _, a := range alerts {
		actual = append(actual, a.Code)
		if a.Message == "" {
			f.t.Fatal("empty alert")
		}
	}
	slices.Sort(codes)
	slices.Sort(actual)
	if !slices.Equal(codes, actual) {
		f.t.Fatalf("expected %v, got %+v", codes, alerts)
	}
	return alerts
}

func TestHealthResourcesRequireDistinctSamplesAndDeduplicateAppliedNodes(t *testing.T) {
	f := newHealthFixture(t)
	node := f.nodes["local"]
	node.Memory.AvailableBytes = 250 << 20
	node.Disk.AvailableBytes = 1 << 30
	f.nodes["local"] = node
	first := f.now
	if alerts, err := f.check(context.Background(), true); err != errHealthPending || len(alerts) != 0 {
		t.Fatalf("first low reading was treated as definitive: %+v %v", alerts, err)
	}
	f.expect(true)
	f.now = f.now.Add(5 * time.Minute)
	alerts := f.expect(true, "disk_low", "memory_low")
	if len(f.calls) != 3 || alerts[0].WorldID != "caves" || alerts[0].Since != first {
		t.Fatalf("duplicate checks or unstable evidence: %+v / %v", alerts, f.calls)
	}
	node.Memory.AvailableBytes = 384 << 20
	node.Disk.AvailableBytes = 2 << 30
	f.nodes["local"] = node
	f.now = f.now.Add(5 * time.Minute)
	f.expect(true)
}

func TestHealthSplitRoomStaleOrMissingMetricsDoNotFallBack(t *testing.T) {
	f := newHealthFixture(t)
	f.targets["caves"] = "agent:remote"
	remote := f.nodes["local"]
	remote.TargetID = "agent:remote"
	remote.Memory.AvailableBytes = 50 << 20
	remote.Stale = true
	f.nodes[remote.TargetID] = remote
	checkUnknown := func() {
		t.Helper()
		if a, err := f.check(context.Background(), true); err == nil || len(a) != 0 {
			t.Fatalf("expected unknown, got %+v, %v", a, err)
		}
	}
	checkUnknown()
	remote.Stale, remote.Online = false, false
	f.nodes[remote.TargetID] = remote
	checkUnknown()
	remote.Online = true
	remote.Memory.AvailableBytes = 0
	f.nodes[remote.TargetID] = remote
	checkUnknown()
	remote.Memory.AvailableBytes = 50 << 20
	f.nodes[remote.TargetID] = remote
	f.now = f.now.Add(5 * time.Minute)
	f.expect(true)
	f.now = f.now.Add(5 * time.Minute)
	if alert := f.expect(true, "memory_low")[0]; alert.WorldID != "caves" {
		t.Fatalf("agent warning attributed to local: %+v", alert)
	}
	f.targets["master"] = ""
	count := len(f.calls)
	alerts, err := f.check(context.Background(), true)
	if err == nil || len(alerts) != 1 || alerts[0].WorldID != "caves" || !slices.Equal(f.calls[count:], []string{"agent:remote"}) {
		t.Fatalf("only the known placement should be checked: %+v %v %v", alerts, err, f.calls[count:])
	}
	f.targets["caves"] = ""
	count = len(f.calls)
	checkUnknown()
	if count != len(f.calls) {
		t.Fatal("empty placements must not enumerate nodes")
	}
}

func TestHealthBackupRequiresRecentRestorableSnapshot(t *testing.T) {
	f := newHealthFixture(t)
	f.expect(true)
	f.now = f.now.Add(24 * time.Hour)
	f.expect(false)
	f.expect(true, "backup_overdue")
	for i, b := range []distributedbackup.Set{
		{RoomID: "room", Status: distributedbackup.StatusVerified, Restorable: true, CreatedAt: f.now.Add(-36 * time.Hour), VerifiedAt: &f.now},
		{RoomID: "room", Status: distributedbackup.StatusVerified, Restorable: false, VerifiedAt: &f.now},
		{RoomID: "room", Status: distributedbackup.StatusVerified, Restorable: true},
		{RoomID: "room", Status: distributedbackup.StatusFailed, Restorable: true, VerifiedAt: &f.now},
		{RoomID: "other", Status: distributedbackup.StatusVerified, Restorable: true, VerifiedAt: &f.now},
	} {
		b.ID = fmt.Sprint(i)
		if b.CreatedAt.IsZero() {
			b.CreatedAt = f.now
		}
		_, err := f.backups.CreateSet(b, nil)
		f.must(err)
		f.expect(true, "backup_overdue")
	}
	_, err := f.backups.CreateSet(distributedbackup.Set{ID: "valid", RoomID: "room", Status: distributedbackup.StatusVerified, Restorable: true, CreatedAt: f.now, VerifiedAt: &f.now}, nil)
	f.must(err)
	f.expect(true)
}

func TestHealthMissedBackupRespectsTimezoneGraceAndDisabledGroup(t *testing.T) {
	f := newHealthFixture(t)
	f.task(automation.ActionBackupCreate, "0 0 20 * * *", f.now.Add(-time.Hour))
	f.expect(true)
	f.now = f.now.Add(44 * time.Minute) // 20:14 Shanghai
	f.expect(true)
	f.now = f.now.Add(2 * time.Minute)
	f.expect(true, "backup_missed")
	group, err := f.automation.Group("room", "group")
	f.must(err)
	group.Enabled = false
	_, err = f.automation.UpdateGroup(group, group.Revision)
	f.must(err)
	f.expect(true)
}

func TestHealthCollectionNeedsNewFailuresWhileActive(t *testing.T) {
	f := newHealthFixture(t)
	task := f.task(automation.ActionPlayerRefresh, "* * * * *", f.now.Add(-time.Hour))
	f.must(f.automation.RecordTaskExecution(task.ID, automation.RunFailed, f.now))
	f.expect(true)
	f.now = f.now.Add(5 * time.Minute)
	f.expect(true) // the same failure
	f.must(f.automation.RecordTaskExecution(task.ID, automation.RunFailed, f.now))
	f.expect(true, "collection_failed")
	f.now = f.now.Add(5 * time.Minute)
	f.must(f.automation.RecordTaskExecution(task.ID, automation.RunFailed, f.now))
	f.expect(false)
	f.now = f.now.Add(10 * time.Minute)
	if alerts, err := f.check(context.Background(), true); err != errHealthPending || len(alerts) != 0 {
		t.Fatalf("stale pre-pause failure should not confirm an incident or its resolution: %+v, %v", alerts, err)
	}
	f.must(f.automation.RecordTaskExecution(task.ID, automation.RunFailed, f.now))
	f.expect(true)
	f.now = f.now.Add(5 * time.Minute)
	f.must(f.automation.RecordTaskExecution(task.ID, automation.RunSucceeded, f.now))
	f.expect(true)
}

func TestHealthGameUpdatesRequireConsecutiveScheduledFailures(t *testing.T) {
	f := newHealthFixture(t)
	task := f.task(automation.ActionGameUpdateEmpty, "*/15 * * * *", f.now.Add(-time.Hour))
	for i, trigger := range []automation.Trigger{automation.TriggerSchedule, automation.TriggerManual, automation.TriggerSchedule, automation.TriggerSchedule} {
		run, err := f.automation.CreateRun(automation.Run{ID: fmt.Sprint(i), RoomID: "room", TaskID: task.ID, Action: task.Action, Trigger: trigger, Status: automation.RunRunning, CreatedAt: f.now})
		f.must(err)
		f.now = f.now.Add(time.Minute)
		f.must(f.automation.FinishRun(run.ID, automation.RunFailed, "", "", 0, f.now))
		if i == 3 {
			f.expect(true, "game_update_failed")
		} else {
			f.expect(true)
		}
	}
}

func TestHealthModUpdatesNeedBlockedStateAndEnabledPolicy(t *testing.T) {
	f := newHealthFixture(t)
	policy, err := f.mods.SavePolicy("room", modupdates.PolicyInput{AutoCheck: true})
	f.must(err)
	state := modupdates.State{RoomID: "room", Status: modupdates.StatusBlocked, ErrorCode: "MOD_UPDATE_CHECK_FAILED"}
	_, err = f.mods.SaveState(state)
	f.must(err)
	for i := 0; i < 2; i++ {
		job, _, err := f.jobs.Create("mod.update.check", "room", "", nil)
		f.must(err)
		_, _, err = f.jobs.MarkRunning(job.ID)
		f.must(err)
		_, _, err = f.jobs.Complete(job.ID, errors.New("unavailable"), false)
		f.must(err)
		if i == 0 {
			f.expect(true)
		}
	}
	f.expect(true, "mod_update_failed")
	state.ErrorCode = "PLAYER_PRESENCE_STALE"
	_, err = f.mods.SaveState(state)
	f.must(err)
	f.expect(true)
	state.ErrorCode = "MOD_UPDATE_CHECK_FAILED"
	_, err = f.mods.SaveState(state)
	f.must(err)
	_, err = f.mods.SavePolicy("room", modupdates.PolicyInput{ExpectedRevision: policy.Revision})
	f.must(err)
	f.expect(true)
}

func TestHealthPartialReadAndDormantRoomKeepUnverifiedAlerts(t *testing.T) {
	f := newHealthFixture(t)
	e := newEntry()
	check := func(running bool) ([]Notice, error) {
		report, err := f.checker.Check(context.Background(), "room", f.statuses(running))
		return e.healthNotices("room", f.now, report), err
	}
	node := f.nodes["local"]
	node.Memory.AvailableBytes = 64 << 20
	f.nodes["local"] = node
	if notes, err := check(true); err != errHealthPending || len(notes) != 0 {
		t.Fatalf("first low sample: %+v, %v", notes, err)
	}
	f.now = f.now.Add(5 * time.Minute)
	if notes, err := check(true); err != nil || len(notes) != 1 || notes[0].Code != "memory_low" {
		t.Fatalf("confirmed low memory: %+v, %v", notes, err)
	}
	f.now = f.now.Add(24 * time.Hour)
	observed := f.now.Add(-time.Hour)
	node.ObservedAt = &observed
	f.nodes["local"] = node
	if notes, err := check(true); err == nil || len(notes) != 1 || notes[0].Code != "backup_overdue" || len(e.Active) != 2 {
		t.Fatalf("stale metrics must not suppress confirmed alerts or clear old ones: %+v, %v", notes, err)
	}
	node.ObservedAt = nil
	f.nodes["local"] = node
	if notes, err := check(false); err != errHealthPending || len(notes) != 0 || len(e.Active) != 2 {
		t.Fatalf("fresh low reading after gap must not resolve an existing incident: %+v, %v", notes, err)
	}
	node.Memory.AvailableBytes = 1 << 30
	f.nodes["local"] = node
	if notes, err := check(false); err != nil || len(notes) != 1 || notes[0].Code != "memory_low" || len(e.Active) != 1 {
		t.Fatalf("only the recovered metric may clear while dormant: %+v, %v", notes, err)
	}
}

func TestHealthDisabledCollectorsAreSilent(t *testing.T) {
	f := newHealthFixture(t)
	task := f.task(automation.ActionPlayerRefresh, "* * * * *", f.now.Add(-time.Hour))
	task.Enabled = false
	_, err := f.automation.UpdateTask(task, task.Revision)
	f.must(err)
	for i := 0; i < 3; i++ {
		f.must(f.automation.RecordTaskExecution(task.ID, automation.RunFailed, f.now))
		if alerts, err := f.check(context.Background(), true); err != nil || len(alerts) != 0 {
			t.Fatalf("disabled collector produced evidence: %+v, %v", alerts, err)
		}
		f.now = f.now.Add(5 * time.Minute)
	}
	task.Enabled = true
	_, err = f.automation.UpdateTask(task, task.Revision)
	f.must(err)
	group, err := f.automation.Group("room", "group")
	f.must(err)
	group.Enabled = false
	_, err = f.automation.UpdateGroup(group, group.Revision)
	f.must(err)
	for i := 0; i < 2; i++ {
		f.must(f.automation.RecordTaskExecution(task.ID, automation.RunFailed, f.now))
		if alerts, err := f.check(context.Background(), true); err != nil || len(alerts) != 0 {
			t.Fatalf("paused group produced evidence: %+v, %v", alerts, err)
		}
		f.now = f.now.Add(5 * time.Minute)
	}
}

func TestHealthLongBackupIntervalAndCanceledRead(t *testing.T) {
	f := newHealthFixture(t)
	f.task(automation.ActionBackupCreate, "0 2 * * 0", f.now.Add(-time.Hour))
	f.now = f.now.Add(25 * time.Hour)
	f.expect(true)
	f.now = f.now.Add(7 * 24 * time.Hour)
	f.expect(true, "backup_missed")
	n := len(f.calls)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if a, err := f.check(ctx, true); !errors.Is(err, context.Canceled) || len(a) != 0 || n != len(f.calls) {
		t.Fatalf("canceled check should not read resources: %+v %v", a, err)
	}
}

func (f *healthFixture) observe(e *entry) []Notice {
	f.t.Helper()
	report, err := f.checker.Check(context.Background(), "room", f.statuses(true))
	if err != nil && !errors.Is(err, errHealthPending) {
		f.t.Fatal(err)
	}
	return e.healthNotices("room", f.now, report)
}

func TestHealthResourceRecoveryIndependentOfOtherChecks(t *testing.T) {
	f := newHealthFixture(t)
	e := newEntry()
	task := f.task(automation.ActionPlayerRefresh, "* * * * *", f.now.Add(-time.Hour))
	f.targets["caves"] = "agent:hidden\x00default"
	remote := f.nodes["local"]
	remote.TargetID, remote.Name = "agent:hidden", "private-node.example.invalid"
	remote.Disk.AvailableBytes = 1 << 30
	f.nodes[remote.TargetID] = remote
	local := f.nodes["local"]
	local.Memory.AvailableBytes = 128 << 20
	f.nodes["local"] = local
	for i := 0; i < 2; i++ {
		f.must(f.automation.RecordTaskExecution(task.ID, automation.RunFailed, f.now))
		notes := f.observe(e)
		if i == 1 && len(notes) != 3 {
			t.Fatalf("expected three confirmed alerts: %+v", notes)
		}
		for _, note := range notes {
			if strings.Contains(note.Message, "private-node") || strings.Contains(note.Message, "agent:") {
				t.Fatalf("public message leaked machine identity: %+v", note)
			}
		}
		f.now = f.now.Add(5 * time.Minute)
	}
	initial := e.Active["memory_low/master"].Since
	local.Memory.AvailableBytes = 32 << 20
	f.nodes["local"] = local
	if notes := f.observe(e); len(notes) != 0 || !strings.Contains(e.Active["memory_low/master"].Message, "32 MiB") || !e.Active["memory_low/master"].Since.Equal(initial) {
		t.Fatalf("repeated alert updated incorrectly: %+v %+v", notes, e.Active)
	}
	// A stale collector, unknown placement and unreadable local disk must
	// not prevent confirming the local node's memory recovery.
	f.now = f.now.Add(5 * time.Minute)
	f.targets["caves"] = ""
	local.Memory.AvailableBytes = 1 << 30
	local.Disk.Available = false
	f.nodes["local"] = local
	report, err := f.checker.Check(context.Background(), "room", f.statuses(true))
	notes := e.healthNotices("room", f.now, report)
	if err == nil || len(notes) != 1 || notes[0].Code != "memory_low" || len(e.Active) != 2 || e.Active["disk_low/caves"].Code == "" || e.Active["collection_failed/"].Code == "" {
		t.Fatalf("partial result resolved unrelated issues: %+v %+v %v", notes, e.Active, err)
	}
}

func TestHealthPartialPlacementStillDetectsLowMemory(t *testing.T) {
	f := newHealthFixture(t)
	f.targets["caves"] = ""
	node := f.nodes["local"]
	node.Memory.AvailableBytes = 128 << 20
	f.nodes["local"] = node
	e := newEntry()
	for i := 0; i < 2; i++ {
		report, err := f.checker.Check(context.Background(), "room", f.statuses(true))
		notes := e.healthNotices("room", f.now, report)
		if err == nil || len(notes) != i || i == 1 && notes[0].WorldID != "master" {
			t.Fatalf("partial check: %+v %v", notes, err)
		}
		f.now = f.now.Add(5 * time.Minute)
	}
	if !slices.Equal(f.calls, []string{"local", "local"}) {
		t.Fatalf("unexpected target lookups: %v", f.calls)
	}
}

func TestHealthGameRetryOnlySuccessResolves(t *testing.T) {
	f := newHealthFixture(t)
	e := newEntry()
	task := f.task(automation.ActionGameUpdateEmpty, "*/15 * * * *", f.now.Add(-time.Hour))
	for i, status := range []automation.RunStatus{automation.RunFailed, automation.RunFailed, automation.RunFailed, automation.RunSkipped, automation.RunCanceled, automation.RunSucceeded} {
		run, err := f.automation.CreateRun(automation.Run{ID: fmt.Sprint(i), RoomID: "room", TaskID: task.ID, Action: task.Action, Trigger: automation.TriggerSchedule, Status: automation.RunQueued, CreatedAt: f.now})
		f.must(err)
		if notes := f.observe(e); len(notes) != 0 {
			t.Fatalf("queued retry: %+v", notes)
		}
		f.must(f.automation.StartRun(run.ID, f.now))
		if notes := f.observe(e); len(notes) != 0 {
			t.Fatalf("running retry: %+v", notes)
		}
		f.now = f.now.Add(time.Minute)
		f.must(f.automation.FinishRun(run.ID, status, "", "", 0, f.now))
		notes := f.observe(e)
		if (len(notes) == 1) != (i == 1 || status == automation.RunSucceeded) || (len(e.Active) == 1) != (i >= 1 && status != automation.RunSucceeded) {
			t.Fatalf("step %d %s: %+v %+v", i, status, notes, e.Active)
		}
		f.now = f.now.Add(14 * time.Minute)
	}
}

func TestHealthModRetryOnlySuccessResolves(t *testing.T) {
	f := newHealthFixture(t)
	e := newEntry()
	_, err := f.mods.SavePolicy("room", modupdates.PolicyInput{AutoCheck: true})
	f.must(err)
	for i := 0; i < 4; i++ {
		job, _, err := f.jobs.Create("mod.update.check", "room", "", nil)
		f.must(err)
		if notes := f.observe(e); len(notes) != 0 {
			t.Fatalf("queued: %+v", notes)
		}
		_, _, err = f.jobs.MarkRunning(job.ID)
		f.must(err)
		_, err = f.mods.SaveState(modupdates.State{RoomID: "room", Status: modupdates.StatusChecking})
		f.must(err)
		if notes := f.observe(e); len(notes) != 0 {
			t.Fatalf("checking: %+v", notes)
		}
		state := modupdates.State{RoomID: "room", Status: modupdates.StatusBlocked, ErrorCode: "MOD_UPDATE_CHECK_FAILED"}
		failure := errors.New("offline")
		if i == 3 {
			state.Status, state.ErrorCode, failure = modupdates.StatusIdle, "", nil
		}
		_, err = f.mods.SaveState(state)
		f.must(err)
		if notes := f.observe(e); len(notes) != 0 {
			t.Fatalf("job still running: %+v", notes)
		}
		_, _, err = f.jobs.Complete(job.ID, failure, false)
		f.must(err)
		notes := f.observe(e)
		if (len(notes) == 1) != (i == 1 || i == 3) || (len(e.Active) == 1) != (i == 1 || i == 2) {
			t.Fatalf("step %d: %+v %+v", i, notes, e.Active)
		}
		f.now = f.now.Add(15 * time.Minute)
	}
}

func TestHealthUnknownPauseNeedsFreshLocalEvidence(t *testing.T) {
	f := newHealthFixture(t)
	task := f.task(automation.ActionPlayerRefresh, "* * * * *", f.now.Add(-time.Hour))
	f.now = f.now.Add(25 * time.Hour)
	statuses := f.statuses(false)
	master := statuses["master"]
	master.Paused = nil
	statuses["master"] = master
	setPlayer := func(world string, local bool) {
		at := f.now
		f.must(f.players.ReplaceWorldSnapshot("room", world, world, []players.Observation{{
			ID: "synthetic", Name: "test", LocalEntity: &local, GameplayState: players.GameplayStateAlive,
			Fields: players.FieldStates{"online": {Source: players.SourceRuntime, Status: players.FreshnessLive, ObservedAt: &at}},
		}}, at))
	}
	check := func(codes ...string) {
		t.Helper()
		report, err := f.checker.Check(context.Background(), "room", statuses)
		if err != errHealthPending {
			f.must(err)
		}
		var got []string
		for _, a := range report.alerts {
			got = append(got, a.Code)
		}
		if !slices.Equal(got, codes) {
			t.Fatalf("got %+v, expected %v", report.alerts, codes)
		}
	}
	check()
	setPlayer("caves", true)
	check() // Caves is known paused.
	f.now = f.now.Add(time.Minute)
	setPlayer("master", false)
	check() // Cluster-wide presence is insufficient.
	for i := 0; i < 2; i++ {
		f.now = f.now.Add(5 * time.Minute)
		setPlayer("master", true)
		f.must(f.automation.RecordTaskExecution(task.ID, automation.RunFailed, f.now))
		if i == 0 {
			check("backup_overdue")
		} else {
			check("backup_overdue", "collection_failed")
		}
	}
	f.must(f.players.MarkWorldStale("room", "master"))
	check()
	f.now = f.now.Add(time.Minute)
	setPlayer("master", true)
	f.now = f.now.Add(21 * time.Second)
	check()
	for i, progress := range []float64{0.2, 0.2, 0.3} {
		cycles := 1
		_, err := f.worlds.Append(worldstate.Snapshot{RoomID: "room", WorldID: "master", SessionID: "session", Cycles: &cycles, DayProgress: &progress, ObservedAt: f.now})
		f.must(err)
		if i < 2 {
			check()
		} else {
			check("backup_overdue")
		}
		f.now = f.now.Add(30 * time.Second)
	}
	f.now = f.now.Add(3 * time.Minute)
	check()
}

func TestHealthColocatedWorldLosingStatusDoesNotDuplicateOrOrphanMemoryAlert(t *testing.T) {
	f := newHealthFixture(t)
	e := newEntry()
	for world := range f.targets {
		e.Worlds[world] = tracking{Placement: "local\x00default"}
	}
	node := f.nodes["local"]
	node.Memory.AvailableBytes = 128 << 20
	f.nodes["local"] = node
	f.observe(e)
	f.now = f.now.Add(5 * time.Minute)
	if notes := f.observe(e); len(notes) != 1 || notes[0].WorldID != "caves" {
		t.Fatalf("initial: %+v", notes)
	}
	f.targets["caves"] = ""
	for i := 0; i < 2; i++ {
		f.now = f.now.Add(5 * time.Minute)
		if i == 1 {
			node.Memory.AvailableBytes = 1 << 30
			f.nodes["local"] = node
		}
		report, err := f.checker.Check(context.Background(), "room", f.statuses(true))
		notes := e.healthNotices("room", f.now, report)
		if err == nil || len(notes) != i || len(e.Active) != 1-i || i == 1 && notes[0].Severity != "info" {
			t.Fatalf("partial check %d: %+v %+v %v", i, notes, e.Active, err)
		}
	}
}
