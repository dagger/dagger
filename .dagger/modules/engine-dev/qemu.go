package main

import (
	"context"

	"dagger/engine-dev/internal/dagger"
	"dagger/engine-dev/internal/dagger/clients/qemu"
)

// qemuBins returns the QEMU user-mode emulators of the image, one file
// qemu-<arch> each, and their guest architectures. The qemu module holds
// what to build: the builder gives only its platform.
func (build *Builder) qemuBins(ctx context.Context) (*dagger.Directory, []string, error) {
	emulators := qemu.New()
	archs, err := emulators.GuestArchs(ctx, qemu.QemuGuestArchsOpts{Platform: build.Platform()})
	if err != nil {
		return nil, nil, err
	}
	return emulators.Emulators(qemu.QemuEmulatorsOpts{Platform: build.Platform()}), archs, nil
}

// qemuReproducible fails if two separate builds of those emulators differ.
func (build *Builder) qemuReproducible(ctx context.Context) error {
	return qemu.New().Reproducible(ctx, qemu.QemuReproducibleOpts{Platform: build.Platform()})
}
