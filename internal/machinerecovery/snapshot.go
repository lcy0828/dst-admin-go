package machinerecovery

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"dont/internal/backupmanifest"
	"dont/internal/backupstorage"
	"dont/internal/rooms"
	"dont/internal/tempfiles"
	"github.com/shirou/gopsutil/v3/disk"
)

var tablePrefix = regexp.MustCompile(`^[a-zA-Z0-9_]*$`)

var ErrBusy = errors.New("房间或模组仍有未完成的操作，请等待任务结束或处理待恢复的操作后再备份")

// VACUUM INTO reads a transactionally consistent view of the active SQLite
// connection, including committed WAL pages. Never copy the live .db alone.
func snapshot(ctx context.Context, db *sql.DB, tmp *tempfiles.File, prefix string) error {
	if !tablePrefix.MatchString(prefix) {
		return errInvalid
	}
	target := tmp.Name()
	original, err := tmp.Stat()
	if err != nil || !original.Mode().IsRegular() || original.Size() != 0 {
		return errInvalid
	}
	var pages, pageSize uint64
	if err := db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages); err != nil {
		return err
	}
	if err := db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize); err != nil {
		return err
	}
	space, err := disk.Usage(filepath.Dir(target))
	if err != nil {
		return err
	}
	// The output includes an encrypted copy of the database as well.
	if space.Free < 256<<20+2*pages*pageSize {
		return backupstorage.ErrNoSpace
	}
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", target); err != nil {
		return fmt.Errorf("无法创建数据库快照: %w", err)
	}
	// Only reopen the new, private copy, never the source database or the
	// database on an offline restore. Complete all edits before hashing it.
	copied, err := os.Lstat(target)
	if err != nil || !os.SameFile(original, copied) || copied.Size() == 0 {
		return errInvalid
	}
	location := url.URL{Scheme: "file", Path: filepath.ToSlash(target), RawQuery: "mode=rw&_journal_mode=DELETE&_secure_delete=on"}
	frozen, err := sql.Open("sqlite3", location.String())
	if err != nil {
		return err
	}
	defer frozen.Close()
	frozen.SetMaxOpenConns(1)
	tx, err := frozen.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	table := func(name string) string { return `"` + prefix + name + `"` }
	var busy bool
	// On startup these operations can automatically roll back or complete
	// writes on game nodes. A restored controller must never replay them.
	// Match modpublication.Store.Active, including interrupted activations.
	if err := tx.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM `+table("save_import")+` WHERE status = 'applying' OR apply_phase <> '') OR
		EXISTS (SELECT 1 FROM `+table("backup_operation")+` WHERE status IN ('running','recovery_required')) OR
		EXISTS (SELECT 1 FROM `+table("room_provision_operation")+` WHERE status IN ('running','recovery_required')) OR
		EXISTS (SELECT 1 FROM `+table("mod_publication")+` WHERE status NOT IN ('succeeded','failed','rolled_back'))`).Scan(&busy); err != nil {
		return err
	}
	if busy {
		return ErrBusy
	}
	if err := checkModActivation(ctx, tx, table("mod_publication")); err != nil {
		return err
	}
	if err := clearExportQueue(ctx, tx, table); err != nil {
		return err
	}
	// Import artifacts are temporary and are never packed. Browser sessions
	// expire on migration. Admin credentials and integration tokens remain.
	for _, name := range []string{"save_import", "admin_session"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table(name)); err != nil {
			return err
		}
	}
	// The source continues to dispatch queued mail and webhooks. Keep their
	// history but prevent a second delivery when the replacement starts.
	if _, err := tx.ExecContext(ctx, "UPDATE "+table("notification_delivery")+
		" SET status='canceled',completed_at=CURRENT_TIMESTAMP WHERE status='queued'"); err != nil {
		return err
	}
	return tx.Commit()
}

// The machine job owns the transfer gate. Other jobs may be marked running
// while still waiting for that gate. Keep terminal receipts and jobs that
// have already transferred data. Their outcome must remain visible.
func clearExportQueue(ctx context.Context, tx *sql.Tx, table func(string) string) error {
	copies, targets := table("backup_vault_copy"), table("job_target")
	// The copy record is admitted before job creation. Its target ID exists
	// in the same transaction as the job, but job_id is linked by the runner.
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+copies+`
		WHERE kind='room' AND status='pending' AND COALESCE(job_id,'')=''
		AND NOT EXISTS (SELECT 1 FROM `+targets+` WHERE target_id=`+copies+`.id)`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE waiting_exports AS
		SELECT j.id AS job_id,c.id AS copy_id,c.kind AS kind
		FROM `+table("job")+` j JOIN `+targets+` t ON t.job_id=j.id JOIN `+copies+` c ON c.id=t.target_id
		WHERE c.status='pending' AND t.status IN ('queued','running')
		AND NOT EXISTS (SELECT 1 FROM `+targets+` other WHERE other.job_id=j.id AND other.target_id<>c.id)
		AND ((j.kind='backup-vault.snapshot' AND j.status='running' AND c.kind='machine' AND c.job_id=j.id)
		 OR (j.kind='backup-vault.replicate' AND j.status IN ('queued','running') AND j.progress=0
		     AND c.kind='room' AND (COALESCE(c.job_id,'')='' OR c.job_id=j.id)))`); err != nil {
		return err
	}
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM temp.waiting_exports WHERE kind='machine'").Scan(&count); err != nil {
		return err
	}
	if count > 1 {
		return ErrBusy
	}
	for _, statement := range []string{
		"DELETE FROM " + targets + " WHERE job_id IN (SELECT job_id FROM temp.waiting_exports)",
		"DELETE FROM " + table("job_event") + " WHERE job_id IN (SELECT job_id FROM temp.waiting_exports)",
		"DELETE FROM " + copies + " WHERE id IN (SELECT copy_id FROM temp.waiting_exports)",
		"DELETE FROM " + table("job") + " WHERE id IN (SELECT job_id FROM temp.waiting_exports)",
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

// The bundled SQLite does not require the JSON1 extension.
func checkModActivation(ctx context.Context, tx *sql.Tx, table string) error {
	rows, err := tx.QueryContext(ctx, "SELECT activation_json FROM "+table+
		" WHERE status='succeeded' AND restart_required=1 AND trim(activation_json)<>''")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		var state struct {
			Status string `json:"status"`
		}
		if json.Unmarshal(raw, &state) != nil {
			return errInvalid
		}
		switch state.Status {
		case "pending", "restarting", "confirming":
			return ErrBusy
		}
	}
	return rows.Err()
}

type setCatalog struct {
	id, roomID, digest string
	parts              map[string]backupmanifest.Part
}

type inventory struct {
	required  map[string]entry
	manifests map[string]setCatalog
}

func (i inventory) add(name string, size int64, digest string) error {
	if !validName(name) || len(i.required) >= maxFiles || size < 0 || size > maxBytes {
		return errInvalid
	}
	if _, exists := i.required[name]; exists {
		return errInvalid
	}
	if digest != "" {
		if _, err := hex.DecodeString(digest); err != nil || len(digest) != 64 {
			return errInvalid
		}
	}
	i.required[name] = entry{name, size, strings.ToLower(digest)}
	return nil
}

// Resolve paths only from the catalog of the frozen database. Exclude live
// saves, caches, in-progress transfers and prior encrypted machine exports.
func inspect(ctx context.Context, filename, prefix string) (inventory, error) {
	index := inventory{make(map[string]entry), make(map[string]setCatalog)}
	if !tablePrefix.MatchString(prefix) {
		return index, errInvalid
	}
	location := url.URL{Scheme: "file", Path: filepath.ToSlash(filename), RawQuery: "mode=ro&immutable=1"}
	db, err := sql.Open("sqlite3", location.String())
	if err != nil {
		return index, err
	}
	defer db.Close()
	var result string
	if err := db.QueryRowContext(ctx, "PRAGMA quick_check(1)").Scan(&result); err != nil || result != "ok" {
		return index, errors.New("数据库快照未通过完整性检查")
	}
	for table, key := range map[string]string{
		"ai_config":             "control/ai/provider.key",
		"notification_channel":  "control/notifications/webhook.key",
		"backup_vault_settings": "backups/.vault/key",
	} {
		var required bool
		condition := " WHERE secret <> ''"
		if table == "backup_vault_settings" {
			condition = ""
		}
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM "`+prefix+table+`"`+condition+`)`).Scan(&required); err != nil {
			return index, err
		}
		if required {
			if err := index.add(key, 32, ""); err != nil {
				return index, err
			}
		}
	}
	if err := index.legacy(ctx, db, prefix); err != nil {
		return index, err
	}
	return index, index.distributed(ctx, db, prefix)
}

func (i inventory) legacy(ctx context.Context, db *sql.DB, prefix string) error {
	rows, err := db.QueryContext(ctx, `SELECT room_id,file_name,size,sha256 FROM "`+prefix+`backup" WHERE status = 'verified'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var roomID, filename, digest string
		var size int64
		if err := rows.Scan(&roomID, &filename, &size, &digest); err != nil {
			return err
		}
		dir, err := rooms.DecodeID(roomID)
		if err != nil || filepath.Base(filename) != filename || size <= 0 || digest == "" {
			return errInvalid
		}
		if err := i.add("backups/"+dir+"/"+filename, size, digest); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (i inventory) distributed(ctx context.Context, db *sql.DB, prefix string) error {
	rows, err := db.QueryContext(ctx, `SELECT s.id,s.room_id,s.manifest_sha256,p.id,p.set_id,p.room_id,p.world_id,p.world_role,p.shard,p.file_name,p.size,p.sha256,p.status
		FROM "`+prefix+`backup_set" s LEFT JOIN "`+prefix+`backup_part" p ON s.id = p.set_id
		WHERE s.status = 'verified'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, roomID, manifestDigest string
		var p backupmanifest.Part
		if err := rows.Scan(&id, &roomID, &manifestDigest, &p.ID, &p.SetID, &p.RoomID, &p.WorldID, &p.WorldRole, &p.Shard, &p.FileName, &p.Size, &p.SHA256, &p.Status); err != nil {
			return err
		}
		if p.Status != "verified" || filepath.Base(id) != id || filepath.Base(p.FileName) != p.FileName || p.Size <= 0 || p.SHA256 == "" || len(manifestDigest) != 64 {
			return errInvalid
		}
		dir := "backups/sets/" + id + "/"
		name := dir + "manifest.json"
		if _, ok := i.manifests[name]; !ok {
			if err := i.add(name, 0, ""); err != nil {
				return err
			}
			i.manifests[name] = setCatalog{id, roomID, manifestDigest, make(map[string]backupmanifest.Part)}
		}
		p.SHA256 = strings.ToLower(p.SHA256)
		if err := i.add(dir+"parts/"+p.FileName, p.Size, p.SHA256); err != nil {
			return err
		}
		i.manifests[name].parts[p.FileName] = p
	}
	return rows.Err()
}
