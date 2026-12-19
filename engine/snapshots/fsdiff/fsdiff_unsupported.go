//go:build !linux

package fsdiff

import (
	"context"
	"errors"

	"github.com/containerd/containerd/v2/core/mount"
	continuityfs "github.com/containerd/continuity/fs"
)

func GetLayerDelta([]mount.Mount, []mount.Mount) (LayerDelta, error) {
	return LayerDelta{}, errors.New("fsdiff is only implemented on linux")
}

func WalkLayerDeltaChanges(context.Context, continuityfs.ChangeFunc, LayerDelta, string, string, Comparison) error {
	return errors.New("fsdiff is only implemented on linux")
}

func WalkChanges(context.Context, string, string, Comparison, continuityfs.ChangeFunc) error {
	return errors.New("fsdiff is only implemented on linux")
}

func IsOpaqueDir(string) (bool, error) {
	return false, errors.New("fsdiff is only implemented on linux")
}

func IsRedirectDir(string) (bool, error) {
	return false, errors.New("fsdiff is only implemented on linux")
}
