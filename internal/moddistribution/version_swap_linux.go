package moddistribution

import "golang.org/x/sys/unix"

func switchModDirectory(stage, live string, exists bool) error {
	flags := uint(unix.RENAME_NOREPLACE)
	if exists {
		flags = unix.RENAME_EXCHANGE
	}
	return unix.Renameat2(unix.AT_FDCWD, stage, unix.AT_FDCWD, live, flags)
}
