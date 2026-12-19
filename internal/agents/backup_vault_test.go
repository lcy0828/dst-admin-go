package agents

import (
	"errors"
	"testing"

	"dont/shared"
)

func TestVaultUsesSelectedRegisteredInstallationForEveryChunk(t *testing.T) {
	service, _, _, transport := newAgentTestService(t)
	advertise := func(ids ...string) {
		var installations []map[string]interface{}
		for _, id := range ids {
			installations = append(installations, map[string]interface{}{"id": id, "driver": "native", "save_path": "/srv/" + id + "/saves", "server_path": "/srv/" + id + "/server", "server_mode": "64"})
		}
		transport.mu.Lock()
		snapshot := transport.snapshots["agent-primary"]
		snapshot.Capabilities = append(snapshot.Capabilities, shared.RuntimeVaultCapability)
		snapshot.Details["runtime_installations"] = installations
		transport.snapshots["agent-primary"] = snapshot
		transport.mu.Unlock()
		if _, err := service.Agent("agent-primary"); err != nil {
			t.Fatal(err)
		}
	}
	advertise("first", "second")
	for _, action := range []shared.RuntimeAction{shared.RuntimeActionVaultRead, shared.RuntimeActionVaultWrite} {
		req := shared.RuntimeOperationRequest{ProtocolVersion: shared.RuntimeOperationProtocolVersion, OperationID: "selected-vault", Action: action, InstallationID: "second", Cluster: "BackupVault", Shard: "Archive"}
		result, err := service.ExecuteRuntime(t.Context(), "agent:agent-primary", req, 60)
		if err != nil || result.Result.InstallationID != "second" {
			t.Fatalf("selected installation rejected or replaced: %+v %v", result, err)
		}
		for _, invalid := range []string{"", "unregistered"} {
			req.InstallationID = invalid
			if _, err := service.ExecuteRuntime(t.Context(), "agent:agent-primary", req, 60); !errors.Is(err, ErrRuntimeInstallationNotRegistered) {
				t.Fatalf("unregistered scope accepted: %v", err)
			}
		}
	}
	advertise("first")
	req := shared.RuntimeOperationRequest{ProtocolVersion: shared.RuntimeOperationProtocolVersion, OperationID: "removed-vault", Action: shared.RuntimeActionVaultRead, InstallationID: "second", Cluster: "BackupVault", Shard: "Archive"}
	if _, err := service.ExecuteRuntime(t.Context(), "agent:agent-primary", req, 60); !errors.Is(err, ErrRuntimeInstallationNotRegistered) {
		t.Fatalf("removed installation accepted: %v", err)
	}
}
