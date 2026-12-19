package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"dont/shared"
	"github.com/google/uuid"
)

func TestVaultTransferIsBoundedAndIndependentOfRoomState(t *testing.T) {
	a, installation := newShardOperationAgent(t, &fakeShardRuntime{})
	id := uuid.NewString()
	makeRequest := func(action shared.RuntimeAction, offset int64, data string) shared.RuntimeOperationRequest {
		r := runtimeOperationRequest(action)
		r.Cluster, r.Shard = "BackupVault", "Archive"
		r.OperationID, r.OperationKey = uuid.NewString(), uuid.NewString()
		r.Backup = &shared.RuntimeBackupRequest{BackupID: id, Offset: offset}
		if action == shared.RuntimeActionVaultWrite {
			r.Backup.Data = []byte(data)
			r.Backup.Size = 6
		}
		return r
	}
	execute := func(req shared.RuntimeOperationRequest, success bool) shared.RuntimeOperationResult {
		t.Helper()
		result, err := a.executeRuntimeOperation(string(req.Action), &req, 30)
		if success != (err == nil) {
			t.Fatalf("success=%v, result=%+v, err=%v", success, result, err)
		}
		return result
	}
	dir := filepath.Join(a.Config.OperationStateFile+".vault", installation.ID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-6 * time.Hour)
	stale := filepath.Join(dir, uuid.NewString()+".age.partial")
	published := filepath.Join(dir, uuid.NewString()+".age")
	for _, name := range []string{stale, published} {
		if err := os.WriteFile(name, []byte("older"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(name, old, old); err != nil {
			t.Fatal(err)
		}
	}
	first := makeRequest(shared.RuntimeActionVaultWrite, 0, "abc")
	if r := execute(first, true); r.Backup == nil || r.Backup.Complete || r.Backup.NextOffset != 3 {
		t.Fatal(r)
	}
	if !execute(first, true).Idempotent {
		t.Fatal("duplicate write was not coalesced")
	}
	execute(makeRequest(shared.RuntimeActionVaultRead, 0, ""), false)
	execute(makeRequest(shared.RuntimeActionVaultWrite, 2, "def"), false)
	changedSize := makeRequest(shared.RuntimeActionVaultWrite, 3, "d")
	changedSize.Backup.Size = 4
	execute(changedSize, false)
	changedTarget := makeRequest(shared.RuntimeActionVaultWrite, 3, "d")
	changedTarget.TopologyRevision = "changed"
	execute(changedTarget, false)
	expired := makeRequest(shared.RuntimeActionVaultWrite, 3, "d")
	past := time.Now().Add(-time.Second)
	expired.LeaseExpiresAt = &past
	execute(expired, false)
	outdated := makeRequest(shared.RuntimeActionVaultWrite, 3, "d")
	outdated.LeaseID = "other"
	execute(outdated, false)
	execute(makeRequest(shared.RuntimeActionVaultWrite, 3, "d"), true)
	if r := execute(makeRequest(shared.RuntimeActionVaultWrite, 4, "ef"), true); r.Backup == nil || !r.Backup.Complete {
		t.Fatal(r)
	}
	execute(makeRequest(shared.RuntimeActionVaultWrite, 0, "abc"), false)
	if r := execute(makeRequest(shared.RuntimeActionVaultRead, 1, ""), true); r.Backup == nil || !r.Backup.Complete || string(r.Backup.Data) != "bcdef" {
		t.Fatal(r)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("abandoned transfer remains: %v", err)
	}
	if _, err := os.Stat(published); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(dir, id+".age")); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("info=%v err=%v", info, err)
	}
	for _, modify := range []func(*shared.RuntimeOperationRequest){
		func(r *shared.RuntimeOperationRequest) { r.InstallationID = "other" },
		func(r *shared.RuntimeOperationRequest) { r.Backup.BackupID = "../file" },
		func(r *shared.RuntimeOperationRequest) { r.Cluster = "Cluster_1" },
		func(r *shared.RuntimeOperationRequest) { r.Backup.Size = 65 << 30 },
		func(r *shared.RuntimeOperationRequest) { r.LeaseID = "" },
	} {
		r := makeRequest(shared.RuntimeActionVaultWrite, 0, "123456")
		r.Backup.BackupID = uuid.NewString()
		modify(&r)
		execute(r, false)
	}
	id = uuid.NewString()
	if err := os.Symlink(filepath.Join(installation.SavePath, "Cluster_1", "cluster.ini"), filepath.Join(dir, id+".age")); err != nil {
		t.Fatal(err)
	}
	execute(makeRequest(shared.RuntimeActionVaultRead, 0, ""), false)
	id = uuid.NewString()
	abandoned := makeRequest(shared.RuntimeActionVaultWrite, 0, "abc")
	abandoned.LeaseID, abandoned.FencingToken = "lease-2", 2
	execute(abandoned, true)
	oldChunk := makeRequest(shared.RuntimeActionVaultWrite, 3, "def")
	id = uuid.NewString()
	next := makeRequest(shared.RuntimeActionVaultWrite, 0, "ghi")
	next.LeaseID, next.FencingToken = "lease-3", 3
	execute(next, true)
	reloaded, err := loadShardOperationState(a.Config.OperationStateFile)
	if err != nil {
		t.Fatal(err)
	}
	a.shardState = reloaded
	oldChunk.FencingToken, oldChunk.LeaseID = next.FencingToken, next.LeaseID
	execute(oldChunk, false)
	oldChunk.Backup.BackupID = id
	execute(oldChunk, true)
	if !execute(oldChunk, true).Idempotent {
		t.Fatal("final receipt unavailable on duplicate")
	}
}

func TestVaultExpiredLeaseDoesNotPublish(t *testing.T) {
	a, installation := newShardOperationAgent(t, &fakeShardRuntime{})
	req := runtimeOperationRequest(shared.RuntimeActionVaultWrite)
	req.Cluster, req.Shard = "BackupVault", "Archive"
	req.Backup = &shared.RuntimeBackupRequest{BackupID: uuid.NewString(), Data: []byte("full"), Size: 4}
	dir := filepath.Join(a.Config.OperationStateFile+".vault", installation.ID)
	name := filepath.Join(dir, req.Backup.BackupID+".age")
	a.now = func() time.Time {
		if _, err := os.Stat(name + ".partial"); err == nil {
			return *req.LeaseExpiresAt
		}
		return time.Now()
	}
	if _, err := a.executeRuntimeOperation(string(req.Action), &req, 30); err == nil {
		t.Fatal("published after lease expired")
	}
	for _, path := range []string{name, name + ".partial"} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("file left after expiration: %v", err)
		}
	}
}
