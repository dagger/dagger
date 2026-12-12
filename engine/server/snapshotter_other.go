//go:build !linux

package server

import (
	"fmt"
	"runtime"

	ctdsnapshot "github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/core/snapshots/storage"
)

func newOverlaySnapshotter(string, *storage.MetaStore) (ctdsnapshot.Snapshotter, error) {
	return nil, fmt.Errorf("overlayfs snapshotter: not supported on %s", runtime.GOOS)
}

func overlaySupported(string) error {
	return fmt.Errorf("overlayfs: not supported on %s", runtime.GOOS)
}
