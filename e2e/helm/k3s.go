package helm

import (
	"context"
	"fmt"
	"time"

	"dagger.io/dagger/core"
)

type k3sCluster struct {
	configCache *core.CacheVolume
	service     *core.Service
	config      *core.File
	// configReader mounts configCache at /cache/k3s.
	configReader *core.Container
}

// The k3s server log, in configCache.
const k3sLogName = "k3s.log"

func newK3S(dag *core.Query, name string) k3sCluster {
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
		// This should be "e2e/helm/k3s-entrypoint.sh"; until
		// https://github.com/dagger/dagger/pull/13053 lands here, the path must be
		// current-workspace relative.
		WithFile("/usr/bin/entrypoint.sh", dag.CurrentWorkspace().File("k3s-entrypoint.sh"), core.ContainerWithFileOpts{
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
		WithExposedPort(6443).
		AsService(core.ContainerAsServiceOpts{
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
