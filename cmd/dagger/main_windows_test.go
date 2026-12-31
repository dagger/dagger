package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestVersionWithoutConsole(t *testing.T) {
	const helper = "DAGGER_TEST_VERSION_WITHOUT_CONSOLE"
	if os.Getenv(helper) == "1" {
		os.Args = []string{"dagger", "version"}
		main()
		return
	}

	// The background color probe runs during package initialization, before
	// main, so redirect all three streams in a fresh process.
	exe, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestVersionWithoutConsole$")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	cmd.Dir = t.TempDir()
	// A forced theme would bypass the probe.
	cmd.Env = []string{helper + "=1", "USERPROFILE=" + cmd.Dir}
	cmd.Stdin = strings.NewReader("")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	require.NoError(t, ctx.Err(), "dagger version timed out")
	require.NoError(t, err, stderr.String())
	require.Contains(t, stdout.String(), "version:")
}
