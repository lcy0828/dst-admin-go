// Package backupmanifest checks the same on-disk backup inventory for room
// exports, coordinated restores and offline controller recovery.
package backupmanifest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
)

const MaxBytes = 8 << 20

var ErrInvalid = errors.New("invalid backup manifest")

// Only decode stable fields. Newer versions include additional diagnostic
// fields that must not affect verification of previously written manifests.
type Manifest struct {
	ID     string `json:"id"`
	RoomID string `json:"roomId"`
	Status string `json:"status"`
	Parts  []Part `json:"parts"`
}

type Part struct {
	ID        string `json:"id"`
	SetID     string `json:"setId"`
	RoomID    string `json:"roomId"`
	WorldID   string `json:"worldId"`
	WorldRole string `json:"worldRole"`
	Shard     string `json:"shard"`
	FileName  string `json:"fileName"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
	Status    string `json:"status"`
}

// Verify uses the digest from the database, not just the one within the file.
// Re-indent the original inner JSON exactly as the writer did. Re-marshaling
// into today's Set struct would add fields absent in older versions.
func Verify(raw []byte, digest string) (Manifest, error) {
	var envelope struct {
		SHA256 string          `json:"sha256"`
		Set    json.RawMessage `json:"set"`
	}
	if len(raw) > MaxBytes || len(digest) != 64 || json.Unmarshal(raw, &envelope) != nil || !strings.EqualFold(envelope.SHA256, digest) {
		return Manifest{}, ErrInvalid
	}
	var canonical bytes.Buffer
	if err := json.Indent(&canonical, envelope.Set, "", "  "); err != nil {
		return Manifest{}, ErrInvalid
	}
	hash := sha256.Sum256(canonical.Bytes())
	if !strings.EqualFold(hex.EncodeToString(hash[:]), digest) {
		return Manifest{}, ErrInvalid
	}
	var m Manifest
	if json.Unmarshal(envelope.Set, &m) != nil || m.ID == "" || m.RoomID == "" || m.Status != "verified" || len(m.Parts) == 0 {
		return Manifest{}, ErrInvalid
	}
	worlds, files := make(map[string]bool), make(map[string]bool)
	for _, p := range m.Parts {
		if p.SetID != m.ID || p.RoomID != m.RoomID || p.ID == "" || p.WorldID == "" || p.Shard == "" ||
			p.Status != "verified" || p.Size <= 0 || p.FileName != p.ID+".zip" || strings.ContainsAny(p.FileName, "/\\\x00") ||
			len(p.SHA256) != 64 || worlds[p.WorldID] || files[p.FileName] {
			return Manifest{}, ErrInvalid
		}
		if _, err := hex.DecodeString(p.SHA256); err != nil {
			return Manifest{}, ErrInvalid
		}
		worlds[p.WorldID], files[p.FileName] = true, true
	}
	return m, nil
}
