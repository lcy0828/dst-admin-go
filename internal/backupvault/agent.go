package backupvault

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"dont/internal/agents"
	"dont/internal/backupstorage"
	"dont/internal/operationlease"
	"dont/internal/shardtransfer"
	"dont/shared"
	"github.com/google/uuid"
)

type agentRuntime interface {
	RuntimeTarget(string) (agents.RuntimeTarget, error)
	ExecuteRuntime(context.Context, string, shared.RuntimeOperationRequest, int) (agents.RuntimeExecutionResult, error)
}
type AgentStorage struct {
	runtime agentRuntime
	leases  *operationlease.Service
}

func NewAgentStorage(runtime agentRuntime, leases *operationlease.Service) *AgentStorage {
	return &AgentStorage{runtime, leases}
}

func (a *AgentStorage) available(d Destination) bool {
	if d.Kind != "agent" || !strings.HasPrefix(d.TargetID, "agent:") || d.InstallationID == "" {
		return false
	}
	target, err := a.runtime.RuntimeTarget(strings.TrimPrefix(d.TargetID, "agent:"))
	if err != nil || target.ID != d.TargetID || !target.Configured || !target.Online || !slices.Contains(target.Capabilities, shared.RuntimeVaultCapability) {
		return false
	}
	return slices.ContainsFunc(target.Installations, func(i agents.RuntimeInstallation) bool { return i.ID == d.InstallationID })
}

func (a *AgentStorage) chunk(ctx context.Context, d Destination, b shared.RuntimeBackupRequest, lease *operationlease.Lease) (*shared.RuntimeBackupResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 65*time.Second)
	defer cancel()
	req := shared.RuntimeOperationRequest{ProtocolVersion: shared.RuntimeOperationProtocolVersion, OperationID: uuid.NewString(), InstallationID: d.InstallationID, Cluster: "BackupVault", Shard: "Archive", TopologyRevision: d.identity(), Action: shared.RuntimeActionVaultRead, Backup: &b}
	expected := shared.RuntimeOutcomeObserved
	if lease != nil {
		if time.Until(lease.ExpiresAt) < 2*time.Minute {
			renewed, e := a.leases.Renew(ctx, *lease, 5*time.Minute)
			if e != nil {
				return nil, ErrAgent
			}
			*lease = renewed
		}
		req.Action = shared.RuntimeActionVaultWrite
		req.OperationKey = req.OperationID
		// A queued request must not remain writable for the rest of the
		// transfer lease after its own response deadline has elapsed.
		expires, _ := ctx.Deadline()
		if lease.ExpiresAt.Before(expires) {
			expires = lease.ExpiresAt
		}
		req.LeaseID, req.FencingToken, req.LeaseExpiresAt = lease.LeaseID, lease.FencingToken, &expires
		expected = shared.RuntimeOutcomeConfirmed
	}
	res, err := a.runtime.ExecuteRuntime(ctx, d.TargetID, req, 60)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
		return nil, context.DeadlineExceeded
	}
	if err != nil || res.Result.Outcome != expected {
		return nil, ErrAgent
	}
	if lease != nil && (res.Result.OperationKey != req.OperationKey || res.Result.FencingToken != req.FencingToken) {
		return nil, ErrVerify
	}
	v := res.Result.Backup
	if v == nil || v.BackupID != b.BackupID || v.Offset != b.Offset || v.NextOffset <= v.Offset || v.Size < v.NextOffset || v.Size > 64<<30 || v.Complete != (v.NextOffset == v.Size) {
		return nil, ErrVerify
	}
	return v, nil
}

func (a *AgentStorage) put(ctx context.Context, d Destination, name string, source *os.File, size int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if source == nil || !backupstorage.ValidName(name) || size <= 0 || size > 64<<30 {
		return ErrInvalid
	}
	if info, err := source.Stat(); err != nil || !info.Mode().IsRegular() || info.Size() != size {
		return ErrInvalid
	}
	if !a.available(d) {
		return ErrAgent
	}
	lease, err := a.leases.Acquire(ctx, "vault:"+d.identity(), "copy:"+name, 5*time.Minute)
	if err != nil {
		return ErrBusy
	}
	defer func() { _ = a.leases.Release(lease) }()
	buffer := make([]byte, shardtransfer.MaxChunkBytes)
	for offset := int64(0); offset < size; {
		block := buffer[:min(int64(len(buffer)), size-offset)]
		if _, err = source.ReadAt(block, offset); err != nil {
			return err
		}
		v, err := a.chunk(ctx, d, shared.RuntimeBackupRequest{BackupID: strings.TrimSuffix(name, ".age"), Offset: offset, Size: size, Data: block}, &lease)
		if err != nil {
			return err
		}
		if v.Size != size || v.NextOffset != offset+int64(len(block)) || len(v.Data) != 0 {
			return ErrVerify
		}
		offset = v.NextOffset
	}
	return nil
}

func (a *AgentStorage) get(ctx context.Context, d Destination, name string, dst io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if dst == nil || !backupstorage.ValidName(name) {
		return ErrInvalid
	}
	if !a.available(d) {
		return ErrAgent
	}
	var size, offset int64
	for {
		v, err := a.chunk(ctx, d, shared.RuntimeBackupRequest{BackupID: strings.TrimSuffix(name, ".age"), Offset: offset}, nil)
		if err != nil {
			return err
		}
		if size != 0 && size != v.Size || v.NextOffset-offset != int64(len(v.Data)) || len(v.Data) > shardtransfer.MaxChunkBytes {
			return ErrVerify
		}
		n, err := dst.Write(v.Data)
		if err != nil {
			return err
		}
		if n != len(v.Data) {
			return io.ErrShortWrite
		}
		if v.Complete {
			return nil
		}
		size, offset = v.Size, v.NextOffset
	}
}
