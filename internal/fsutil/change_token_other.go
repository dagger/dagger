//go:build !linux && !darwin

package fsutil

import (
	"os"

	"github.com/dagger/dagger/internal/fsutil/types"
)

// Retain the metadata-only comparison on hosts without a change token.
func setSourceChangeToken(*types.Stat, os.FileInfo, int64) {}
