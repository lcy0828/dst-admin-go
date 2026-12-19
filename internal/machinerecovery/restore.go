package machinerecovery

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"dont/internal/backupmanifest"

	"github.com/go-ini/ini"
)

// Restore never starts a service or follows installation paths from the
// archive. No restored data becomes visible at dst until authentication, file
// checks, SQLite checks and the final rename have all succeeded.
func Restore(ctx context.Context, src io.Reader, password string, dst string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	absolute, err := filepath.Abs(dst)
	if err != nil {
		return err
	}
	if err := absent(absolute); err != nil {
		return err
	}
	plain, err := Decrypt(contextReader{ctx, src}, password)
	if err != nil {
		return err
	}
	staging, err := os.MkdirTemp(filepath.Dir(absolute), ".dst-restore-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	if err := unpack(ctx, plain, staging); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := absent(absolute); err != nil {
		return err
	}
	return os.Rename(staging, absolute)
}

func absent(path string) error {
	if _, err := os.Lstat(path); err == nil {
		return errors.New("目标已存在，请指定一个全新的目录")
	} else if !os.IsNotExist(err) {
		return err
	}
	return nil
}

func unpack(ctx context.Context, src io.Reader, staging string) error {
	root, err := os.OpenRoot(staging)
	if err != nil {
		return err
	}
	defer root.Close()
	tr := tar.NewReader(src)
	var total int64
	var actual []entry
	for {
		h, err := tr.Next()
		if err != nil {
			return errors.Join(errInvalid, err)
		}
		if h.Typeflag != tar.TypeReg || h.Linkname != "" || h.Size <= 0 || h.Size > maxBytes-total {
			return errInvalid
		}
		if h.Name == metadataName {
			if h.Size > maxManifest {
				return errInvalid
			}
			break
		}
		if !validName(h.Name) || len(actual) >= maxFiles {
			return errInvalid
		}
		item, err := extract(ctx, root, h, tr)
		if err != nil {
			return err
		}
		actual = append(actual, item)
		total += item.Size
	}
	raw, err := io.ReadAll(tr)
	if err != nil {
		return err
	}
	var meta manifest
	if err := json.Unmarshal(raw, &meta); err != nil || !slices.Equal(actual, meta.Files) {
		return errInvalid
	}
	if _, err := tr.Next(); err != io.EOF {
		return errInvalid
	}
	// A tar reader can stop before the encrypted stream's final authentication
	// tag. Require an authenticated EOF and reject any extra payload.
	if n, err := io.CopyN(io.Discard, src, 1); n != 0 || err != io.EOF {
		return errInvalid
	}
	index, err := inspect(ctx, filepath.Join(staging, databaseName), meta.TablePrefix)
	if err != nil {
		return err
	}
	if err := meta.validate(index); err != nil {
		return err
	}
	config, err := root.Open(configName)
	if err != nil {
		return err
	}
	if err := errors.Join(checkConfig(config, meta.Files[0].Size, meta.TablePrefix), config.Close()); err != nil {
		return err
	}
	for name, catalog := range index.manifests {
		info, err := root.Stat(name)
		if err != nil {
			return err
		}
		file, err := root.Open(name)
		if err != nil {
			return err
		}
		check := catalog.verify(file, info.Size())
		if err := errors.Join(check, file.Close()); err != nil {
			return err
		}
	}
	return root.WriteFile(metadataName, raw, 0600)
}

// A changed table prefix can make a healthy restored database look empty
// and expose the initial administrator setup instead of existing accounts.
func checkConfig(file *os.File, size int64, prefix string) error {
	if size <= 0 || size > maxManifest {
		return errInvalid
	}
	cfg, err := ini.Load(io.NewSectionReader(file, 0, size))
	if err != nil || !cfg.HasSection("server") || !cfg.HasSection("app") || !cfg.HasSection("database") {
		return errors.New("面板配置文件不完整，请检查配置后重新备份")
	}
	db := cfg.Section("database")
	if strings.TrimSpace(db.Key("TYPE").String()) != "sqlite3" || strings.TrimSpace(db.Key("TABLE_PREFIX").String()) != prefix {
		return errors.New("面板配置与备份中的数据库不匹配，请核对数据库设置后重新备份")
	}
	return nil
}

func extract(ctx context.Context, root *os.Root, h *tar.Header, r io.Reader) (entry, error) {
	name := filepath.FromSlash(h.Name)
	if err := root.MkdirAll(filepath.Dir(name), 0700); err != nil {
		return entry{}, err
	}
	out, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return entry{}, err
	}
	item, err := copyEntry(ctx, out, r, h.Name, h.Size)
	if err == nil {
		err = out.Sync()
	}
	return item, errors.Join(err, out.Close())
}

func (m manifest) validate(index inventory) error {
	if m.Format != format || m.CreatedAt.IsZero() || m.Schema == "" || len(m.Files) < 2 || len(m.Files) > maxFiles ||
		m.Files[0].Path != configName || m.Files[1].Path != databaseName {
		return errInvalid
	}
	seen := make(map[string]bool, len(m.Files))
	for _, item := range m.Files {
		if seen[item.Path] || !validName(item.Path) || item.Size <= 0 {
			return errInvalid
		}
		if (strings.HasSuffix(item.Path, ".key") || strings.HasSuffix(item.Path, "/key")) && item.Size != 32 {
			return errInvalid
		}
		seen[item.Path] = true
		if expected, ok := index.required[item.Path]; ok {
			if expected.Size != 0 && item.Size != expected.Size || expected.SHA256 != "" && item.SHA256 != expected.SHA256 {
				return errInvalid
			}
		} else if strings.HasSuffix(item.Path, ".zip") || strings.HasSuffix(item.Path, "/manifest.json") {
			return errInvalid
		}
	}
	for name := range index.required {
		if !seen[name] {
			return fmt.Errorf("缺少恢复文件: %s", name)
		}
	}
	for name := range seen {
		if strings.HasPrefix(name, "control/steam-auth/") && strings.HasSuffix(name, ".json") &&
			!seen[strings.TrimSuffix(name, ".json")+".key"] && !seen["control/steam-auth/key"] {
			return errors.New("缺少 Steam 登录配置密钥")
		}
	}
	return nil
}

// The SQL catalog selects which files to copy. Verify that it still describes
// the whole immutable set, even if a missing row would omit a valid ZIP.
func (c setCatalog) verify(file *os.File, size int64) error {
	if size <= 0 || size > backupmanifest.MaxBytes {
		return errInvalid
	}
	raw, err := io.ReadAll(io.NewSectionReader(file, 0, size))
	if err != nil {
		return err
	}
	m, err := backupmanifest.Verify(raw, c.digest)
	if err != nil || m.ID != c.id || m.RoomID != c.roomID || len(m.Parts) != len(c.parts) {
		return errInvalid
	}
	for _, part := range m.Parts {
		part.SHA256 = strings.ToLower(part.SHA256)
		if stored, ok := c.parts[part.FileName]; !ok || stored != part {
			return errInvalid
		}
	}
	return nil
}
