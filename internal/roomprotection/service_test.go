package roomprotection

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"dont/internal/console"
	"dont/internal/jobs"
	"dont/internal/logstream"
	"dont/internal/roomops"
	"dont/internal/rooms"
	"dont/internal/runtimeaudit"
	"dont/internal/shards"
	"github.com/jinzhu/gorm"
	_ "github.com/mattn/go-sqlite3"
)

type testCatalog struct{ worlds []rooms.World }

func (c testCatalog) Room(string) (rooms.Room, error) {
	return rooms.Room{ID: "r", DirectoryName: "Room", Managed: true, ControlAvailable: true}, nil
}
func (c testCatalog) List() ([]rooms.Room, error)          { r, _ := c.Room(""); return []rooms.Room{r}, nil }
func (c testCatalog) Worlds(string) ([]rooms.World, error) { return c.worlds, nil }
func (c testCatalog) World(_, id string) (rooms.World, error) {
	for _, w := range c.worlds {
		if w.ID == id {
			return w, nil
		}
	}
	return rooms.World{}, rooms.ErrWorldNotFound
}

type testRuntime struct {
	mu      sync.Mutex
	samples map[string]shards.RuntimeStatus
	starts  map[string]int
	fail    bool
}

func (r *testRuntime) Status(_ context.Context, _, world string) (shards.RuntimeStatus, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.samples[world]
	if !ok {
		return st, errors.New("unavailable")
	}
	return st, nil
}
func (r *testRuntime) Start(_ context.Context, _, world string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.starts[world]++
	if r.fail {
		return errors.New("load failed")
	}
	st := r.samples[world]
	st.State, st.SessionExists = shards.RuntimeRunning, true
	r.samples[world] = st
	return nil
}
func (r *testRuntime) Stop(context.Context, string, string) error {
	panic("guard should never stop worlds")
}
func (r *testRuntime) IsRunning(ctx context.Context, room, world string) (bool, error) {
	st, err := r.Status(ctx, room, world)
	return running(st), err
}

type testLogs struct{}

func (testLogs) SnapshotContext(context.Context, string, string, int, string) (logstream.Snapshot, error) {
	return logstream.Snapshot{Lines: []logstream.Line{{Text: "normal"}, {Text: "Error: password=example-placeholder"}, {Text: "stack traceback"}}}, nil
}

type fixture struct {
	t       *testing.T
	now     time.Time
	db      *gorm.DB
	tasks   *jobs.Service
	catalog testCatalog
	runtime *testRuntime
	service *Service
	notices []Notice
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db, err := gorm.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.DB().SetMaxOpenConns(1)
	db.LogMode(false)
	t.Cleanup(func() { db.Close() })
	store := jobs.NewStore(db, "p_")
	if err = store.Migrate(); err != nil {
		t.Fatal(err)
	}
	tasks, err := jobs.NewService(store, jobs.NewBroker())
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, now: time.Now().UTC(), db: db, tasks: tasks, runtime: &testRuntime{starts: map[string]int{}, samples: map[string]shards.RuntimeStatus{}}}
	for _, id := range []string{"Master", "Caves"} {
		w := rooms.World{ID: id, RoomID: "r", Name: id, DirectoryName: id, IsMaster: id == "Master", Role: rooms.WorldRoleCaves}
		if w.IsMaster {
			w.Role = rooms.WorldRoleMaster
		}
		f.catalog.worlds = append(f.catalog.worlds, w)
		f.runtime.samples[id] = shards.RuntimeStatus{PlacementKey: "local", HostBoot: "boot1", State: shards.RuntimeRunning, SessionExists: true}
	}
	f.reload()
	return f
}
func (f *fixture) reload() {
	ops := shards.NewOperations(f.catalog, f.runtime)
	store := runtimeaudit.NewStore(f.db, "p_")
	if err := store.Migrate(); err != nil {
		f.t.Fatal(err)
	}
	audit, err := runtimeaudit.NewService(f.catalog, ops, store)
	if err != nil {
		f.t.Fatal(err)
	}
	s, err := New(f.db, "p_", f.catalog, ops, f.tasks, audit, testLogs{}, nil, func(n Notice) { f.notices = append(f.notices, n) })
	if err != nil {
		f.t.Fatal(err)
	}
	s.now = func() time.Time { return f.now }
	audit.ConfigureObserver(s.Action)
	f.service = s
}
func (f *fixture) setup(settings Settings) {
	f.t.Helper()
	v, err := f.service.Get("r")
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.service.Update("r", settings, v.SettingsRevision); err != nil {
		f.t.Fatal(err)
	}
	f.tick()
}
func (f *fixture) tick() {
	f.t.Helper()
	f.now = f.now.Add(15 * time.Second)
	room, _ := f.catalog.Room("r")
	s := f.service
	rev, ok := s.ActiveRooms()[room.ID]
	if !ok {
		return
	}
	s.Observe(context.Background(), room, f.catalog.worlds, f.runtime.samples, rev)
	until := time.Now().Add(4 * time.Second)
	for {
		s.mu.Lock()
		busy := s.inflight["r"]
		s.mu.Unlock()
		if !busy {
			resume, err := s.jobs.PauseIfIdle()
			if err == nil {
				resume()
				break
			}
		}
		if time.Now().After(until) {
			f.t.Fatal("job did not finish")
		}
		time.Sleep(2 * time.Millisecond)
	}
}
func (f *fixture) stop(world string) {
	value := f.runtime.samples[world]
	value.State = shards.RuntimeStopped
	value.SessionExists = false
	f.runtime.samples[world] = value
}
func (f *fixture) world(index int) World {
	v, err := f.service.Get("r")
	if err != nil {
		f.t.Fatal(err)
	}
	return v.Worlds[index]
}

func TestRecoverOnlyExitedWorldAndKeepFirstEvidence(t *testing.T) {
	f := newFixture(t)
	if len(f.service.ActiveRooms()) != 0 {
		t.Fatal("new install is active")
	}
	f.setup(Settings{AutoRecover: true})
	rev := f.service.ActiveRooms()["r"]
	f.tick()
	if rev != f.service.ActiveRooms()["r"] {
		t.Fatal("rewrote healthy state")
	}
	f.stop("Caves")
	f.tick()
	w := f.world(1)
	if w.State != "pending" || w.Attempts != 0 || w.NextAttemptAt == nil || !strings.Contains(w.FirstError, "[REDACTED]") || strings.Contains(w.FirstError, "placeholder") {
		t.Fatalf("pending %#v", w)
	}
	f.tick()
	if w = f.world(1); w.State != "recovered" || w.Attempts != 1 || f.runtime.starts["Caves"] != 1 || f.runtime.starts["Master"] != 0 {
		t.Fatalf("unexpected recovery %#v, %v", w, f.runtime.starts)
	}
	for i := 0; i < 41; i++ {
		f.tick()
	}
	if f.world(1).Attempts != 0 || len(f.notices) != 2 {
		t.Fatalf("budget not reset or duplicate notices: %+v", f.notices)
	}
	f.setup(Settings{})
	f.reload()
	if len(f.service.ActiveRooms()) != 0 {
		t.Fatal("disabled room still monitored")
	}
}

func TestRecoveryBoundedBackoffAndManualStop(t *testing.T) {
	f := newFixture(t)
	f.runtime.fail = true
	f.setup(Settings{AutoRecover: true})
	f.stop("Caves")
	for i := 0; i < 26; i++ {
		f.tick()
	}
	w := f.world(1)
	if w.State != "exhausted" || w.Attempts != 3 || f.runtime.starts["Caves"] != 3 {
		t.Fatalf("recovery loop: %+v, starts=%v", w, f.runtime.starts)
	}
	for i, d := range []time.Duration{15 * time.Second, time.Minute, 3 * time.Minute} {
		if f.notices[i+1].At.Sub(f.notices[i].At) != d {
			t.Fatalf("wrong retry timing %+v", f.notices)
		}
	}
	f.reload()
	f.tick()
	if f.world(1).State != "exhausted" {
		t.Fatal("restart reset budget")
	}
	f.service.Action(runtimeaudit.Event{RoomID: "r", WorldID: "Caves", Type: runtimeaudit.EventStopRequested})
	if f.world(1).Attempts != 0 {
		t.Fatal("operator stop did not cancel")
	}
}

func TestDoNotRecoverAmbiguousOrIntentionalStop(t *testing.T) {
	for _, kind := range []string{"operator", "maintenance", "cancel_pending", "paused", "agent_offline", "clean_exit", "changed_placement", "monitor_gap", "panel_restart", "disabled", "startup_failure", "busy"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			if kind == "startup_failure" {
				f.stop("Caves")
			}
			f.setup(Settings{AutoRecover: true, RestoreOnBoot: true})
			st := f.runtime.samples["Caves"]
			switch kind {
			case "operator":
				f.service.Action(runtimeaudit.Event{RoomID: "r", WorldID: "Caves", Type: runtimeaudit.EventStopRequested})
				f.tick()
			case "maintenance":
				f.service.DriverLifecycle("r", "Caves", true)
			case "cancel_pending":
				f.stop("Caves")
				f.tick()
				f.service.Lifecycle("r", "Caves", true)
			case "paused":
				p := true
				st.Paused = &p
				f.runtime.samples["Caves"] = st
				f.tick()
			case "agent_offline":
				delete(f.runtime.samples, "Caves")
				f.tick()
				f.runtime.samples["Caves"] = st
			case "clean_exit":
				st.Code = "CONTAINER_EXIT_CLEAN"
				f.runtime.samples["Caves"] = st
			case "changed_placement":
				st.PlacementKey = "agent:other"
				f.runtime.samples["Caves"] = st
			case "monitor_gap":
				f.now = f.now.Add(time.Hour)
			case "panel_restart":
				f.reload()
			case "disabled":
				f.stop("Caves")
				f.tick()
				f.setup(Settings{})
			case "busy":
				_, release, err := roomops.Acquire(context.Background(), "r")
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			}
			f.stop("Caves")
			for i := 0; i < 4; i++ {
				f.tick()
			}
			if len(f.runtime.starts) != 0 {
				t.Fatalf("%s: unexpected start %v", kind, f.runtime.starts)
			}
		})
	}
}

func TestBootRestoresOnlyPriorWorldsOnRebootedTargets(t *testing.T) {
	f := newFixture(t)
	c := f.runtime.samples["Caves"]
	c.PlacementKey = "agent:other"
	f.runtime.samples["Caves"] = c
	f.setup(Settings{RestoreOnBoot: true})
	f.reload()
	f.stop("Caves")
	c = f.runtime.samples["Caves"]
	c.HostBoot = "boot2"
	f.runtime.samples["Caves"] = c
	f.tick()
	f.tick()
	if f.runtime.starts["Caves"] != 1 || f.runtime.starts["Master"] != 0 {
		t.Fatalf("wrong targets: %v %#v", f.runtime.starts, f.world(1))
	}
}
func TestBothWorldsOnBootShareAStartJob(t *testing.T) {
	f := newFixture(t)
	f.setup(Settings{RestoreOnBoot: true})
	f.reload()
	for id, st := range f.runtime.samples {
		st.HostBoot = "boot2"
		f.runtime.samples[id] = st
		f.stop(id)
	}
	f.tick()
	f.tick()
	list, count, err := f.tasks.List(jobs.ListFilter{Kind: "room.recover", Limit: 10})
	if err != nil || count != 1 || len(list[0].Targets) != 2 || list[0].Status != jobs.StatusSucceeded {
		t.Fatalf("boot recovery: %+v %v", list, err)
	}
}
func TestAlertsDedupAndRecovery(t *testing.T) {
	f := newFixture(t)
	f.setup(Settings{Alerts: true})
	c := f.runtime.samples["Caves"]
	delete(f.runtime.samples, "Caves")
	for i := 0; i < 11; i++ {
		f.tick()
	}
	v, _ := f.service.Get("r")
	if len(f.notices) != 1 || len(v.AlertsActive) != 1 || v.AlertsActive[0].Code != "observation_unavailable" {
		t.Fatalf("alert %+v %+v", v, f.notices)
	}
	f.runtime.samples["Caves"] = c
	f.tick()
	f.tick()
	v, _ = f.service.Get("r")
	if len(f.notices) != 2 || len(v.AlertsActive) != 0 || f.notices[1].Severity != "info" {
		t.Fatalf("recovery %+v", f.notices)
	}
	if len(f.runtime.starts) != 0 {
		t.Fatal("alert started a world")
	}
}

func TestRemovedRoomAndWorldForgetState(t *testing.T) {
	f := newFixture(t)
	f.setup(Settings{AutoRecover: true, Alerts: true})
	delete(f.runtime.samples, "Caves")
	for i := 0; i < 10; i++ {
		f.tick()
	}
	v, _ := f.service.Get("r")
	if len(v.AlertsActive) != 1 {
		t.Fatal(v)
	}
	f.catalog.worlds = f.catalog.worlds[:1]
	f.tick()
	v, _ = f.service.Get("r")
	if len(v.AlertsActive) != 0 {
		t.Fatal("orphaned alert")
	}
	f.service.ForgetRoom("r")
	f.reload()
	if len(f.service.ActiveRooms()) > 0 {
		t.Fatal("old room guard retained")
	}
}

func TestStaggeredBootWaitsForAuthorizedMaster(t *testing.T) {
	f := newFixture(t)
	f.setup(Settings{RestoreOnBoot: true})
	for id, st := range f.runtime.samples {
		st.HostBoot = "new"
		f.runtime.samples[id] = st
		f.stop(id)
	}
	master := f.runtime.samples["Master"]
	delete(f.runtime.samples, "Master")
	f.tick()
	f.runtime.samples["Master"] = master
	f.tick()
	if len(f.runtime.starts) > 0 {
		t.Fatal("attempted start before master eligible")
	}
	f.tick()
	if f.runtime.starts["Master"] != 1 || f.runtime.starts["Caves"] != 1 {
		t.Fatalf("staggered boot: %v", f.runtime.starts)
	}
}
func TestPausedWorldOnlyRestoresAfterActualBoot(t *testing.T) {
	for _, boot := range []string{"boot1", "boot2"} {
		f := newFixture(t)
		st := f.runtime.samples["Caves"]
		paused := true
		st.Paused = &paused
		f.runtime.samples["Caves"] = st
		f.setup(Settings{RestoreOnBoot: true, AutoRecover: true})
		st.Paused = nil
		st.HostBoot = boot
		f.runtime.samples["Caves"] = st
		f.stop("Caves")
		f.tick()
		f.tick()
		if (f.runtime.starts["Caves"] == 1) != (boot == "boot2") {
			t.Errorf("boot %s, starts: %v", boot, f.runtime.starts)
		}
	}
}
func TestFailedStopDoesNotDisarmFutureCrashes(t *testing.T) {
	f := newFixture(t)
	f.setup(Settings{AutoRecover: true})
	job, err := f.tasks.Submit("room.stop", "r", "Caves", []jobs.TargetSpec{{ID: "Caves", Name: "Caves"}}, func(ctx context.Context, report func(jobs.TargetResult)) error {
		report(jobs.TargetResult{TargetID: "Caves", Status: jobs.StatusFailed, Error: &jobs.Error{Code: "DEPENDENCY_SELECTION_INCOMPLETE"}})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	f.service.Action(runtimeaudit.Event{Type: runtimeaudit.EventStopRequested, RoomID: "r", WorldID: "Caves", JobID: job.ID})
	f.tick()
	f.tick()
	f.stop("Caves")
	f.tick()
	f.tick()
	if f.runtime.starts["Caves"] != 1 {
		t.Fatal("failed stop disarmed protection")
	}
}
func TestSlowRecoveryCanRetryKnownFailure(t *testing.T) {
	f := newFixture(t)
	f.setup(Settings{AutoRecover: true})
	f.stop("Caves")
	f.tick()
	s := f.service
	f.now = f.now.Add(15 * time.Second)
	token, err := s.claim(context.Background(), "r", []string{"Caves"}, s.ActiveRooms()["r"])
	if err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(100 * time.Second)
	s.finish(context.Background(), "r", []string{"Caves"}, token, map[string]jobs.TargetResult{"Caves": {TargetID: "Caves", Status: jobs.StatusFailed, Error: &jobs.Error{Code: "START_FAILED"}}}, nil)
	for i := 0; i < 4; i++ {
		f.tick()
	}
	if f.runtime.starts["Caves"] != 1 || f.world(1).Attempts != 2 {
		t.Fatal(f.world(1))
	}
}
func TestStopDuringRecoveryPreflightCancelsDispatch(t *testing.T) {
	f := newFixture(t)
	f.setup(Settings{AutoRecover: true})
	f.stop("Caves")
	f.tick()
	s := f.service
	f.now = f.now.Add(15 * time.Second)
	token, err := s.claim(context.Background(), "r", []string{"Caves"}, s.ActiveRooms()["r"])
	if err != nil {
		t.Fatal(err)
	}
	s.Lifecycle("r", "Caves", true)
	if err = s.revalidate(context.Background(), "r", []string{"Caves"}, token); !errors.Is(err, errChanged) {
		t.Fatal("stale claim still allowed")
	}
}
func TestCommandStopAndUnresponsiveEvidence(t *testing.T) {
	f := newFixture(t)
	f.setup(Settings{AutoRecover: true, Alerts: true})
	s := f.service
	run := console.Run{ID: "test", RoomID: "r", WorldID: "Caves", CommandID: "shutdown", Mode: "builtin", Status: console.RunSending}
	s.Command(run)
	run.Status = console.RunUncertain
	s.Command(run)
	f.stop("Caves")
	f.tick()
	f.tick()
	if len(f.runtime.starts) != 0 {
		t.Fatal("console shutdown triggered auto-start")
	}
	run.WorldID = "Master"
	run.CommandID = "world_info"
	run.Status = console.RunUnresponsive
	s.Command(run)
	if len(f.notices) != 0 {
		t.Fatal("missing receipt alone is not an unresponsive console")
	}
	run.RecoveryOutcome = "failed"
	s.Command(run)
	s.Command(run)
	f.tick()
	if len(f.notices) != 1 || f.notices[0].Code != "console_unresponsive" {
		t.Fatal(f.notices)
	}
	run.Status = console.RunSucceeded
	run.CreatedAt = f.now
	s.Command(run)
	if len(f.notices) != 2 || f.notices[1].Severity != "info" {
		t.Fatal(f.notices)
	}
}

func TestStartAcknowledgementWithoutRunningStateNeverReportsSuccess(t *testing.T) {
	f := newFixture(t)
	f.setup(Settings{AutoRecover: true})
	f.stop("Caves")
	f.tick()
	f.now = f.now.Add(15 * time.Second)
	s := f.service
	token, err := s.claim(context.Background(), "r", []string{"Caves"}, s.ActiveRooms()["r"])
	if err != nil {
		t.Fatal(err)
	}
	results := map[string]jobs.TargetResult{"Caves": {TargetID: "Caves", Status: jobs.StatusSucceeded}}
	s.finish(context.Background(), "r", []string{"Caves"}, token, results, nil)
	for i := 0; i < 6; i++ {
		f.tick()
	}
	if r := results["Caves"]; r.Status != jobs.StatusFailed || r.Error == nil || r.Error.Code != "RECOVERY_UNCONFIRMED" || len(f.runtime.starts) != 0 || f.world(1).State != "blocked" {
		t.Fatalf("false completion %+v %+v", r, f.world(1))
	}
}
