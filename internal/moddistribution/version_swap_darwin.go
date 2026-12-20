package moddistribution

import "golang.org/x/sys/unix"

func switchModDirectory(stage, live string, exists bool) error {
	flags := uint32(unix.RENAME_EXCL)
	if exists {
		flags = unix.RENAME_SWAP
	}
	return unix.RenameatxNp(unix.AT_FDCWD, stage, unix.AT_FDCWD, live, flags)
}
