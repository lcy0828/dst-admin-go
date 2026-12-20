package moddistribution

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"dont/shared"
)

// FileErrorCode transports only typed errors, never node-local paths.
func FileErrorCode(err error) string {
	if err == nil {
		return ""
	}
	for code, sentinel := range fileErrors {
		if errors.Is(err, sentinel) {
			return code
		}
	}
	return "MOD_FILE_VERSIONS_UNAVAILABLE"
}

var fileErrors = map[string]error{
	"MOD_FILE_CHANGED":         ErrVersionChanged,
	"MOD_ARCHIVE_INVALID":      ErrModArchive,
	"MOD_FILE_UNSAFE":          ErrUnsafePath,
	"MOD_FILE_INVALID":         ErrInvalidInput,
	"MOD_FILE_TOO_LARGE":       ErrIntegrity,
	"MOD_FILE_NO_SPACE":        ErrInsufficientSpace,
	"MOD_FILE_MANUAL":          ErrManualWorkshop,
	"MOD_FILE_VERSION_MISSING": ErrVersionUnavailable,
}

func FileError(code string) error { return fileErrors[code] }

// A zero-size Apply selects a pre-existing tree by digest. A nonempty
// Apply is for a local Mod ZIP whose exact bytes were sent in bounded chunks.
func ValidFileOperation(action shared.RuntimeAction, m shared.RuntimeModRequest) bool {
	if len(m.ProtectedRevisions) > 0 && (action != shared.RuntimeActionModFileApply || m.Size != 0 || !validProtectedRevisions(m.ProtectedRevisions)) {
		return false
	}
	if !ValidVersionID(m.ModID) || m.Language != "" || m.Kind != "" || m.UploadID != "" || m.OperationID != "" || m.WorkshopID != "" || m.PeerSubject != "" ||
		m.Metadata != (shared.RuntimeModMetadata{}) || len(m.ModIDs)+len(m.WorkshopIDs)+len(m.Worlds)+len(m.FetchSources)+len(m.FetchLocations) > 0 ||
		m.IncludeLocal || m.Validate || m.RoomDirectory != "" || m.WorldDirectory != "" {
		return false
	}
	if action == shared.RuntimeActionModFileVersions {
		return m.ExpectedTreeSHA256 == "" && m.SHA256 == "" && m.Size == 0 && m.Offset == 0 && len(m.Data) == 0
	}
	if action == shared.RuntimeActionModFilePreserve {
		return validSHA256(m.ExpectedTreeSHA256) && m.SHA256 == "" && m.Size == 0 && m.Offset == 0 && len(m.Data) == 0
	}
	if !ValidExpectedRevision(m.ExpectedTreeSHA256) || !validSHA256(m.SHA256) || m.Size < 0 || m.Size > shared.MaxModZIPBytes || m.Size > 0 && !strings.HasPrefix(m.ModID, "local:") {
		return false
	}
	switch action {
	case shared.RuntimeActionModFileWrite:
		return m.Offset >= 0 && m.Offset < m.Size && len(m.Data) > 0 && len(m.Data) <= shared.MaxChunkBytes && int64(len(m.Data)) <= m.Size-m.Offset
	case shared.RuntimeActionModFileApply:
		return len(m.Data) == 0 && m.Offset == 0
	default:
		return false
	}
}

// The installation's fenced write lock serializes all callers. An interrupted
// transfer leaves at most one bounded file, replaced on the next first chunk.
func RunFileOperation(ctx context.Context, installation TrustedInstallation, action shared.RuntimeAction, m shared.RuntimeModRequest) (shared.RuntimeModResult, error) {
	result := shared.RuntimeModResult{}
	if !ValidFileOperation(action, m) {
		return result, ErrInvalidInput
	}
	var versions shared.ModFileVersions
	var err error
	switch {
	case action == shared.RuntimeActionModFileVersions:
		versions, err = ListFileVersions(ctx, installation, m.ModID)
	case action == shared.RuntimeActionModFilePreserve:
		versions, err = PreserveFileVersion(ctx, installation, m.ModID, m.ExpectedTreeSHA256)
	case m.Size == 0:
		ctx = WithProtectedRevisions(ctx, m.ProtectedRevisions)
		versions, err = ApplyFileVersion(ctx, installation, m.ModID, m.ExpectedTreeSHA256, m.SHA256, nil, 0)
	default:
		s, e := openVersionStore(installation, m.ModID)
		if e != nil {
			return result, e
		}
		archive := filepath.Join(s.root, "upload.part")
		if action == shared.RuntimeActionModFileWrite {
			if e = writeArchiveChunk(archive, m); e != nil {
				return result, e
			}
			result.NextOffset = m.Offset + int64(len(m.Data))
			result.Complete = true
			return result, nil
		}
		stat, e := os.Lstat(archive)
		if e != nil || !stat.Mode().IsRegular() || stat.Size() != m.Size {
			return result, ErrModArchive
		}
		defer os.Remove(archive)
		sum, e := hashFile(ctx, archive)
		if e != nil || sum != m.SHA256 {
			return result, ErrModArchive
		}
		f, e := os.Open(archive)
		if e != nil {
			return result, e
		}
		defer f.Close()
		versions, err = ApplyFileVersion(ctx, installation, m.ModID, m.ExpectedTreeSHA256, "", f, m.Size)
	}
	if err == nil {
		result.Complete = true
		result.FileVersions = &versions
	}
	return result, err
}

func writeArchiveChunk(path string, m shared.RuntimeModRequest) error {
	flags := os.O_WRONLY | os.O_APPEND
	if m.Offset == 0 {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		if err := ensureDiskSpace(filepath.Dir(path), m.Size, modDiskReserve); err != nil {
			return err
		}
		flags |= os.O_CREATE | os.O_EXCL
	} else if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() || multipleLinks(info) || info.Size() != m.Offset {
		return ErrModArchive
	}
	f, err := os.OpenFile(path, flags, 0600)
	if err != nil {
		return err
	}
	n, err := f.Write(m.Data)
	if err == nil && n != len(m.Data) {
		err = io.ErrShortWrite
	}
	return errors.Join(err, f.Close())
}
