package agent

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"dont/internal/shardtransfer"
	"dont/shared"

	"github.com/google/uuid"
	"github.com/shirou/gopsutil/v3/disk"
)

var errVaultChunk = errors.New("加密备份传输失败，请核对安装、文件和磁盘空间")

// Persist only the identity of the first accepted chunk. A new lease must not
// complete an abandoned upload, even if the file happens to have the right size.
type vaultUpload struct {
	BackupID         string `json:"backup_id"`
	Size             int64  `json:"size"`
	TopologyRevision string `json:"topology_revision"`
}

func uploadFor(req shared.RuntimeOperationRequest) vaultUpload {
	return vaultUpload{BackupID: req.Backup.BackupID, Size: req.Backup.Size, TopologyRevision: req.TopologyRevision}
}

func validateVaultChunk(req shared.RuntimeOperationRequest) error {
	b := req.Backup
	if b == nil || req.Cluster != "BackupVault" || req.Shard != "Archive" || b.ContentSize != 0 || b.FileCount != 0 || b.PublishShared || b.SHA256 != "" || b.SharedSHA256 != "" || b.Offset < 0 || b.Offset >= 64<<30 {
		return errVaultChunk
	}
	id, err := uuid.Parse(b.BackupID)
	if err != nil || id == uuid.Nil || id.String() != b.BackupID {
		return errVaultChunk
	}
	if req.Action == shared.RuntimeActionVaultRead {
		if len(b.Data) != 0 || b.Size != 0 {
			return errVaultChunk
		}
		return nil
	}
	if len(b.Data) == 0 || len(b.Data) > shardtransfer.MaxChunkBytes || b.Size <= 0 || b.Size > 64<<30 || b.Offset+int64(len(b.Data)) > b.Size {
		return errVaultChunk
	}
	return nil
}

// Store only opaque encrypted bytes, outside every game and save directory.
// Only the final link is readable. Lost connections never publish partial files.
func (a *Agent) vaultChunk(ctx context.Context, req shared.RuntimeOperationRequest) (result shared.RuntimeOperationResult, err error) {
	result = runtimeResult(req, shared.RuntimeOutcomeConfirmed, "加密备份分段传输完成")
	defer func() {
		if err != nil {
			result.Outcome = shared.RuntimeOutcomeFailed
			result.Message = errVaultChunk.Error()
			err = errVaultChunk
		}
	}()
	if a.Config.OperationStateFile == "" || ctx.Err() != nil || validateVaultChunk(req) != nil {
		return result, errVaultChunk
	}
	base := a.Config.OperationStateFile + ".vault"
	dir := filepath.Join(base, req.InstallationID)
	write := req.Action == shared.RuntimeActionVaultWrite
	for _, path := range []string{base, dir} {
		if write {
			if e := os.Mkdir(path, 0700); e != nil && !os.IsExist(e) {
				return result, e
			}
		}
		info, e := os.Lstat(path)
		if e != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
			return result, errVaultChunk
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return result, err
	}
	defer root.Close()
	b := req.Backup
	response := &shared.RuntimeBackupResult{BackupID: b.BackupID, Offset: b.Offset}
	result.Backup = response
	name := b.BackupID + ".age"
	if !write {
		info, e := root.Lstat(name)
		if e != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() <= b.Offset || info.Size() > 64<<30 {
			return result, errVaultChunk
		}
		f, e := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if e != nil {
			return result, e
		}
		defer f.Close()
		if opened, e := f.Stat(); e != nil || !os.SameFile(info, opened) || opened.Size() != info.Size() {
			return result, errVaultChunk
		}
		response.Size = info.Size()
		response.Data = make([]byte, min(info.Size()-b.Offset, shardtransfer.MaxChunkBytes))
		if _, e = f.ReadAt(response.Data, b.Offset); e != nil {
			return result, e
		}
		response.NextOffset = b.Offset + int64(len(response.Data))
		response.Complete = response.NextOffset == info.Size()
		result.Outcome = shared.RuntimeOutcomeObserved
		return result, nil
	}
	part := name + ".partial"
	flags := os.O_WRONLY | os.O_APPEND | syscall.O_NONBLOCK
	var before os.FileInfo
	if b.Offset == 0 {
		pruneVaultPartials(ctx, root, time.Now().Add(-5*time.Hour))
		usage, e := disk.Usage(dir)
		if e != nil || usage.Free < uint64(b.Size)+(256<<20) {
			return result, errVaultChunk
		}
		if _, e = root.Lstat(name); !os.IsNotExist(e) {
			return result, errVaultChunk
		}
		flags |= os.O_CREATE | os.O_EXCL
	} else {
		info, e := root.Lstat(part)
		if e != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() != b.Offset {
			return result, errVaultChunk
		}
		before = info
	}
	if ctx.Err() != nil || req.LeaseExpiresAt == nil || !req.LeaseExpiresAt.After(a.now()) {
		return result, errVaultChunk
	}
	file, e := root.OpenFile(part, flags, 0600)
	if e != nil {
		return result, e
	}
	opened, e := file.Stat()
	if e != nil || !opened.Mode().IsRegular() || opened.Size() != b.Offset || before != nil && !os.SameFile(before, opened) {
		_ = file.Close()
		return result, errVaultChunk
	}
	defer func() {
		if err != nil {
			_ = root.Remove(part)
		}
	}()
	n, e := file.Write(b.Data)
	if n != len(b.Data) && e == nil {
		e = io.ErrShortWrite
	}
	response.Size = b.Size
	response.NextOffset = b.Offset + int64(n)
	if e == nil && response.NextOffset == b.Size {
		e = file.Sync()
	}
	if e = errors.Join(e, file.Close()); e != nil {
		return result, e
	}
	if response.NextOffset == b.Size {
		if current, e := root.Lstat(part); e != nil || !os.SameFile(opened, current) || current.Size() != b.Size ||
			ctx.Err() != nil || !req.LeaseExpiresAt.After(a.now()) {
			return result, errVaultChunk
		}
		if e = root.Link(part, name); e != nil {
			return result, e
		}
		if e = root.Remove(part); e != nil {
			return result, e
		}
		response.Complete = true
	}
	return result, nil
}

// No background scan. An upload lasts at most four hours. Reclaim abandoned
// partials only on the next transfer, never deleting a published archive.
func pruneVaultPartials(ctx context.Context, root *os.Root, before time.Time) {
	directory, err := root.Open(".")
	if err != nil {
		return
	}
	defer directory.Close()
	for ctx.Err() == nil {
		batch, readErr := directory.ReadDir(128)
		for _, entry := range batch {
			id, ok := strings.CutSuffix(entry.Name(), ".age.partial")
			if !ok {
				continue
			}
			parsed, e := uuid.Parse(id)
			if e != nil || parsed.String() != id {
				continue
			}
			info, e := root.Lstat(entry.Name())
			if e == nil && info.Mode().IsRegular() && info.ModTime().Before(before) {
				_ = root.Remove(entry.Name())
			}
		}
		if readErr != nil {
			return
		}
	}
}
