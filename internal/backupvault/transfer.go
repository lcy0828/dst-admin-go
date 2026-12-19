package backupvault

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"
	"syscall"

	"dont/internal/backupstorage"
	"dont/internal/distributedbackup"
	"dont/internal/machinerecovery"
	"dont/internal/saveimport"
	"dont/internal/tempfiles"

	"github.com/google/uuid"
	"github.com/jinzhu/gorm"
	"github.com/shirou/gopsutil/v3/disk"
)

// Public error messages never interpolate credentials, URLs, OS paths,
// upstream error bodies or data from a potentially untrusted archive.
func Message(err error) string {
	for _, safe := range []error{ErrInvalid, ErrChanged, ErrKey, ErrUnconfigured, ErrBusy, ErrVerify, ErrDecode, ErrAgent, ErrBackup, ErrMachine, ErrInterrupted, machinerecovery.ErrBusy} {
		if errors.Is(err, safe) {
			return safe.Error()
		}
	}
	switch {
	case errors.Is(err, context.Canceled):
		return "任务已取消，请核对目标文件"
	case errors.Is(err, context.DeadlineExceeded):
		return "备份传输超时，请检查网络并核对目标文件"
	case errors.Is(err, backupstorage.ErrPermission), errors.Is(err, os.ErrPermission):
		return "无法访问备份位置，请检查权限和访问凭据"
	case errors.Is(err, backupstorage.ErrNotFound), errors.Is(err, os.ErrNotExist):
		return "未找到备份目录或文件，请检查保存位置和文件名"
	case errors.Is(err, backupstorage.ErrNoSpace), errors.Is(err, syscall.ENOSPC), errors.Is(err, saveimport.ErrInsufficientSpace):
		return "磁盘空间不足，请清理后重试"
	case errors.Is(err, backupstorage.ErrTooLarge), errors.Is(err, saveimport.ErrArchiveTooLarge):
		return "文件超过存储或导入大小限制"
	case errors.Is(err, backupstorage.ErrConflict):
		return "目标文件已存在，未覆盖原文件"
	case errors.Is(err, distributedbackup.ErrIntegrity), errors.Is(err, distributedbackup.ErrIncomplete):
		return "房间备份不完整或文件与清单不符，请检查备份文件或选择其他备份"
	case errors.Is(err, distributedbackup.ErrNotFound):
		return "找不到所选房间备份"
	case errors.Is(err, backupstorage.ErrUnavailable):
		return "无法连接备份位置，请检查地址、网络和权限"
	case errors.Is(err, backupstorage.ErrIncomplete):
		return "备份传输不完整，未通过校验"
	}
	return "备份处理失败，请检查源文件、存储位置和剩余空间"
}

type boundedWriter struct {
	ctx        context.Context
	dst        io.Writer
	remaining  int64
	root       string
	untilCheck int64
}

func (b *boundedWriter) Write(p []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	if int64(len(p)) > b.remaining {
		return 0, backupstorage.ErrTooLarge
	}
	if b.root != "" && b.untilCheck <= 0 {
		usage, err := disk.Usage(b.root)
		if err != nil {
			return 0, err
		}
		if usage.Free < 256<<20 {
			return 0, backupstorage.ErrNoSpace
		}
		b.untilCheck = 32 << 20
	}
	n, err := b.dst.Write(p)
	b.remaining -= int64(n)
	b.untilCheck -= int64(n)
	return n, err
}

func (s *Service) transfer(ctx context.Context, in Input, r *Record) error {
	_, _ = s.jobs.UpdateProgress(r.JobID, 5, "正在校验源文件并加密")
	file, err := tempfiles.Create(ctx, s.root, tempfiles.Exports)
	if err != nil {
		return err
	}
	defer file.Close()
	sum := sha256.New()
	limit := int64(64 << 30)
	if in.Kind == "oss" || in.Kind == "cos" || in.Kind == "s3" {
		limit = 5 << 30
	}
	dst := &boundedWriter{ctx: ctx, dst: io.MultiWriter(file, sum), remaining: limit, root: s.root}
	if r.Kind == "machine" {
		s.packing.Store(true)
		err = s.machine(ctx, dst, in.Password, s.root)
		s.packing.Store(false)
		if err != nil {
			if errors.Is(err, machinerecovery.ErrBusy) || errors.Is(err, backupstorage.ErrTooLarge) || errors.Is(err, backupstorage.ErrNoSpace) || ctx.Err() != nil {
				return err
			}
			return ErrMachine
		}
	} else if err = s.encryptRoom(ctx, r.BackupSetID, dst, in.Password); err != nil {
		return err
	}
	if err = file.Sync(); err != nil {
		return err
	}
	r.Size = limit - dst.remaining
	r.Digest = hex.EncodeToString(sum.Sum(nil))
	if r.Size <= 0 {
		return ErrVerify
	}
	_, _ = s.jobs.UpdateProgress(r.JobID, 40, "正在复制加密备份")
	if in.Kind == "agent" {
		if s.remote == nil {
			return ErrAgent
		}
		err = s.remote.put(ctx, in.Destination, r.FileName, file.File, r.Size)
	} else {
		err = backupstorage.Put(ctx, in.storage(), r.FileName, file.File)
	}
	if err != nil {
		return err
	}
	_, _ = s.jobs.UpdateProgress(r.JobID, 80, "已传输，正在重新读取并校验副本")
	sum.Reset()
	check := &boundedWriter{ctx: ctx, dst: sum, remaining: r.Size}
	if err = s.fetch(ctx, in, r.FileName, check); err != nil {
		return err
	}
	if check.remaining != 0 || r.Digest != hex.EncodeToString(sum.Sum(nil)) {
		return ErrVerify
	}
	return ctx.Err()
}

// The exporter reuses compressed entries. Estimate the scratch ZIP from
// the source parts before writing it, leaving space for other panel work.
func checkExportSpace(parts []distributedbackup.Part, free uint64) error {
	const reserve = 256 << 20
	for _, part := range parts {
		if part.Size <= 0 {
			return ErrBackup
		}
		if free < uint64(part.Size)+reserve {
			return backupstorage.ErrNoSpace
		}
		free -= uint64(part.Size)
	}
	return nil
}

func (s *Service) exportRoom(ctx context.Context, id string) (*tempfiles.File, int64, error) {
	v, err := s.export.InspectLegacy(ctx, id)
	if err != nil {
		return nil, 0, err
	}
	if !restorable(v) {
		return nil, 0, ErrBackup
	}
	space, err := disk.Usage(s.root)
	if err != nil {
		return nil, 0, err
	}
	if err := checkExportSpace(v.Parts, space.Free); err != nil {
		return nil, 0, err
	}
	file, set, err := s.export.Export(ctx, id)
	if err != nil {
		return nil, 0, err
	}
	info, err := file.Stat()
	if err == nil {
		switch {
		case !restorable(set):
			err = ErrBackup
		case info.Size() > saveimport.MaxUploadBytes:
			err = saveimport.ErrArchiveTooLarge
		}
	}
	if err != nil {
		file.Close()
		return nil, 0, err
	}
	return file, info.Size(), nil
}

func (s *Service) encryptRoom(ctx context.Context, id string, dst io.Writer, password string) error {
	file, _, err := s.exportRoom(ctx, id)
	if err != nil {
		return err
	}
	defer file.Close()
	w, err := machinerecovery.Encrypt(dst, password)
	if err != nil {
		return err
	}
	if _, err = io.Copy(w, file); err != nil {
		return err
	}
	return w.Close()
}

func (s *Service) fetch(ctx context.Context, in Input, name string, dst io.Writer) error {
	if in.Kind == "agent" {
		if s.remote == nil {
			return ErrAgent
		}
		return s.remote.get(ctx, in.Destination, name, dst)
	}
	return backupstorage.Get(ctx, in.storage(), name, dst)
}

// ImportSet uses the same scanner and deployment policies as a ZIP upload.
// The new-room constraint remains enforced after the import dialog is closed.
func (s *Service) ImportSet(ctx context.Context, id string) (saveimport.Session, error) {
	select {
	case s.gate <- struct{}{}:
		defer func() { <-s.gate }()
	default:
		return saveimport.Session{}, ErrBusy
	}
	file, size, err := s.exportRoom(ctx, id)
	if err != nil {
		return saveimport.Session{}, err
	}
	defer file.Close()
	return s.imports.UploadForNewRoom(ctx, "", file, size)
}

// File names, not just database IDs, also work after loss of the controller.
// Where a local receipt exists, pin the exact bytes before checking age.
func (s *Service) ImportCopy(ctx context.Context, name, password string) (session saveimport.Session, err error) {
	id, e := uuid.Parse(strings.TrimSuffix(name, ".age"))
	if e != nil || id == uuid.Nil || name != id.String()+".age" || password != "" && !validPassword(password) {
		return session, ErrInvalid
	}
	in, err := s.settings()
	if err != nil {
		return session, err
	}
	if in.Kind == "" {
		return session, ErrUnconfigured
	}
	if password == "" {
		password = in.Password
	}
	var record Record
	err = s.db.Table(s.recordsTable).Where("id = ? AND destination = ?", id.String(), in.identity()).First(&record).Error
	if err != nil && !gorm.IsRecordNotFoundError(err) {
		return session, err
	}
	if record.Kind == "machine" {
		return session, ErrBackup
	}
	release, err := s.reserve("import:" + name)
	if err != nil {
		return session, err
	}
	defer release()
	err = s.run(ctx, in, func(ctx context.Context) error {
		file, err := tempfiles.Create(ctx, s.root, tempfiles.Exports)
		if err != nil {
			return err
		}
		defer file.Close()
		sum := sha256.New()
		dst := &boundedWriter{ctx: ctx, dst: io.MultiWriter(file, sum), remaining: saveimport.MaxUploadBytes + (16 << 20), root: s.root}
		if err = s.fetch(ctx, in, name, dst); err != nil {
			return err
		}
		if record.Status == "verified" && record.Digest != hex.EncodeToString(sum.Sum(nil)) {
			return ErrVerify
		}
		size, err := file.Seek(0, io.SeekCurrent)
		if err != nil {
			return err
		}
		if _, err = file.Seek(0, io.SeekStart); err != nil {
			return err
		}
		plain, err := machinerecovery.Decrypt(file, password)
		if err != nil {
			return ErrDecode
		}
		reader := bufio.NewReader(plain)
		signature, err := reader.Peek(4)
		if err != nil || string(signature) != "PK\x03\x04" {
			return ErrDecode
		}
		// UploadWithSize publishes only after it has read through authenticated EOF.
		session, err = s.imports.UploadWithSize(ctx, "", "room.zip", reader, min(size, saveimport.MaxUploadBytes))
		if err != nil && !errors.Is(err, saveimport.ErrInsufficientSpace) && !errors.Is(err, saveimport.ErrArchiveTooLarge) && !errors.Is(err, syscall.ENOSPC) && ctx.Err() == nil {
			return ErrDecode
		}
		return err
	})
	return session, err
}
