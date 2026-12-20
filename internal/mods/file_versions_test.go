package mods

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"dont/internal/moddistribution"
)

type modVersionDownload struct {
	lifecycleRunner
	validated bool
}

func (r *modVersionDownload) Download(ctx context.Context, ids []string, validate bool, output io.Writer) error {
	r.validated = validate
	return r.lifecycleRunner.Download(ctx, ids, validate, output)
}

func TestWorkshopVersionExplicitUpdateKeepsRollbackAndValidatesNextDownload(t *testing.T) {
	s, _, settings := newConfigTestService(t)
	i := moddistribution.TrustedInstallation{ID: "primary", ServerPath: s.config.ServerRoot, WorkshopContentPath: s.config.WorkshopContentRoot}
	var err error
	i.ServerPath, err = filepath.EvalSymlinks(i.ServerPath)
	if err != nil {
		t.Fatal(err)
	}
	i.WorkshopContentPath, err = filepath.EvalSymlinks(i.WorkshopContentPath)
	if err != nil {
		t.Fatal(err)
	}
	s.config.ServerRoot, s.config.WorkshopContentRoot = i.ServerPath, i.WorkshopContentPath
	t.Cleanup(func() {
		_ = filepath.WalkDir(i.WorkshopContentPath, func(p string, d os.DirEntry, e error) error {
			if e == nil && d.IsDir() {
				_ = os.Chmod(p, 0700)
			}
			return nil
		})
	})
	id := "378160973"
	ctx := context.Background()
	original, err := moddistribution.ListFileVersions(ctx, i, id)
	if err != nil {
		t.Fatal(err)
	}
	config, err := os.ReadFile(settings)
	if err != nil {
		t.Fatal(err)
	}
	runner := &modVersionDownload{lifecycleRunner: lifecycleRunner{root: i.WorkshopContentPath, content: "version='new'"}}
	s.runner = runner
	if _, err := s.UpdateLibrary(ctx, id, io.Discard); err != nil || runner.validated {
		t.Fatal(err)
	}
	updated, err := moddistribution.ListFileVersions(ctx, i, id)
	if err != nil || len(updated.Versions) != 1 || updated.Versions[0].Revision != original.CurrentRevision {
		t.Fatal(updated, err)
	}
	if _, err := moddistribution.ApplyFileVersion(ctx, i, id, updated.CurrentRevision, original.CurrentRevision, nil, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateLibrary(ctx, id, io.Discard); err != nil || !runner.validated || moddistribution.WorkshopFilesRestored(i.WorkshopContentPath, id) {
		t.Fatal("restored files require checked update", err)
	}
	if current, err := os.ReadFile(settings); err != nil || string(current) != string(config) {
		t.Fatal("room settings changed", err)
	}
}
