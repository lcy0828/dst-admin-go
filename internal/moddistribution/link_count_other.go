//go:build !unix

package moddistribution

import "io/fs"

func multipleLinks(fs.FileInfo) bool { return false }
