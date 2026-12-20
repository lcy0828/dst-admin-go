package moddistribution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"dont/internal/roomops"
	"dont/shared"
)

const (
	versionStoreName      = ".dst-admin-versions"
	historyLimit          = 3
	historyBudget         = 1 << 30
	maxSnapshots          = 128
	maxProtectedRevisions = 100
)

var (
	ErrVersionChanged     = errors.New("模组文件已变化，请重新读取后再操作")
	ErrVersionUnavailable = errors.New("旧版文件缺失或校验失败，无法恢复")
	ErrManualWorkshop     = errors.New("本机工坊入口由人工维护，请先核对目录，面板不会替换它")
)

type versionStore struct {
	ref    shared.ModReference
	live   string
	root   string
	prefix string
}

type savedModFiles struct {
	shared.ModFileVersion
	ModID       string    `json:"modId"`
	Entries     int       `json:"entries"`
	ConfirmedAt time.Time `json:"confirmedAt"`
	path        string
}

type modTree struct {
	shared.ModFileVersion
	entries []Entry
}

func ValidVersionID(id string) bool {
	ref, ok := shared.ParseModReference(id)
	if !ok || ref.ID != id || strings.TrimSpace(ref.DirectoryName) != ref.DirectoryName {
		return false
	}
	if ref.Source == "workshop" {
		return validWorkshopID(id)
	}
	name := strings.ToLower(ref.DirectoryName)
	return !strings.HasPrefix(name, ".") && !strings.HasPrefix(name, "workshop-") &&
		name != "dedicated_server_mods_setup.lua" && name != "modsettings.lua"
}

func ValidExpectedRevision(value string) bool {
	return value == shared.MissingModRevision || validSHA256(value) && value == strings.ToLower(value)
}

func openVersionStore(installation TrustedInstallation, id string) (versionStore, error) {
	if !ValidVersionID(id) || !filepath.IsAbs(installation.ServerPath) {
		return versionStore{}, ErrInvalidInput
	}
	if _, err := trustedExistingDirectory(installation.ServerPath); err != nil {
		return versionStore{}, err
	}
	ref, _ := shared.ParseModReference(id)
	live := filepath.Join(installation.ServerPath, "mods", ref.DirectoryName)
	if ref.Source == "workshop" && installation.WorkshopContentPath == "" {
		return versionStore{}, ErrManualWorkshop
	}
	if ref.Source == "workshop" {
		if !filepath.IsAbs(installation.WorkshopContentPath) {
			return versionStore{}, ErrInvalidInput
		}
		// Only a standard Workshop link owned by this installation may
		// reference the Steam directory. Never replace an operator's folder.
		if err := rejectSymlinkComponents(filepath.Dir(live)); err != nil {
			return versionStore{}, err
		}
		target := installationModTarget(installation, id)
		info, err := os.Lstat(live)
		if err == nil {
			if info.Mode()&os.ModeSymlink == 0 {
				return versionStore{}, ErrManualWorkshop
			}
			link, err := os.Readlink(live)
			if err != nil {
				return versionStore{}, err
			}
			if !filepath.IsAbs(link) {
				link = filepath.Join(filepath.Dir(live), link)
			}
			if filepath.Clean(link) != target {
				return versionStore{}, ErrManualWorkshop
			}
		} else if !os.IsNotExist(err) {
			return versionStore{}, err
		}
		live = target
	}
	root := filepath.Join(filepath.Dir(live), versionStoreName)
	if err := rejectSymlinkComponents(root); err != nil {
		return versionStore{}, err
	}
	digest := sha256.Sum256([]byte(id))
	return versionStore{ref: ref, live: live, root: root, prefix: hex.EncodeToString(digest[:]) + "-"}, nil
}

func readModTree(ctx context.Context, path string) (modTree, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return modTree{ModFileVersion: shared.ModFileVersion{Revision: shared.MissingModRevision}}, nil
	}
	if err != nil {
		return modTree{}, err
	}
	if !info.IsDir() {
		return modTree{}, ErrUnsafePath
	}
	entries, size, err := scanBoundedTree(ctx, path, maxModEntries, maxModExpanded, true)
	if err != nil {
		return modTree{}, err
	}
	for _, entry := range entries {
		if entry.Path == "modinfo.lua" && entry.Kind == "file" && entry.Size > 0 && entry.Size <= maxOverridesBytes {
			_, version, _ := observeModIdentity(filepath.Join(path, entry.Path), entry.Size)
			return modTree{ModFileVersion: shared.ModFileVersion{Revision: hashEntries(entries), Version: version, SizeBytes: size}, entries: entries}, nil
		}
	}
	return modTree{}, ErrModArchive
}

func (s versionStore) saved(all bool) ([]savedModFiles, error) {
	entries, err := os.ReadDir(s.root)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var result []savedModFiles
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || len(name) != 129 || name[64] != '-' || !validSHA256(name[:64]) || !validSHA256(name[65:]) || !all && !strings.HasPrefix(name, s.prefix) {
			continue
		}
		path := filepath.Join(s.root, name)
		meta := filepath.Join(path, "version.json")
		info, err := os.Lstat(meta)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
			return nil, ErrVersionUnavailable
		}
		var item savedModFiles
		if readJSON(meta, &item) != nil || item.Revision != name[65:] || item.SizeBytes < 1 || item.SizeBytes > maxModExpanded || item.Entries < 1 || item.Entries > maxModEntries {
			return nil, ErrVersionUnavailable
		}
		key := sha256.Sum256([]byte(item.ModID))
		if hex.EncodeToString(key[:]) != name[:64] {
			return nil, ErrVersionUnavailable
		}
		item.path = path
		result = append(result, item)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].CreatedAt.After(result[j].CreatedAt) })
	return result, nil
}

func (s versionStore) listing(current modTree) (shared.ModFileVersions, error) {
	value := shared.ModFileVersions{
		ModID: s.ref.ID, CurrentRevision: current.Revision, CurrentVersion: current.Version, Versions: []shared.ModFileVersion{},
		Message: "所有使用此安装的房间共用模组文件，修改后需重启相关世界生效。不会自动重启或回退存档。",
	}
	saved, err := s.saved(false)
	if err != nil {
		return shared.ModFileVersions{}, err
	}
	var latest time.Time
	for _, item := range saved {
		if item.ConfirmedAt.After(latest) {
			value.ConfirmedRevision = item.Revision
			latest = item.ConfirmedAt
		}
		if item.Revision != current.Revision {
			value.Versions = append(value.Versions, item.ModFileVersion)
		}
	}
	return value, nil
}

func ListFileVersions(ctx context.Context, installation TrustedInstallation, id string) (shared.ModFileVersions, error) {
	s, err := openVersionStore(installation, id)
	if err != nil {
		return shared.ModFileVersions{}, err
	}
	ctx, release, err := roomops.Acquire(ctx, "workshop:"+filepath.Dir(s.live))
	if err != nil {
		return shared.ModFileVersions{}, err
	}
	defer release()
	current, err := readModTree(ctx, s.live)
	if err != nil {
		return shared.ModFileVersions{}, err
	}
	return s.listing(current)
}

func makeVersionDirsWritable(path string) error {
	// Only adjust directory permissions. Never chmod files which might
	// also have names outside the directory we are cleaning up.
	return filepath.WalkDir(path, func(p string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.IsDir() {
			return os.Chmod(p, 0700)
		}
		return nil
	})
}

func removeVersionDir(path string) error {
	if err := makeVersionDirsWritable(path); err != nil {
		return err
	}
	return os.RemoveAll(path)
}

// Only run under the physical root lock at the start of an explicit write.
// A crash before/after the atomic exchange can leave at most one staging
// directory of each kind. Never follow a symlink or remove unrelated names.
func (s versionStore) prepare() error {
	if err := rejectSymlinkComponents(s.root); err != nil {
		return err
	}
	if err := os.MkdirAll(s.root, 0700); err != nil {
		return err
	}
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return err
	}
	for _, item := range entries {
		if !item.IsDir() {
			continue
		}
		name := item.Name()
		for _, prefix := range []string{".saving-", ".applying-"} {
			if suffix, ok := strings.CutPrefix(name, prefix); ok {
				if _, err := strconv.ParseUint(suffix, 10, 32); err == nil {
					if err := removeVersionDir(filepath.Join(s.root, name)); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

type protectedRevisionsKey struct{}

// WithProtectedRevisions pins in-flight restore targets and the rollback
// points already captured by earlier steps of the same room restore.
func WithProtectedRevisions(ctx context.Context, revisions []string) context.Context {
	// Copy at most one beyond the limit so oversized requests still fail.
	bounded := revisions[:min(len(revisions), maxProtectedRevisions+1)]
	return context.WithValue(ctx, protectedRevisionsKey{}, slices.Clone(bounded))
}

func validProtectedRevisions(revisions []string) bool {
	if len(revisions) > maxProtectedRevisions {
		return false
	}
	for _, revision := range revisions {
		if !validSHA256(revision) || revision != strings.ToLower(revision) {
			return false
		}
	}
	return true
}

// ProtectedRevisions returns an independent copy for the node request.
func ProtectedRevisions(ctx context.Context) ([]string, error) {
	revisions, _ := ctx.Value(protectedRevisionsKey{}).([]string)
	if !validProtectedRevisions(revisions) {
		return nil, ErrInvalidInput
	}
	return slices.Clone(revisions), nil
}

// Compute the full eviction plan before writing any history. Hard limits
// apply even if multiple Mods have identical content and share a digest.
func planVersionPruning(saved []savedModFiles, newest string, protected []string) ([]string, error) {
	pinned := make(map[string]bool, len(protected))
	for _, revision := range protected {
		pinned[revision] = true
	}
	confirmed := make(map[string]savedModFiles)
	for _, item := range saved {
		if item.ConfirmedAt.After(confirmed[item.ModID].ConfirmedAt) {
			confirmed[item.ModID] = item
		}
	}
	priority := func(item savedModFiles) int {
		if item.path == newest || pinned[item.Revision] {
			return 2
		}
		if item.path == confirmed[item.ModID].path {
			return 1
		}
		return 0
	}
	sort.SliceStable(saved, func(i, j int) bool { return priority(saved[i]) > priority(saved[j]) })
	counts := make(map[string]int)
	remaining := int64(historyBudget)
	var remove []string
	kept := 0
	for _, item := range saved {
		cost := item.SizeBytes + int64(item.Entries+3)*4096
		if kept >= maxSnapshots || counts[item.ModID] >= historyLimit || cost > remaining {
			if priority(item) == 2 {
				return nil, ErrInsufficientSpace
			}
			remove = append(remove, item.path)
			continue
		}
		counts[item.ModID]++
		kept++
		remaining -= cost
	}
	return remove, nil
}

func pruneVersionDirs(paths []string) error {
	for _, path := range paths {
		if err := removeVersionDir(path); err != nil {
			return err
		}
	}
	return nil
}

func (s versionStore) preserve(ctx context.Context, tree modTree, confirmed bool) error {
	protected, err := ProtectedRevisions(ctx)
	if err != nil {
		return err
	}
	if tree.Revision == shared.MissingModRevision {
		return nil
	}
	if err := os.MkdirAll(s.root, 0700); err != nil {
		return err
	}
	target := filepath.Join(s.root, s.prefix+tree.Revision)
	item := savedModFiles{ModFileVersion: tree.ModFileVersion, ModID: s.ref.ID, Entries: len(tree.entries), path: target}
	item.CreatedAt = time.Now().UTC()
	if confirmed {
		item.ConfirmedAt = item.CreatedAt
	}
	if err := rejectSymlinkComponents(target); err != nil {
		return err
	}
	saved, err := s.saved(true)
	if err != nil {
		return err
	}
	for index, previous := range saved {
		if previous.path == target {
			if !confirmed {
				item.ConfirmedAt = previous.ConfirmedAt
			}
			saved = slices.Delete(saved, index, index+1)
			break
		}
	}
	remove, err := planVersionPruning(append(saved, item), target, protected)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(target); err == nil {
		// Never discard live files on the strength of a stale manifest.
		stored, e := readModTree(ctx, filepath.Join(target, "content"))
		if e != nil || stored.Revision != tree.Revision {
			return ErrVersionUnavailable
		}
		if e = writeJSONAtomic(filepath.Join(target, "version.json"), item, 0600); e != nil {
			return e
		}
		return pruneVersionDirs(remove)
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := ensureDiskSpace(s.root, tree.SizeBytes+int64(len(tree.entries))*4096, modDiskReserve); err != nil {
		return err
	}
	temp, err := os.MkdirTemp(s.root, ".saving-")
	if err != nil {
		return err
	}
	defer removeVersionDir(temp)
	if err := copyManifestTree(ctx, s.live, filepath.Join(temp, "content"), Manifest{Entries: tree.entries}); err != nil {
		return err
	}
	if err := writeJSONAtomic(filepath.Join(temp, "version.json"), item, 0600); err != nil {
		return err
	}
	// The cache copier normally seals directories as read-only. Snapshot
	// files stay sealed, but the owning non-root service must be able to
	// remove their directories without elevated privileges.
	if err := makeVersionDirsWritable(temp); err != nil {
		return err
	}
	if err := syncTree(temp); err != nil {
		return err
	}
	if err := os.Rename(temp, target); err != nil {
		return err
	}
	if err := syncDirectory(s.root); err != nil {
		return err
	}
	return pruneVersionDirs(remove)
}

func (s versionStore) stageSaved(ctx context.Context, revision, stage string) (string, error) {
	if !validSHA256(revision) {
		return "", ErrInvalidInput
	}
	saved, err := s.saved(false)
	if err != nil {
		return "", err
	}
	for _, item := range saved {
		if item.Revision != revision {
			continue
		}
		content := filepath.Join(item.path, "content")
		tree, e := readModTree(ctx, content)
		if e != nil || tree.Revision != revision {
			return "", ErrVersionUnavailable
		}
		if err := ensureDiskSpace(stage, tree.SizeBytes+int64(len(tree.entries))*4096, modDiskReserve); err != nil {
			return "", err
		}
		dest := filepath.Join(stage, "content")
		if err := copyManifestTree(ctx, content, dest, Manifest{Entries: tree.entries}); err != nil {
			return "", err
		}
		return dest, makeTreeOwnerWritable(dest)
	}
	return "", ErrVersionUnavailable
}

// ApplyFileVersion stages and checks the requested tree, saves the previous
// bytes and exchanges directories in one filesystem operation. Exactly one
// of zipInput or a previously recorded revision must be supplied.
func ApplyFileVersion(ctx context.Context, installation TrustedInstallation, id, expected, revision string, zipInput io.ReaderAt, size int64) (shared.ModFileVersions, error) {
	var empty shared.ModFileVersions
	s, err := openVersionStore(installation, id)
	if err != nil {
		return empty, err
	}
	if !ValidExpectedRevision(expected) || (zipInput != nil) == (revision != "") || zipInput != nil && s.ref.Source != "local" {
		return empty, ErrInvalidInput
	}
	ctx, release, err := roomops.Acquire(ctx, "workshop:"+filepath.Dir(s.live))
	if err != nil {
		return empty, err
	}
	defer release()
	current, err := readModTree(ctx, s.live)
	if err != nil {
		return empty, err
	}
	if expected != current.Revision {
		return empty, ErrVersionChanged
	}
	if err := s.prepare(); err != nil {
		return empty, err
	}
	temp, err := os.MkdirTemp(s.root, ".applying-")
	if err != nil {
		return empty, err
	}
	defer removeVersionDir(temp)
	var stage string
	if zipInput != nil {
		stage, err = extractModZIP(ctx, zipInput, size, temp)
	} else {
		stage, err = s.stageSaved(ctx, revision, temp)
	}
	if err != nil {
		return empty, err
	}
	if err := os.Chmod(stage, 0755); err != nil {
		return empty, err
	}
	next, err := readModTree(ctx, stage)
	if err != nil {
		return empty, err
	}
	if next.Revision == shared.MissingModRevision || revision != "" && next.Revision != revision {
		return empty, ErrVersionUnavailable
	}
	if next.Revision == expected {
		return s.listing(current)
	}
	// Files are synced while extracting/copying. Sync their directories,
	// including the staging parent for wrapped ZIPs and restores, before
	// making the tree visible or modifying the retained versions.
	if err := syncTree(temp); err != nil {
		return empty, err
	}
	if err := syncDirectory(s.root); err != nil {
		return empty, err
	}
	if err := syncDirectory(filepath.Dir(s.root)); err != nil {
		return empty, err
	}
	if err := s.preserve(ctx, current, false); err != nil {
		return empty, err
	}
	value, err := s.listing(next)
	if err != nil {
		return empty, err
	}
	// A user may edit the files directly while the upload is being verified.
	latest, err := readModTree(ctx, s.live)
	if err != nil || latest.Revision != expected {
		return empty, ErrVersionChanged
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if _, err := openVersionStore(installation, id); err != nil {
		return empty, err
	}
	// Invalidate the newer Steam receipt before exposing old files. If
	// interrupted between these writes, the next download will validate.
	marked := s.ref.Source == "workshop" && !WorkshopFilesRestored(installation.WorkshopContentPath, id)
	if marked {
		if err := s.markWorkshopRestore(); err != nil {
			return empty, err
		}
	}
	exists := expected != shared.MissingModRevision
	if err := switchModDirectory(stage, s.live, exists); err != nil {
		if marked {
			ClearWorkshopRestore(installation.WorkshopContentPath, []string{id})
		}
		return empty, fmt.Errorf("替换文件失败: %w", err)
	}
	if s.ref.Source == "workshop" {
		if err := s.finishWorkshopRestore(installation); err != nil {
			// The old bytes are still in the exchanged directory. Avoid
			// returning a successful restore with an unusable game entry.
			var rollbackErr error
			if exists {
				rollbackErr = switchModDirectory(stage, s.live, true)
			} else {
				rollbackErr = os.Rename(s.live, stage)
			}
			if marked && rollbackErr == nil {
				ClearWorkshopRestore(installation.WorkshopContentPath, []string{id})
			}
			return empty, errors.Join(err, rollbackErr)
		}
	}
	if err := syncDirectory(filepath.Dir(s.live)); err != nil {
		return empty, err
	}
	return value, nil
}

// PreserveFileVersion is internal-only. The caller must already have evidence
// of a successful start for this exact revision.
func PreserveFileVersion(ctx context.Context, i TrustedInstallation, id, expected string) (shared.ModFileVersions, error) {
	var empty shared.ModFileVersions
	s, err := openVersionStore(i, id)
	if err != nil {
		return empty, err
	}
	if !validSHA256(expected) {
		return empty, ErrInvalidInput
	}
	ctx, release, err := roomops.Acquire(ctx, "workshop:"+filepath.Dir(s.live))
	if err != nil {
		return empty, err
	}
	defer release()
	current, err := readModTree(ctx, s.live)
	if err != nil {
		return empty, err
	}
	if current.Revision != expected {
		return empty, ErrVersionChanged
	}
	if err := s.prepare(); err != nil {
		return empty, err
	}
	if err := s.preserve(ctx, current, true); err != nil {
		return empty, err
	}
	return s.listing(current)
}
