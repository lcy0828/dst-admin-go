package backupstorage

import (
	"context"
	"errors"
	"io"
	"os"
	"syscall"
	"time"
)

const (
	// Single-part PUT is deliberately bounded to the common provider limit.
	maxSinglePut    = int64(5 << 30)
	maxArchive      = int64(64 << 30)
	transferTimeout = 2 * time.Hour
)

func maxBytes(kind string) int64 {
	if kind == "local" || kind == "webdav" {
		return maxArchive
	}
	return maxSinglePut
}

// Put transfers one complete encrypted file from byte zero without changing
// the caller's file offset or taking ownership of the file.
func Put(ctx context.Context, cfg Config, name string, source *os.File) error {
	if source == nil || !ValidName(name) || Validate(cfg) != nil {
		return ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, transferTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := source.Stat()
	if err != nil {
		return safeError(err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return ErrInvalid
	}
	if info.Size() > maxBytes(cfg.Kind) {
		return ErrTooLarge
	}
	if cfg.Kind == "local" {
		return putLocal(ctx, cfg.Directory, name, source, info.Size())
	}
	return transfer(ctx, cfg, name, source, info.Size(), nil)
}

// Get streams one encrypted file. The caller must discard partial output on
// error and authenticate the downloaded object before restoring any data.
func Get(ctx context.Context, cfg Config, name string, dst io.Writer) error {
	if dst == nil || !ValidName(name) || Validate(cfg) != nil {
		return ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, transferTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	if cfg.Kind == "local" {
		return getLocal(ctx, cfg.Directory, name, dst)
	}
	return transfer(ctx, cfg, name, nil, 0, dst)
}

// copyObject checks cancellation between fixed-size chunks, rejects an empty
// or truncated download and never writes the byte past the configured bound.
func copyObject(ctx context.Context, dst io.Writer, src io.Reader, size, limit int64) error {
	if size > limit {
		return ErrTooLarge
	}
	if size == 0 {
		return ErrIncomplete
	}
	var total int64
	buf := make([]byte, 128<<10)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := src.Read(buf[:min(int64(len(buf)), limit-total+1)])
		if n > 0 {
			total += int64(n)
			if total > limit {
				return ErrTooLarge
			}
			if size >= 0 && total > size {
				return ErrIncomplete
			}
			written, writeErr := dst.Write(buf[:n])
			if writeErr != nil {
				return safeError(writeErr)
			}
			if written != n {
				return ErrIncomplete
			}
		}
		if err == io.EOF {
			if total == 0 || (size >= 0 && total != size) {
				return ErrIncomplete
			}
			return ctx.Err()
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return safeError(err)
		}
	}
}

func safeError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded), os.IsTimeout(err):
		return context.DeadlineExceeded
	case errors.Is(err, ErrNoSpace), errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return ErrNoSpace
	case errors.Is(err, os.ErrPermission), errors.Is(err, syscall.EROFS):
		return ErrPermission
	case errors.Is(err, os.ErrExist):
		return ErrConflict
	case errors.Is(err, os.ErrNotExist):
		return ErrNotFound
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.ErrShortWrite):
		return ErrIncomplete
	case errors.Is(err, ErrTooLarge), errors.Is(err, syscall.EFBIG):
		return ErrTooLarge
	default:
		return ErrUnavailable
	}
}
