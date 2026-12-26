// Utility for running dockerd in Dagger
//
// A utility module for configuring a dockerd service in your Dagger pipeline

package main

import (
	"dagger.io/dagger/core"
	"fmt"
	"main/internal/dagger"
)

// Module for running docker in dagger
type Dockerd struct{}

// Attach a dockerd service to a container
func (t *Dockerd) Attach(
	container *dagger.Container,
	// +optional
	// +default="24.0"
	dockerVersion string,
) *dagger.Container {
	return container.
		WithServiceBinding("docker", t.Service(dockerVersion)).
		WithEnvVariable("DOCKER_HOST", "tcp://docker:2375")
}

// Get a Service container running dockerd
func (t *Dockerd) Service(
	// +optional
	// +default="24.0"
	dockerVersion string,
) *dagger.Service {
	port := 2375
	return core.NewContainer().
		From(fmt.Sprintf("docker:%s-dind", dockerVersion)).
		WithMountedCache(
			"/var/lib/docker",
			core.NewCacheVolume(dockerVersion+"-docker-lib"),
			dagger.ContainerWithMountedCacheOpts{
				Sharing: dagger.CacheSharingModeLocked,
			}).
		WithExposedPort(port).
		WithExec([]string{
			"dockerd",
			"--host=tcp://0.0.0.0:2375",
			"--host=unix:///var/run/docker.sock",
			"--tls=false",
		}, dagger.ContainerWithExecOpts{
			InsecureRootCapabilities: true,
		}).
		AsService()
}
