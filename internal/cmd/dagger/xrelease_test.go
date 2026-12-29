package daggercmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"dagger.io/dagger/engineconn"
	"github.com/dagger/dagger/engine"
	iversion "github.com/dagger/dagger/internal/version"
)

func TestXReleaseReleaseRef(t *testing.T) {
	for _, tc := range []struct {
		name        string
		ref         string
		downloadRef string
		engineRef   string
		ok          bool
	}{
		{
			name:        "release with v",
			ref:         "v0.20.8",
			downloadRef: "0.20.8",
			engineRef:   "v0.20.8",
			ok:          true,
		},
		{
			name:        "release without v",
			ref:         "0.20.8",
			downloadRef: "0.20.8",
			engineRef:   "v0.20.8",
			ok:          true,
		},
		{
			name:        "prerelease",
			ref:         "v0.21.0-beta.1",
			downloadRef: "0.21.0-beta.1",
			engineRef:   "v0.21.0-beta.1",
			ok:          true,
		},
		{
			name: "main",
			ref:  "main",
		},
		{
			name: "sha",
			ref:  "74bff7d10fd78dd6935c60c4514558598f216451",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			downloadRef, engineRef, ok := xReleaseReleaseRef(tc.ref)
			require.Equal(t, tc.ok, ok)
			require.Equal(t, tc.downloadRef, downloadRef)
			require.Equal(t, tc.engineRef, engineRef)
		})
	}
}

func TestXReleaseProcessEnvPreservesEngineSelection(t *testing.T) {
	env, engineEnvs := xReleaseProcessEnv([]string{
		daggerXReleaseEnv + "=v0.20.8",
		engineEnv + "=container://dagger-engine.dev",
		RunnerHostEnv + "=docker-container://dagger-engine.dev",
		RunnerImageLoaderEnv + "=docker",
		"KEEP=1",
	})

	require.Equal(t, []string{engineEnv, RunnerHostEnv}, engineEnvs)
	require.Equal(t, []string{
		engineEnv + "=container://dagger-engine.dev",
		RunnerHostEnv + "=docker-container://dagger-engine.dev",
		"KEEP=1",
		"DAGGER_LEAVE_OLD_ENGINE=1",
	}, env)
}

func TestXReleaseProcessEnvWithoutEngineSelection(t *testing.T) {
	env, engineEnvs := xReleaseProcessEnv([]string{"KEEP=1"})

	require.Empty(t, engineEnvs)
	require.Equal(t, []string{
		"KEEP=1",
		"DAGGER_LEAVE_OLD_ENGINE=1",
	}, env)
}

func TestXReleaseProcessEnvKeepsExplicitLeaveOldEngine(t *testing.T) {
	env, _ := xReleaseProcessEnv([]string{"DAGGER_LEAVE_OLD_ENGINE=false", "KEEP=1"})

	require.Equal(t, []string{
		"DAGGER_LEAVE_OLD_ENGINE=false",
		"KEEP=1",
	}, env)
}

func TestShouldCleanupOldEnginesUsesUserConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("DAGGER_CONFIG", path)
	t.Setenv("DAGGER_LEAVE_OLD_ENGINE", "")
	require.NoError(t, os.Unsetenv("DAGGER_LEAVE_OLD_ENGINE"))

	require.True(t, shouldCleanupOldEngines(), "no file")

	require.NoError(t, os.WriteFile(path, []byte("[engine]\nleave_old_engines = true\n"), 0o600))
	require.False(t, shouldCleanupOldEngines(), "config keeps engines")

	t.Setenv("DAGGER_LEAVE_OLD_ENGINE", "false")
	require.True(t, shouldCleanupOldEngines(), "env wins over config")
}

func TestIsRunningRelease(t *testing.T) {
	const sha = "74bff7d10fd78dd6935c60c4514558598f216451"
	for _, tc := range []struct {
		name    string
		release string
		version string
		tag     string
		dirty   bool
		want    bool
	}{
		{name: "release build", release: "v1.0.0", version: "v1.0.0", tag: "v1.0.0", want: true},
		{name: "prerelease build", release: "v1.0.0-beta.33", version: "v1.0.0-beta.33", tag: "v1.0.0-beta.33", want: true},
		{name: "another release", release: "v0.21.10", version: "v1.0.0", tag: "v1.0.0"},
		{name: "older prerelease", release: "v1.0.0-beta.33", version: "v1.0.0", tag: "v1.0.0"},
		{name: "commit build of the release's version", release: "v1.0.0", version: "v1.0.0", tag: sha},
		{name: "engine tag overridden", release: "v1.0.0", version: "v1.0.0", tag: "dev"},
		{name: "version overridden", release: "v1.0.0", version: "v1.0.1", tag: "v1.0.0"},
		{name: "build with uncommitted changes", release: "v1.0.0", version: "v1.0.0", tag: "v1.0.0", dirty: true},
		{name: "shorthand is not the release", release: "v1.0", version: "v1.0.0", tag: "v1.0.0"},
		{name: "build without a version", release: "v1.0.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, isRunningRelease(tc.release, tc.version, tc.tag, tc.dirty))
		})
	}
}

// The environment of the child process of TestExecXRelease, besides the
// variables that select its version and release.
const (
	// xReleaseChildEnv is the URL of the server that stands for the place the
	// release downloads come from. A process that has it is the child.
	xReleaseChildEnv = "DAGGER_TEST_XRELEASE_CHILD"
	// xReleaseChildDirtyEnv makes the child a build with uncommitted changes.
	xReleaseChildDirtyEnv = "DAGGER_TEST_XRELEASE_CHILD_DIRTY"
)

// xReleaseChildResult is what the child of TestExecXRelease reports.
type xReleaseChildResult struct {
	Err               string
	XReleaseEnvSet    bool
	ImageStoreEnvSet  bool
	RunnerImageLoader string
	LeaveOldEngineSet bool
}

// runExecXReleaseChild calls execXRelease as Main does and reports what it
// did. When execXRelease downloads and runs a release it replaces the process,
// so a test that calls it in the test process itself would end that process.
func runExecXReleaseChild() {
	engineconn.OverrideChecksumsURL = os.Getenv(xReleaseChildEnv) + "/checksums.txt"
	iversion.Dirty = os.Getenv(xReleaseChildDirtyEnv) != ""
	// Main reads the variable into xRelease before it calls execXRelease.
	xRelease = os.Getenv(daggerXReleaseEnv)
	ctx := context.Background()
	err := execXRelease(ctx)
	if err == nil {
		// Main calls it again after it discovers the SDK commands.
		err = execXRelease(ctx)
	}
	var result xReleaseChildResult
	if err != nil {
		result.Err = err.Error()
	}
	_, result.XReleaseEnvSet = os.LookupEnv(daggerXReleaseEnv)
	_, result.ImageStoreEnvSet = os.LookupEnv(RunnerImageLoaderEnv)
	result.RunnerImageLoader = RunnerImageLoader
	_, result.LeaveOldEngineSet = os.LookupEnv("DAGGER_LEAVE_OLD_ENGINE")
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		panic(err)
	}
	os.Exit(0)
}

func TestExecXRelease(t *testing.T) {
	if os.Getenv(xReleaseChildEnv) != "" {
		runExecXReleaseChild()
		panic("x-release child returned")
	}

	const sha = "74bff7d10fd78dd6935c60c4514558598f216451"
	for _, tc := range []struct {
		name    string
		version string
		tag     string
		dirty   bool
		release string
		// withEngine selects an engine by environment variable.
		withEngine bool
		// kept is whether the process keeps running as the release.
		kept bool
	}{
		{
			name: "the release that is running", version: "v1.0.0", tag: "v1.0.0",
			release: "v1.0.0", withEngine: true, kept: true,
		},
		{
			name: "the release written without its v", version: "v1.0.0", tag: "v1.0.0",
			release: "1.0.0", kept: true,
		},
		{
			name: "a prerelease that is running", version: "v1.0.0-beta.33", tag: "v1.0.0-beta.33",
			release: "v1.0.0-beta.33", kept: true,
		},
		{name: "another release", version: "v1.0.0", tag: "v1.0.0", release: "v0.21.10"},
		{name: "a commit build of the release", version: "v1.0.0", tag: sha, release: "v1.0.0"},
		{name: "a build of the release with uncommitted changes", version: "v1.0.0", tag: "v1.0.0", dirty: true, release: "v1.0.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var downloads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				downloads.Add(1)
				w.WriteHeader(http.StatusNotFound)
			}))
			defer server.Close()

			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestExecXRelease$")
			home := t.TempDir()
			cmd.Env = []string{
				"PATH=" + os.Getenv("PATH"),
				"HOME=" + home,
				"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
				"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
				"XDG_STATE_HOME=" + filepath.Join(home, ".local", "state"),
				engine.DaggerVersionEnv + "=" + tc.version,
				engine.DaggerTagEnv + "=" + tc.tag,
				daggerXReleaseEnv + "=" + tc.release,
				RunnerImageLoaderEnv + "=docker",
				xReleaseChildEnv + "=" + server.URL,
			}
			if tc.dirty {
				cmd.Env = append(cmd.Env, xReleaseChildDirtyEnv+"=1")
			}
			if tc.withEngine {
				cmd.Env = append(cmd.Env, engineEnv+"=tls://127.0.0.1:1")
			}
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			require.NoError(t, cmd.Run(), stderr.String())
			var result xReleaseChildResult
			require.NoError(t, json.Unmarshal(stdout.Bytes(), &result), stdout.String())

			announcement := "release v" + strings.TrimPrefix(tc.release, "v") + " is already running; not downloading it"
			if !tc.kept {
				require.Contains(t, result.Err, "download experimental release CLI")
				require.EqualValues(t, 1, downloads.Load(), "it asks for the release's checksums")
				require.NotContains(t, stderr.String(), "already running")
				return
			}

			require.Empty(t, result.Err)
			require.Zero(t, downloads.Load(), "it downloads nothing")
			require.NotContains(t, stderr.String(), "Downloading CLI")
			require.Equal(t, 1, strings.Count(stderr.String(), announcement), "it says so once, however often it is called:\n%s", stderr.String())

			// It continues as the exec'd CLI would start, without the
			// variables that CLI drops, and without a second cleanup of the
			// engines or a reason to keep them.
			require.False(t, result.XReleaseEnvSet)
			require.False(t, result.ImageStoreEnvSet)
			require.Empty(t, result.RunnerImageLoader)
			require.False(t, result.LeaveOldEngineSet)
			require.Equal(t, tc.withEngine, strings.Contains(stderr.String(), "being used with "+engineEnv),
				"it warns about the engine the environment selects:\n%s", stderr.String())
		})
	}
}
