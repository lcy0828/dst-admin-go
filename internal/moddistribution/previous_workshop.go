package moddistribution

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"dont/shared"
)

// RememberWorkshopFiles is called only before an explicit Steam download,
// with the Workshop root already locked. Broken/oversized installations must
// still be repairable, so a skipped snapshot is a warning, not a download
// failure. Bound the extra work of batch updates even on large libraries.
func RememberWorkshopFiles(ctx context.Context, server, content string, ids []string) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	var warning error
	remaining := int64(historyBudget)
	prepared := false
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		store, err := openVersionStore(TrustedInstallation{ServerPath: server, WorkshopContentPath: content}, id)
		if err == nil {
			var current modTree
			current, err = readModTree(ctx, store.live)
			if err == nil {
				remaining -= current.SizeBytes
				if remaining < 0 {
					return errors.New("本批模组体积较大，部分旧版未保留")
				}
				if !prepared && current.Revision != shared.MissingModRevision {
					if err := store.prepare(); err != nil {
						return errors.New("无法准备旧版模组目录，请检查运行机器的目录权限")
					}
					prepared = true
				}
				err = store.preserve(ctx, current, false)
			}
		}
		if err != nil && warning == nil {
			warning = fmt.Errorf("模组 %s 未能保留更新前的文件，下载将继续", id)
		}
	}
	return warning
}

// SteamCMD owns appworkshop_*.acf. After restoring an older tree its newer
// receipt must not be reported as installation evidence. Keep the marker
// until a successful download, even if the game writes extra files or a
// partial Steam update changes the directory's timestamp.
func (s versionStore) finishWorkshopRestore(installation TrustedInstallation) error {
	if _, err := openVersionStore(installation, s.ref.ID); err != nil {
		return err
	}
	entry := filepath.Join(installation.ServerPath, "mods", s.ref.DirectoryName)
	if _, err := os.Lstat(entry); os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(entry), 0755); err != nil {
			return err
		}
		return os.Symlink(s.live, entry)
	} else if err != nil {
		return err
	}
	return nil
}

func (s versionStore) markWorkshopRestore() error {
	return writeJSONAtomic(filepath.Join(s.root, "restored-"+s.ref.ID), time.Now().UTC(), 0600)
}

func WorkshopFilesRestored(content, id string) bool {
	if !validWorkshopID(id) || content == "" {
		return false
	}
	root := filepath.Join(content, versionStoreName)
	if stat, err := os.Lstat(root); err != nil || !stat.IsDir() {
		return false
	}
	marker := filepath.Join(root, "restored-"+id)
	stat, err := os.Lstat(marker)
	return err == nil && stat.Mode().IsRegular()
}

func ValidateRestoredWorkshop(content string, ids []string) bool {
	for _, id := range ids {
		if WorkshopFilesRestored(content, id) {
			return true
		}
	}
	return false
}

func ClearWorkshopRestore(content string, ids []string) {
	root := filepath.Join(content, versionStoreName)
	if content == "" || rejectSymlinkComponents(root) != nil {
		return
	}
	for _, id := range ids {
		if validWorkshopID(id) {
			_ = os.Remove(filepath.Join(root, "restored-"+id))
		}
	}
}
