package mac_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"dagger.io/dagger/engineconn"
	"github.com/dagger/dagger/engine/session/mac"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/emptypb"
)

// Use one free Sequoia VM slot. The outer engine only runs and tunnels two
// successive test engine processes, which share a test-specific state volume.
func TestLiveRootSnapshotCache(t *testing.T) {
	if os.Getenv("DAGGER_TEST_LIVE_ROOT_SNAPSHOT") != "1" {
		t.Skip("requires an engine image, a cached managed Sequoia image and one free VM slot")
	}
	require.NotEmpty(t, os.Getenv("_EXPERIMENTAL_DAGGER_CLI_BIN"), "set the path to the development CLI")
	outerEndpoint := os.Getenv("_EXPERIMENTAL_DAGGER_RUNNER_HOST")
	require.NotEmpty(t, outerEndpoint, "set the address of the outer development engine")
	engineTar := os.Getenv("_DAGGER_TESTS_ENGINE_TAR")
	require.NotEmpty(t, engineTar, "set the path to the test engine image tarball")

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	defer cancel()
	outer := connectSnapshotTestEngine(ctx, t, outerEndpoint, "")
	defer func() { require.NoError(t, outer.Close()) }()
	outerQuery := core.NewQuery(outer)
	testID := "root-snapshot-" + strings.ToLower(rand.Text())
	deviceName := "dgsnap" + testID[len(testID)-6:]
	engine := outerQuery.Container().Import(outerQuery.Host().File(engineTar)).
		WithMountedCache("/var/lib/dagger", outerQuery.CacheVolume(testID), core.ContainerWithMountedCacheOpts{Sharing: core.CacheSharingModeLocked}).
		WithExposedPort(1234, core.ContainerWithExposedPortOpts{Name: "engine"}).
		WithDefaultArgs([]string{"--addr", "tcp://0.0.0.0:1234", "--network-name", deviceName, "--network-cidr", "10.89.254.0/24", "--oci-cni-pool-size", "1"})
	endpoint, stopEngine := startSnapshotTestEngine(ctx, t, outerQuery, engine)
	defer func() { stopEngine() }()

	config := filepath.Join(t.TempDir(), "dagger.toml")
	writeConfig := func(allowRoot bool) {
		require.NoError(t, os.WriteFile(config, fmt.Appendf(nil, `
[mac]
idleGracePeriod = "1m"

[[machines]]
os = "macos"
provider = "cua"
arch = "arm64"
flavor = %q
macOSVersion = "15.3.1"
allowRoot = %t
`, testID, allowRoot), 0600))
	}
	writeConfig(true)
	machineFile := "/private/var/tmp/" + testID
	const workspaceFile = "snapshot-token"
	const rootAction = `
		test "$(/usr/bin/id -u)" = 0
		token="$(/usr/sbin/scutil --get HostName) $(/usr/bin/uuidgen)"
		printf '%s' "$token" > "$1"
		printf '%s' "$token" > "$2"
		/bin/chmod 0666 "$1" "$2"
		printf '%s' "$token"
	`
	moduleDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(moduleDir, "dagger-module.toml"), []byte(`
name = "snapshot-test"
engineVersion = "v1.0.0-beta.32"

[runtime]
source = "dang"
`), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(moduleDir, "main.dang"), fmt.Appendf(nil, `
type SnapshotTest {
  pub token(machineFile: String!): String! {
    Dagger.mac(macOSVersion: "15.3.1")
      .withSystemExec(["/bin/sh", "-ceu", %q, "snapshot-test", machineFile, %q], disableDaggerInDagger: true)
      .stdout
  }
}
`, rootAction, workspaceFile), 0600))
	callModule := func() (string, string, error) {
		cmd := exec.CommandContext(ctx, os.Getenv("_EXPERIMENTAL_DAGGER_CLI_BIN"), "--engine="+endpoint, "--progress=plain",
			"call", "-m", ".", "token", "--machine-file="+machineFile)
		cmd.Dir = moduleDir
		cmd.Env = slices.DeleteFunc(cmd.Environ(), func(entry string) bool {
			name, _, _ := strings.Cut(entry, "=")
			return slices.Contains([]string{"DAGGER_MAC_HOST", "DAGGER_SESSION_PORT", "DAGGER_SESSION_TOKEN", "DAGGER_CONFIG"}, name)
		})
		cmd.Env = append(cmd.Env, "DAGGER_CONFIG="+config)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		stdout, err := cmd.Output()
		return strings.TrimSpace(string(stdout)), stderr.String(), err
	}
	readModule := func(expectCacheHit bool) string {
		t.Helper()
		stdout, trace, err := callModule()
		require.NoError(t, err, "%s", trace)
		if expectCacheHit {
			require.Contains(t, trace, "SnapshotTest.token CACHED", "%s", trace)
		}
		return stdout
	}
	parent := func(client *dagger.Client) *core.MacContainer {
		return core.NewQuery(client).Mac(core.MacOpts{MacOSVersion: "15.3.1"}).
			WithSystemExec([]string{"/bin/sh", "-ceu", rootAction, "snapshot-test", machineFile, workspaceFile}, core.MacContainerWithSystemExecOpts{DisableDaggerInDagger: true})
	}
	readParent := func(client *dagger.Client) string {
		t.Helper()
		result := parent(client)
		stdout, err := result.Stdout(ctx)
		require.NoError(t, err)
		require.NotEmpty(t, stdout)
		contents, err := result.File(workspaceFile).Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, stdout, contents)
		return stdout
	}

	client := connectSnapshotTestEngine(ctx, t, endpoint, config)
	defer client.Close()
	token := readParent(client)
	require.NoError(t, client.Close())
	checkpoint := findRootSnapshotTestCheckpoint(t, token)
	defer checkpoint.remove(t)

	client = connectSnapshotTestEngine(ctx, t, endpoint, config)
	defer client.Close()
	require.Equal(t, token, readParent(client), "reuse across client sessions")
	require.NoError(t, client.Close())
	require.Equal(t, token, readModule(false), "reuse in an enclosing module function")
	require.Equal(t, token, readModule(true), "reuse the enclosing module function across client sessions")
	t.Log("Reused the root action in a second client session and in a module function")

	stopEngine()
	endpoint, stopEngine = startSnapshotTestEngine(ctx, t, outerQuery, engine.WithEnvVariable("DAGGER_TEST_RESTART", testID))
	require.Equal(t, token, readModule(true), "reuse the enclosing module function after restart")
	client = connectSnapshotTestEngine(ctx, t, endpoint, config)
	defer client.Close()
	require.Equal(t, token, readParent(client), "reuse after an engine restart")

	fork := func(mutation string) string {
		t.Helper()
		result := parent(client).WithExec([]string{"/bin/sh", "-ceu", `
			test "$(/usr/bin/id -u)" != 0
			! /usr/bin/sudo -n -- /usr/bin/true
			test "$(/bin/cat "$1")" = "$3"
			test "$(/bin/cat "$2")" = "$3"
			if (printf '%s' "$4" > "$1") 2>/dev/null; then
				echo "withExec wrote outside the workspace" >&2
				exit 1
			fi
			printf '%s' "$4" > "$2"
			/usr/sbin/sysctl -n kern.bootsessionuuid
		`, "snapshot-test", machineFile, workspaceFile, token, mutation}, core.MacContainerWithExecOpts{
			NoCache: true, DisableDaggerInDagger: true,
		})
		boot, err := result.Stdout(ctx)
		require.NoError(t, err)
		require.NotEmpty(t, strings.TrimSpace(boot))
		return boot
	}
	require.Equal(t, fork("first fork"), fork("second fork"), "eligible commands from the same snapshot share a VM")
	require.NoError(t, client.Close())
	t.Log("Reused the system action after restart and isolated two workspaces in one VM")

	writeConfig(false)
	const rootDenied = `allowRoot|does not permit root execution`
	moduleOutput, trace, err := callModule()
	require.Error(t, err, "%s", trace)
	require.Regexp(t, rootDenied, trace)
	require.Empty(t, moduleOutput)
	client = connectSnapshotTestEngine(ctx, t, endpoint, config)
	defer client.Close()
	stdout, err := parent(client).Stdout(ctx)
	require.Error(t, err)
	require.Regexp(t, rootDenied, err.Error())
	require.Empty(t, stdout)
	contents, err := parent(client).File(workspaceFile).Contents(ctx)
	require.Error(t, err)
	require.Regexp(t, rootDenied, err.Error())
	require.Empty(t, contents)
	require.NoError(t, client.Close())
	t.Log("Denied both cached outputs after root permission was revoked")

	writeConfig(true)
	// Move the test checkpoint disk out of the way while its catalog entry
	// still exists. Restore the disk when the test returns.
	disk := filepath.Join(checkpoint.stateDir, "lume", checkpoint.id, "disk.img")
	missing := disk + ".live-test"
	require.NoError(t, os.Rename(disk, missing))
	defer func() { require.NoError(t, os.Rename(missing, disk)) }()
	newToken := readModule(false)
	require.NotEqual(t, token, newToken, "a missing snapshot must trigger a new execution")
	newCheckpoint := findRootSnapshotTestCheckpoint(t, newToken)
	defer newCheckpoint.remove(t)
	client = connectSnapshotTestEngine(ctx, t, endpoint, config)
	defer client.Close()
	require.Equal(t, newToken, readParent(client), "reuse the new execution")
	require.NoError(t, client.Close())
}

type rootSnapshotTestCheckpoint struct {
	stateDir string
	id       string
}

func findRootSnapshotTestCheckpoint(t *testing.T, token string) rootSnapshotTestCheckpoint {
	t.Helper()
	source, _, found := strings.Cut(token, " ")
	require.True(t, found)
	require.Regexp(t, `^dagger-[a-z2-7]{26}$`, source)
	cache, err := os.UserCacheDir()
	require.NoError(t, err)
	stateDir, err := filepath.EvalSymlinks(filepath.Join(cache, "dagger", "mac-cua-v1"))
	require.NoError(t, err)
	checkpointDir := filepath.Join(stateDir, "home", "sandboxes", ".checkpoints")
	entries, err := os.ReadDir(checkpointDir)
	require.NoError(t, err)
	validName := regexp.MustCompile(`^dagger-state-[a-z2-7]{26}\.json$`)
	var matching []string
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !validName.MatchString(entry.Name()) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(checkpointDir, entry.Name()))
		if os.IsNotExist(err) {
			continue
		}
		require.NoError(t, err)
		var checkpoint struct{ Name, Source string }
		id := strings.TrimSuffix(entry.Name(), ".json")
		if err := json.Unmarshal(raw, &checkpoint); err == nil && checkpoint.Name == id && strings.TrimPrefix(checkpoint.Source, "local:") == source {
			matching = append(matching, id)
		}
	}
	require.Len(t, matching, 1, "find the checkpoint that came from this test's guest")
	return rootSnapshotTestCheckpoint{stateDir: stateDir, id: matching[0]}
}

func (c rootSnapshotTestCheckpoint) remove(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
	defer cancel()
	// Connect to Dagger's managed Cua daemon over its per-store Unix socket.
	key := sha256.Sum256([]byte(c.stateDir))
	socket := filepath.Join("/tmp", fmt.Sprintf("dagger-cua-%d-%x", os.Geteuid(), key[:12]), "cua.sock")
	conn, err := grpc.NewClient("passthrough:///cua", grpc.WithNoProxy(), grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		}))
	require.NoError(t, err)
	defer conn.Close()
	const rpc = "/cua.daemon.v1.SandboxService/"
	require.NoError(t, conn.Invoke(ctx, rpc+"PinCheckpoint", &mac.CuaRPCPinCheckpointRequest{Name: c.id}, &mac.CuaRPCCheckpointResponse{}))
	require.NoError(t, conn.Invoke(ctx, rpc+"DeleteCheckpoint", &mac.CuaRPCSandboxRequest{Name: c.id}, &emptypb.Empty{}))
	catalog := filepath.Join(c.stateDir, "mac-action-states-v2")
	require.NoError(t, os.Remove(filepath.Join(catalog, c.id+".json")))
	require.NoError(t, os.RemoveAll(filepath.Join(catalog, c.id)))
	if err := os.Remove(filepath.Join(catalog, c.id+".json.lock")); !os.IsNotExist(err) {
		require.NoError(t, err)
	}
}

func connectSnapshotTestEngine(ctx context.Context, t *testing.T, endpoint, config string) *dagger.Client {
	t.Helper()
	env := []string{"DAGGER_ENGINE=" + endpoint}
	if config != "" {
		env = append(env, "DAGGER_CONFIG="+config)
	}
	conn, found, err := engineconn.FromLocalCLI(ctx, &engineconn.Config{
		RunnerHost: endpoint, LogOutput: os.Stderr, ExtraEnv: env,
		UnsetEnv: []string{"DAGGER_MAC_HOST", "DAGGER_SESSION_PORT", "DAGGER_SESSION_TOKEN"},
	})
	require.NoError(t, err)
	require.True(t, found)
	client, err := dagger.Connect(ctx, dagger.WithConn(conn))
	require.NoError(t, err)
	return client
}

func startSnapshotTestEngine(ctx context.Context, t *testing.T, outer *core.Query, engine *core.Container) (string, func()) {
	t.Helper()
	service, err := engine.AsService(core.ContainerAsServiceOpts{UseEntrypoint: true, InsecureRootCapabilities: true}).Start(ctx)
	require.NoError(t, err)
	tunnel, err := outer.Host().Tunnel(service.WithTCPPort("engine", 0)).Start(ctx)
	require.NoError(t, err)
	address, err := tunnel.Address(ctx, "engine")
	require.NoError(t, err)
	return "tcp://" + address, func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		tunnelErr := tunnel.Stop(stopCtx)
		_, engineErr := service.Stop(stopCtx)
		require.NoError(t, tunnelErr)
		require.NoError(t, engineErr)
	}
}
