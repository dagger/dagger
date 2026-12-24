// Package observer is what the engine knows of recording the paths that a
// container's processes read of a mount. engine/ebpf/readtracer implements it.
package observer

import (
	"context"
	"errors"
)

// Observer records what is read of mounted filesystems.
type Observer interface {
	// Observe starts recording what is read of the filesystem mounted at root,
	// which nothing may have read since it was mounted: a path read before
	// would be missing from the record.
	Observe(root string) (Observation, error)
}

// Observation is the recording of one filesystem.
type Observation interface {
	// Stop ends the recording and returns what was read, while the filesystem
	// is still mounted at root. It fails with ErrIncomplete when it can't tell
	// that it saw every read. It is called once.
	Stop(ctx context.Context) (Reads, error)
}

// Reads are the paths read of a filesystem, relative to its root, which is
// ".". They are as the reads named them, once resolved: a path read through a
// symlink is both the link's and the target's.
type Reads struct {
	// Looked are the paths looked up, whether or not they were there.
	Looked []string
	// Listed are the directories whose names were read.
	Listed []string
}

// ErrIncomplete means an observation may have missed reads.
var ErrIncomplete = errors.New("observation may have missed reads")
