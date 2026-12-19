package backupvault

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"dont/internal/distributedbackup"
	"dont/internal/jobs"
	"dont/internal/saveimport"

	"github.com/google/uuid"
	"github.com/jinzhu/gorm"
	_ "github.com/mattn/go-sqlite3"
)

// Offline exports must use the verified archive parts, even when the live
// room/catalog and one of the original machines are no longer available.
type offline struct {
	distributedbackup.RoomCatalog
	distributedbackup.PlacementResolver
	distributedbackup.RuntimeRouter
	distributedbackup.LeaseService
}

func newVault(t *testing.T) *Service {
	t.Helper()
	db, err := gorm.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SingularTable(true)
	db.LogMode(false)
	db.DB().SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	const prefix = "test_"
	sets := distributedbackup.NewStore(db, prefix)
	jobStore := jobs.NewStore(db, prefix)
	importStore := saveimport.NewStore(db, prefix)
	for _, migration := range []func() error{sets.Migrate, jobStore.Migrate, importStore.Migrate} {
		if err := migration(); err != nil {
			t.Fatal(err)
		}
	}
	tasks, err := jobs.NewService(jobStore, nil)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	imports, err := saveimport.NewService(saveimport.Config{SaveRoot: t.TempDir(), ImportRoot: filepath.Join(root, ".imports"), WorkshopRoot: t.TempDir()}, importStore, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	noRuntime := offline{}
	coordinator, err := distributedbackup.NewCoordinator(root, noRuntime, noRuntime, noRuntime, noRuntime, sets)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(db, prefix, root, sets, coordinator, imports, tasks, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func localVaultInput(t *testing.T) Input {
	t.Helper()
	return Input{Settings: Settings{Revision: "0", Destination: Destination{Kind: "local", Directory: t.TempDir()}}, Password: uuid.NewString()}
}

// Use the production shared/ and shard/ layout and the actual Coordinator.Export,
// so a bad file offset or an omitted shard fails when the save scanner runs.
func verifiedSet(t *testing.T, s *Service, split bool) distributedbackup.Set {
	t.Helper()
	return verifiedRoomSet(t, s, split, "room-example")
}

func verifiedRoomSet(t *testing.T, s *Service, split bool, roomID string) distributedbackup.Set {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	set := distributedbackup.Set{ID: uuid.NewString(), RoomID: roomID, RoomName: "Example", Name: "Example copy", Kind: "manual", Status: distributedbackup.StatusVerified, Restorable: true, VerifiedAt: &now, CreatedAt: now, UpdatedAt: now}
	dir := filepath.Join(s.root, "sets", set.ID, "parts")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	var parts []distributedbackup.Part
	for i, world := range []string{"Master", "Caves"} {
		target := "local"
		if split && i == 1 {
			target = "agent:offline"
		}
		var buf bytes.Buffer
		z := zip.NewWriter(&buf)
		for name, content := range map[string]string{
			"shared/cluster.ini":                   "[GAMEPLAY]\ngame_mode = survival\nmax_players = 6\n[NETWORK]\ncluster_name = Example\n[SHARD]\nshard_enabled = true\n",
			"shard/server.ini":                     fmt.Sprintf("[NETWORK]\nserver_port = %d\n[SHARD]\nis_master = %t\nid = %d\n[STEAM]\nauthentication_port = %d\nmaster_server_port = %d\n", 11000+i, i == 0, i+1, 12000+i, 13000+i),
			"shard/save/shardindex":                `return {session_id="ACTIVE"}`,
			"shard/save/session/ACTIVE/0000000001": world + "-snapshot",
		} {
			out, err := z.Create(name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = io.WriteString(out, content); err != nil {
				t.Fatal(err)
			}
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		part := distributedbackup.Part{ID: uuid.NewString(), SetID: set.ID, RoomID: set.RoomID, WorldID: world, WorldName: world, WorldRole: []string{"master", "secondary"}[i], TargetID: target, Shard: world, Status: distributedbackup.PartVerified, Restorable: true, VerifiedAt: &now, Size: int64(buf.Len()), SHA256: fmt.Sprintf("%x", sha256.Sum256(buf.Bytes()))}
		part.FileName = part.ID + ".zip"
		if err := os.WriteFile(filepath.Join(dir, part.FileName), buf.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		parts = append(parts, part)
	}
	set.Parts = parts
	raw, err := json.MarshalIndent(set, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	checksum := fmt.Sprintf("%x", sha256.Sum256(raw))
	manifest, err := json.MarshalIndent(map[string]any{"sha256": checksum, "set": set}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "..", "manifest.json"), manifest, 0600); err != nil {
		t.Fatal(err)
	}
	set.ManifestSHA256 = checksum
	value, err := s.sets.CreateSet(set, parts)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func completions(s *Service) <-chan jobs.Job {
	done := make(chan jobs.Job, 4)
	s.jobs.AddCompletionListener(func(job jobs.Job) { done <- job })
	return done
}

func waitVaultJob(t *testing.T, done <-chan jobs.Job, status jobs.Status) jobs.Job {
	t.Helper()
	select {
	case job := <-done:
		if job.Status != status {
			t.Fatalf("job %s: got %s, want %s: %+v", job.Kind, job.Status, status, job.Error)
		}
		return job
	case <-time.After(45 * time.Second):
		t.Fatal("backup job timed out")
		return jobs.Job{}
	}
}
