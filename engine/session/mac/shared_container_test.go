package mac

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestSharedContainerRequiresAnUnprivilegedVMBase(t *testing.T) {
	root := "/private/tmp/dagger-mac-container-00112233445566778899aabbccddeeff/container"
	p := &Provider{machines: map[string]machine{
		"managed": {Provider: "cua", managedDefault: true},
		"cua":     {Provider: "cua", AllowRoot: true},
		"lume":    {Provider: "lume"},
	}}
	container := metadata.Pairs(SafeReuseHeader, "1", SharedContainerHeader, root)
	old := metadata.Pairs(SafeReuseHeader, "1")
	for _, tc := range []struct {
		name       string
		lease      *LeaseRequest
		headers    metadata.MD
		shared     bool
		sharedUser bool
	}{
		{"managed base", &LeaseRequest{Environment: "managed", PrivateMachine: true}, container, true, true},
		{"connections", &LeaseRequest{
			Environment: "managed", PrivateMachine: true,
			ServiceEndpoints:   []*ServiceBinding{{Alias: "service", Ports: []uint32{80}}},
			NestedSessionToken: "token", NestedSessionClientId: "client",
		}, container, true, true},
		{"legacy Cua lease", &LeaseRequest{Environment: "managed"}, old, true, false},
		{"no opt-in", &LeaseRequest{Environment: "managed", PrivateMachine: true}, old, false, false},
		{"invalid root", &LeaseRequest{Environment: "managed", PrivateMachine: true},
			metadata.Pairs(SafeReuseHeader, "1", SharedContainerHeader, "/private/tmp"), false, false},
		{"debugger", &LeaseRequest{Environment: "managed", PrivateMachine: true},
			metadata.Join(container, metadata.Pairs(DebugWorkspaceHeader, root)), false, false},
		{"root", &LeaseRequest{Environment: "managed", PrivateMachine: true, Root: true}, container, false, false},
		{"capture", &LeaseRequest{Environment: "managed", PrivateMachine: true, CaptureMachine: true}, container, false, false},
		{"secrets", &LeaseRequest{Environment: "managed", PrivateMachine: true, Secrets: map[string]string{"TOKEN": "secret"}}, container, false, false},
		{"replay", &LeaseRequest{Environment: "managed", PrivateMachine: true, Replay: []*Command{{Args: []string{"true"}}}}, container, false, false},
		{"configured Cua base", &LeaseRequest{Environment: "cua", PrivateMachine: true}, container, true, true},
		{"Lume base", &LeaseRequest{Environment: "lume", PrivateMachine: true}, container, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, ok := p.sharedMachine(metadata.NewIncomingContext(t.Context(), tc.headers), tc.lease)
			require.Equal(t, tc.shared, ok)
			require.Equal(t, tc.sharedUser, m.sharedContainer)
			require.Equal(t, tc.sharedUser, m.usesScopedCuaRoot())
		})
	}
}

func TestSharedContainerFromSystemSnapshot(t *testing.T) {
	actionPinTestHome(t)
	machine := actionPinTestCua
	machine.AllowRoot = true
	p, env := actionPinTestEnvironment(t, "host", machine, false)
	state := durableState{ID: durableVMNamePrefix + strings.Repeat("a", 26), Environment: env.Id, Ready: true, RequiresRoot: true}
	makeActionPinTestCheckpoint(t, state)
	root := "/private/tmp/dagger-mac-container-00112233445566778899aabbccddeeff/container"
	ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs(SafeReuseHeader, "1", SharedContainerHeader, root))
	request := &LeaseRequest{PrivateMachine: true, Environment: env.Id, State: state.ID}
	config, shared := p.sharedMachine(ctx, request)
	require.True(t, shared)
	require.True(t, config.sharedContainer)
	require.True(t, config.actionStateRoot)

	// A module can install CoreSimulator into an Xcode system snapshot.
	machine.Xcode = &xcodeSetup{}
	p.machines[env.Id] = machine
	_, shared = p.sharedMachine(ctx, request)
	require.False(t, shared)

	denied, env := actionPinTestEnvironment(t, "host", actionPinTestCua, false)
	request.Environment = env.Id
	_, shared = denied.sharedMachine(ctx, request)
	require.False(t, shared)
}

func TestSharedSnapshotWorkspaceWait(t *testing.T) {
	p := &Provider{}
	unlock, err := p.lockSnapshotWorkspace(t.Context(), "vm", "/one")
	require.NoError(t, err)
	other, err := p.lockSnapshotWorkspace(t.Context(), "vm", "/two")
	require.NoError(t, err)
	other()

	nested := metadata.NewIncomingContext(t.Context(), metadata.Pairs(NestedMacAncestorHeader, "1"))
	_, err = p.lockSnapshotWorkspace(nested, "vm", "/one")
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	other, err = p.lockSnapshotWorkspace(nested, "vm", "/two")
	require.NoError(t, err)
	other()

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	_, err = p.lockSnapshotWorkspace(ctx, "vm", "/one")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	unlock()
	next, err := p.lockSnapshotWorkspace(t.Context(), "vm", "/one")
	require.NoError(t, err)
	next()
}

func TestSharedContainerServiceRelayNeedsNoSudo(t *testing.T) {
	g := &guest{dir: "/private/tmp/dagger-mac-" + strings.Repeat("A", 26),
		config: machine{Provider: "cua", privateAction: true}}
	bindings := []*ServiceBinding{{Alias: "service", Ports: []uint32{80}}}
	command, password, err := g.serviceRelayCommand("listen", bindings, false, true)
	require.NoError(t, err)
	require.Empty(t, password)
	require.True(t, strings.HasPrefix(command, "'/usr/bin/perl' "))
	require.Contains(t, command, "'listen' '"+g.dir+"' '--nested' '127.0.0.1' 'service' '80'")
}

func TestSharedContainerRelaysUseDifferentGuestPorts(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("requires the macOS guest runtime layout")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	binding := &ServiceBinding{Alias: "service", Ports: []uint32{80}}
	openRelay := func() *serviceRelay {
		t.Helper()
		dir := "/private/tmp/dagger-mac-" + rand.Text()
		require.NoError(t, os.Mkdir(dir, 0700))
		t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
		cmd := exec.CommandContext(ctx, "/usr/bin/perl", "-e", serviceRelayScript, "--", "listen",
			dir, "--nested", "127.0.0.1", binding.Alias, "80")
		control, err := cmd.StdinPipe()
		require.NoError(t, err)
		output, err := cmd.StdoutPipe()
		require.NoError(t, err)
		require.NoError(t, cmd.Start())
		t.Cleanup(func() {
			_ = control.Close()
			_ = cmd.Wait()
		})
		lines := bufio.NewScanner(output)
		require.True(t, lines.Scan())
		relay := &serviceRelay{routes: []ServiceConnection{{Alias: binding.Alias, Port: 80}}}
		require.True(t, relay.readReady(lines.Text(), true, []*ServiceBinding{binding}), lines.Text())
		return relay
	}
	first, second := openRelay(), openRelay()
	require.Len(t, map[uint32]struct{}{
		first.nestedPort: {}, second.nestedPort: {},
		first.endpoints[0].FrontendPorts[0]: {}, second.endpoints[0].FrontendPorts[0]: {},
	}, 4)
}

func TestSharedWorkerGateOpen(t *testing.T) {
	dir, err := os.MkdirTemp("", "gate-")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "gate")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	require.NoError(t, err)
	defer listener.Close()
	require.NoError(t, listener.SetDeadline(time.Now().Add(5*time.Second)))

	for _, tc := range []struct {
		reply   sharedWorkerControlResult
		wantErr string
	}{
		{sharedWorkerControlResult{Slot: "2"}, ""},
		{sharedWorkerControlResult{Error: "busy"}, "busy"},
		{sharedWorkerControlResult{}, "invalid shared Mac runner slot"},
		{sharedWorkerControlResult{Slot: "4"}, "invalid shared Mac runner slot"},
	} {
		request := sharedWorkerControl{Action: "open", ID: "test"}
		var received sharedWorkerControl
		done := make(chan error, 1)
		go func() {
			conn, err := listener.Accept()
			if err == nil {
				defer conn.Close()
				err = json.NewDecoder(conn).Decode(&received)
				if err == nil {
					err = json.NewEncoder(conn).Encode(tc.reply)
				}
			}
			done <- err
		}()
		slot, err := callWorkerGate(t.Context(), socket, request)
		require.NoError(t, <-done)
		require.Equal(t, request, received)
		if tc.wantErr != "" {
			require.ErrorContains(t, err, tc.wantErr)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, tc.reply.Slot, slot)
	}
}
