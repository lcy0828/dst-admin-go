package moddistribution

import (
	"archive/zip"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"dont/shared"
	"golang.org/x/text/unicode/norm"
)

const (
	maxModEntries  = 10000
	maxModExpanded = 256 << 20
	modDiskReserve = 128 << 20
)

var ErrModArchive = errors.New("请上传安全的单个模组 ZIP，根目录或唯一子目录中应包含 modinfo.lua")

// Bound the central directory before archive/zip can allocate an unbounded
// number of File entries. The compressed payload is streamed separately.
type zipDirectoryReader struct {
	io.ReaderAt
	budget int
}

func (r *zipDirectoryReader) ReadAt(p []byte, off int64) (int, error) {
	if r.budget >= 0 {
		if len(p) > r.budget {
			return 0, ErrModArchive
		}
		r.budget -= len(p)
	}
	return r.ReaderAt.ReadAt(p, off)
}

// Extract only regular files into an empty, private staging directory. No
// archive permissions are inherited and no uploaded Lua is executed here.
func extractModZIP(ctx context.Context, input io.ReaderAt, size int64, stage string) (string, error) {
	if input == nil || size <= 0 || size > shared.MaxModZIPBytes {
		return "", ErrModArchive
	}
	guard := &zipDirectoryReader{ReaderAt: input, budget: 4 << 20}
	z, err := zip.NewReader(guard, size)
	if err != nil || len(z.File) == 0 || len(z.File) > maxModEntries {
		return "", ErrModArchive
	}
	guard.budget = -1
	var expanded int64
	remaining := uint64(size)
	paths := make(map[string]bool, len(z.File))
	seen := make(map[string]bool, len(z.File))
	var root string
	found := false
	for _, f := range z.File {
		name := strings.TrimSuffix(f.Name, "/")
		key := strings.ToLower(norm.NFC.String(name))
		if f.Flags&1 != 0 || f.NonUTF8 || !utf8.ValidString(name) || !fs.ValidPath(name) || name == "." ||
			len(name) > 1024 || strings.Count(name, "/") > 32 || strings.ContainsAny(name, ":\\") || strings.IndexFunc(name, unicode.IsControl) >= 0 ||
			seen[key] || f.CompressedSize64 > remaining || !f.Mode().IsRegular() && f.Mode().Type() != fs.ModeDir || f.UncompressedSize64 > uint64(maxModExpanded-expanded) {
			return "", ErrModArchive
		}
		seen[key] = true
		remaining -= f.CompressedSize64
		// Count implicit parent directories as well as explicit ZIP entries.
		for p := name; !paths[p]; {
			paths[p] = true
			if len(paths) > maxModEntries {
				return "", ErrModArchive
			}
			slash := strings.LastIndexByte(p, '/')
			if slash < 0 {
				break
			}
			p = p[:slash]
		}
		expanded += int64(f.UncompressedSize64)
		if filepath.Base(name) == "modinfo.lua" && !f.Mode().IsDir() {
			if found || f.UncompressedSize64 == 0 || f.UncompressedSize64 > maxOverridesBytes || strings.Count(name, "/") > 1 {
				return "", ErrModArchive
			}
			found = true
			if folder, _, ok := strings.Cut(name, "/"); ok {
				root = folder
			}
		}
	}
	if !found {
		return "", ErrModArchive
	}
	if err := ensureDiskSpace(stage, expanded+int64(len(paths))*4096, modDiskReserve); err != nil {
		return "", err
	}
	for _, f := range z.File {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		name := strings.TrimSuffix(f.Name, "/")
		if root != "" && !strings.HasPrefix(name, root+"/") && !(name == root && f.Mode().IsDir()) {
			return "", ErrModArchive
		}
		dst := filepath.Join(stage, filepath.FromSlash(name))
		if f.Mode().IsDir() {
			if err := os.MkdirAll(dst, 0755); err != nil {
				return "", ErrModArchive
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
			return "", ErrModArchive
		}
		if err := extractModEntry(ctx, f, dst); err != nil {
			return "", err
		}
	}
	return filepath.Join(stage, root), nil
}

func extractModEntry(ctx context.Context, f *zip.File, dst string) error {
	src, err := f.Open()
	if err != nil {
		return ErrModArchive
	}
	defer src.Close()
	target, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return ErrModArchive
	}
	size := int64(f.UncompressedSize64)
	n, writeErr := io.Copy(target, io.LimitReader(&contextReader{ctx: ctx, reader: src}, size+1))
	if writeErr != nil || n != size {
		_ = target.Close()
		return ErrModArchive
	}
	return errors.Join(target.Sync(), target.Close())
}
