package agents

import (
	"context"
	"errors"
	"testing"

	"dont/shared"
)

func TestModFileVersionsRequireNodeSupport(t *testing.T) {
	service, _, _, transport := newAgentTestService(t)
	transport.mu.Lock()
	snapshot := transport.snapshots["agent-primary"]
	snapshot.Capabilities = append(snapshot.Capabilities, shared.LocalModCapability)
	transport.snapshots["agent-primary"] = snapshot
	transport.mu.Unlock()
	for _, action := range []shared.RuntimeAction{shared.RuntimeActionModFileVersions, shared.RuntimeActionModFileWrite, shared.RuntimeActionModFilePreserve, shared.RuntimeActionModFileApply} {
		_, err := service.ExecuteRuntime(context.Background(), "agent:agent-primary", shared.RuntimeOperationRequest{Action: action, Mod: &shared.RuntimeModRequest{ModID: "local:sample"}}, 30)
		if !errors.Is(err, ErrUnsupportedAction) {
			t.Fatalf("old node must not accept %v, got %v", action, err)
		}
		if runtimeCapability(action) != shared.ModFileVersionsCapability {
			t.Fatal("missing capability", action)
		}
	}
}

func TestModFileUploadChunksKeepRegisteredInstallation(t *testing.T) {
	service, _, _, transport := newAgentTestService(t)
	transport.mu.Lock()
	snapshot := transport.snapshots["agent-primary"]
	snapshot.Capabilities = append(snapshot.Capabilities, shared.LocalModCapability, shared.ModFileVersionsCapability)
	snapshot.Details["runtime_installations"] = []map[string]interface{}{
		{"id": "first", "driver": "native", "save_path": "/srv/first/saves", "server_path": "/srv/first/server", "server_mode": "64"},
		{"id": "second", "driver": "native", "save_path": "/srv/second/saves", "server_path": "/srv/second/server", "server_mode": "64"},
	}
	transport.snapshots["agent-primary"] = snapshot
	transport.mu.Unlock()
	request := shared.RuntimeOperationRequest{
		ProtocolVersion: shared.RuntimeOperationProtocolVersion, OperationID: "first-chunk",
		Action: shared.RuntimeActionModFileWrite, InstallationID: "second", Cluster: "Mods", Shard: "Installation",
		Mod: &shared.RuntimeModRequest{ModID: "local:sample", Size: 2, Data: []byte{1}},
	}
	for offset := int64(0); offset < 2; offset++ {
		if offset > 0 {
			request.OperationID = "second-chunk"
		}
		request.Mod.Offset = offset
		got, err := service.ExecuteRuntime(context.Background(), "agent:agent-primary", request, 30)
		if err != nil || got.Result.InstallationID != "second" {
			t.Fatalf("chunk %v changed installation: %+v %v", offset, got, err)
		}
	}
	request.InstallationID = "unknown"
	if _, err := service.ExecuteRuntime(context.Background(), "agent:agent-primary", request, 30); !errors.Is(err, ErrRuntimeInstallationNotRegistered) {
		t.Fatalf("accepted unknown installation on subsequent chunk: %v", err)
	}
}
