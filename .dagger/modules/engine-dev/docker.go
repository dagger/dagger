package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"slices"
	"strings"

	"dagger/engine-dev/internal/dagger"

	"dagger.io/dagger/core"
)

// Load the engine container into a Docker engine
// +cache="session"
func (dev *EngineDev) LoadToDocker(
	ctx context.Context,

	// The socket of the Docker engine to load into
	docker *dagger.Socket,

	// The name to tag the loaded image with
	// +optional
	// +default="localhost/dagger-engine.dev:latest"
	name string,

	// The platform to build for. Default: the platform of the engine that
	// runs this build
	// +optional
	platform dagger.Platform,

	// Enable experimental GPU support
	// +optional
	gpuSupport bool,
) (*LoadedEngine, error) {
	ctr, err := dev.Container(ctx, platform, gpuSupport, "")
	if err != nil {
		return nil, err
	}
	tar := ctr.AsTarball(dagger.ContainerAsTarballOpts{
		// use gzip to avoid incompatibility w/ older docker versions
		ForcedCompression: dagger.ImageLayerCompressionGzip,
	})

	loader := core.NewContainer().
		From("docker:cli").
		WithUnixSocket("/var/run/docker.sock", docker).
		WithMountedFile("/image.tar.gz", tar).
		WithEnvVariable("CACHEBUSTER", rand.Text())

	stdout, err := loader.
		WithExec([]string{"docker", "load", "-i", "/image.tar.gz"}).
		Stdout(ctx)
	if err != nil {
		return nil, fmt.Errorf("docker load failed: %w", err)
	}

	_, imageID, ok := strings.Cut(stdout, "Loaded image ID: sha256:")
	if !ok {
		_, imageID, ok = strings.Cut(stdout, "Loaded image: sha256:") // podman
		if !ok {
			return nil, fmt.Errorf("unexpected output from docker load")
		}
	}
	imageID = strings.TrimSpace(imageID)

	_, err = loader.
		WithExec([]string{"docker", "tag", imageID, name}).
		Sync(ctx)
	if err != nil {
		return nil, fmt.Errorf("docker tag failed: %w", err)
	}

	return &LoadedEngine{
		Loader:     loader,
		Image:      name,
		GPUSupport: gpuSupport,
	}, nil
}

// An engine image loaded into a Docker engine
type LoadedEngine struct {
	Loader *dagger.Container // +private
	// The name the image is tagged with
	Image string

	GPUSupport bool // +private
}

// Start the loaded engine container
// +cache="session"
func (e LoadedEngine) Start(
	ctx context.Context,

	// The name of the container, and of the Docker volume for its state. A
	// container that has the name is stopped and removed first
	// +optional
	// +default="dagger-engine.dev"
	name string,
	// A Dagger Cloud token for the engine
	// +optional
	cloudToken *dagger.Secret,
	// The URL of the Dagger Cloud API, for the engine
	// +optional
	cloudURL string,

	// Publish the engine's debug endpoints on port 6060 of the host
	// +optional
	debug bool,

	// Entries to add to the engine container's hosts file, each as
	// host:address
	// +optional
	extraHosts []string,
) error {
	loader := e.Loader

	names, err := loader.WithExec([]string{"docker", "ps", "-a", "--format", "{{.Names}}"}).Stdout(ctx)
	if err != nil {
		return err
	}
	if slices.Contains(strings.Fields(names), name) {
		// Let the engine flush its persistent cache and mark a clean shutdown.
		// Docker's default stop timeout can kill it before that finishes.
		_, err = loader.WithExec([]string{"docker", "stop", "--time=-1", name}).Sync(ctx)
		if err != nil {
			return err
		}
		_, err = loader.WithExec([]string{"docker", "rm", "-v", name}).Sync(ctx)
		if err != nil {
			return err
		}
	}

	args := []string{
		"docker",
		"run",
		"-d",
	}
	if e.GPUSupport {
		args = append(args, "--gpus", "all")
		loader = loader.WithEnvVariable("_EXPERIMENTAL_DAGGER_GPU_SUPPORT", "true")
	}

	// NOTE: this is only for connecting to dagger cloud's cache service
	if cloudToken != nil {
		args = append(args, "-e", "DAGGER_CLOUD_TOKEN")
		loader = loader.WithSecretVariable("DAGGER_CLOUD_TOKEN", cloudToken)
	}
	if cloudURL != "" {
		args = append(args, "-e", "DAGGER_CLOUD_URL")
		loader = loader.WithEnvVariable("DAGGER_CLOUD_URL", cloudURL)
	}
	if debug {
		args = append(args, "-p", "6060:6060")
	}

	if len(extraHosts) > 0 {
		args = append(args, "--add-host", strings.Join(extraHosts, ","))
	}

	args = append(args, []string{
		"-v", name + ":" + settings.EngineDefaultStateDir,
		"--name", name,
		"--privileged",
	}...)
	args = append(args, e.Image)
	args = append(args, "--extra-debug", "--debugaddr=0.0.0.0:6060")

	_, err = loader.WithExec(args).Sync(ctx)
	return err
}
