package fsdiff

import (
	"path/filepath"
	"strings"

	"github.com/containerd/containerd/v2/core/mount"
)

func IsOverlayMountType(mnt mount.Mount) bool {
	return mnt.Type == "overlay"
}

func VolatileIncompatDir(mnt mount.Mount) string {
	if !IsOverlayMountType(mnt) {
		return ""
	}
	var hasVolatile bool
	var workDir string
	for _, opt := range mnt.Options {
		if opt == "volatile" {
			hasVolatile = true
			continue
		}
		if strings.HasPrefix(opt, "workdir=") {
			workDir = strings.TrimPrefix(opt, "workdir=")
			continue
		}
	}
	if !hasVolatile || workDir == "" {
		return ""
	}
	return filepath.Join(workDir, "work", "incompat")
}

func VolatileIncompatDirs(mounts []mount.Mount) []string {
	if len(mounts) == 0 {
		return nil
	}
	seen := map[string]struct{}{}
	out := make([]string, 0, 1)
	for _, m := range mounts {
		if dir := VolatileIncompatDir(m); dir != "" {
			if _, ok := seen[dir]; ok {
				continue
			}
			seen[dir] = struct{}{}
			out = append(out, dir)
		}
	}
	return out
}

// LayerDelta is what separates two overlay snapshots of one lineage: the
// layers each has above the layers they share, bottom first. Every
// difference between the two trees is recorded in those layers: on top of
// the same shared layers, a path can only differ where one side's own
// layers hold an entry for it.
type LayerDelta struct {
	// Lower are the layers only the lower snapshot has.
	Lower []string
	// Upper are the layers only the upper snapshot has.
	Upper []string
	// Same reports that both snapshots have exactly the same layers: their
	// trees are identical.
	Same bool
}

// Empty reports whether there is nothing to go by: no layers to walk, nor
// the knowledge that there are none because both sides are the same.
func (d *LayerDelta) Empty() bool {
	return d == nil || !d.Same && len(d.Lower) == 0 && len(d.Upper) == 0
}
