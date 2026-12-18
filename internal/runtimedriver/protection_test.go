package runtimedriver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"dont/internal/agents"
	"dont/internal/rooms"
	"dont/internal/shards"
	"dont/internal/topology"
	"dont/shared"
)

type protectionStopControl struct {
	nativeLifecycleControl
	stopErr, afterStopErr error
}

func (c *protectionStopControl) Stop(context.Context, string, string) error {
	c.stops++
	return c.stopErr
}

func (c *protectionStopControl) Status(ctx context.Context, cluster, shard string) (shards.RuntimeStatus, error) {
	if c.stops > 0 && c.afterStopErr != nil {
		return shards.RuntimeStatus{}, c.afterStopErr
	}
	return c.nativeLifecycleControl.Status(ctx, cluster, shard)
}

func TestProtectionNativeStopWithdrawsOnlyExplicitRefusal(t *testing.T) {
	refused := errors.New("maintenance busy")
	for _, tc := range []struct {
		name                  string
		stopErr, afterStopErr error
		rejected              bool
	}{
		{"known before dispatch", fmt.Errorf("control: %w", shards.StopRejected(refused)), nil, true},
		{"timeout before send proven by control", shards.StopRejected(context.DeadlineExceeded), nil, true},
		{"timeout after possible delivery", context.DeadlineExceeded, nil, false},
		{"canceled during dispatch", context.Canceled, nil, false},
		{"container fallback", errors.New("forced stop"), nil, false},
		{"lost reply", io.ErrUnexpectedEOF, nil, false},
		{"post-stop read failed", nil, io.ErrUnexpectedEOF, false},
		{"confirmed exit", nil, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			control := &protectionStopControl{stopErr: tc.stopErr, afterStopErr: tc.afterStopErr}
			control.statuses = []shards.RuntimeStatus{
				{State: shards.RuntimeRunning, SessionExists: true}, {State: shards.RuntimeStopped},
			}
			driver := newNativeLifecycleDriver(t, control)
			target := nativeLifecycleTarget()
			target.RoomID, target.WorldID = "room-id", "world-id"
			begun, withdrawn := 0, 0
			driver.ConfigureLifecycle(func(room, world string, stopping bool) func() {
				if room != target.RoomID || world != target.WorldID || !stopping || control.stops != 0 {
					t.Fatal("stop intent must precede dispatch to its own world")
				}
				begun++
				return func() { withdrawn++ }
			})
			result, err := driver.ExecuteShard(context.Background(), target, Operation{ID: "stop-native"}, shared.ShardActionStop, time.Second)
			if (err != nil) != (tc.stopErr != nil || tc.afterStopErr != nil) || begun != 1 || control.stops != 1 ||
				withdrawn > 1 || (withdrawn == 1) != tc.rejected || result.StopRejected != tc.rejected {
				t.Fatalf("stop calls=%d intents=%d withdrawn=%d result=%+v err=%v", control.stops, begun, withdrawn, result, err)
			}
		})
	}
}

type protectionAgentExecutor struct {
	emptyMigrationExecutor
	calls     int
	execution agents.ShardExecutionResult
	err       error
}

func (e *protectionAgentExecutor) ExecuteShard(context.Context, string, shared.ShardOperationRequest, int) (agents.ShardExecutionResult, error) {
	e.calls++
	return e.execution, e.err
}

func TestProtectionCanceledBeforeStopDoesNotDisarmEitherDriver(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	control := &nativeLifecycleControl{statuses: []shards.RuntimeStatus{{State: shards.RuntimeRunning, SessionExists: true}}}
	local := newNativeLifecycleDriver(t, control)
	executor := &protectionAgentExecutor{}
	remote, err := NewAgent(executor)
	if err != nil {
		t.Fatal(err)
	}
	unexpected := func(string, string, bool) func() {
		t.Fatal("pre-canceled request recorded a stop intent")
		return nil
	}
	local.ConfigureLifecycle(unexpected)
	remote.ConfigureLifecycle(unexpected)
	target := nativeLifecycleTarget()
	for _, driver := range []Driver{local, remote} {
		result, err := driver.ExecuteShard(ctx, target, Operation{ID: "canceled-stop"}, shared.ShardActionStop, time.Minute)
		if !errors.Is(err, context.Canceled) || !result.StopRejected || control.stops != 0 || executor.calls != 0 {
			t.Fatalf("driver=%T calls=%d/%d result=%+v err=%v", driver, control.stops, executor.calls, result, err)
		}
		target.TargetID = "agent:node"
	}
}

func TestProtectionAgentStopRequiresBoundRejectionOrKnownPreflightFailure(t *testing.T) {
	target := Target{TargetID: "agent:node", InstallationID: "default", Cluster: "room", Shard: "Caves",
		RoomID: "room-id", WorldID: "world-id", TopologyRevision: "placement"}
	until := time.Now().Add(time.Minute)
	operation := Operation{ID: "stop-remote", Key: "stop-remote-key", LeaseID: "lease-id", FencingToken: 5,
		LeaseExpiresAt: &until, RuntimeMode: shared.RuntimePerformanceModeGame}
	// The Agent normalizes the default game mode to empty on stop requests.
	running := shared.ShardOperationResult{
		ProtocolVersion: shared.ShardOperationProtocolVersion, OperationID: operation.ID, OperationKey: operation.Key,
		Action: shared.ShardActionStop, InstallationID: target.InstallationID, Cluster: target.Cluster, Shard: target.Shard,
		FencingToken: operation.FencingToken, ObservedAt: time.Now().UTC(), Status: shared.ShardRuntimeStatus{State: "running", SessionExists: true},
	}
	refusal := running
	refusal.StopRejected = true
	preflight := refusal
	preflight.Status = shared.ShardRuntimeStatus{}
	empty := shared.ShardOperationResult{}
	failure := errors.New("agent refused")
	for _, tc := range []struct {
		name, remoteID string
		result         shared.ShardOperationResult
		err            error
		rejected       bool
	}{
		{"offline before dispatch", "", empty, fmt.Errorf("preflight: %w", agents.ErrAgentOffline), true},
		{"transport not initialized", "", empty, agents.ErrUnavailable, true},
		{"unsupported capability", "", empty, agents.ErrUnsupportedAction, true},
		{"invalid target installation", "", empty, agents.ErrRuntimeInstallationNotRegistered, true},
		{"write failed without command ID", "", empty, io.ErrUnexpectedEOF, false},
		{"invalid response dropped by controller", "", empty, errors.New("wrong operation"), false},
		{"disconnected after dispatch", "command", empty, agents.ErrAgentOffline, false},
		{"wait canceled", "command", empty, context.Canceled, false},
		{"wait timed out", "command", running, context.DeadlineExceeded, false},
		{"older agent timed out with prior sample", "command", running, errors.New("context deadline exceeded"), false},
		{"container stopped via fallback", "command", running, errors.New("forced stop"), false},
		{"bound refusal", "command", refusal, failure, true},
		{"agent rejected before status", "command", preflight, failure, true},
		{"missing remote ID", "", refusal, failure, false},
		{"success conflicts with refusal flag", "command", refusal, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor := &protectionAgentExecutor{execution: agents.ShardExecutionResult{RemoteID: tc.remoteID, Result: tc.result}, err: tc.err}
			driver, err := NewAgent(executor)
			if err != nil {
				t.Fatal(err)
			}
			begun, withdrawn := 0, 0
			driver.ConfigureLifecycle(func(room, world string, stopping bool) func() {
				if room != target.RoomID || world != target.WorldID || !stopping || executor.calls != 0 {
					t.Fatal("unexpected stop intent")
				}
				begun++
				return func() { withdrawn++ }
			})
			result, err := driver.ExecuteShard(context.Background(), target, operation, shared.ShardActionStop, time.Minute)
			if !errors.Is(err, tc.err) || begun != 1 || executor.calls != 1 || withdrawn > 1 ||
				(withdrawn == 1) != tc.rejected || result.StopRejected != tc.rejected {
				t.Fatalf("calls=%d intents=%d withdrawn=%d result=%+v err=%v", executor.calls, begun, withdrawn, result, err)
			}
		})
	}
	request := shared.ShardOperationRequest{
		ProtocolVersion: shared.ShardOperationProtocolVersion, OperationID: operation.ID, OperationKey: operation.Key,
		Action: shared.ShardActionStop, InstallationID: target.InstallationID, Cluster: target.Cluster, Shard: target.Shard,
		FencingToken: operation.FencingToken, RuntimeMode: operation.RuntimeMode,
	}
	for name, alter := range map[string]func(*shared.ShardOperationResult){
		"protocol":     func(r *shared.ShardOperationResult) { r.ProtocolVersion++ },
		"operation":    func(r *shared.ShardOperationResult) { r.OperationID += "-other" },
		"key":          func(r *shared.ShardOperationResult) { r.OperationKey += "-other" },
		"token":        func(r *shared.ShardOperationResult) { r.FencingToken++ },
		"installation": func(r *shared.ShardOperationResult) { r.InstallationID += "-other" },
		"cluster":      func(r *shared.ShardOperationResult) { r.Cluster += "-other" },
		"shard":        func(r *shared.ShardOperationResult) { r.Shard = "Master" },
		"action":       func(r *shared.ShardOperationResult) { r.Action = shared.ShardActionStart },
		"mode":         func(r *shared.ShardOperationResult) { r.RuntimeMode = shared.RuntimePerformanceModeLuaJIT },
		"launch":       func(r *shared.ShardOperationResult) { r.LaunchOptions.SkipUpdateServerMods = true },
	} {
		other := refusal
		alter(&other)
		if agentStopRejected(request, agents.ShardExecutionResult{RemoteID: "command", Result: other}, failure) {
			t.Errorf("accepted a refusal with mismatched %s", name)
		}
	}
}

func TestProtectionStatusUsesBootOfAppliedHost(t *testing.T) {
	for _, tc := range []struct{ name, target, boot string }{
		{"local", "local", shards.HostBoot()},
		{"remote", "agent:node", "remote-boot"},
		{"legacy agent", "agent:node", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			placement := &cpuLifecyclePlacement{placement: topology.ExecutionPlacement{
				AppliedTargetID: tc.target, AppliedInstallationID: "default", Revision: "rev1",
				Room: rooms.Room{DirectoryName: "room"}, World: rooms.World{DirectoryName: "Master"},
			}}
			local := newNativeLifecycleDriver(t, &nativeLifecycleControl{statuses: []shards.RuntimeStatus{{State: shards.RuntimeStopped}}})
			remote, err := NewAgent(statusReportingExecutor{status: shared.ShardRuntimeStatus{
				State: "stopped", HostBoot: tc.boot, PlacementKey: "untrusted",
			}})
			if err != nil {
				t.Fatal(err)
			}
			router, err := NewRouter(placement, cpuLifecycleLease{}, local, remote)
			if err != nil {
				t.Fatal(err)
			}
			st, err := router.Status(context.Background(), "room", "master")
			if err != nil || st.HostBoot != tc.boot || st.PlacementKey != tc.target+"\x00default\x00rev1" {
				t.Fatalf("routed status = %+v, err = %v", st, err)
			}
			data, err := json.Marshal(st)
			if err != nil {
				t.Fatal(err)
			}
			var wire shared.ShardRuntimeStatus
			if err := json.Unmarshal(data, &wire); err != nil || wire.HostBoot != tc.boot || wire.PlacementKey != "" {
				t.Fatalf("wire status = %s, err = %v", data, err)
			}
		})
	}
}
