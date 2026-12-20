//go:build unix

package moddistribution

import (
	"io/fs"
	"syscall"
)

func multipleLinks(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink > 1
}
