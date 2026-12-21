package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/dagger/dagger/engine/session/windowsvm"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

func TestProviderPlacement(t *testing.T) {
	user := &windowsvm.Command{Args: []string{"whoami.exe"}}
	admin := &windowsvm.Command{Args: []string{"whoami.exe"}, System: true}
	p := &provider{}
	for _, exclusive := range []bool{false, true} {
		got, err := p.placement(&windowsvm.Plan{Exclusive: exclusive, Commands: []*windowsvm.Command{user}})
		require.NoError(t, err)
		require.Equal(t, exclusive, got)
		_, err = p.Execute(t.Context(), &windowsvm.Plan{Exclusive: exclusive, Commands: []*windowsvm.Command{user, admin}})
		require.Equal(t, codes.PermissionDenied, status.Code(err))
	}
	p.allowSystem = true
	private, err := p.placement(&windowsvm.Plan{Commands: []*windowsvm.Command{user, admin, user}})
	require.NoError(t, err)
	require.True(t, private)
	require.False(t, user.System)
	for _, plan := range []*windowsvm.Plan{nil, {}, {Commands: []*windowsvm.Command{nil}}, {Commands: []*windowsvm.Command{{}}}} {
		_, err := p.placement(plan)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	}
}

func TestProviderRetainsVMOnFailedRemoval(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake Cua command needs /bin/sh")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	logPath := filepath.Join(dir, "calls")
	t.Setenv("CALLS", logPath)
	script := filepath.Join(dir, "cua")
	for _, exclusive := range []bool{false, true} {
		require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\necho \"$*\" >> \"$CALLS\"\nexit 1\n"), 0700))
		p := &provider{shared: newSlot(), private: newSlot()}
		slot := &p.shared
		if exclusive {
			slot = &p.private
		}
		slot.name = "win-test"
		require.Error(t, slot.discard())
		require.True(t, slot.retiring)
		req := &windowsvm.Plan{Exclusive: exclusive, Commands: []*windowsvm.Command{{Args: []string{"whoami"}}}}
		_, err := p.Execute(t.Context(), req)
		require.ErrorContains(t, err, "remove Windows VM win-test")
		require.Equal(t, "win-test", slot.name)
		require.True(t, slot.retiring)
		calls, err := os.ReadFile(logPath)
		require.NoError(t, err)
		require.Equal(t, strings.Repeat("sb rm --local --force win-test\n", 2), string(calls))
		require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0700))
		require.NoError(t, slot.discard())
		require.Empty(t, slot.name)
		require.False(t, slot.retiring)
		require.NoError(t, os.WriteFile(logPath, nil, 0600))
	}
}

// This exercises the actual supervisor ACLs in a disposable Windows guest.
func TestWindowsCommandInputsLive(t *testing.T) {
	socket := os.Getenv("DAGGER_TEST_WINDOWS_SOCKET")
	if socket == "" {
		t.Skip("requires the Windows provider with system execution enabled")
	}
	conn, err := grpc.NewClient("unix://"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()
	res, err := windowsvm.NewProviderClient(conn).Execute(t.Context(), &windowsvm.Plan{Commands: []*windowsvm.Command{
		{Args: []string{"powershell.exe", "-NoProfile", "-Command", `foreach($file in @('..\plan.json','..\1.json')) { try { $null=[IO.File]::ReadAllText((Join-Path (Get-Location) $file)); exit 12 } catch [System.UnauthorizedAccessException] {} }; 'ok' > proof.txt`}},
		{System: true, Env: map[string]string{"LATER": "test value"}, Args: []string{"powershell.exe", "-NoProfile", "-Command", "if ($env:LATER -ne 'test value') {exit 13}; Get-Content proof.txt"}},
	}})
	require.NoError(t, err)
	require.Equal(t, "ok", strings.TrimSpace(string(res.Stdout)))
}

func TestWindowsLiveCommandsRequirePrivateVM(t *testing.T) {
	p := &provider{}
	cmd := &windowsvm.Command{Args: []string{"cmd.exe"}, Terminal: true}
	plan := &windowsvm.Plan{Commands: []*windowsvm.Command{cmd}}
	private, err := p.placement(plan)
	require.NoError(t, err)
	require.True(t, private)
	cmd.Terminal = false
	cmd.Listeners = []*windowsvm.Listener{{Address: 1, Port: 8080, Names: []string{"app.example"}}}
	private, err = p.placement(plan)
	require.NoError(t, err)
	require.True(t, private)
	cmd.Listeners[0].Names = []string{"invalid\r\n127.0.0.1 other"}
	_, err = p.placement(plan)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}
