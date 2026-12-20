package modcontrol

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"dont/internal/moddistribution"
	"dont/internal/runtimedriver"
	"dont/shared"
)

type modVersionDriverFixture struct {
	*testModDriver
	t           *testing.T
	i           moddistribution.TrustedInstallation
	writes      []runtimedriver.Operation
	protected   []string
	failReceipt bool
}

func (f *modVersionDriverFixture) ModFileOperation(ctx context.Context, target runtimedriver.Target, op runtimedriver.Operation, action shared.RuntimeAction, m shared.RuntimeModRequest) (shared.RuntimeModResult, error) {
	f.t.Helper()
	if target.InstallationID != f.i.ID || target.TargetID != "agent:other" {
		f.t.Fatal("unexpected target", target)
	}
	if shared.RuntimeActionMutates(action) {
		if op.LeaseID == "" || op.FencingToken == 0 || op.LeaseExpiresAt == nil || op.Key == "" {
			f.t.Fatal("unfenced", op)
		}
		for _, existing := range f.writes {
			if existing.Key == op.Key {
				f.t.Fatal("duplicate operation key", op)
			}
		}
		f.writes = append(f.writes, op)
	}
	if action == shared.RuntimeActionModFileApply {
		f.protected = m.ProtectedRevisions
	}
	result, err := moddistribution.RunFileOperation(ctx, f.i, action, m)
	if action == shared.RuntimeActionModFileApply && f.failReceipt {
		return shared.RuntimeModResult{}, context.DeadlineExceeded
	}
	return result, err
}

func modVersionZIP(t *testing.T, version string) *bytes.Reader {
	t.Helper()
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	f, err := writer.CreateHeader(&zip.FileHeader{Name: "modinfo.lua", Method: zip.Store})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte("version='" + version + "'"))
	_, _ = f.Write(bytes.Repeat([]byte(" "), shared.MaxChunkBytes))
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(buf.Bytes())
}

func TestInstallationModFileVersionsLocalAndAgentIsolation(t *testing.T) {
	fixture := newRuntimeFixture(t, 32)
	remoteRoot := filepath.Join(fixture.root, "other")
	if err := os.Mkdir(remoteRoot, 0755); err != nil {
		t.Fatal(err)
	}
	driver := &modVersionDriverFixture{testModDriver: &testModDriver{}, t: t, i: moddistribution.TrustedInstallation{ID: "secondary", ServerPath: remoteRoot}}
	runtime, err := NewRuntime(&SnapshotSource{}, fixture.manager, driver, fixture.cache, fixture.transfers)
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewInstallationUpdater(&installationCatalogFixture{}, &installationContentFixture{}, runtime, &installationLeaseFixture{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	id := "local:example"
	apply := func(target, installation, expected, version string) (shared.ModFileVersions, error) {
		file := modVersionZIP(t, version)
		return s.ApplyInstallationModVersion(ctx, target, installation, id, expected, "", file, file.Size())
	}
	if _, err := apply("local", "secondary", "missing", "wrong"); !errors.Is(err, moddistribution.ErrInvalidInput) {
		t.Fatal(err)
	}
	local, err := apply("local", "primary", "missing", "primary")
	if err != nil || len(driver.writes) > 0 || local.CurrentVersion != "primary" {
		t.Fatal(local, err)
	}
	other, err := apply("agent:other", "secondary", "missing", "secondary")
	if err != nil || len(driver.writes) != 3 || other.CurrentVersion != "secondary" {
		t.Fatal(other, err)
	}
	if err := s.PreserveInstallationModVersion(ctx, "agent:other", "secondary", id, other.CurrentRevision); err != nil {
		t.Fatal(err)
	}
	before := len(driver.writes)
	driver.failReceipt = true
	if _, err := apply("agent:other", "secondary", other.CurrentRevision, "next"); !errors.Is(err, context.DeadlineExceeded) || len(driver.writes) != before+3 {
		t.Fatal(err)
	}
	driver.failReceipt = false
	after, err := s.InstallationModVersions(ctx, "agent:other", "secondary", id)
	if err != nil || after.CurrentVersion != "next" || after.ConfirmedRevision != other.CurrentRevision {
		t.Fatal(after, err)
	}
	pinned := moddistribution.WithProtectedRevisions(ctx, []string{after.ConfirmedRevision})
	back, err := s.ApplyInstallationModVersion(pinned, "agent:other", "secondary", id, after.CurrentRevision, after.ConfirmedRevision, nil, 0)
	if err != nil || back.CurrentRevision != other.CurrentRevision || len(driver.protected) != 1 || driver.protected[0] != after.ConfirmedRevision {
		t.Fatal(back, driver.protected, err)
	}
	got, err := s.InstallationModVersions(ctx, "local", "primary", id)
	if err != nil || got.CurrentRevision != local.CurrentRevision || len(got.Versions) > 0 {
		t.Fatal(got, err)
	}
	runtime.remote = &testModDriver{}
	if _, err := apply("agent:other", "secondary", other.CurrentRevision, "not-supported"); !errors.Is(err, runtimedriver.ErrCapabilityMissing) {
		t.Fatal(err)
	}
}
