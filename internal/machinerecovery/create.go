package machinerecovery

import (
	"archive/tar"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"dont/internal/buildinfo"
	"dont/internal/tempfiles"
	"dont/models"
	"dont/pkg/setting"
)

type source struct {
	db                            *sql.DB
	config, backup, fleet, prefix string
}

// Create uses the currently configured controller and the active SQLite pool.
func Create(ctx context.Context, dst io.Writer, password string) error {
	return CreateWithConfig(ctx, dst, password, "")
}

// CreateWithConfig accepts the actual backup root of the application generation
// that started this job. A subsequent settings change cannot redirect the job.
func CreateWithConfig(ctx context.Context, dst io.Writer, password, backupRoot string) error {
	db := models.DB()
	if db == nil || setting.Cfg == nil {
		return errors.New("面板数据库尚未就绪")
	}
	config, err := setting.CurrentSnapshot().Reload()
	if err != nil {
		return errors.New("无法读取面板配置")
	}
	if backupRoot == "" {
		backupRoot = config.Path("paths", "DST_BACKUP_PATH", "DST_ADMIN_BACKUP_PATH")
	}
	fleet := config.Path("fleet", "STATE_PATH", "DST_ADMIN_FLEET_STATE_PATH")
	prefix := strings.TrimSpace(setting.Cfg.Section("database").Key("TABLE_PREFIX").String())
	return create(ctx, dst, password, source{db.DB(), config.ConfigPath, backupRoot, fleet, prefix})
}

func create(ctx context.Context, dst io.Writer, password string, src source) error {
	if err := checkPassword(password); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	tmp, err := tempfiles.Create(ctx, src.backup, tempfiles.Exports)
	if err != nil {
		return err
	}
	defer tmp.Close()
	dbFile := tmp.Name()
	if err := snapshot(ctx, src.db, tmp, src.prefix); err != nil {
		return err
	}
	index, err := inspect(ctx, dbFile, src.prefix)
	if err != nil {
		return err
	}
	controller, err := os.OpenRoot(filepath.Dir(src.config))
	if err != nil {
		return err
	}
	defer controller.Close()
	backups, err := os.OpenRoot(src.backup)
	if err != nil {
		return err
	}
	defer backups.Close()
	temp, err := os.OpenRoot(filepath.Dir(tmp.Name()))
	if err != nil {
		return err
	}
	defer temp.Close()
	enc, err := Encrypt(dst, password)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(enc)
	b := &builder{ctx: ctx, writer: tw, index: index, manifest: manifest{
		Format: format, CreatedAt: time.Now().UTC(), Panel: buildinfo.Current(), Schema: models.CurrentMigrationVersion, TablePrefix: src.prefix,
	}}
	if err := b.file(controller, filepath.Base(src.config), configName, false); err != nil {
		return err
	}
	if err := b.file(temp, filepath.Base(dbFile), databaseName, false); err != nil {
		return err
	}
	// Release plaintext storage before streaming the much larger room archives.
	if err := tmp.Close(); err != nil {
		return err
	}
	for _, name := range []string{"ai/provider.key", "notifications/webhook.key"} {
		if err := b.file(controller, name, "control/"+name, true); err != nil {
			return err
		}
	}
	if err := b.steam(controller); err != nil {
		return err
	}
	if err := b.file(backups, ".vault/key", "backups/.vault/key", true); err != nil {
		return err
	}
	if err := b.fleet(backups, src.fleet); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(index.required)) {
		if !strings.HasPrefix(name, "backups/") || name == "backups/.vault/key" {
			continue
		}
		if err := b.file(backups, strings.TrimPrefix(name, "backups/"), name, false); err != nil {
			return err
		}
	}
	if err := b.manifest.validate(index); err != nil {
		return err
	}
	meta, err := json.Marshal(b.manifest)
	if err != nil || len(meta) > maxManifest {
		return errInvalid
	}
	if err := tw.WriteHeader(header(metadataName, int64(len(meta)))); err != nil {
		return err
	}
	if _, err := tw.Write(meta); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return enc.Close()
}

type builder struct {
	ctx      context.Context
	writer   *tar.Writer
	index    inventory
	manifest manifest
	total    int64
}

func (b *builder) fleet(backups *os.Root, location string) error {
	var root *os.Root
	var err error
	if location == "" {
		root, err = backups.OpenRoot(".dst-admin-fleet")
	} else {
		root, err = os.OpenRoot(location)
	}
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	for _, name := range []string{"member.conf", "runtime-state.json"} {
		if err := b.file(root, name, "backups/.dst-admin-fleet/"+name, true); err != nil {
			return err
		}
	}
	return nil
}

func (b *builder) steam(root *os.Root) error {
	dir, err := root.Open("steam-auth")
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	names, err := dir.Readdirnames(maxFiles + 1)
	if err != nil && err != io.EOF {
		return err
	}
	if len(names) > maxFiles {
		return errInvalid
	}
	for _, file := range names {
		name := "steam-auth/" + file
		if validName("control/" + name) {
			if err := b.file(root, name, "control/"+name, false); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *builder) file(root *os.Root, relative, name string, optional bool) error {
	if err := b.ctx.Err(); err != nil {
		return err
	}
	if !validName(name) || len(b.manifest.Files) >= maxFiles {
		return errInvalid
	}
	relative = filepath.FromSlash(relative)
	stat, err := root.Lstat(relative)
	expected, required := b.index.required[name]
	if optional && !required && os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("无法读取恢复文件 %s: %w", name, err)
	}
	if !stat.Mode().IsRegular() || stat.Size() <= 0 || stat.Size() > maxBytes-b.total || expected.Size != 0 && expected.Size != stat.Size() {
		return fmt.Errorf("恢复文件类型或大小异常: %s", name)
	}
	file, err := root.Open(relative)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := unchanged(file, stat); err != nil {
		return err
	}
	if name == configName {
		if err := checkConfig(file, stat.Size(), b.manifest.TablePrefix); err != nil {
			return err
		}
	}
	if err := b.writer.WriteHeader(header(name, stat.Size())); err != nil {
		return err
	}
	if catalog, ok := b.index.manifests[name]; ok {
		if err := catalog.verify(file, stat.Size()); err != nil {
			return err
		}
	}
	item, err := copyEntry(b.ctx, b.writer, file, name, stat.Size())
	if err != nil {
		return err
	}
	if expected.SHA256 != "" && item.SHA256 != expected.SHA256 {
		return fmt.Errorf("备份文件校验未通过: %s", name)
	}
	if err := unchanged(file, stat); err != nil {
		return err
	}
	b.total += item.Size
	b.manifest.Files = append(b.manifest.Files, item)
	return nil
}

func unchanged(file *os.File, original os.FileInfo) error {
	current, err := file.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(current, original) || current.Size() != original.Size() || !current.ModTime().Equal(original.ModTime()) {
		return errors.New("制作恢复包时文件发生变化，请稍后重试")
	}
	return nil
}
