package machinerecovery

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"regexp"
	"strings"
	"time"

	"dont/internal/buildinfo"
)

const (
	format       = "dst-admin-machine/v1"
	metadataName = "manifest.json"
	configName   = "control/app.conf"
	databaseName = "control/go-dont.db"
	maxFiles     = 20000
	maxManifest  = 8 << 20
	maxBytes     = 64 << 30
)

var (
	errInvalid = errors.New("恢复包内容不完整或校验未通过")
	steamName  = regexp.MustCompile(`^control/steam-auth/[0-9a-f]{64}\.(key|json)$`)
)

type entry struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type manifest struct {
	Format      string         `json:"format"`
	CreatedAt   time.Time      `json:"createdAt"`
	Panel       buildinfo.Info `json:"panel"`
	Schema      string         `json:"schema"`
	TablePrefix string         `json:"tablePrefix"`
	Files       []entry        `json:"files"`
}

func validName(name string) bool {
	if len(name) > 1024 || !fs.ValidPath(name) || strings.ContainsAny(name, "\x00\r\n\\:") {
		return false
	}
	switch name {
	case configName, databaseName, "control/ai/provider.key", "control/notifications/webhook.key", "control/steam-auth/key",
		"backups/.vault/key", "backups/.dst-admin-fleet/member.conf", "backups/.dst-admin-fleet/runtime-state.json":
		return true
	}
	if steamName.MatchString(name) {
		return true
	}
	parts := strings.Split(name, "/")
	if parts[0] != "backups" {
		return false
	}
	if len(parts) == 3 {
		return !strings.HasPrefix(parts[1], ".") && strings.HasSuffix(parts[2], ".zip")
	}
	return len(parts) >= 4 && parts[1] == "sets" && (len(parts) == 4 && parts[3] == "manifest.json" ||
		len(parts) == 5 && parts[3] == "parts" && strings.HasSuffix(parts[4], ".zip"))
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// Keep archive entries regular and private regardless of original permissions.
func header(name string, size int64) *tar.Header {
	return &tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0600, Size: size}
}

func copyEntry(ctx context.Context, dst io.Writer, src io.Reader, name string, size int64) (entry, error) {
	sum := sha256.New()
	if _, err := io.CopyN(io.MultiWriter(dst, sum), contextReader{ctx, src}, size); err != nil {
		return entry{}, err
	}
	return entry{Path: name, Size: size, SHA256: hex.EncodeToString(sum.Sum(nil))}, nil
}
