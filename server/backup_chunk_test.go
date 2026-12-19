package server

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"dont/shared"
)

func TestBackupChunkDoesNotRemainInCommandHistory(t *testing.T) {
	for _, tc := range []struct {
		name   string
		action shared.RuntimeAction
	}{
		{"complete", shared.RuntimeActionVaultRead},
		{"canceled", shared.RuntimeActionVaultWrite},
		{"timeout", shared.RuntimeActionBackupRead},
		{"rejected", shared.RuntimeActionRestoreWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !IsBackupChunk(tc.action) {
				t.Fatal("chunk not classified")
			}
			s, agent := commandWaitFixture()
			id := backupChunkIDPrefix + shared.GenerateCommandID()
			s.commandResults[id] = &CommandResult{AgentID: agent.AgentID, CommandID: id, Type: string(tc.action), Status: "pending"}
			data := strings.Repeat("A", 350000)
			m, err := shared.CreateMessage(shared.TypeCommandResp, agent.AgentID, shared.CommandResponsePayload{CommandID: id, Success: true, Output: data})
			if err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			switch tc.name {
			case "complete":
				s.handleCommandResponse(agent, m)
				if history := s.GetCommandResults(agent.AgentID, 10); len(history) != 1 || history[0].CommandID != "command" {
					t.Fatal("chunk leaked to normal command history")
				}
			case "canceled":
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = canceled
			case "timeout":
				bounded, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
				defer cancel()
				ctx = bounded
			case "rejected":
				ack, err := shared.CreateMessage(shared.TypeCommandAck, agent.AgentID, map[string]string{"command_id": id, "status": "rejected"})
				if err != nil {
					t.Fatal(err)
				}
				s.handleCommandAck(agent, ack)
			}
			r, err := s.WaitCommandResult(ctx, id, nil)
			switch tc.name {
			case "complete":
				if err != nil || r.Output != data {
					t.Fatalf("payload not delivered: %v", err)
				}
			case "rejected":
				if err != nil || r.Status != "failed" {
					t.Fatalf("rejection not delivered: %v", err)
				}
			default:
				if !errors.Is(err, ctx.Err()) || r != nil {
					t.Fatalf("unexpected cancellation: %v", err)
				}
			}
			if len(s.commandResults) != 1 || s.commandResults["command"] == nil {
				t.Fatal("cache still holds a chunk or lost ordinary history")
			}
			s.handleCommandResponse(agent, m)
			if len(s.commandResults) != 1 {
				t.Fatal("late reply recreated the chunk")
			}
		})
	}
}

func TestBackupChunkSendFailureRemovesPendingEntry(t *testing.T) {
	s, agent := commandWaitFixture()
	s.agents = map[string]*AgentConnection{agent.AgentID: agent}
	_, err := s.SendRuntimeOperation(agent.AgentID, shared.RuntimeOperationRequest{
		ProtocolVersion: shared.RuntimeOperationProtocolVersion, Action: shared.RuntimeActionVaultRead,
		InstallationID: "default", Cluster: "BackupVault", Shard: "Archive",
	}, 30)
	if err == nil || len(s.commandResults) != 1 {
		t.Fatalf("pending cache after failure: %d, error: %v", len(s.commandResults), err)
	}
	if IsBackupChunk(shared.RuntimeActionBackupStage) || IsBackupChunk(shared.RuntimeActionRestoreComplete) {
		t.Fatal("ordinary backup actions should retain their history")
	}
}

func TestBackupChunkDeadlineIncludesGatewayAndAgentLockWait(t *testing.T) {
	for _, name := range []string{"gateway", "agent"} {
		t.Run(name, func(t *testing.T) {
			s, node := commandWaitFixture()
			s.agents = map[string]*AgentConnection{node.AgentID: node}
			if name == "gateway" {
				s.agentMutex.Lock()
				defer s.agentMutex.Unlock()
			} else {
				node.Mutex.Lock()
				defer node.Mutex.Unlock()
			}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := s.SendRuntimeOperationContext(ctx, node.AgentID, shared.RuntimeOperationRequest{
					ProtocolVersion: shared.RuntimeOperationProtocolVersion, Action: shared.RuntimeActionVaultRead,
					InstallationID: "default", Cluster: "BackupVault", Shard: "Archive",
				}, 30)
				done <- err
			}()
			select {
			case err := <-done:
				if !errors.Is(err, context.DeadlineExceeded) || len(s.commandResults) != 1 {
					t.Fatalf("blocked send leaked or ignored timeout: %v, records=%d", err, len(s.commandResults))
				}
			case <-time.After(time.Second):
				t.Fatal("blocked send outlived deadline")
			}
		})
	}
}
