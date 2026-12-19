package backupstorage

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/google/uuid"
	"github.com/shirou/gopsutil/v3/disk"
)

// Only use an existing directory. Creating it silently when a backup disk
// has been unmounted could fill the system disk instead.
func openDirectory(dir string) (*os.Root, error) {
	dir = filepath.Clean(dir)
	before, err := os.Lstat(dir)
	if err != nil {
		return nil, safeError(err)
	}
	if !before.IsDir() {
		return nil, ErrInvalid
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, safeError(err)
	}
	after, err := root.Stat(".")
	if err != nil || !os.SameFile(before, after) {
		root.Close()
		return nil, ErrConflict
	}
	return root, nil
}

func putLocal(ctx context.Context, dir, name string, source *os.File, size int64) error {
	root, err := openDirectory(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	usage, err := disk.Usage(dir)
	if err != nil {
		return safeError(err)
	}
	if usage.Free < uint64(size)+(256<<20) {
		return ErrNoSpace
	}
	temp := "." + uuid.NewString() + ".partial"
	f, err := root.OpenFile(temp, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return safeError(err)
	}
	defer root.Remove(temp)
	err = copyObject(ctx, f, io.NewSectionReader(source, 0, size), size, maxArchive)
	if err == nil {
		err = safeError(f.Sync())
	}
	if closeErr := f.Close(); err == nil {
		err = safeError(closeErr)
	}
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// Link atomically publishes the complete file without replacing a
	// previous copy or following an existing symlink under the same name.
	return safeError(root.Link(temp, name))
}

func getLocal(ctx context.Context, dir, name string, dst io.Writer) error {
	root, err := openDirectory(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	before, err := root.Lstat(name)
	if err != nil {
		return safeError(err)
	}
	if !before.Mode().IsRegular() {
		return ErrInvalid
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return safeError(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !os.SameFile(before, info) {
		return ErrConflict
	}
	return copyObject(ctx, dst, f, info.Size(), maxArchive)
}
