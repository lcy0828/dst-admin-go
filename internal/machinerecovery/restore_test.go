package machinerecovery

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dont/internal/aicontrol"
	"dont/internal/authn"
	"dont/internal/backups"
	"dont/internal/distributedbackup"
	"dont/internal/jobs"
	"dont/internal/modpublication"
	"dont/internal/notifications"
	"dont/internal/roomprovision"
	"dont/internal/rooms"
	"dont/internal/saveimport"
	"dont/internal/steamlogin"
	"dont/models"
	"dont/pkg/setting"
	"dont/shared"

	"github.com/go-ini/ini"
	"github.com/jinzhu/gorm"
)

const password = "synthetic test phrase"

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func put(t *testing.T, filename string, data []byte) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(filename), 0700))
	must(t, os.WriteFile(filename, data, 0600))
}

func hash(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func fixture(t *testing.T) source {
	t.Helper()
	root := t.TempDir()
	src := source{config: filepath.Join(root, "controller", "active.conf"), backup: filepath.Join(root, "manual"), prefix: "example_"}
	put(t, src.config, []byte("[database]\nTYPE = sqlite3\nTABLE_PREFIX = example_\n[server]\n[app]\n"))
	put(t, filepath.Join(src.backup, ".vault", "key"), bytes.Repeat([]byte{3}, 32))
	put(t, filepath.Join(src.backup, ".dst-admin-fleet", "member.conf"), []byte("fixture only"))
	put(t, filepath.Join(src.backup, ".vault", "old.age"), []byte("do not include"))
	put(t, filepath.Join(src.backup, "other", "unregistered.zip"), []byte("do not include"))
	db, err := gorm.Open("sqlite3", filepath.Join(root, "active.db")+"?_journal_mode=WAL&_txlock=immediate")
	must(t, err)
	t.Cleanup(func() { db.Close() })
	src.db = db.DB()
	old := backups.NewStore(db, src.prefix)
	sets := distributedbackup.NewStore(db, src.prefix)
	must(t, old.Migrate())
	must(t, sets.Migrate())
	auth, err := authn.NewServiceWithTablePrefix(db, src.prefix)
	must(t, err)
	must(t, auth.Migrate())
	must(t, jobs.NewStore(db, src.prefix).Migrate())
	must(t, saveimport.NewStore(db, src.prefix).Migrate())
	must(t, roomprovision.NewStore(db, src.prefix).Migrate())
	must(t, modpublication.NewStore(db, src.prefix).Migrate())
	notices := notifications.NewStore(db, src.prefix, filepath.Join(root, "controller", "notifications"))
	must(t, notices.Migrate())
	_, err = notices.Save("", notifications.ChannelInput{Name: "synthetic", Type: "webhook", URL: "https://example.invalid/mock"})
	must(t, err)
	ai := aicontrol.NewStore(db, src.prefix, filepath.Join(root, "controller", "ai"))
	must(t, ai.Migrate())
	cfg, err := ai.Config()
	must(t, err)
	_, err = ai.SaveConfig(aicontrol.ConfigInput{Config: cfg, APIKey: "synthetic-provider-key"})
	must(t, err)
	_, _, err = ai.CreateToken(aicontrol.TokenInput{Name: "fixture", Days: 1, Profile: aicontrol.ProfileGameRead, RoomIDs: []string{rooms.EncodeID("demo")}})
	must(t, err)
	_, err = notices.Enqueue(notifications.Event{ID: "demo"}, []notifications.Channel{{ID: "queued"}, {ID: "sent"}})
	must(t, err)
	_, err = sets.CreateOperation(distributedbackup.Operation{ID: "prior", RoomID: rooms.EncodeID("demo"), Kind: "restore", Status: distributedbackup.OperationSucceeded})
	must(t, err)
	_, err = src.db.Exec(`UPDATE example_notification_delivery SET status='sent' WHERE channel_id='sent';
		INSERT INTO example_room_provision_operation(id,room_id,room_name,topology_revision,fencing_token,phase,status,created_at,updated_at)
		    VALUES('prior','room','fixture','revision',1,'completed','succeeded',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP);
		INSERT INTO example_mod_publication(id,idempotency_key,room_id,status,outcome,topology_revision,plan_hash,plan_json,protection_backup_json,fences_json,activation_json,commit_decision,restart_required,created_at,updated_at)
		    VALUES('prior','key','room','succeeded','full','revision','hash','{}','[]','[]','{"status":"skipped"}',1,1,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP);
		CREATE TABLE example_backup_vault_settings(payload TEXT);
		INSERT INTO example_backup_vault_settings VALUES('fixture');
		CREATE TABLE example_backup_vault_copy(id TEXT,job_id TEXT,status TEXT,kind TEXT);
		INSERT INTO example_save_import(id,name,source_name,artifact_name,status,size,created_at,updated_at)
			VALUES ('temp','demo','demo.zip','demo.zip','ready',5,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP);
		CREATE TABLE example_automation_task(name TEXT);`)
	must(t, err)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("Master/save/fixture")
	must(t, err)
	_, err = w.Write([]byte("synthetic snapshot"))
	must(t, err)
	must(t, zw.Close())
	data := buf.Bytes()
	roomID := rooms.EncodeID("demo")
	put(t, filepath.Join(src.backup, "demo", "legacy.zip"), data)
	_, err = old.Create(backups.Backup{ID: "sample", RoomID: roomID, FileName: "legacy.zip", Size: int64(len(data)), SHA256: hash(data), Status: "verified"})
	must(t, err)
	part := distributedbackup.Part{ID: "p", RoomID: roomID, SetID: "set", WorldID: rooms.EncodeID("Master"), Shard: "Master", Status: distributedbackup.PartVerified, FileName: "p.zip", SHA256: hash(data), Size: int64(len(data))}
	caves := part
	caves.ID, caves.WorldID, caves.Shard, caves.FileName = "q", rooms.EncodeID("Caves"), "Caves", "q.zip"
	set := distributedbackup.Set{ID: "set", RoomID: roomID, Status: distributedbackup.StatusVerified, Parts: []distributedbackup.Part{caves, part}}
	raw, err := json.MarshalIndent(set, "", "  ")
	must(t, err)
	manifest, err := json.MarshalIndent(map[string]any{"sha256": hash(raw), "set": set}, "", "  ")
	must(t, err)
	set.ManifestSHA256 = hash(raw)
	_, err = sets.CreateSet(set, set.Parts)
	must(t, err)
	put(t, filepath.Join(src.backup, "sets/set/manifest.json"), manifest)
	put(t, filepath.Join(src.backup, "sets/set/parts/p.zip"), data)
	put(t, filepath.Join(src.backup, "sets/set/parts/q.zip"), data)
	_, err = src.db.Exec(`INSERT INTO example_automation_task VALUES('daily')`)
	must(t, err)
	return src
}

func TestCreateAndRestoreOffline(t *testing.T) {
	src := fixture(t)
	ctx := t.Context()
	// Exercise the same process database, prefix and path handling as the
	// backup service. Only the synthetic database in this test is opened.
	original, path, names := setting.Cfg, setting.ConfigPath, gorm.DefaultTableNameHandler
	t.Cleanup(func() {
		must(t, models.CloseDB())
		setting.Cfg, setting.ConfigPath, gorm.DefaultTableNameHandler = original, path, names
	})
	config, err := ini.Load(src.config)
	must(t, err)
	setting.Cfg, setting.ConfigPath = config, src.config
	t.Setenv("DST_ADMIN_DATABASE_PATH", filepath.Join(filepath.Dir(filepath.Dir(src.config)), "active.db"))
	t.Setenv("DST_ADMIN_FLEET_STATE_PATH", "")
	t.Setenv("DST_ADMIN_BACKUP_PATH", filepath.Join(t.TempDir(), "other"))
	_, opened, err := models.OpenConfigured()
	must(t, err)
	if !opened {
		t.Fatal("expected isolated database")
	}
	auth, err := authn.NewServiceWithTablePrefix(models.DB(), src.prefix)
	must(t, err)
	_, cookie, err := auth.Setup("test-admin", "Synthetic-Account-123!", "", "")
	must(t, err)
	store := jobs.NewStore(models.DB(), src.prefix)
	for _, tc := range []struct{ id, kind, status string }{
		{"snapshot", "backup-vault.snapshot", "pending"},
		{"previous", "backup-vault.snapshot", "verified"},
		{"unrelated", "backup-vault.replicate", "pending"},
	} {
		job, _, err := store.Create(tc.kind, "", "", []jobs.TargetSpec{{ID: tc.id, Name: "fixture"}})
		must(t, err)
		_, _, err = store.MarkRunning(job.ID)
		must(t, err)
		if tc.status == "verified" {
			_, _, err = store.RecordTarget(job.ID, jobs.TargetResult{TargetID: tc.id, Status: jobs.StatusSucceeded})
			must(t, err)
			_, _, err = store.Complete(job.ID, nil, false)
			must(t, err)
		}
		_, err = src.db.Exec("INSERT INTO example_backup_vault_copy VALUES(?,?,?,?)", tc.id, job.ID, tc.status, "machine")
		must(t, err)
	}
	// The legacy profile uses a shared key. Current profiles use one key per
	// installation. Configuration stores credentials without running SteamCMD.
	executables := []string{filepath.Join(t.TempDir(), "legacy"), filepath.Join(t.TempDir(), "current")}
	steamDir := filepath.Join(filepath.Dir(src.config), "steam-auth")
	steam := steamlogin.New(steamDir)
	for n, exe := range executables {
		put(t, exe, []byte("fixture"))
		must(t, os.Chmod(exe, 0700))
		_, err := steam.Manage(exe, shared.SteamLoginRequest{Action: "configure", Mode: "account", Username: "test_account", Password: "synthetic-credential"})
		must(t, err)
		if n == 0 {
			keys, err := filepath.Glob(filepath.Join(steamDir, "*.key"))
			must(t, err)
			if len(keys) != 1 {
				t.Fatal("expected one Steam profile key")
			}
			must(t, os.Rename(keys[0], filepath.Join(steamDir, "key")))
		}
	}
	steam.Close()
	var encrypted bytes.Buffer
	must(t, CreateWithConfig(ctx, &encrypted, password, src.backup))
	_, err = auth.Authenticate(cookie)
	must(t, err)
	verifySnapshotState(t, src.db, true)
	artifacts, err := filepath.Glob(filepath.Join(src.backup, ".exports", "backup-*"))
	must(t, err)
	if len(artifacts) != 0 {
		t.Fatal("database snapshot was not removed")
	}
	raw := encrypted.Bytes()
	if !bytes.HasPrefix(raw, []byte("age-encryption.org/v1")) || bytes.Contains(raw, []byte("TABLE_PREFIX")) {
		t.Fatal("unexpected archive encoding")
	}
	base := t.TempDir()
	archive := filepath.Join(base, "machine.age")
	passwordFile := filepath.Join(base, "password")
	put(t, archive, raw)
	put(t, passwordFile, []byte(password+"\r\n"))
	root := filepath.Join(base, "recovered")
	must(t, RunRestoreCommand(ctx, []string{"-input", archive, "-output", root, "-password-file", passwordFile}))
	for _, name := range []string{configName, databaseName, "control/ai/provider.key", "control/notifications/webhook.key", "backups/.vault/key", "backups/.dst-admin-fleet/member.conf", "backups/sets/set/manifest.json", "backups/sets/set/parts/p.zip", "backups/sets/set/parts/q.zip", "backups/demo/legacy.zip", metadataName} {
		info, err := os.Stat(filepath.Join(root, name))
		must(t, err)
		if info.Mode().Perm() != 0600 || info.Size() == 0 {
			t.Errorf("%s is empty or not private", name)
		}
	}
	for _, name := range []string{"backups/.vault/old.age", "backups/other/unregistered.zip", "control/go-dont.db-wal", "control/go-dont.db-shm"} {
		if _, err := os.Lstat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Errorf("unexpected output: %s", name)
		}
	}
	db, err := sql.Open("sqlite3", filepath.Join(root, databaseName))
	must(t, err)
	defer db.Close()
	verifySnapshotState(t, db, false)
	restored, err := gorm.Open("sqlite3", db)
	must(t, err)
	control := filepath.Join(root, "control")
	notices := notifications.NewStore(restored, src.prefix, filepath.Join(control, "notifications"))
	channels, err := notices.Channels()
	must(t, err)
	if len(channels) != 1 {
		t.Fatal("notification channel not recovered")
	}
	secret, err := notices.Secret(channels[0].ID)
	must(t, err)
	if secret.URL != "https://example.invalid/mock" {
		t.Fatal("notification credentials not recovered")
	}
	ai := aicontrol.NewStore(restored, src.prefix, filepath.Join(control, "ai"))
	_, apiKey, err := ai.Provider()
	must(t, err)
	if apiKey != "synthetic-provider-key" {
		t.Fatal("provider credentials not recovered")
	}
	tokens, err := ai.Tokens()
	must(t, err)
	if len(tokens) != 1 || tokens[0].Profile != aicontrol.ProfileGameRead || len(tokens[0].RoomIDs) != 1 || tokens[0].RoomIDs[0] != rooms.EncodeID("demo") {
		t.Fatal("access scope changed")
	}
	recoveredSteam := steamlogin.New(filepath.Join(control, "steam-auth"))
	defer recoveredSteam.Close()
	for _, exe := range executables {
		status, err := recoveredSteam.Status(exe)
		must(t, err)
		if status.RecoveryRequired || status.Mode != "account" || !status.PasswordSet {
			t.Fatal("Steam login configuration not recovered")
		}
	}
	var value string
	must(t, db.QueryRow("SELECT name FROM example_automation_task").Scan(&value))
	if value != "daily" {
		t.Fatal("missing committed WAL data")
	}
	put(t, filepath.Join(root, "keep"), []byte("preserve"))
	if err := Restore(ctx, bytes.NewReader(raw), password, root); err == nil {
		t.Fatal("overwrote existing destination")
	}
	keep, err := os.ReadFile(filepath.Join(root, "keep"))
	must(t, err)
	if string(keep) != "preserve" {
		t.Fatal("changed original files")
	}
	if err := os.Chmod(passwordFile, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readPassword(passwordFile); err == nil {
		t.Fatal("accepted world-readable password file")
	}
	changed := bytes.Clone(raw)
	changed[len(changed)-5] ^= 1
	for _, tc := range []struct {
		name, key string
		raw       []byte
	}{
		{"wrong", "incorrect test phrase", raw}, {"bitflip", password, changed}, {"truncated", password, raw[:len(raw)-2]}, {"trailing", password, append(bytes.Clone(raw), 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			if err := Restore(t.Context(), bytes.NewReader(tc.raw), tc.key, filepath.Join(parent, "target")); err == nil {
				t.Fatal("invalid file accepted")
			}
			files, err := os.ReadDir(parent)
			must(t, err)
			if len(files) != 0 {
				t.Fatal("partial files were exposed")
			}
		})
	}
}

func TestRejectIncompleteOrChangedSource(t *testing.T) {
	for _, name := range []string{".vault/key", "sets/set/parts/p.zip", "demo/legacy.zip", "sets/set/manifest.json"} {
		t.Run(name, func(t *testing.T) {
			src := fixture(t)
			target := filepath.Join(src.backup, name)
			if name == ".vault/key" {
				must(t, os.Remove(target))
			} else {
				data, err := os.ReadFile(target)
				must(t, err)
				data[0] ^= 1
				put(t, target, data)
			}
			if err := create(t.Context(), io.Discard, password, src); err == nil {
				t.Fatal("damaged input accepted")
			}
		})
	}
}

func TestRejectUnsafeEntriesAndPassword(t *testing.T) {
	for _, p := range []string{"", "short", password + " ", password + "\r", password + "\x00", strings.Repeat("a", 129)} {
		if _, err := Encrypt(io.Discard, p); !errors.Is(err, ErrPassword) {
			t.Fatal("accepted invalid password")
		}
	}
	for _, name := range []string{"backups", "../outside", "/absolute", "control/../../oops", "control/other", "backups/../escape.zip", "backups/a/..\\escape.zip"} {
		if validName(name) {
			t.Errorf("unsafe name %s", name)
		}
	}
	for _, h := range []*tar.Header{
		{Typeflag: tar.TypeSymlink, Name: configName, Linkname: "../../outside"},
		{Typeflag: tar.TypeLink, Name: databaseName, Linkname: "../../outside"},
		{Typeflag: tar.TypeReg, Name: "../outside", Size: 1},
		{Typeflag: tar.TypeReg, Name: configName, Size: maxBytes + 1},
	} {
		var buf bytes.Buffer
		w := tar.NewWriter(&buf)
		must(t, w.WriteHeader(h))
		if err := unpack(t.Context(), &buf, t.TempDir()); !errors.Is(err, errInvalid) {
			t.Errorf("entry accepted or written: %v", err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := create(ctx, io.Discard, password, source{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %v", err)
	}
}

func verifySnapshotState(t *testing.T, db *sql.DB, live bool) {
	t.Helper()
	ephemeral := 0
	if live {
		ephemeral = 1
	}
	for query, expected := range map[string]int{
		"SELECT COUNT(*) FROM example_auth WHERE username='test-admin'":                                           1,
		"SELECT COUNT(*) FROM example_notification_delivery WHERE status='queued'":                                ephemeral,
		"SELECT COUNT(*) FROM example_notification_delivery WHERE status='canceled' AND completed_at IS NOT NULL": 1 - ephemeral,
		"SELECT COUNT(*) FROM example_notification_delivery WHERE status='sent'":                                  1,
		"SELECT COUNT(*) FROM example_ai_token":                                                                   1,
		"SELECT COUNT(*) FROM example_automation_task":                                                            1,
		"SELECT COUNT(*) FROM example_backup_operation WHERE status='succeeded'":                                  1,
		"SELECT COUNT(*) FROM example_admin_session":                                                              ephemeral,
		"SELECT COUNT(*) FROM example_save_import":                                                                ephemeral,
		"SELECT COUNT(*) FROM example_backup_vault_copy WHERE id='snapshot'":                                      ephemeral,
		"SELECT COUNT(*) FROM example_backup_vault_copy WHERE id IN ('previous','unrelated')":                     2,
		"SELECT COUNT(*) FROM example_job WHERE kind='backup-vault.snapshot' AND status='running'":                ephemeral,
		"SELECT COUNT(*) FROM example_job WHERE kind='backup-vault.snapshot' AND status='succeeded'":              1,
		"SELECT COUNT(*) FROM example_job WHERE kind='backup-vault.replicate' AND status='running'":               1,
		"SELECT COUNT(*) FROM example_job_target WHERE job_id NOT IN (SELECT id FROM example_job)":                0,
		"SELECT COUNT(*) FROM example_job_event WHERE job_id NOT IN (SELECT id FROM example_job)":                 0,
		"SELECT COUNT(DISTINCT job_id) FROM example_job_target":                                                   2 + ephemeral,
		"SELECT COUNT(DISTINCT job_id) FROM example_job_event":                                                    2 + ephemeral,
	} {
		var count int
		must(t, db.QueryRow(query).Scan(&count))
		if count != expected {
			t.Errorf("live=%v query=%s got=%d expected=%d", live, query, count, expected)
		}
	}
}

func TestBlockIncompleteOperationsBeforeEncryption(t *testing.T) {
	for _, tc := range []struct{ name, statement string }{
		{"applying", "UPDATE example_save_import SET status='applying'"},
		{"journal", "UPDATE example_save_import SET status='applied', apply_phase='applied'"},
		{"running", "UPDATE example_backup_operation SET status='running'"},
		{"needs-recovery", "UPDATE example_backup_operation SET status='recovery_required'"},
		{"room-migration", "UPDATE example_room_provision_operation SET status='running'"},
		{"room-recovery", "UPDATE example_room_provision_operation SET status='recovery_required'"},
		{"mod-publication", "UPDATE example_mod_publication SET status='publishing'"},
		{"mod-restart", `UPDATE example_mod_publication SET activation_json='{"status":"restarting"}'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := fixture(t)
			_, err := src.db.Exec(tc.statement)
			must(t, err)
			var out bytes.Buffer
			if err := create(t.Context(), &out, password, src); !errors.Is(err, ErrBusy) || out.Len() != 0 {
				t.Fatalf("unexpected output during pending operation: size=%d err=%v", out.Len(), err)
			}
			var count int
			must(t, src.db.QueryRow("SELECT COUNT(*) FROM example_save_import").Scan(&count))
			if count != 1 {
				t.Fatal("changed active import data")
			}
			files, err := filepath.Glob(filepath.Join(src.backup, ".exports", "backup-*"))
			must(t, err)
			if len(files) != 0 {
				t.Fatal("temporary files not released")
			}
		})
	}
}

func TestRejectInconsistentCatalogAndConfig(t *testing.T) {
	for _, tc := range []struct{ name, statement string }{
		{"missing-shard", "DELETE FROM example_backup_part WHERE id='q'"},
		{"changed-world", "UPDATE example_backup_part SET world_id='other' WHERE id='q'"},
		{"different-room", "UPDATE example_backup_set SET room_id='other'"},
		{"prefix-changed", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := fixture(t)
			if tc.statement == "" {
				put(t, src.config, []byte("[database]\nTYPE=sqlite3\nTABLE_PREFIX=other_\n[server]\n[app]\n"))
			} else {
				_, err := src.db.Exec(tc.statement)
				must(t, err)
			}
			if err := create(t.Context(), io.Discard, password, src); err == nil {
				t.Fatal("accepted inconsistent controller snapshot")
			}
		})
	}
}

func TestSnapshotExcludesWaitingCopiesOnly(t *testing.T) {
	src := fixture(t)
	db, err := gorm.Open("sqlite3", src.db)
	must(t, err)
	store := jobs.NewStore(db, src.prefix)
	for _, tc := range []struct {
		id, kind, status string
		running, linked  bool
	}{
		{"queued", "backup-vault.replicate", "pending", false, false},
		{"starting", "backup-vault.replicate", "pending", true, false},
		{"waiting", "backup-vault.replicate", "pending", true, true},
		{"done", "backup-vault.replicate", "verified", true, true},
		{"failed", "backup-vault.replicate", "failed", true, true},
		{"other", "other.job", "pending", true, true},
	} {
		job, _, err := store.Create(tc.kind, "", "", []jobs.TargetSpec{{ID: tc.id, Name: "fixture"}})
		must(t, err)
		if tc.running {
			_, _, err = store.MarkRunning(job.ID)
			must(t, err)
		}
		if tc.status != "pending" {
			status := jobs.StatusSucceeded
			if tc.status == "failed" {
				status = jobs.StatusFailed
			}
			_, _, err = store.RecordTarget(job.ID, jobs.TargetResult{TargetID: tc.id, Status: status})
			must(t, err)
			_, _, err = store.Complete(job.ID, nil, false)
			must(t, err)
		}
		jobID := ""
		if tc.linked {
			jobID = job.ID
		}
		_, err = src.db.Exec("INSERT INTO example_backup_vault_copy VALUES(?,?,?,'room')", tc.id, jobID, tc.status)
		must(t, err)
	}
	_, err = src.db.Exec("INSERT INTO example_backup_vault_copy VALUES('admitted','','pending','room')")
	must(t, err)
	var archive bytes.Buffer
	must(t, create(t.Context(), &archive, password, src))
	output := filepath.Join(t.TempDir(), "controller")
	must(t, Restore(t.Context(), &archive, password, output))
	frozen, err := sql.Open("sqlite3", filepath.Join(output, databaseName))
	must(t, err)
	defer frozen.Close()
	for _, item := range []struct {
		db            *sql.DB
		count, copies int
	}{{src.db, 3, 7}, {frozen, 0, 3}} {
		for query, want := range map[string]int{
			"SELECT COUNT(*) FROM example_backup_vault_copy":                                                          item.copies,
			"SELECT COUNT(*) FROM example_backup_vault_copy WHERE id IN ('done','failed','other')":                    3,
			"SELECT COUNT(*) FROM example_job WHERE status IN ('failed','succeeded')":                                 2,
			"SELECT COUNT(*) FROM example_job WHERE kind='other.job'":                                                 1,
			"SELECT COUNT(*) FROM example_job WHERE kind='backup-vault.replicate' AND status IN ('queued','running')": item.count,
			"SELECT COUNT(*) FROM example_job_target":                                                                 3 + item.count,
			"SELECT COUNT(DISTINCT job_id) FROM example_job_event":                                                    3 + item.count,
		} {
			var got int
			must(t, item.db.QueryRow(query).Scan(&got))
			if got != want {
				t.Errorf("%s got %d, want %d", query, got, want)
			}
		}
	}
}

func TestPasswordFileAccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pass")
	put(t, path, []byte(password+"\n"))
	must(t, os.Chmod(path, 0400))
	value, err := readPassword(path)
	must(t, err)
	if value != password {
		t.Fatal("single-line password not read")
	}
	link := path + ".link"
	must(t, os.Symlink(path, link))
	if _, err := readPassword(link); err == nil {
		t.Fatal("followed password symlink")
	}
	for _, mode := range []os.FileMode{0700, 0640, 0644} {
		must(t, os.Chmod(path, mode))
		if _, err := readPassword(path); err == nil {
			t.Errorf("accepted file mode %#o", mode)
		}
	}
}
