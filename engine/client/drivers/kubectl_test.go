package drivers

import (
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine"
)

var allProvisionAccess = func() []string {
	var all []string
	for _, a := range provisionAccess {
		all = append(all, a.verb+" "+a.resource)
	}
	return all
}()

func TestKubectlAvailable(t *testing.T) {
	t.Run("reachable and permitted", func(t *testing.T) {
		argsLog := fakeKubectl(t, allProvisionAccess, false)

		ok, err := kubectlImageDriver.Available(t.Context(), parse(t, "image+kubectl://engine?context=prod&namespace=dagger"))
		require.NoError(t, err)
		require.True(t, ok)

		args, err := os.ReadFile(argsLog)
		require.NoError(t, err)
		require.Contains(t, string(args), "--context=prod --namespace=dagger")
	})

	t.Run("kubeconfig selects the cluster", func(t *testing.T) {
		argsLog := fakeKubectl(t, nil, false)

		ok, err := kubectlImageDriver.Available(t.Context(), parse(t, "image+kubectl://engine?kubeconfig=/tmp/other.yaml&context=prod"))
		require.False(t, ok)
		var unavailable *UnavailableError
		require.ErrorAs(t, err, &unavailable)
		require.Contains(t, unavailable.Reason, `prod of kubeconfig "/tmp/other.yaml"`)

		args, err := os.ReadFile(argsLog)
		require.NoError(t, err)
		require.Contains(t, string(args), "--kubeconfig=/tmp/other.yaml --context=prod auth can-i")
	})

	t.Run("missing RBAC says what is missing", func(t *testing.T) {
		fakeKubectl(t, []string{"get pods", "list pods"}, false)

		ok, err := kubectlImageDriver.Available(t.Context(), parse(t, "image+kubectl://engine?namespace=locked"))
		require.False(t, ok)
		var unavailable *UnavailableError
		require.ErrorAs(t, err, &unavailable)
		require.Contains(t, unavailable.Reason, "not permitted to watch pods")
		require.Contains(t, unavailable.Reason, `namespace "locked"`)
	})

	t.Run("checks what cleanup and the ConfigMap and Secret need", func(t *testing.T) {
		allowed := slices.DeleteFunc(slices.Clone(allProvisionAccess), func(a string) bool {
			return a == "delete secrets"
		})
		fakeKubectl(t, allowed, false)

		ok, err := kubectlImageDriver.Available(t.Context(), parse(t, "image+kubectl://engine"))
		require.False(t, ok)
		var unavailable *UnavailableError
		require.ErrorAs(t, err, &unavailable)
		require.Contains(t, unavailable.Reason, "not permitted to delete secrets")
	})

	t.Run("unreachable cluster", func(t *testing.T) {
		fakeKubectl(t, nil, true)

		ok, err := kubectlImageDriver.Available(t.Context(), parse(t, "image+kubectl://engine?context=dead"))
		require.False(t, ok)
		var unavailable *UnavailableError
		require.ErrorAs(t, err, &unavailable)
		require.Contains(t, unavailable.Reason, "not reachable")
		require.Contains(t, unavailable.Reason, "dead")
		require.Contains(t, unavailable.Reason, "connection refused")
	})

	t.Run("kubectl not installed", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())

		ok, err := kubectlImageDriver.Available(t.Context(), parse(t, "image://engine"))
		require.NoError(t, err)
		require.False(t, ok)
	})
}

func TestKubectlImageTarget(t *testing.T) {
	orig := engine.Tag
	t.Cleanup(func() { engine.Tag = orig })
	engine.Tag = "v1.2.3"
	t.Setenv("DAGGER_LEAVE_OLD_ENGINE", "false")

	target, err := parseImageTarget(parse(t, "image+kubectl://registry.dagger.io/engine:v1.2.3"))
	require.NoError(t, err)
	require.Equal(t, &imageTarget{
		Ref:     "registry.dagger.io/engine:v1.2.3",
		Version: "v1.2.3",
		Cleanup: true,
	}, target)

	target, err = parseImageTarget(parse(t, "image+kubectl://my-mirror.io/dagger-engine:v1.0.0?pod=engine&env=A=1"))
	require.NoError(t, err)
	require.Equal(t, &imageTarget{
		Ref:     "my-mirror.io/dagger-engine:v1.0.0",
		Version: "v1.0.0",
		Name:    "engine",
		Cleanup: true,
		Env:     []string{"A=1"},
	}, target)

	// a given ref without a tag is left alone
	target, err = parseImageTarget(parse(t, "image+kubectl://my-mirror.io/dagger-engine"))
	require.NoError(t, err)
	require.Equal(t, "my-mirror.io/dagger-engine", target.Ref)
	require.Equal(t, "latest", target.Version)

	// no image at all gets the CLI's engine
	target, err = parseImageTarget(parse(t, "image+kubectl://?namespace=ci"))
	require.NoError(t, err)
	require.Equal(t, "registry.dagger.io/engine:v1.2.3", target.Ref)
	require.Equal(t, "v1.2.3", target.Version)
}

// fakeKubectl puts a kubectl on PATH that answers `auth can-i VERB RESOURCE`
// from allowed ("VERB RESOURCE" entries), fails as an unreachable cluster if
// unreachable is set, and records its arguments in the returned file.
func fakeKubectl(t *testing.T, allowed []string, unreachable bool) (argsLog string) {
	t.Helper()

	dir := t.TempDir()
	argsLog = filepath.Join(dir, "args.log")

	script := "#!/bin/sh\necho \"$@\" >> " + argsLog + "\n"
	if unreachable {
		script += "echo 'Unable to connect to the server: dial tcp 127.0.0.1:1: connect: connection refused' >&2\nexit 1\n"
	} else {
		script += `case "$*" in
`
		for _, a := range allowed {
			script += "  *\"auth can-i " + a + "\"*) echo yes; exit 0;;\n"
		}
		script += `  *"auth can-i"*) echo no; exit 1;;
  *"get pod"*) case "$*" in *missing*) echo 'Error from server (NotFound)' >&2; exit 1;; *) echo pod/x; exit 0;; esac;;
esac
exit 0
`
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kubectl"), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return argsLog
}

func parse(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	return u
}
