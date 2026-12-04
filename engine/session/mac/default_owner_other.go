//go:build !unix

package mac

import "io/fs"

func defaultMacOwner(fs.FileInfo) (int, bool) { return 0, false }
