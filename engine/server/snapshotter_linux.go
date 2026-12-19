//go:build linux

package server

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/containerd/containerd/v2/core/mount"
	ctdsnapshot "github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/core/snapshots/storage"
	"github.com/containerd/containerd/v2/plugins/snapshots/overlay"
	"github.com/containerd/containerd/v2/plugins/snapshots/overlay/overlayutils"
	"github.com/containerd/continuity/fs"
	"github.com/dagger/dagger/engine/slog"
)

// newOverlaySnapshotter makes the overlayfs snapshotter of rootDir.
func newOverlaySnapshotter(rootDir string, mdStore *storage.MetaStore) (ctdsnapshot.Snapshotter, error) {
	opts := []overlay.Opt{
		overlay.WithMetaStore(mdStore),
		overlay.AsynchronousRemove,
	}
	if overlayVolatileSupported(rootDir) {
		opts = append(opts, overlay.WithMountOptions([]string{"volatile"}))
	}
	sn, err := overlay.NewSnapshotter(rootDir, opts...)
	if err != nil {
		return nil, err
	}
	return &overlayUsageSnapshotter{Snapshotter: sn, ms: mdStore, root: rootDir}, nil
}

// overlaySupported is overlayutils.Supported without its probe mount where the
// kernel takes the "volatile" option. Unmounting that probe, an overlay with
// an upper directory, syncs the whole filesystem under rootDir, so a starting
// engine waited for every pending write there, its own or not. The volatile
// probe mounts the same overlay, with "volatile", whose unmount doesn't sync.
func overlaySupported(rootDir string) error {
	// The volatile probe runs once per process, so it doesn't create rootDir
	// again after a cache reset moved the worker state aside.
	if err := os.MkdirAll(rootDir, 0700); err != nil {
		return err
	}
	if !overlayVolatileSupported(rootDir) {
		return overlayutils.Supported(rootDir)
	}
	supportsDType, err := fs.SupportsDType(rootDir)
	if err != nil {
		return err
	}
	if !supportsDType {
		return fmt.Errorf("%s does not support d_type. If the backing filesystem is xfs, please reformat with ftype=1 to enable d_type support", rootDir)
	}
	return nil
}

var overlayVolatileOnce sync.Once
var overlayVolatileOK bool

func overlayVolatileSupported(rootDir string) bool {
	overlayVolatileOnce.Do(func() {
		ok, err := checkOverlayVolatile(rootDir)
		if err != nil {
			slog.Debug("overlayfs volatile option unavailable, skipping", "err", err)
		}
		overlayVolatileOK = ok
	})
	return overlayVolatileOK
}

func checkOverlayVolatile(rootDir string) (bool, error) {
	if err := os.MkdirAll(rootDir, 0700); err != nil {
		return false, err
	}
	td, err := os.MkdirTemp(rootDir, "overlay-volatile-check-")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(td)

	for _, dir := range []string{"lower1", "lower2", "upper", "work", "merged"} {
		if err := os.Mkdir(filepath.Join(td, dir), 0755); err != nil {
			return false, err
		}
	}

	upper := filepath.Join(td, "upper")
	work := filepath.Join(td, "work")
	lowers := fmt.Sprintf("%s:%s", filepath.Join(td, "lower2"), filepath.Join(td, "lower1"))
	options := []string{
		fmt.Sprintf("lowerdir=%s", lowers),
		fmt.Sprintf("upperdir=%s", upper),
		fmt.Sprintf("workdir=%s", work),
		"volatile",
	}

	if userxattr, err := overlayutils.NeedsUserXAttr(rootDir); err == nil && userxattr {
		options = append(options, "userxattr")
	}

	m := mount.Mount{
		Type:    "overlay",
		Source:  "overlay",
		Options: options,
	}
	dest := filepath.Join(td, "merged")
	if err := m.Mount(dest); err != nil {
		return false, err
	}
	if err := mount.UnmountAll(dest, 0); err != nil {
		slog.Debug("failed to unmount overlayfs volatile check", "err", err)
	}
	return true, nil
}
