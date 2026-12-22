package daggercmd

import (
	"bytes"
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestSessionCmdWorkspaceFlag verifies that phase 1 exposes workspace selection
// directly on the hidden session command.
func TestSessionCmdWorkspaceFlag(t *testing.T) {
	cmd := sessionCmd()

	flag := cmd.Flags().Lookup("workspace")
	require.NotNil(t, flag)
	require.Equal(t, "W", flag.Shorthand)
}

func TestSilentFromEnv(t *testing.T) {
	for _, test := range []struct {
		name  string
		value string
		want  bool
	}{
		{name: "unset", value: "", want: false},
		{name: "true", value: "true", want: true},
		{name: "one", value: "1", want: true},
		{name: "false", value: "false", want: false},
		{name: "zero", value: "0", want: false},
		{name: "invalid", value: "not-a-bool", want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("DAGGER_SILENT", test.value)
			require.Equal(t, test.want, silentFromEnv())
		})
	}
}

// TestSessionClientParamsWorkspace verifies that the session command forwards
// its explicit workspace selection into engine client params.
func TestSessionClientParamsWorkspace(t *testing.T) {
	oldWorkspace := sessionWorkspace
	oldGlobalWorkspace := workspaceRef
	oldVersion := sessionVersion
	oldLoad := sessionLoadWorkspaceModules
	oldSkip := sessionSkipWorkspaceModules
	t.Cleanup(func() {
		sessionWorkspace = oldWorkspace
		workspaceRef = oldGlobalWorkspace
		sessionVersion = oldVersion
		sessionLoadWorkspaceModules = oldLoad
		sessionSkipWorkspaceModules = oldSkip
	})

	sessionWorkspace = "github.com/acme/ws"
	workspaceRef = ""
	sessionVersion = "v1.2.3"
	sessionLoadWorkspaceModules = true

	params, err := sessionClientParams("secret")
	require.NoError(t, err)

	require.Equal(t, "secret", params.SecretToken)
	require.Equal(t, "v1.2.3", params.Version)
	require.True(t, params.LoadWorkspaceModules)
	require.NotNil(t, params.Workspace)
	require.Equal(t, "github.com/acme/ws", *params.Workspace)
}

func TestSessionClientParamsGlobalWorkspace(t *testing.T) {
	oldWorkspace := sessionWorkspace
	oldGlobalWorkspace := workspaceRef
	oldVersion := sessionVersion
	oldLoad := sessionLoadWorkspaceModules
	oldSkip := sessionSkipWorkspaceModules
	t.Cleanup(func() {
		sessionWorkspace = oldWorkspace
		workspaceRef = oldGlobalWorkspace
		sessionVersion = oldVersion
		sessionLoadWorkspaceModules = oldLoad
		sessionSkipWorkspaceModules = oldSkip
	})

	sessionWorkspace = ""
	workspaceRef = "github.com/acme/global"
	sessionVersion = ""
	sessionLoadWorkspaceModules = false
	sessionSkipWorkspaceModules = false

	params, err := sessionClientParams("secret")
	require.NoError(t, err)

	require.NotNil(t, params.Workspace)
	require.Equal(t, "github.com/acme/global", *params.Workspace)
}

func TestSessionClientParamsRejectConflictingWorkspaceModuleFlags(t *testing.T) {
	oldWorkspace := sessionWorkspace
	oldGlobalWorkspace := workspaceRef
	oldLoad := sessionLoadWorkspaceModules
	oldSkip := sessionSkipWorkspaceModules
	t.Cleanup(func() {
		sessionWorkspace = oldWorkspace
		workspaceRef = oldGlobalWorkspace
		sessionLoadWorkspaceModules = oldLoad
		sessionSkipWorkspaceModules = oldSkip
	})

	sessionWorkspace = ""
	workspaceRef = ""
	sessionLoadWorkspaceModules = true
	sessionSkipWorkspaceModules = true

	_, err := sessionClientParams("secret")
	require.ErrorContains(t, err, "mutually exclusive")
}

// An SDK ends `dagger session` by closing its stdin, and then stops reading its
// output. That has to end the session while it still waits for its engine too,
// or the CLI keeps dialing for a program that has gone.
func TestSessionEndsItsEngineWaitWhenStdinCloses(t *testing.T) {
	// Run the session in a fresh process, as an SDK does, without an engine.
	const sessionEnv = "DAGGER_TEST_SESSION_ENGINE_WAIT"
	if os.Getenv(sessionEnv) != "" {
		os.Args = []string{"dagger", "session"}
		Main()
		return
	}

	// An engine that takes every connection and never answers it: the
	// session is in its wait for the engine once it has connected here.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer lis.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		if conn, err := lis.Accept(); err == nil {
			accepted <- conn
		}
	}()

	executable, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestSessionEndsItsEngineWaitWhenStdinCloses$")
	// A clean environment: a test run inside a Dagger exec has the exec's
	// DAGGER_SESSION_PORT, and the session would join that one at once.
	home := t.TempDir()
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
		"XDG_STATE_HOME=" + filepath.Join(home, ".local", "state"),
		sessionEnv + "=1",
		"_EXPERIMENTAL_DAGGER_RUNNER_HOST=tls://" + lis.Addr().String(),
	}
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Start())
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	select {
	case conn := <-accepted:
		defer conn.Close()
	case err := <-exited:
		t.Fatalf("the session ended before it reached the engine: %v\n%s", err, stderr.String())
	case <-time.After(30 * time.Second):
		cancel()
		<-exited
		t.Fatalf("the session did not reach the engine; it printed:\n%s", stderr.String())
	}

	require.NoError(t, stdin.Close())
	select {
	case err := <-exited:
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit)
		// 2 is the status of a command that was canceled, which prints nothing.
		require.Equal(t, 2, exit.ExitCode(), stderr.String())
	case <-time.After(10 * time.Second):
		cancel()
		<-exited
		t.Fatalf("the session still waited for its engine 10 s after its stdin closed; it printed:\n%s", stderr.String())
	}
}
