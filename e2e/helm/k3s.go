package helm

import (
	"context"
	"fmt"
	"time"

	dagger "github.com/dagger/dagger/e2e/helm/dagger"
)

type k3sCluster struct {
	configCache *dagger.CacheVolume
	service     *dagger.Service
	config      *dagger.File
	// configReader mounts configCache at /cache/k3s.
	configReader *dagger.Container
}

// The k3s server log, in configCache.
const k3sLogName = "k3s.log"

// k3sImagesDir is where k3s finds image tarballs to import into its
// containerd when it starts, before its kubelet runs.
const k3sImagesDir = "/var/lib/rancher/k3s/agent/images"

// newK3S makes a k3s cluster whose containerd holds image, an OCI image
// tarball that names its image, before any pod is scheduled.
func newK3S(dag *dagger.Client, name string, image *dagger.File) k3sCluster {
	kubeconfigName := fmt.Sprintf("k3s-%d.yaml", time.Now().UnixNano())
	// Each cluster owns its mutable state, even when service names match.
	cacheKey := name + "_" + kubeconfigName
	kubeconfigPath := "/etc/rancher/k3s/" + kubeconfigName
	kubeconfigCachePath := "/cache/k3s/" + kubeconfigName
	waitForKubeconfig := fmt.Sprintf(`while [ ! -f "%s" ]; do echo "%s not ready, is server started?. waiting.. " && sleep 0.5; done`, kubeconfigCachePath, kubeconfigName)
	k3s := k3sCluster{
		configCache: dag.CacheVolume("k3s_config_" + cacheKey),
	}

	k3s.service = dag.Container().
		From("rancher/k3s:latest").
		// Keep this asset tied to the workspace, not CurrentModule, so the
		// client-only dagger.json does not become part of the file-loading contract.
		// This should be "e2e/helm/k3s-entrypoint.sh"; until
		// https://github.com/dagger/dagger/pull/13053 lands here, the path must be
		// current-workspace relative.
		WithFile("/usr/bin/entrypoint.sh", dag.CurrentWorkspace().File("k3s-entrypoint.sh"), dagger.ContainerWithFileOpts{
			Permissions: 0o755,
		}).
		WithEntrypoint([]string{"entrypoint.sh"}).
		WithMountedCache("/etc/rancher/k3s", k3s.configCache).
		WithMountedTemp("/etc/lib/cni").
		WithMountedTemp("/var/lib/kubelet").
		WithMountedCache("/var/lib/rancher", dag.CacheVolume("k3s_cache_"+cacheKey)).
		WithEnvVariable("CACHEBUST", time.Now().String()).
		WithExec([]string{"rm", "-rf", "/var/lib/rancher/k3s/", "/etc/rancher/k3s/k3s.yaml", kubeconfigPath}).
		WithMountedTemp("/var/log").
		WithMountedFile(k3sImagesDir+"/image.tar", image).
		WithExposedPort(6443).
		AsService(dagger.ContainerAsServiceOpts{
			Args: []string{
				"sh", "-c",
				"k3s server --debug --log /etc/rancher/k3s/" + k3sLogName + " --alsologtostderr --bind-address $(ip route | grep src | awk '{print $NF}') --write-kubeconfig " + kubeconfigPath + " --disable traefik --disable metrics-server --egress-selector-mode=disabled",
			},
			InsecureRootCapabilities: true,
			UseEntrypoint:            true,
		})

	k3s.configReader = dag.Container().
		From("alpine").
		WithMountedCache("/cache/k3s", k3s.configCache)

	k3s.config = k3s.configReader.
		WithEnvVariable("CACHE", time.Now().String()).
		WithExec([]string{"sh", "-c", waitForKubeconfig}).
		WithExec([]string{"cp", kubeconfigCachePath, "k3s.yaml"}).
		File("k3s.yaml")

	return k3s
}

// serverLogTail returns the last warnings and errors in the k3s server log.
func (k k3sCluster) serverLogTail(ctx context.Context) (string, error) {
	return k.configReader.
		WithEnvVariable("CACHE", time.Now().String()).
		WithExec([]string{"sh", "-c", `grep -E 'level=(warning|error|fatal)|^[EWF][0-9]{4} ' /cache/k3s/` + k3sLogName + ` 2>&1 | tail -n 40`}).
		Stdout(ctx)
}
