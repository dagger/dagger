//go:build !unix

package clientidentity

import "io/fs"

// On non-Unix platforms the state directory inherits the user's access controls.
func ownedByUser(fs.FileInfo) bool { return true }
