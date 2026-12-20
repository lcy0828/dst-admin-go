package modcontrol

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"time"

	"dont/internal/moddistribution"
	"dont/internal/modpublication"
	"dont/internal/roomops"
	"dont/internal/runtimedriver"
	"dont/shared"

	"github.com/google/uuid"
)

func (u *InstallationUpdater) ModUploadDirectory() string { return u.runtime.tempRoot }

func (u *InstallationUpdater) InstallationModVersions(ctx context.Context, targetID, installationID, id string) (shared.ModFileVersions, error) {
	var empty shared.ModFileVersions
	if !validInstallationUpdateTarget(targetID, installationID) || !moddistribution.ValidVersionID(id) {
		return empty, moddistribution.ErrInvalidInput
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if targetID == "local" {
		i, ok := u.runtime.manager.Installation(installationID)
		if !ok {
			return empty, moddistribution.ErrInvalidInput
		}
		return moddistribution.ListFileVersions(ctx, i, id)
	}
	driver, ok := u.runtime.remote.(runtimedriver.ModFileVersionDriver)
	if !ok {
		return empty, runtimedriver.ErrCapabilityMissing
	}
	target := targetRuntimeTarget(installationContentTarget(targetID, installationID, nil), shared.ModFileVersionsCapability)
	response, err := driver.ModFileOperation(ctx, target, runtimedriver.Operation{}, shared.RuntimeActionModFileVersions, shared.RuntimeModRequest{ModID: id})
	if err != nil {
		return empty, err
	}
	return *response.FileVersions, nil
}

// File replacements share the same installation lock and durable fencing
// domain as Steam downloads and exact-version publication. Never retry a
// missing write receipt and never route remote paths to the Controller.
func (u *InstallationUpdater) ApplyInstallationModVersion(ctx context.Context, targetID, installationID, id, expected, revision string, archive io.ReaderAt, size int64) (shared.ModFileVersions, error) {
	var empty shared.ModFileVersions
	if !validInstallationUpdateTarget(targetID, installationID) || !moddistribution.ValidVersionID(id) ||
		!moddistribution.ValidExpectedRevision(expected) || (archive != nil) == (revision != "") ||
		archive != nil && (size <= 0 || size > shared.MaxModZIPBytes || !strings.HasPrefix(id, "local:")) ||
		archive == nil && (size != 0 || !validModArtifactDigest(revision)) {
		return empty, moddistribution.ErrInvalidInput
	}
	defer runtimedriver.NotifyRuntimeTargetsChanged(u.runtime.mutations, targetID)
	return u.writeModVersion(ctx, targetID, installationID, shared.RuntimeActionModFileApply, shared.RuntimeModRequest{ModID: id, ExpectedTreeSHA256: expected, SHA256: revision, Size: size}, archive)
}

// PreserveInstallationModVersion is only used after a verified world restart.
func (u *InstallationUpdater) PreserveInstallationModVersion(ctx context.Context, targetID, installationID, id, expected string) error {
	if !validInstallationUpdateTarget(targetID, installationID) || !moddistribution.ValidVersionID(id) || !validModArtifactDigest(expected) {
		return moddistribution.ErrInvalidInput
	}
	_, err := u.writeModVersion(ctx, targetID, installationID, shared.RuntimeActionModFilePreserve, shared.RuntimeModRequest{ModID: id, ExpectedTreeSHA256: expected}, nil)
	return err
}

func (u *InstallationUpdater) writeModVersion(ctx context.Context, targetID, installationID string, action shared.RuntimeAction, request shared.RuntimeModRequest, archive io.ReaderAt) (shared.ModFileVersions, error) {
	var empty shared.ModFileVersions
	size := request.Size
	if action == shared.RuntimeActionModFileApply && archive == nil {
		revisions, err := moddistribution.ProtectedRevisions(ctx)
		if err != nil {
			return empty, err
		}
		request.ProtectedRevisions = revisions
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	ctx, release, err := roomops.Acquire(ctx, installationResource(targetID, installationID))
	if err != nil {
		return empty, err
	}
	defer release()
	resource := installationResource(targetID, installationID)
	key := "mod.versions:" + uuid.NewString()
	fence, err := u.leases.Acquire(ctx, resource, key, 5*time.Minute)
	if err != nil {
		return empty, err
	}
	defer u.leases.Release(fence)
	if targetID == "local" {
		i, ok := u.runtime.manager.Installation(installationID)
		if !ok {
			return empty, moddistribution.ErrInvalidInput
		}
		if action == shared.RuntimeActionModFilePreserve {
			return moddistribution.PreserveFileVersion(ctx, i, request.ModID, request.ExpectedTreeSHA256)
		}
		return moddistribution.ApplyFileVersion(ctx, i, request.ModID, request.ExpectedTreeSHA256, request.SHA256, archive, size)
	}
	driver, ok := u.runtime.remote.(runtimedriver.ModFileVersionDriver)
	if !ok {
		return empty, runtimedriver.ErrCapabilityMissing
	}
	plan := installationContentTarget(targetID, installationID, nil)
	base, err := runtimeOperation(plan, modpublication.RuntimeOperation{Fences: []modpublication.Fence{fence}, IdempotencyKey: key})
	if err != nil {
		return empty, err
	}
	target := targetRuntimeTarget(plan, shared.ModFileVersionsCapability)

	if archive != nil {
		hash := sha256.New()
		if n, err := io.Copy(hash, io.NewSectionReader(archive, 0, size)); err != nil || n != size {
			return empty, moddistribution.ErrModArchive
		}
		request.SHA256 = hex.EncodeToString(hash.Sum(nil))
		buf := make([]byte, shared.MaxChunkBytes)
		for offset := int64(0); offset < size; {
			chunk := request
			chunk.Offset = offset
			chunk.Data = buf[:min(int64(len(buf)), size-offset)]
			if n, err := archive.ReadAt(chunk.Data, offset); err != nil || n != len(chunk.Data) {
				return empty, moddistribution.ErrModArchive
			}
			step := runtimeStepOperation(base, fmt.Sprintf("chunk:%d", offset))
			if _, err = driver.ModFileOperation(ctx, target, step, shared.RuntimeActionModFileWrite, chunk); err != nil {
				return empty, err
			}
			offset += int64(len(chunk.Data))
		}
	}
	response, err := driver.ModFileOperation(ctx, target, runtimeStepOperation(base, "apply"), action, request)
	if err != nil {
		return empty, err
	}
	return *response.FileVersions, nil
}
