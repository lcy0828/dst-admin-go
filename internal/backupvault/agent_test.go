package backupvault

import (
	"bytes"
	"context"
	"os"
	"testing"
	"time"

	"dont/internal/agents"
	"dont/internal/operationlease"
	"dont/shared"
	"github.com/google/uuid"
)

type vaultRuntime struct {
	data                                                []byte
	calls                                               int
	unavailable, offline, corrupt, wrongLease, timedOut bool
}

func (f *vaultRuntime) RuntimeTarget(agentID string) (agents.RuntimeTarget, error) {
	return agents.RuntimeTarget{ID: "agent:" + agentID, Online: !f.offline, Configured: !f.unavailable, Installations: []agents.RuntimeInstallation{{ID: "example"}}, Capabilities: []string{shared.RuntimeVaultCapability}}, nil
}
func (f *vaultRuntime) ExecuteRuntime(ctx context.Context, target string, r shared.RuntimeOperationRequest, timeout int) (agents.RuntimeExecutionResult, error) {
	f.calls++
	b := r.Backup
	limit, bounded := ctx.Deadline()
	if !bounded || time.Until(limit) > 65*time.Second {
		return agents.RuntimeExecutionResult{}, ErrAgent
	}
	if f.timedOut {
		return agents.RuntimeExecutionResult{}, context.DeadlineExceeded
	}
	if target != "agent:node" || r.InstallationID != "example" || timeout != 60 || b == nil {
		return agents.RuntimeExecutionResult{}, ErrAgent
	}
	res := &shared.RuntimeBackupResult{BackupID: b.BackupID, Offset: b.Offset}
	outcome := shared.RuntimeOutcomeConfirmed
	if r.Action == shared.RuntimeActionVaultWrite {
		if r.LeaseID == "" || r.FencingToken == 0 || int64(len(f.data)) != b.Offset || r.LeaseExpiresAt == nil || r.LeaseExpiresAt.After(limit) {
			return agents.RuntimeExecutionResult{}, ErrAgent
		}
		f.data = append(f.data, b.Data...)
		res.NextOffset, res.Size = int64(len(f.data)), b.Size
	} else {
		outcome = shared.RuntimeOutcomeObserved
		res.Size = int64(len(f.data))
		res.NextOffset = min(b.Offset+128<<10, res.Size)
		res.Data = f.data[b.Offset:res.NextOffset]
	}
	res.Complete = res.NextOffset == res.Size
	if f.corrupt {
		res.BackupID = uuid.NewString()
	}
	if f.wrongLease {
		r.FencingToken++
	}
	return agents.RuntimeExecutionResult{Result: shared.RuntimeOperationResult{Backup: res, Outcome: outcome, OperationKey: r.OperationKey, FencingToken: r.FencingToken}}, nil
}
func TestAgentRemoteReceiptAndRouting(t *testing.T) {
	s := newVault(t)
	leases := operationlease.NewService(s.db, "test_")
	if err := leases.Migrate(); err != nil {
		t.Fatal(err)
	}
	f := &vaultRuntime{}
	remote := NewAgentStorage(f, leases)
	d := Destination{Kind: "agent", TargetID: "agent:node", InstallationID: "example"}
	if !remote.available(d) {
		t.Fatal("registered installation not found")
	}
	file, err := os.CreateTemp(t.TempDir(), "tmp")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	contents := bytes.Repeat([]byte{1, 2, 3}, 200000)
	if _, err = file.Write(contents); err != nil {
		t.Fatal(err)
	}
	name := uuid.NewString() + ".age"
	if err = remote.put(t.Context(), d, name, file, 0); err != ErrInvalid {
		t.Fatalf("accepted empty upload: %v", err)
	}
	if err = remote.put(t.Context(), d, name, file, 1); err != ErrInvalid {
		t.Fatalf("accepted truncated upload: %v", err)
	}
	if err = remote.put(t.Context(), d, "other", file, int64(len(contents))); err != ErrInvalid {
		t.Fatalf("accepted invalid name: %v", err)
	}
	if err = remote.put(t.Context(), d, name, file, int64(len(contents))); err != nil {
		t.Fatal(err)
	}
	var dst bytes.Buffer
	if err = remote.get(t.Context(), d, name, &dst); err != nil || !bytes.Equal(dst.Bytes(), contents) || f.calls != 8 {
		t.Fatalf("calls=%d read=%d err=%v", f.calls, dst.Len(), err)
	}
	f.corrupt = true
	if err = remote.get(t.Context(), d, name, &dst); err != ErrVerify {
		t.Fatal(err)
	}
	f.data, f.corrupt, f.wrongLease = nil, false, true
	if err = remote.put(t.Context(), d, name, file, int64(len(contents))); err != ErrVerify {
		t.Fatalf("accepted stale receipt: %v", err)
	}
	f.timedOut = true
	calls := f.calls
	if err = remote.get(t.Context(), d, name, &dst); err != context.DeadlineExceeded || f.calls != calls+1 {
		t.Fatalf("timeout not surfaced or retried: %v", err)
	}
	f.timedOut = false
	f.offline = true
	if err = remote.get(t.Context(), d, name, &dst); err != ErrAgent {
		t.Fatalf("offline target accepted: %v", err)
	}
	f.unavailable, f.offline = true, false
	if err = remote.get(t.Context(), d, name, &dst); err != ErrAgent {
		t.Fatal(err)
	}
	d.TargetID = "local"
	if remote.available(d) {
		t.Fatal("agent target fell back to local")
	}
}
