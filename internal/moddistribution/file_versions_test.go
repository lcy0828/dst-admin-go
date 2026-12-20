package moddistribution

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"dont/shared"
)

func localVersionFixture(t *testing.T) TrustedInstallation {
	t.Helper()
	server, content := localModFixture(t)
	t.Cleanup(func() { _ = removeVersionDir(filepath.Dir(server)) })
	return TrustedInstallation{ID: "primary", ServerPath: server, WorkshopContentPath: content, SavePath: server}
}

func modTestZIP(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for name, data := range files {
		h := zip.FileHeader{Name: name, Method: zip.Store}
		if data == "SYMLINK" {
			h.SetMode(os.ModeSymlink | 0777)
		}
		f, err := z.CreateHeader(&h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestModFileVersionsLifecycle(t *testing.T) {
	ctx := context.Background()
	i := localVersionFixture(t)
	id := "local:模组"
	initial, err := ListFileVersions(ctx, i, id)
	if err != nil || initial.CurrentRevision != "missing" || len(initial.Versions) != 0 {
		t.Fatal(initial, err)
	}
	if _, err := os.Lstat(filepath.Join(i.ServerPath, "mods")); !os.IsNotExist(err) {
		t.Fatal("reading should not create files")
	}
	put := func(old, ver, prefix string) (shared.ModFileVersions, error) {
		data := modTestZIP(t, map[string]string{prefix + "modinfo.lua": "version='" + ver + "'\n", prefix + "a/b.lua": "return " + ver})
		return ApplyFileVersion(ctx, i, id, old, "", bytes.NewReader(data), int64(len(data)))
	}
	first, err := put("missing", "1", "folder/")
	if err != nil || first.CurrentVersion != "1" || len(first.Versions) != 0 {
		t.Fatal(first, err)
	}
	if _, err = put("missing", "2", ""); !errors.Is(err, ErrVersionChanged) {
		t.Fatal("stale create should not overwrite", err)
	}
	second, err := put(first.CurrentRevision, "2", "")
	if err != nil || second.CurrentVersion != "2" || len(second.Versions) != 1 || second.Versions[0].Revision != first.CurrentRevision {
		t.Fatal(second, err)
	}
	same, err := put(second.CurrentRevision, "2", "")
	if err != nil || same.CurrentRevision != second.CurrentRevision || len(same.Versions) != 1 {
		t.Fatal(same, err)
	}
	back, err := ApplyFileVersion(ctx, i, id, second.CurrentRevision, first.CurrentRevision, nil, 0)
	if err != nil || back.CurrentRevision != first.CurrentRevision || len(back.Versions) != 1 || back.Versions[0].Revision != second.CurrentRevision {
		t.Fatal(back, err)
	}
	path := filepath.Join(i.ServerPath, "mods", "模组", "a", "b.lua")
	if data, err := os.ReadFile(path); err != nil || string(data) != "return 1" {
		t.Fatalf("bad restore: %s %v", data, err)
	}
	if err := os.WriteFile(path, []byte("user edit"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err = ApplyFileVersion(ctx, i, id, back.CurrentRevision, second.CurrentRevision, nil, 0); !errors.Is(err, ErrVersionChanged) {
		t.Fatal(err)
	}
	reloaded, err := ListFileVersions(ctx, i, id)
	if err != nil {
		t.Fatal(err)
	}
	for n := 3; n <= 7; n++ {
		reloaded, err = put(reloaded.CurrentRevision, fmt.Sprint(n), "")
		if err != nil || len(reloaded.Versions) > historyLimit {
			t.Fatal(err, reloaded)
		}
	}
	if len(reloaded.Versions) != historyLimit || reloaded.Versions[0].Version != "6" {
		t.Fatal(reloaded)
	}
	store, _ := openVersionStore(i, id)
	bad := reloaded.Versions[0].Revision
	snapshot := filepath.Join(store.root, store.prefix+bad, "content", "modinfo.lua")
	if err := os.Chmod(snapshot, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snapshot, []byte("tampered!"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyFileVersion(ctx, i, id, reloaded.CurrentRevision, bad, nil, 0); !errors.Is(err, ErrVersionUnavailable) {
		t.Fatal(err)
	}
}

func TestModFileVersionsRejectArchivesAndForeignDirectories(t *testing.T) {
	i := localVersionFixture(t)
	for _, id := range []string{"unknown", "local:/etc", "local:../dir", "local:..", "local:.dst-admin-versions", "local:workshop-12", "local:WORKSHOP-12", "local:dedicated_server_mods_setup.lua", "local:modsettings.lua", "local: bad", "local:a\\b"} {
		if ValidVersionID(id) {
			t.Fatal("bad id accepted", id)
		}
	}
	for _, files := range []map[string]string{
		{"modinfo.lua": "v", "../other": "test"}, {"modinfo.lua": "v", "/outside": "test"}, {"modinfo.lua": "v", "bad\\input": "test"},
		{"modinfo.lua": "v", "MODINFO.LUA": "v"}, {"sub/modinfo.lua": "v", "elsewhere": "test"}, {"other/modinfo.lua": "v", "sub/modinfo.lua": "v"},
		{"sub/sub/modinfo.lua": "v"}, {"modinfo.lua": "v", "link": "SYMLINK"}, {"modinfo.lua": ""}, {"main.lua": "x"},
	} {
		data := modTestZIP(t, files)
		if _, err := ApplyFileVersion(context.Background(), i, "local:example", "missing", "", bytes.NewReader(data), int64(len(data))); !errors.Is(err, ErrModArchive) {
			t.Fatalf("accepted %#v: %v", files, err)
		}
	}
	if _, err := os.Stat(filepath.Join(i.ServerPath, "mods", "example")); !os.IsNotExist(err) {
		t.Fatal("failed upload changed live files")
	}
	if err := os.Symlink(i.ServerPath, filepath.Join(i.ServerPath, "mods", "example")); err != nil {
		t.Fatal(err)
	}
	if _, err := ListFileVersions(context.Background(), i, "local:example"); !errors.Is(err, ErrUnsafePath) {
		t.Fatal(err)
	}
	data := modTestZIP(t, map[string]string{"modinfo.lua": "version='test'"})
	if _, err := ApplyFileVersion(context.Background(), i, "123", "missing", "", bytes.NewReader(data), int64(len(data))); !errors.Is(err, ErrInvalidInput) {
		t.Fatal(err)
	}
	if _, err := ApplyFileVersion(context.Background(), i, "local:other", "missing", strings.Repeat("a", 64), nil, 0); !errors.Is(err, ErrVersionUnavailable) {
		t.Fatal(err)
	}
}

func TestModFileVersionsParallelCreate(t *testing.T) {
	i := localVersionFixture(t)
	data := modTestZIP(t, map[string]string{"modinfo.lua": "version='test'"})
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := ApplyFileVersion(context.Background(), i, "local:item", "missing", "", bytes.NewReader(data), int64(len(data)))
			results <- err
		}()
	}
	wg.Wait()
	a, b := <-results, <-results
	if a == nil && errors.Is(b, ErrVersionChanged) || b == nil && errors.Is(a, ErrVersionChanged) {
		return
	}
	t.Fatal(a, b)
}

func TestWorkshopVersionPreservesRealBytesAndDoesNotBorrowSteamReceipt(t *testing.T) {
	i := localVersionFixture(t)
	ctx := context.Background()
	if err := LinkWorkshopMods(ctx, i.ServerPath, i.WorkshopContentPath, []string{"123"}); err != nil {
		t.Fatal(err)
	}
	before, err := ListFileVersions(ctx, i, "123")
	if err != nil {
		t.Fatal(err)
	}
	if err := RememberWorkshopFiles(ctx, i.ServerPath, i.WorkshopContentPath, []string{"123"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(i.WorkshopContentPath, "123", "modinfo.lua"), []byte("version='2'"), 0644); err != nil {
		t.Fatal(err)
	}
	acf := filepath.Join(filepath.Dir(filepath.Dir(i.WorkshopContentPath)), "appworkshop_322330.acf")
	if err := os.WriteFile(acf, []byte(`"AppWorkshop" { "WorkshopItemsInstalled" { "123" { "manifest" "2222" } } }`), 0644); err != nil {
		t.Fatal(err)
	}
	after, err := ListFileVersions(ctx, i, "123")
	if err != nil || len(after.Versions) != 1 || after.CurrentRevision == before.CurrentRevision {
		t.Fatal(after, err)
	}
	reverted, err := ApplyFileVersion(ctx, i, "123", after.CurrentRevision, before.CurrentRevision, nil, 0)
	if err != nil || reverted.CurrentRevision != before.CurrentRevision || !ValidateRestoredWorkshop(i.WorkshopContentPath, []string{"123"}) {
		t.Fatal(reverted, err)
	}
	if err := os.WriteFile(filepath.Join(i.WorkshopContentPath, "123", "partial.tmp"), []byte("partial download"), 0644); err != nil {
		t.Fatal(err)
	}
	if !ValidateRestoredWorkshop(i.WorkshopContentPath, []string{"123"}) {
		t.Fatal("an incomplete download must not revalidate the newer Steam receipt")
	}
	files, err := ObserveInstallationFiles(ctx, i, []string{"123"}, nil)
	if err != nil || files.Mods["123"].SteamManifestID != "" || files.Mods["123"].MetadataReason != "workshop_version_restored" {
		t.Fatal(files, err)
	}
	ClearWorkshopRestore(i.WorkshopContentPath, []string{"123"})
	files, err = ObserveInstallationFiles(ctx, i, []string{"123"}, nil)
	if err != nil || files.Mods["123"].SteamManifestID != "2222" {
		t.Fatal(files, err)
	}
	entry := filepath.Join(i.ServerPath, "mods", "workshop-123")
	if err := os.Remove(entry); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(entry, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyFileVersion(ctx, i, "123", reverted.CurrentRevision, after.CurrentRevision, nil, 0); !errors.Is(err, ErrManualWorkshop) {
		t.Fatal(err)
	}
}

func TestConfirmedFileVersionSurvivesRepeatedReplacements(t *testing.T) {
	i := localVersionFixture(t)
	ctx := context.Background()
	id := "local:history"
	old := "missing"
	var confirmed string
	for n := 0; n < 7; n++ {
		data := modTestZIP(t, map[string]string{"modinfo.lua": fmt.Sprintf("version='%d'", n)})
		value, err := ApplyFileVersion(ctx, i, id, old, "", bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			if value.ConfirmedRevision != "" {
				t.Fatal("upload alone is not a confirmed boot")
			}
			confirmed = value.CurrentRevision
			for range 2 {
				if _, err := PreserveFileVersion(ctx, i, id, confirmed); err != nil {
					t.Fatal(err)
				}
			}
		} else if value.ConfirmedRevision != confirmed || len(value.Versions) > historyLimit {
			t.Fatal(value)
		}
		old = value.CurrentRevision
	}
	if _, err := PreserveFileVersion(ctx, i, id, confirmed); !errors.Is(err, ErrVersionChanged) {
		t.Fatal(err)
	}
	if value, err := ApplyFileVersion(ctx, i, id, old, confirmed, nil, 0); err != nil || value.CurrentVersion != "0" {
		t.Fatal(value, err)
	}
}

func TestModFileVersionsRejectHardLinksAndCleanInterruptedStage(t *testing.T) {
	i := localVersionFixture(t)
	id := "local:demo"
	s, err := openVersionStore(i, id)
	if err != nil {
		t.Fatal(err)
	}
	abandoned := filepath.Join(s.root, ".saving-1234567")
	if err := os.MkdirAll(abandoned, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(s.root, ".saving-not-managed"), 0700); err != nil {
		t.Fatal(err)
	}
	z := modTestZIP(t, map[string]string{"modinfo.lua": "version='one'"})
	ctx := context.Background()
	if _, err := ApplyFileVersion(ctx, i, id, "missing", "", bytes.NewReader(z), int64(len(z))); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(abandoned); !os.IsNotExist(err) {
		t.Fatal("abandoned stage not removed", err)
	}
	if _, err := os.Stat(filepath.Join(s.root, ".saving-not-managed")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(s.live, "modinfo.lua"), filepath.Join(i.ServerPath, "unrelated-file")); err != nil {
		t.Fatal(err)
	}
	if _, err := ListFileVersions(ctx, i, id); !errors.Is(err, ErrUnsafePath) {
		t.Fatal("hard link should be rejected", err)
	}
}

func TestWorkshopVersionRestoreRepairsMissingEntry(t *testing.T) {
	i := localVersionFixture(t)
	ctx := context.Background()
	known, err := ListFileVersions(ctx, i, "123")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PreserveFileVersion(ctx, i, "123", known.CurrentRevision); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(i.WorkshopContentPath, "123")); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyFileVersion(ctx, i, "123", "missing", known.CurrentRevision, nil, 0); err != nil {
		t.Fatal(err)
	}
	observation, err := ObserveInstallationFiles(ctx, i, []string{"123"}, nil)
	if err != nil || observation.Mods["123"].Status != FileReady || observation.Mods["123"].Reason != "" {
		t.Fatal(observation, err)
	}
}

func TestModFileVersionsProtectBatchTargets(t *testing.T) {
	// Existing files are newest first. Saving A would evict B (the next
	// restore) or C (already restored, still needed for manual rollback).
	tree := func(mod, revision string) savedModFiles {
		return savedModFiles{ModID: mod, path: revision, Entries: 1, ModFileVersion: shared.ModFileVersion{
			Revision: revision, SizeBytes: historyBudget/4 - 4*4096,
		}}
	}
	saved := []savedModFiles{tree("A", "a1"), tree("D", "d1"), tree("C", "c2"), tree("B", "b1"), tree("A", "a2")}
	remove, err := planVersionPruning(saved, "a2", []string{"b1", "c2"})
	if err != nil || len(remove) != 1 || remove[0] != "d1" {
		t.Fatal("protected target evicted", remove, err)
	}
	if remove, err := planVersionPruning(saved, "a2", []string{"a1", "b1", "c2", "d1"}); !errors.Is(err, ErrInsufficientSpace) || len(remove) != 0 {
		t.Fatal("over-budget restore must leave history intact", remove, err)
	}
}

func TestModFileVersionsProtectedRestoreOverLimitDoesNotReplace(t *testing.T) {
	ctx := context.Background()
	i := localVersionFixture(t)
	id := "local:stock"
	live := shared.MissingModRevision
	var revisions []string
	for n := 0; n <= historyLimit; n++ {
		z := modTestZIP(t, map[string]string{"modinfo.lua": fmt.Sprintf("version='%d'", n)})
		value, err := ApplyFileVersion(ctx, i, id, live, "", bytes.NewReader(z), int64(len(z)))
		if err != nil {
			t.Fatal(err)
		}
		live = value.CurrentRevision
		revisions = append(revisions, live)
	}
	pins := revisions[:historyLimit]
	local := WithProtectedRevisions(ctx, pins)
	if _, err := ApplyFileVersion(local, i, id, live, pins[0], nil, 0); !errors.Is(err, ErrInsufficientSpace) {
		t.Fatal("insufficient local history protection", err)
	}
	req := shared.RuntimeModRequest{ModID: id, ExpectedTreeSHA256: live, SHA256: pins[0], ProtectedRevisions: pins}
	if _, err := RunFileOperation(ctx, i, shared.RuntimeActionModFileApply, req); !errors.Is(err, ErrInsufficientSpace) {
		t.Fatal("insufficient node history protection", err)
	}
	got, err := ListFileVersions(ctx, i, id)
	if err != nil || got.CurrentRevision != live || len(got.Versions) != historyLimit {
		t.Fatal("unsafe replacement or changed retention", got, err)
	}
	for index, v := range got.Versions {
		if v.Revision != pins[len(pins)-1-index] {
			t.Fatal("old version evicted", got.Versions)
		}
	}
	// The pins are limited to the call; standalone restores still work.
	req.ProtectedRevisions = nil
	result, err := RunFileOperation(ctx, i, shared.RuntimeActionModFileApply, req)
	if err != nil || result.FileVersions.CurrentRevision != pins[0] {
		t.Fatal(result, err)
	}
}

func TestModFileVersionsProtectedRevisionsAreBounded(t *testing.T) {
	revision := strings.Repeat("a", 64)
	values := make([]string, maxProtectedRevisions+1)
	for i := range values {
		values[i] = revision
	}
	req := shared.RuntimeModRequest{ModID: "local:example", ExpectedTreeSHA256: shared.MissingModRevision, SHA256: revision, ProtectedRevisions: values[:maxProtectedRevisions]}
	if !ValidFileOperation(shared.RuntimeActionModFileApply, req) {
		t.Fatal("repeated revisions can belong to different Mods")
	}
	ctx := WithProtectedRevisions(context.Background(), req.ProtectedRevisions)
	values[0] = strings.Repeat("b", 64)
	got, err := ProtectedRevisions(ctx)
	if err != nil || len(got) != maxProtectedRevisions || got[0] != revision {
		t.Fatal("pinned context must own its data", err)
	}
	for _, invalid := range [][]string{values, {strings.ToUpper(revision)}, {"outside"}, {shared.MissingModRevision}, {""}} {
		req.ProtectedRevisions = invalid
		if ValidFileOperation(shared.RuntimeActionModFileApply, req) {
			t.Fatal("invalid pin passed remote validation")
		}
		if _, err := ProtectedRevisions(WithProtectedRevisions(ctx, invalid)); !errors.Is(err, ErrInvalidInput) {
			t.Fatal("invalid pin passed local validation", err)
		}
	}
	req.Size, req.ProtectedRevisions = 123, []string{revision}
	if ValidFileOperation(shared.RuntimeActionModFileApply, req) {
		t.Fatal("ZIP upload must not accept restore-only options")
	}
}
