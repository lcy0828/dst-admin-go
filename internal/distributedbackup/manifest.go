package distributedbackup

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"dont/internal/backupmanifest"
)

// verifyInventory checks that all worlds in the original manifest still exist
// in the controller index, including the shard names used to build a room ZIP.
// This is independent of current placements: an offline copy may be the only
// remaining evidence of the room's original topology.
func (c *Coordinator) verifyInventory(v Set) error {
	dir, err := c.setDirectory(v.ID)
	if err != nil {
		return errors.Join(ErrIntegrity, err)
	}
	info, err := os.Lstat(filepath.Join(dir, "parts"))
	if err != nil || !info.IsDir() {
		return errors.Join(ErrIntegrity, err)
	}
	path := filepath.Join(dir, "manifest.json")
	info, err = os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > backupmanifest.MaxBytes {
		return errors.Join(ErrIntegrity, err)
	}
	file, err := os.Open(path)
	if err != nil {
		return errors.Join(ErrIntegrity, err)
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return ErrIntegrity
	}
	raw, err := io.ReadAll(io.LimitReader(file, backupmanifest.MaxBytes+1))
	if err != nil {
		return errors.Join(ErrIntegrity, err)
	}
	m, err := backupmanifest.Verify(raw, v.ManifestSHA256)
	if err != nil || m.ID != v.ID || m.RoomID != v.RoomID || len(m.Parts) != len(v.Parts) {
		return ErrIntegrity
	}
	byID := make(map[string]backupmanifest.Part, len(m.Parts))
	for _, p := range m.Parts {
		byID[p.ID] = p
	}
	for _, p := range v.Parts {
		expected, ok := byID[p.ID]
		if !ok || p.SetID != expected.SetID || p.RoomID != expected.RoomID || p.WorldID != expected.WorldID ||
			p.WorldRole != expected.WorldRole || p.Shard != expected.Shard || p.Status != PartVerified ||
			p.FileName != expected.FileName || p.Size != expected.Size || !strings.EqualFold(p.SHA256, expected.SHA256) {
			return ErrIntegrity
		}
		delete(byID, p.ID)
	}
	return nil
}
