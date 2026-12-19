package backupvault

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dont/internal/distributedbackup"
	"dont/internal/jobs"
	"dont/internal/machinerecovery"
	"dont/internal/saveimport"
	"dont/internal/tempfiles"

	"github.com/google/uuid"
	"github.com/jinzhu/gorm"
)

type Record struct {
	ID          string     `json:"id" gorm:"primary_key;type:char(36)"`
	Kind        string     `json:"kind" gorm:"type:varchar(12)"`
	Destination string     `json:"-" gorm:"type:char(64);index"`
	RoomID      string     `json:"roomId,omitempty" gorm:"type:varchar(255);index"`
	BackupSetID string     `json:"backupSetId,omitempty" gorm:"type:char(36)"`
	Name        string     `json:"name" gorm:"type:varchar(160)"`
	FileName    string     `json:"fileName" gorm:"type:varchar(64)"`
	Status      string     `json:"status" gorm:"type:varchar(16)"`
	Message     string     `json:"message,omitempty" gorm:"type:text"`
	Size        int64      `json:"size"`
	CreatedAt   time.Time  `json:"createdAt" gorm:"index"`
	VerifiedAt  *time.Time `json:"verifiedAt,omitempty"`
	JobID       string     `json:"jobId,omitempty" gorm:"type:char(36)"`
	Digest      string     `json:"-" gorm:"type:char(64)"`
}

type Coverage struct {
	Configured        bool       `json:"configured"`
	Automatic         bool       `json:"automatic"`
	LocalVerifiedAt   *time.Time `json:"localVerifiedAt,omitempty"`
	LatestLocalCopied bool       `json:"latestLocalCopied"`
	CopyVerifiedAt    *time.Time `json:"copyVerifiedAt,omitempty"`
	RestoredAt        *time.Time `json:"restoredAt,omitempty"`
	StartedAt         *time.Time `json:"startedAt,omitempty"`
	LastError         string     `json:"lastError,omitempty"`
}

type Exporter interface {
	InspectLegacy(context.Context, string) (distributedbackup.Set, error)
	Export(context.Context, string) (*tempfiles.File, distributedbackup.Set, error)
}

type remoteStorage interface {
	available(Destination) bool
	put(context.Context, Destination, string, *os.File, int64) error
	get(context.Context, Destination, string, io.Writer) error
}

type Service struct {
	db                                *gorm.DB
	root, settingsTable, recordsTable string
	sets                              *distributedbackup.Store
	export                            Exporter
	imports                           *saveimport.Service
	jobs                              *jobs.Service
	remote                            remoteStorage
	machine                           func(context.Context, io.Writer, string, string) error
	mu                                sync.Mutex
	active                            map[string]bool
	gate                              chan struct{}
	packing                           atomic.Bool
}

func New(db *gorm.DB, prefix, root string, sets *distributedbackup.Store, export Exporter, imports *saveimport.Service, jobService *jobs.Service, remote remoteStorage) (*Service, error) {
	prefix = strings.TrimSpace(prefix)
	s := &Service{
		db: db, root: root, settingsTable: prefix + "backup_vault_settings", recordsTable: prefix + "backup_vault_copy",
		sets: sets, export: export, imports: imports, jobs: jobService, remote: remote,
		machine: machinerecovery.CreateWithConfig, active: map[string]bool{}, gate: make(chan struct{}, 1),
	}
	if err := db.Table(s.settingsTable).AutoMigrate(&settingsRow{}).Error; err != nil {
		return nil, err
	}
	if err := db.Table(s.recordsTable).AutoMigrate(&Record{}).Error; err != nil {
		return nil, err
	}
	// Never resend an interrupted upload. Its final acknowledgement might
	// have been lost even though the destination already has the object.
	err := db.Table(s.recordsTable).Where("status = ?", "pending").Updates(map[string]any{"status": "failed", "message": ErrInterrupted.Error()}).Error
	return s, err
}

func (s *Service) Coverage(roomID string) (Coverage, error) {
	var c Coverage
	local, err := s.sets.Coverage(roomID)
	if err != nil {
		return c, err
	}
	c.LocalVerifiedAt, c.RestoredAt, c.StartedAt = local.VerifiedAt, local.RestoredAt, local.StartedAt
	in, err := s.settings()
	if errors.Is(err, ErrKey) {
		c.LastError = ErrKey.Error()
		return c, nil
	}
	if err != nil || in.Kind == "" {
		return c, err
	}
	c.Configured, c.Automatic = true, in.Automatic
	var recent Record
	query := func() *gorm.DB {
		return s.db.Table(s.recordsTable).Where("room_id = ? AND destination = ? AND kind = ?", roomID, in.identity(), "room")
	}
	err = query().Where("status <> ?", "pending").Order("created_at desc").First(&recent).Error
	if gorm.IsRecordNotFoundError(err) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if recent.Status == "failed" {
		c.LastError = recent.Message
	}
	var verified Record
	err = query().Where("status = ?", "verified").Order("verified_at desc").First(&verified).Error
	if gorm.IsRecordNotFoundError(err) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	c.CopyVerifiedAt = verified.VerifiedAt
	// A fresh upload of an older save is not evidence that the latest
	// local save has been copied. Earlier verified receipts still count.
	if local.SetID != "" {
		c.LatestLocalCopied = verified.BackupSetID == local.SetID
		if !c.LatestLocalCopied {
			var match Record
			err = query().Select("id").Where("status = ? AND backup_set_id = ?", "verified", local.SetID).First(&match).Error
			if err != nil && !gorm.IsRecordNotFoundError(err) {
				return c, err
			}
			c.LatestLocalCopied = err == nil
		}
	}
	return c, nil
}

// PackingMachine is true only while reading local backup files. Remote
// upload and readback do not prevent pruning unrelated local archives.
func (s *Service) PackingMachine() bool { return s.packing.Load() }

// CheckDeletion also protects copies waiting behind a slow upload: retention
// can run immediately after the next scheduled backup, before Export starts.
func (s *Service) CheckDeletion(value distributedbackup.Set) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.PackingMachine() || s.active[value.ID] {
		return distributedbackup.ErrInUse
	}
	return nil
}

// Run at most one expensive export/encryption/transfer at a time. Admission
// precedes job creation, so duplicate clicks cannot create unbounded runners.
func (s *Service) reserve(key string) (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active[key] || len(s.active) >= 16 {
		return nil, ErrBusy
	}
	s.active[key] = true
	return func() { s.mu.Lock(); delete(s.active, key); s.mu.Unlock() }, nil
}

func (s *Service) run(ctx context.Context, in Input, fn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Hour)
	defer cancel()
	select {
	case s.gate <- struct{}{}:
		defer func() { <-s.gate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	current, err := s.settings()
	if err != nil {
		return err
	}
	if !current.sameStorage(in) {
		return ErrChanged
	}
	return fn(ctx)
}

type RoomArchives struct {
	Items        []distributedbackup.RoomArchive `json:"items"`
	Total        int                             `json:"total"`
	NextBeforeID string                          `json:"nextBeforeId,omitempty"`
	Unavailable  int                             `json:"unavailable"`
}

func (s *Service) Archives(ctx context.Context, beforeID string) (RoomArchives, error) {
	var page RoomArchives
	ids, next, err := s.sets.LegacyBatch(beforeID)
	if err != nil {
		return page, err
	}
	if len(ids) > 0 {
		select {
		case s.gate <- struct{}{}:
			defer func() { <-s.gate }()
		default:
			return page, ErrBusy
		}
		for _, id := range ids {
			v, err := s.export.InspectLegacy(ctx, id)
			if err != nil && !errors.Is(err, distributedbackup.ErrNotFound) {
				return page, err
			}
			if err != nil || !v.Restorable && v.ArtifactState != "available" {
				page.Unavailable++
			}
		}
	}
	page.NextBeforeID = next
	page.Items, err = s.sets.RecoverableRooms()
	page.Total = len(page.Items)
	return page, err
}

func (s *Service) Replicate(ctx context.Context, setID string) (jobs.Job, error) {
	value, err := s.sets.GetSet(setID)
	if err == nil && !value.Restorable && (value.ContentKind == "unknown" || value.ContentKind == "") {
		select {
		case s.gate <- struct{}{}:
			defer func() { <-s.gate }()
		default:
			return jobs.Job{}, ErrBusy
		}
		value, err = s.export.InspectLegacy(ctx, setID)
	}
	if err != nil {
		return jobs.Job{}, err
	}
	return s.submit(value, false)
}

func (s *Service) Snapshot() (jobs.Job, error) { return s.submit(distributedbackup.Set{}, false) }

func (s *Service) Automatic(value distributedbackup.Set) error {
	if value.ID == "" || (value.Kind != "snapshot" && value.Kind != "manual") || !restorable(value) {
		return nil
	}
	_, err := s.submit(value, true)
	return err
}

func restorable(v distributedbackup.Set) bool {
	return v.Status == distributedbackup.StatusVerified && v.VerifiedAt != nil && v.Restorable && len(v.Parts) > 0
}

func (s *Service) submit(set distributedbackup.Set, automatic bool) (jobs.Job, error) {
	in, err := s.settings()
	if err != nil {
		return jobs.Job{}, err
	}
	if automatic && !in.Automatic {
		return jobs.Job{}, nil
	}
	if in.Kind == "" {
		return jobs.Job{}, ErrUnconfigured
	}
	kind, title, key := "backup-vault.snapshot", "整机备份", "machine"
	record := Record{ID: uuid.NewString(), Kind: "machine", Name: title, Destination: in.identity(), Status: "pending", CreatedAt: time.Now().UTC()}
	if set.ID != "" {
		if !restorable(set) {
			return jobs.Job{}, ErrBackup
		}
		kind, title, key = "backup-vault.replicate", "复制房间备份", set.ID
		record.RoomID, record.BackupSetID, record.Kind, record.Name = set.RoomID, set.ID, "room", set.Name
	}
	record.FileName = record.ID + ".age"
	release, err := s.reserve(key)
	if err != nil {
		if automatic {
			record.Status, record.Message = "failed", ErrBusy.Error()
			if e := s.db.Table(s.recordsTable).Create(&record).Error; e != nil {
				return jobs.Job{}, e
			}
		}
		return jobs.Job{}, err
	}
	if err = s.db.Table(s.recordsTable).Create(&record).Error; err != nil {
		release()
		return jobs.Job{}, err
	}
	job, err := s.jobs.SubmitFactory(kind, set.RoomID, "", []jobs.TargetSpec{{ID: record.ID, Name: title}}, func(job jobs.Job) jobs.Runner {
		record.JobID = job.ID
		return func(ctx context.Context, report func(jobs.TargetResult)) error {
			defer release()
			e := s.db.Table(s.recordsTable).Where("id = ?", record.ID).Update("job_id", job.ID).Error
			if e == nil {
				e = s.run(ctx, in, func(ctx context.Context) error { return s.transfer(ctx, in, &record) })
			}
			if e == nil {
				// Once we persist success the job must not be marked canceled.
				e = jobs.CommitExecution(ctx)
			}
			if storeErr := s.finish(&record, e); storeErr != nil {
				e = storeErr
			}
			result := jobs.TargetResult{TargetID: record.ID, Status: jobs.StatusSucceeded, Message: "副本已保存并通过回读校验"}
			if e != nil {
				result.Status = jobs.StatusFailed
				result.Message = ""
				result.Error = &jobs.Error{Code: "BACKUP_COPY_FAILED", Message: Message(e)}
			}
			report(result)
			return nil
		}
	})
	if err != nil {
		release()
		_ = s.finish(&record, err)
	}
	return job, err
}

func (s *Service) finish(record *Record, err error) error {
	if err != nil {
		record.Status = "failed"
		record.Message = Message(err)
	} else {
		now := time.Now().UTC()
		record.VerifiedAt = &now
		record.Status = "verified"
	}
	result := s.db.Table(s.recordsTable).Where("id = ? AND status = ?", record.ID, "pending").
		Updates(map[string]any{"status": record.Status, "message": record.Message, "verified_at": record.VerifiedAt, "size": record.Size, "digest": record.Digest})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrInterrupted
	}
	return nil
}
