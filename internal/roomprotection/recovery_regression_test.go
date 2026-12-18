package roomprotection

import (
	"context"
	"errors"
	"testing"
	"time"

	"dont/internal/console"
	"dont/internal/jobs"
	"dont/internal/runtimeaudit"
	"dont/internal/shards"
	"dont/shared"
)

func TestRejectedStopsRearmOnlyAfterRunningSample(t *testing.T) {
	for _, kind := range []string{"maintenance", "shutdown", "raw"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			f.setup(Settings{AutoRecover: true})
			s := f.service
			if kind == "maintenance" {
				rejected := s.DriverLifecycle("r", "Caves", true)
				if rejected == nil || !s.MaintenanceStopPending("r", "Caves") {
					t.Fatal("maintenance intent not registered")
				}
				rejected()
			} else {
				run := console.Run{ID: "req", RoomID: "r", WorldID: "Caves", Mode: "builtin", CommandID: "shutdown", Status: console.RunSending}
				if kind == "raw" {
					run.Mode, run.CommandID, run.RawCommand = "raw", "", "c_shutdown(true);"
				}
				s.Command(run)
				run.Status, run.ExecutionOutcome = console.RunFailed, "rejected"
				s.Command(run)
			}
			f.reload()
			if f.world(1).State != "idle" || f.service.MaintenanceStopPending("r", "Caves") {
				t.Fatal("failed stop must wait for a new observation")
			}
			f.tick()
			if f.world(1).State != "watching" {
				t.Fatalf("still disarmed: %+v", f.world(1))
			}
			f.stop("Caves")
			f.tick()
			f.tick()
			if f.runtime.starts["Caves"] != 1 {
				t.Fatalf("no recovery after subsequent crash: %+v", f.world(1))
			}
		})
	}
}

func TestStaleStopRejectionCannotReleaseNewerIntent(t *testing.T) {
	f := newFixture(t)
	f.setup(Settings{AutoRecover: true, RestoreOnBoot: true})
	rejected := f.service.DriverLifecycle("r", "Caves", true)
	f.service.DriverLifecycle("r", "Caves", true)
	rejected()
	// A later rejected retry must also preserve the earlier unresolved stop.
	f.service.DriverLifecycle("r", "Caves", true)()
	f.reload()
	for i := 0; i < 44; i++ {
		f.tick()
	}
	if !f.service.MaintenanceStopPending("r", "Caves") {
		t.Fatal("unconfirmed stop was cleared")
	}
	f.stop("Caves")
	f.tick()
	f.tick()
	if len(f.runtime.starts) != 0 {
		t.Fatal(f.runtime.starts)
	}
}

func TestStaleSettingsCannotRestoreAutoStart(t *testing.T) {
	f := newFixture(t)
	initial, err := f.service.Get("r")
	if err != nil {
		t.Fatal(err)
	}
	f.setup(Settings{AutoRecover: true})
	old, err := f.service.Get("r")
	if err != nil {
		t.Fatal(err)
	}
	f.stop("Caves")
	f.tick()
	// A runtime event must not invalidate an unrelated settings edit.
	disabled, err := f.service.Update("r", Settings{}, old.SettingsRevision)
	if err != nil {
		t.Fatal(err)
	}
	f.reload()
	for _, rev := range []string{"", initial.SettingsRevision, old.SettingsRevision} {
		if _, err = f.service.Update("r", Settings{AutoRecover: true, Alerts: true}, rev); !errors.Is(err, ErrSettingsChanged) {
			t.Fatalf("accepted stale revision %q: %v", rev, err)
		}
	}
	if f.service.Enabled("r") || len(f.service.ActiveRooms()) != 0 {
		t.Fatal("stale write reactivated protection")
	}
	if _, err = f.service.Update("r", Settings{Alerts: true}, disabled.SettingsRevision); err != nil {
		t.Fatal(err)
	}
	f.tick()
	f.tick()
	if len(f.runtime.starts) != 0 {
		t.Fatal(f.runtime.starts)
	}
}

func TestAlertChangeWhileRecoveringKeepsReceipt(t *testing.T) {
	f := newFixture(t)
	f.setup(Settings{AutoRecover: true})
	f.stop("Caves")
	f.tick()
	s := f.service
	ctx := context.Background()
	ids := []string{"Caves"}
	f.now = f.now.Add(15 * time.Second)
	token, err := s.claim(ctx, "r", ids, s.ActiveRooms()["r"])
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.Get("r")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Update("r", Settings{AutoRecover: true, Alerts: true}, v.SettingsRevision); err != nil {
		t.Fatal(err)
	}
	if err = s.revalidate(ctx, "r", ids, token); err != nil {
		t.Fatal(err)
	}
	if err = f.runtime.Start(ctx, "r", "Caves"); err != nil {
		t.Fatal(err)
	}
	results := map[string]jobs.TargetResult{"Caves": {TargetID: "Caves", Status: jobs.StatusSucceeded}}
	s.finish(ctx, "r", ids, token, results, nil)
	v, err = s.Get("r")
	if err != nil || !v.Alerts || v.Worlds[1].State != "recovered" || results["Caves"].Status != jobs.StatusSucceeded {
		t.Fatalf("lost a setting or a receipt: %+v %+v %v", v, results, err)
	}
}

// Interleave normal audit samples with a slow start, inside the actual job.
type delayedMasterOps struct {
	Operations
	f *fixture
}

func (o delayedMasterOps) Plan(action shards.Action, room string, ids []string) ([]jobs.TargetSpec, jobs.Runner, error) {
	specs, run, err := o.Operations.Plan(action, room, ids)
	if err != nil || len(ids) != 1 || ids[0] != "Master" {
		return specs, run, err
	}
	return specs, func(ctx context.Context, report func(jobs.TargetResult)) error {
		f := o.f
		s := f.service
		r, _ := f.catalog.Room(room)
		for i := 0; i < 6; i++ {
			f.now = f.now.Add(15 * time.Second)
			if i == 2 {
				f.stop("Caves")
			}
			s.Observe(ctx, r, f.catalog.worlds, f.runtime.samples, s.ActiveRooms()[room])
		}
		return run(ctx, report)
	}, nil
}

func TestSlowStartDoesNotLoseSiblingCrash(t *testing.T) {
	f := newFixture(t)
	f.setup(Settings{AutoRecover: true})
	f.service.ops = delayedMasterOps{f.service.ops, f}
	f.stop("Master")
	for i := 0; i < 6; i++ {
		f.tick()
	}
	if f.runtime.starts["Master"] != 1 || f.runtime.starts["Caves"] != 1 || f.world(0).State != "recovered" || f.world(1).State != "recovered" {
		t.Fatalf("starts=%v master=%+v caves=%+v", f.runtime.starts, f.world(0), f.world(1))
	}
}

func TestPausedWorldRecoversAfterConfirmedOOM(t *testing.T) {
	f := newFixture(t)
	st := f.runtime.samples["Caves"]
	yes := true
	st.Paused = &yes
	f.runtime.samples["Caves"] = st
	f.setup(Settings{AutoRecover: true})
	st.Paused, st.SessionExists, st.State, st.Code = nil, false, shards.RuntimeFailed, "CONTAINER_OOM_KILLED"
	f.runtime.samples["Caves"] = st
	f.tick()
	f.tick()
	if f.runtime.starts["Caves"] != 1 {
		t.Fatal(f.world(1))
	}
}

type modeCapture struct {
	*testRuntime
	observed shared.RuntimePerformanceMode
}

func (r *modeCapture) StartWithRuntimeMode(ctx context.Context, room, world string, mode shared.RuntimePerformanceMode) error {
	r.observed = mode
	return r.testRuntime.Start(ctx, room, world)
}

func TestCleanContainerBootRestoresOnlyEligibleWorldAndEngine(t *testing.T) {
	for _, tc := range []struct {
		kind, boot, placement string
		recover               bool
	}{
		{"host restarted", "boot2", "local", true},
		{"panel restarted", "boot1", "local", false},
		{"legacy agent", "", "local", false},
		{"moved", "boot2", "elsewhere", false},
		{"unknown placement", "boot2", "", false},
		{"maintenance", "boot2", "local", false},
		{"already stopped", "boot2", "local", false},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			f := newFixture(t)
			c := f.runtime.samples["Caves"]
			if tc.kind == "unknown placement" {
				c.PlacementKey = ""
			}
			c.RuntimeMode = shared.RuntimePerformanceModeLuaJIT
			f.runtime.samples["Caves"] = c
			if tc.kind == "already stopped" {
				f.stop("Caves")
			}
			f.setup(Settings{RestoreOnBoot: true, AutoRecover: true})
			if tc.kind == "maintenance" {
				f.service.DriverLifecycle("r", "Caves", true)
			}
			f.reload()
			r := &modeCapture{testRuntime: f.runtime}
			f.service.ops = shards.NewOperations(f.catalog, r)
			f.stop("Caves")
			c = f.runtime.samples["Caves"]
			c.HostBoot, c.PlacementKey, c.RuntimeMode, c.Code = tc.boot, tc.placement, "", "CONTAINER_EXIT_CLEAN"
			f.runtime.samples["Caves"] = c
			for i := 0; i < 4; i++ {
				f.tick()
			}
			if tc.recover {
				if f.runtime.starts["Caves"] != 1 || r.observed != shared.RuntimePerformanceModeLuaJIT {
					t.Fatalf("mode=%s starts=%v state=%+v", r.observed, f.runtime.starts, f.world(1))
				}
			} else if len(f.runtime.starts) != 0 {
				t.Fatalf("unexpected recovery %v", f.runtime.starts)
			}
		})
	}
}

func TestFailedStopJobRequiresClearDispatchOutcome(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rejected bool
		want     int
	}{
		{"confirmed rejection", true, 1},
		{"unconfirmed delivery", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.setup(Settings{AutoRecover: true})
			s := f.service
			_, err := f.tasks.SubmitFactory("room.stop", "r", "Caves", []jobs.TargetSpec{{ID: "Caves", Name: "Caves"}}, func(j jobs.Job) jobs.Runner {
				return func(_ context.Context, report func(jobs.TargetResult)) error {
					if err := s.audit.RecordAction(runtimeaudit.ActionRequest{RoomID: "r", WorldIDs: []string{"Caves"}, Action: "stop", Source: runtimeaudit.SourceAPI, JobID: j.ID, RequestID: "api"}); err != nil {
						return err
					}
					cancelStop := s.DriverLifecycle("r", "Caves", true)
					if tc.rejected {
						cancelStop()
					}
					report(jobs.TargetResult{TargetID: "Caves", Status: jobs.StatusFailed, Error: &jobs.Error{Code: "STOP_FAILED"}})
					return nil
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			f.tick()
			f.reload()
			f.tick()
			if f.service.MaintenanceStopPending("r", "Caves") == tc.rejected {
				t.Fatal("incorrect pending stop intent")
			}
			f.stop("Caves")
			f.tick()
			f.tick()
			if f.runtime.starts["Caves"] != tc.want {
				t.Fatalf("starts=%v want=%d", f.runtime.starts, tc.want)
			}
		})
	}
}

func TestRevokedTargetCancelsGroupBeforeDispatch(t *testing.T) {
	f := newFixture(t)
	f.setup(Settings{AutoRecover: true})
	ids := []string{"Master", "Caves"}
	for _, id := range ids {
		f.stop(id)
	}
	f.tick()
	s := f.service
	f.now = f.now.Add(15 * time.Second)
	ctx := context.Background()
	token, err := s.claim(ctx, "r", ids, s.ActiveRooms()["r"])
	if err != nil {
		t.Fatal(err)
	}
	s.Lifecycle("r", "Caves", true)
	if s.claimed("r", ids, token) != nil {
		t.Fatal("old group still authorized")
	}
	s.finish(ctx, "r", ids, token, nil, errChanged)
	if f.world(0).State != "blocked" || f.world(1).State != "idle" || s.entries["r"].Worlds["Master"].Claim != 0 || !s.entries["r"].Worlds["Caves"].Stopping {
		t.Fatalf("cancellation left a stale claim or overwrote the stop: %+v", s.entries["r"].Worlds)
	}
}
