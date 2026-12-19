package backupvault

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dont/internal/backupstorage"
	"dont/internal/distributedbackup"
	"dont/internal/jobs"
	"dont/internal/machinerecovery"
	"dont/internal/saveimport"

	"github.com/google/uuid"
)

func checkSession(t *testing.T, s *Service, session saveimport.Session, newOnly bool) {
	t.Helper()
	analyzed, err := s.imports.Analyze(t.Context(), session.ID)
	if err != nil || analyzed.Status != saveimport.StatusReady || analyzed.NewRoomOnly != newOnly ||
		analyzed.Manifest == nil || len(analyzed.Manifest.Candidates) != 1 {
		t.Fatalf("import analysis: status=%s newOnly=%v / %v", analyzed.Status, analyzed.NewRoomOnly, err)
	}
	candidate := analyzed.Manifest.Candidates[0]
	if candidate.Compatibility == "blocked" || len(candidate.Worlds) != 2 {
		t.Fatalf("import candidate: %+v", candidate)
	}
	for _, world := range candidate.Worlds {
		if world.SessionCount != 1 {
			t.Fatalf("missing save for %s", world.Name)
		}
	}
}

func TestRoomCopyRoundTripAndRecoveryWithoutDatabaseReceipt(t *testing.T) {
	ctx := t.Context()
	s := newVault(t)
	set := verifiedSet(t, s, true)
	original, err := s.ImportSet(ctx, set.ID)
	if err != nil {
		t.Fatal(err)
	}
	checkSession(t, s, original, true)
	if _, err := s.Replicate(t.Context(), set.ID); !errors.Is(err, ErrUnconfigured) {
		t.Fatalf("missing target: %v", err)
	}
	in := localVaultInput(t)
	if _, err := s.Update(in); err != nil {
		t.Fatal(err)
	}
	done := completions(s)
	job, err := s.Replicate(t.Context(), set.ID)
	if err != nil {
		t.Fatal(err)
	}
	completed := waitVaultJob(t, done, jobs.StatusSucceeded)
	view, err := s.View()
	if err != nil || len(view.Records) != 1 || completed.ID != job.ID {
		t.Fatalf("completion: %v / %d records", err, len(view.Records))
	}
	copy := view.Records[0]
	if copy.Status != "verified" || copy.VerifiedAt == nil || copy.JobID != job.ID || copy.RoomID != set.RoomID ||
		copy.BackupSetID != set.ID || copy.FileName != copy.ID+".age" || copy.Size <= 0 {
		t.Fatalf("invalid copy receipt: %+v", copy)
	}
	path := filepath.Join(in.Directory, copy.FileName)
	encrypted, err := os.ReadFile(path)
	if err != nil || int64(len(encrypted)) != copy.Size || !bytes.HasPrefix(encrypted, []byte("age-encryption.org/v1")) ||
		strings.Contains(string(encrypted), in.Password) || fmt.Sprintf("%x", sha256.Sum256(encrypted)) != copy.Digest {
		t.Fatalf("incomplete or unencrypted copy: %v", err)
	}
	restored, err := s.ImportCopy(ctx, copy.FileName, "")
	if err != nil {
		t.Fatal(err)
	}
	checkSession(t, s, restored, false)
	if _, err := s.ImportCopy(ctx, copy.FileName, uuid.NewString()); !errors.Is(err, ErrDecode) {
		t.Fatalf("wrong password: %v", err)
	}
	// Recreate on a clean controller with a different configured password.
	// Only possession of both the file and its original password is needed.
	fresh := newVault(t)
	other := in
	other.Password = uuid.NewString()
	if _, err := fresh.Update(other); err != nil {
		t.Fatal(err)
	}
	recovered, err := fresh.ImportCopy(ctx, copy.FileName, in.Password)
	if err != nil {
		t.Fatal(err)
	}
	checkSession(t, fresh, recovered, false)

	encrypted[len(encrypted)-1] ^= 1
	if err := os.WriteFile(path, encrypted, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ImportCopy(ctx, copy.FileName, ""); !errors.Is(err, ErrVerify) {
		t.Fatalf("known corrupted copy: %v", err)
	}
	if _, err := fresh.ImportCopy(ctx, copy.FileName, in.Password); !errors.Is(err, ErrDecode) {
		t.Fatalf("corrupt copy without receipt: %v", err)
	}
	for vault, count := range map[*Service]int{s: 2, fresh: 1} {
		sessions, err := vault.imports.List()
		if err != nil || len(sessions) != count {
			t.Fatalf("failed decrypt published a session: got %d want %d / %v", len(sessions), count, err)
		}
	}
}

func TestAutomaticReplicationAndCoverage(t *testing.T) {
	s := newVault(t)
	set := verifiedSet(t, s, false)
	in := localVaultInput(t)
	v, err := s.Update(in)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Automatic(set); err != nil {
		t.Fatal(err)
	}
	v.Automatic = true
	v, err = s.Update(Input{Settings: v.Settings})
	if err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*distributedbackup.Set){
		func(v *distributedbackup.Set) { v.Kind = "protection" },
		func(v *distributedbackup.Set) { v.Status = distributedbackup.StatusPartial },
		func(v *distributedbackup.Set) { v.Restorable = false },
		func(v *distributedbackup.Set) { v.VerifiedAt = nil },
		func(v *distributedbackup.Set) { v.Parts = nil },
	} {
		incomplete := set
		mutate(&incomplete)
		if err = s.Automatic(incomplete); err != nil {
			t.Fatal(err)
		}
	}
	if v, err = s.View(); err != nil || len(v.Records) != 0 {
		t.Fatal("unexpected automatic copies")
	}
	done := completions(s)
	set.Kind = "snapshot"
	if err = s.Automatic(set); err != nil {
		t.Fatal(err)
	}
	waitVaultJob(t, done, jobs.StatusSucceeded)
	now := time.Now().UTC().Truncate(time.Second)
	_, err = s.sets.CreateOperation(distributedbackup.Operation{
		ID: uuid.NewString(), Kind: "restore", RoomID: set.RoomID, SetID: set.ID,
		Phase: "completed", Status: distributedbackup.OperationSucceeded, StartedAt: &now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	coverage, err := s.Coverage(set.RoomID)
	if err != nil || !coverage.Automatic || !coverage.Configured || coverage.LocalVerifiedAt == nil ||
		coverage.CopyVerifiedAt == nil || !coverage.LatestLocalCopied || coverage.RestoredAt == nil || coverage.StartedAt == nil || coverage.LastError != "" {
		t.Fatalf("missing coverage: %+v / %v", coverage, err)
	}
	other, err := s.Coverage("another-room")
	if err != nil || other.CopyVerifiedAt != nil || other.RestoredAt != nil || other.LocalVerifiedAt != nil {
		t.Fatalf("room data crossed scope: %+v / %v", other, err)
	}
	v.Directory = t.TempDir()
	changed, err := s.Update(Input{Settings: v.Settings})
	if err != nil || len(changed.Records) != 0 {
		t.Fatal("old copy visible under new target")
	}
	coverage, err = s.Coverage(set.RoomID)
	if err != nil || coverage.CopyVerifiedAt != nil || coverage.LocalVerifiedAt == nil {
		t.Fatalf("target scope: %+v / %v", coverage, err)
	}
}

func TestRemoteReadbackFailureIsNotReportedAsVerified(t *testing.T) {
	s := newVault(t)
	set := verifiedSet(t, s, false)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusCreated)
			return
		}
		io.WriteString(w, "incomplete")
	}))
	defer srv.Close()
	in := Input{Settings: Settings{Revision: "0", Destination: Destination{Kind: "webdav", Endpoint: srv.URL, Username: "tester"}}, Secret: uuid.NewString(), Password: uuid.NewString()}
	if _, err := s.Update(in); err != nil {
		t.Fatal(err)
	}
	done := completions(s)
	if _, err := s.Replicate(t.Context(), set.ID); err != nil {
		t.Fatal(err)
	}
	waitVaultJob(t, done, jobs.StatusFailed)
	coverage, err := s.Coverage(set.RoomID)
	if err != nil || coverage.LastError != Message(ErrVerify) || coverage.CopyVerifiedAt != nil {
		t.Fatalf("readback incorrectly accepted: %+v / %v", coverage, err)
	}
}

func TestSnapshotSeparatedFromRoomImportsAndCoverage(t *testing.T) {
	s := newVault(t)
	in := localVaultInput(t)
	if _, err := s.Update(in); err != nil {
		t.Fatal(err)
	}
	// Supply a synthetic encrypted machine payload. The vault must not
	// read the actual machine configuration or place it in the room list.
	s.machine = func(ctx context.Context, dst io.Writer, password, root string) error {
		if root != s.root || password != in.Password {
			return ErrMachine
		}
		w, err := machinerecovery.Encrypt(dst, password)
		if err != nil {
			return err
		}
		if _, err = io.WriteString(w, "synthetic machine data"); err != nil {
			return err
		}
		return w.Close()
	}
	done := completions(s)
	if _, err := s.Snapshot(); err != nil {
		t.Fatal(err)
	}
	waitVaultJob(t, done, jobs.StatusSucceeded)
	view, err := s.View()
	if err != nil || len(view.Records) != 1 || view.Records[0].Kind != "machine" || view.Records[0].Status != "verified" {
		t.Fatalf("machine snapshot receipt: %+v / %v", view.Records, err)
	}
	if _, err = s.ImportCopy(t.Context(), view.Records[0].FileName, ""); !errors.Is(err, ErrBackup) {
		t.Fatalf("machine backup accepted as a room: %v", err)
	}
	coverage, err := s.Coverage("example")
	if err != nil || coverage.CopyVerifiedAt != nil {
		t.Fatalf("machine snapshot counted for room coverage: %+v / %v", coverage, err)
	}
}

func TestBusyMachineExportExplainsWhenToRetry(t *testing.T) {
	s := newVault(t)
	if _, err := s.Update(localVaultInput(t)); err != nil {
		t.Fatal(err)
	}
	s.machine = func(context.Context, io.Writer, string, string) error {
		return fmt.Errorf("private detail: %w", machinerecovery.ErrBusy)
	}
	done := completions(s)
	if _, err := s.Snapshot(); err != nil {
		t.Fatal(err)
	}
	waitVaultJob(t, done, jobs.StatusFailed)
	view, err := s.View()
	if err != nil || len(view.Records) != 1 || view.Records[0].Message != machinerecovery.ErrBusy.Error() {
		t.Fatalf("missing busy reason or leaked private detail: %+v / %v", view.Records, err)
	}
}

func TestUnverifiedSourceDoesNotPublishAnyVaultCopy(t *testing.T) {
	s := newVault(t)
	set := verifiedSet(t, s, true)
	in := localVaultInput(t)
	if _, err := s.Update(in); err != nil {
		t.Fatal(err)
	}
	// One damaged world invalidates the complete room archive.
	if err := os.WriteFile(filepath.Join(s.root, "sets", set.ID, "parts", set.Parts[0].FileName), []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	done := completions(s)
	if _, err := s.Replicate(t.Context(), set.ID); err != nil {
		t.Fatal(err)
	}
	waitVaultJob(t, done, jobs.StatusFailed)
	entries, err := os.ReadDir(in.Directory)
	if err != nil || len(entries) != 0 {
		t.Fatalf("partial room uploaded: %v / %v", entries, err)
	}
	set.Restorable = false
	if _, err := s.sets.SaveSet(set); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Replicate(t.Context(), set.ID); !errors.Is(err, ErrBackup) {
		t.Fatalf("non-restorable backup accepted: %v", err)
	}
}

func TestBoundedTransferAndAdmission(t *testing.T) {
	s := newVault(t)
	set := verifiedSet(t, s, false)
	in := localVaultInput(t)
	in.Automatic = true
	if _, err := s.Update(in); err != nil {
		t.Fatal(err)
	}
	release, err := s.reserve(set.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := s.Replicate(t.Context(), set.ID); !errors.Is(err, ErrBusy) {
		t.Fatalf("duplicate: %v", err)
	}
	if err := s.Automatic(set); !errors.Is(err, ErrBusy) {
		t.Fatalf("duplicate automatic: %v", err)
	}
	coverage, err := s.Coverage(set.RoomID)
	if err != nil || coverage.LastError != Message(ErrBusy) {
		t.Fatalf("rejected task hidden: %+v / %v", coverage, err)
	}
	for i := 1; i < 16; i++ {
		done, err := s.reserve(fmt.Sprintf("item-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		defer done()
	}
	if _, err := s.reserve("too-many"); !errors.Is(err, ErrBusy) {
		t.Fatal("unbounded admission")
	}
	s.gate <- struct{}{}
	if _, err := s.ImportSet(t.Context(), set.ID); !errors.Is(err, ErrBusy) {
		t.Fatal("concurrent import")
	}
	<-s.gate
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dst := &boundedWriter{ctx: ctx, dst: io.Discard, remaining: 2}
	if n, err := dst.Write([]byte("too many")); n != 0 || !errors.Is(err, backupstorage.ErrTooLarge) {
		t.Fatalf("size bound: %d / %v", n, err)
	}
	cancel()
	if n, err := dst.Write([]byte("ok")); n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %d / %v", n, err)
	}
	for _, name := range []string{"../" + uuid.NewString() + ".age", "room.zip", uuid.Nil.String() + ".age"} {
		if _, err := s.ImportCopy(t.Context(), name, ""); !errors.Is(err, ErrInvalid) {
			t.Fatalf("unsafe name %q: %v", name, err)
		}
	}
}

func TestOlderBackupSetCanBeRecoveredOnAnEmptyMachine(t *testing.T) {
	s := newVault(t)
	set := verifiedSet(t, s, true)
	set.Restorable = false
	set.ContentKind = "unknown"
	if _, err := s.sets.SaveSet(set); err != nil {
		t.Fatal(err)
	}
	page, err := s.Archives(t.Context(), "")
	items := page.Items
	if err != nil || len(items) != 1 || items[0].ID != set.ID {
		t.Fatalf("old archive lookup: %+v %v", items, err)
	}
	imported, err := s.ImportSet(t.Context(), set.ID)
	if err != nil {
		t.Fatal(err)
	}
	checkSession(t, s, imported, true)
	if _, err = s.Update(localVaultInput(t)); err != nil {
		t.Fatal(err)
	}
	done := completions(s)
	if _, err = s.Replicate(t.Context(), set.ID); err != nil {
		t.Fatal(err)
	}
	waitVaultJob(t, done, jobs.StatusSucceeded)
}

func TestRecoveryScanCanPassADamagedBatch(t *testing.T) {
	s := newVault(t)
	old := verifiedSet(t, s, true)
	old.Restorable, old.ContentKind = false, "unknown"
	if _, err := s.sets.SaveSet(old); err != nil {
		t.Fatal(err)
	}
	// Same timestamp, no surviving files. Must not repeat forever or hide
	// the last healthy set from a different room.
	for i := range 8 {
		later := old
		later.RoomID = fmt.Sprintf("lost-%d", i)
		later.CreatedAt = old.CreatedAt.Add(time.Minute)
		later.ID = uuid.NewString()
		if _, err := s.sets.CreateSet(later, nil); err != nil {
			t.Fatal(err)
		}
	}
	result, err := s.Archives(t.Context(), "")
	if err != nil || result.NextBeforeID == "" || result.Total != 0 || result.Unavailable != 8 {
		t.Fatalf("damaged page: %+v / %v", result, err)
	}
	result, err = s.Archives(t.Context(), result.NextBeforeID)
	if err != nil || result.NextBeforeID != "" || result.Total != 1 || result.Items[0].ID != old.ID || result.Unavailable != 0 {
		t.Fatalf("older page: %+v / %v", result, err)
	}
}

func TestRecoveryScanResumesAtSameTimestampAfterIndexChanges(t *testing.T) {
	s := newVault(t)
	created := time.Now().UTC().Truncate(time.Second)
	for i := range 10 {
		set := verifiedRoomSet(t, s, false, fmt.Sprintf("room-%d", i))
		if err := s.db.Table("test_backup_set").Where("id = ?", set.ID).Updates(map[string]any{"created_at": created, "restorable": false, "content_kind": "unknown"}).Error; err != nil {
			t.Fatal(err)
		}
	}
	first, err := s.Archives(t.Context(), "")
	if err != nil || first.Total != 8 || first.NextBeforeID == "" || first.Unavailable != 0 {
		t.Fatalf("initial batch: %+v / %v", first, err)
	}
	second, err := s.Archives(t.Context(), first.NextBeforeID)
	if err != nil || second.Total != 10 || second.NextBeforeID != "" || second.Unavailable != 0 {
		t.Fatalf("continued batch: %+v / %v", second, err)
	}
}

func TestExportChecksAllShardSizesBeforeWriting(t *testing.T) {
	parts := []distributedbackup.Part{{Size: 100}, {Size: 200}}
	if err := checkExportSpace(parts, (256<<20)+299); !errors.Is(err, backupstorage.ErrNoSpace) {
		t.Fatalf("scratch space for only the first world accepted: %v", err)
	}
	if err := checkExportSpace(parts, (256<<20)+300); err != nil {
		t.Fatal(err)
	}
	parts[1].Size = -1
	if err := checkExportSpace(parts, 512<<20); !errors.Is(err, ErrBackup) {
		t.Fatalf("invalid part size accepted: %v", err)
	}
}

func TestLateCopyOfOldSaveDoesNotCoverLatestLocalSave(t *testing.T) {
	s := newVault(t)
	in := localVaultInput(t)
	if _, err := s.Update(in); err != nil {
		t.Fatal(err)
	}
	old := verifiedSet(t, s, false)
	past := time.Now().UTC().Add(-time.Hour)
	old.VerifiedAt = &past
	if _, err := s.sets.SaveSet(old); err != nil {
		t.Fatal(err)
	}
	latest := verifiedSet(t, s, false)
	done := completions(s)
	for i, id := range []string{old.ID, latest.ID, old.ID} {
		if _, err := s.Replicate(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		waitVaultJob(t, done, jobs.StatusSucceeded)
		coverage, err := s.Coverage(old.RoomID)
		if err != nil || coverage.CopyVerifiedAt == nil || coverage.LatestLocalCopied != (i > 0) {
			t.Fatalf("copy %d: %+v / %v", i, coverage, err)
		}
	}
}

func TestQueuedCopyPinsSourceAndSettingsButAllowsAutomaticToggle(t *testing.T) {
	s := newVault(t)
	in := localVaultInput(t)
	in.Automatic = true
	view, err := s.Update(in)
	if err != nil {
		t.Fatal(err)
	}
	value := verifiedSet(t, s, false)
	s.gate <- struct{}{}
	done := completions(s)
	err = s.Automatic(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CheckDeletion(value); !errors.Is(err, distributedbackup.ErrInUse) {
		t.Fatalf("waiting source not protected: %v", err)
	}
	if err := s.CheckDeletion(distributedbackup.Set{ID: uuid.NewString()}); err != nil {
		t.Fatalf("independent source locked: %v", err)
	}
	move := Input{Settings: view.Settings}
	move.Directory = t.TempDir()
	if _, err := s.Update(move); !errors.Is(err, ErrBusy) {
		t.Fatalf("changed destination with waiting copy: %v", err)
	}
	if _, err := s.Update(Input{Settings: view.Settings, Password: uuid.NewString()}); !errors.Is(err, ErrBusy) {
		t.Fatalf("changed passphrase with waiting copy: %v", err)
	}
	view.Automatic = false
	view, err = s.Update(Input{Settings: view.Settings})
	if err != nil || view.Automatic {
		t.Fatalf("cannot pause new copies: %v", err)
	}
	<-s.gate
	waitVaultJob(t, done, jobs.StatusSucceeded)
	if err := s.CheckDeletion(value); err != nil {
		t.Fatalf("completed job kept a source lock: %v", err)
	}
	move.Revision = view.Revision
	if _, err := s.Update(move); err != nil {
		t.Fatalf("cannot change storage after job: %v", err)
	}
}

func TestSnapshotProtectsSourcesOnlyDuringPackaging(t *testing.T) {
	s := newVault(t)
	if _, err := s.Update(localVaultInput(t)); err != nil {
		t.Fatal(err)
	}
	s.machine = func(ctx context.Context, dst io.Writer, password, root string) error {
		if !s.PackingMachine() || !errors.Is(s.CheckDeletion(distributedbackup.Set{ID: uuid.NewString()}), distributedbackup.ErrInUse) {
			t.Error("unprotected machine export")
		}
		return machinerecovery.ErrBusy
	}
	done := completions(s)
	if _, err := s.Snapshot(); err != nil {
		t.Fatal(err)
	}
	waitVaultJob(t, done, jobs.StatusFailed)
	if s.PackingMachine() || s.CheckDeletion(distributedbackup.Set{ID: uuid.NewString()}) != nil {
		t.Fatal("failed export kept archive locked")
	}
}

func TestCopyAndNewRoomRejectMissingWorldInIndex(t *testing.T) {
	s := newVault(t)
	in := localVaultInput(t)
	if _, err := s.Update(in); err != nil {
		t.Fatal(err)
	}
	value := verifiedSet(t, s, true)
	if err := s.db.Exec("DELETE FROM test_backup_part WHERE set_id = ? AND shard = ?", value.ID, "Caves").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.ImportSet(t.Context(), value.ID); !errors.Is(err, distributedbackup.ErrIntegrity) {
		t.Fatalf("import accepted missing world: %v", err)
	}
	done := completions(s)
	if _, err := s.Replicate(t.Context(), value.ID); err != nil {
		t.Fatal(err)
	}
	waitVaultJob(t, done, jobs.StatusFailed)
	if entries, err := os.ReadDir(in.Directory); err != nil || len(entries) != 0 {
		t.Fatalf("published incomplete copy: %v / %v", entries, err)
	}
}
