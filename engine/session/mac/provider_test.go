package mac

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestResolveUsesSessionConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	write := func(revision string) {
		require.NoError(t, os.WriteFile(path, []byte(fmt.Sprintf(`
[[machines]]
os = "macos"
arch = "arm64"
flavor = "desktop"
provider = "lume"
image = "seed"
user = "builder"
macOSVersion = "15.2"
macOSBuild = "24C101"
revision = %q
`, revision)), 0600))
	}
	t.Setenv("DAGGER_CONFIG", path)
	write("one")
	first := NewProvider(t.Context(), "host")
	t.Cleanup(func() { require.NoError(t, first.Close()) })
	write("two")
	req := &Requirements{Arch: "arm64", Flavor: "desktop", MacosVersion: "15.2"}
	proof, err := first.ResolveCache(t.Context(), req)
	require.NoError(t, err)
	_, _, err = first.lookup(proof.Id, "")
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	a, err := first.Resolve(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, a, proof)
	require.True(t, a.Snapshot)
	require.Equal(t, "arm64", a.Arch)
	require.Equal(t, "24C101", a.MacosBuild)
	require.Equal(t, "one", a.Revision)
	_, err = first.Resolve(t.Context(), &Requirements{Arch: "x86_64", Flavor: "desktop"})
	require.Error(t, err)

	b, err := first.Resolve(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, a, b)
	second := NewProvider(t.Context(), "host")
	t.Cleanup(func() { require.NoError(t, second.Close()) })
	c, err := second.Resolve(t.Context(), req)
	require.NoError(t, err)
	require.NotEqual(t, a.Id, c.Id)
	changedProof, err := second.ResolveCache(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, c, changedProof)
	_, err = second.ResolveCache(t.Context(), &Requirements{Flavor: "other"})
	require.Error(t, err)

	third := NewProvider(t.Context(), "")
	t.Cleanup(func() { require.NoError(t, third.Close()) })
	_, err = third.ResolveCache(t.Context(), req)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
}

func TestConfigRejectsWritableAndRelativeFiles(t *testing.T) {
	_, err := readConfig("dagger.toml")
	require.ErrorContains(t, err, "absolute path")
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, nil, 0600))
	require.NoError(t, os.Chmod(path, 0620))
	_, err = readConfig(path)
	require.ErrorContains(t, err, "writable only by its owner")
}

func TestMacIdleGraceConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name       string
		config     string
		missing    bool
		implicit   bool
		grace      time.Duration
		useDefault bool
		invalid    bool
	}{
		{name: "no config", missing: true, implicit: true, grace: 30 * time.Second, useDefault: true},
		{name: "missing explicit config", missing: true, grace: 30 * time.Second},
		{name: "empty explicit config", grace: 30 * time.Second},
		{name: "configured machine", config: "[[machines]]\nos = \"macos\"\n", grace: 30 * time.Second},
		{name: "disabled", config: "[mac]\nidleGracePeriod = \"0s\"\n", useDefault: true},
		{name: "override", config: "[mac]\nidleGracePeriod = \"1m\"\n", grace: time.Minute, useDefault: true},
		{name: "negative", config: "[mac]\nidleGracePeriod = \"-30s\"\n", invalid: true},
		{name: "malformed", config: "[mac]\nidleGracePeriod = \"soon\"\n", invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.toml")
			if !tc.missing {
				require.NoError(t, os.WriteFile(path, []byte(tc.config), 0600))
			}
			p := newProvider(t.Context(), "test-host", path, !tc.implicit, dir)
			t.Cleanup(func() { require.NoError(t, p.Close()) })
			require.Equal(t, tc.useDefault, p.useDefault)
			if tc.invalid {
				require.ErrorContains(t, p.configErr, "mac.idleGracePeriod")
				return
			}
			require.NoError(t, p.configErr)
			require.Equal(t, tc.grace, p.idleGracePeriod)
		})
	}
}

func TestReservationSharedAndExclusive(t *testing.T) {
	dir := t.TempDir()
	resetLog := filepath.Join(dir, "resets")
	reset := "printf 'reset\\n' >> " + quote(resetLog)
	check := func(id, share, operation string, want int) {
		t.Helper()
		require.Equal(t, want, runReservationScript(t, dir, reset, id, share, operation))
	}
	check("AAAA", "env-one", acquireReservation, 0)
	check("BBBB", "env-one", acquireReservation, 0)
	check("CCCC", "env-two", acquireReservation, sshPoolBusy)
	check("DDDD", "", acquireReservation, sshPoolBusy)
	check("AAAA", "", releaseReservation, 0)
	check("AAAA", "", releaseReservation, 0)
	check("AAAA", "", confirmReservationRelease, sshPoolDraining)
	check("EEEE", "env-one", acquireReservation, sshPoolBusy)
	check("DDDD", "", acquireReservation, sshPoolBusy)
	check("BBBB", "", releaseReservation, 0)
	check("AAAA", "", confirmReservationRelease, 0)
	check("DDDD", "", acquireReservation, 0)
	check("FFFF", "env-one", acquireReservation, sshPoolBusy)
	check("DDDD", "", releaseReservation, 0)
	resets, err := os.ReadFile(resetLog)
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("reset\n", 4), string(resets))
}

func TestReservationRejectsLateCancelledClaim(t *testing.T) {
	dir := t.TempDir()
	require.Equal(t, 0, runReservationScript(t, dir, "true", "AAAA", "", cancelReservation))
	require.Equal(t, sshPoolQuarantined, runReservationScript(t, dir, "true", "AAAA", "", acquireReservation))
	require.Equal(t, 0, runReservationScript(t, dir, "true", "BBBB", "", acquireReservation))
	require.Equal(t, 0, runReservationScript(t, dir, "true", "BBBB", "", releaseReservation))
}

func TestReservationQuarantinesFailedReset(t *testing.T) {
	dir := t.TempDir()
	require.Equal(t, 0, runReservationScript(t, dir, "true", "AAAA", "", acquireReservation))
	require.Equal(t, sshPoolQuarantined, runReservationScript(t, dir, "false", "AAAA", "", releaseReservation))
	require.Equal(t, sshPoolQuarantined, runReservationScript(t, dir, "true", "BBBB", "", acquireReservation))
	require.Equal(t, 0, runReservationScript(t, dir, "true", "AAAA", "", releaseReservation))
	require.Equal(t, 0, runReservationScript(t, dir, "true", "BBBB", "", acquireReservation))
}

func runReservationScript(t *testing.T, dir, reset, id, share, operation string) int {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-s", "--", dir, id, share, filepath.Join(dir, "work-"))
	cmd.Stdin = strings.NewReader(reservationScript(reset, "true", operation))
	output, err := cmd.CombinedOutput()
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "%s", output)
	return exit.ExitCode()
}

func TestProviderCloseCancelsAndWaitsForWork(t *testing.T) {
	p := NewProvider(t.Context(), "host")
	ctx, done, err := p.begin(t.Context())
	require.NoError(t, err)
	closed := make(chan error, 1)
	go func() { closed <- p.Close() }()
	<-ctx.Done()
	select {
	case <-closed:
		t.Fatal("provider closed with an active operation")
	default:
	}
	done()
	require.NoError(t, <-closed)
	_, _, err = p.begin(t.Context())
	require.Equal(t, codes.Unavailable, status.Code(err))
}

func TestProviderSpansUseEngineTrace(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { require.NoError(t, tracer.Shutdown(context.Background())) })
	ctx, engineSpan := tracer.Tracer("test").Start(t.Context(), "Engine action")
	defer engineSpan.End()
	md, _ := metadata.FromOutgoingContext(injectTrace(ctx))
	p := &Provider{tracer: tracer.Tracer(instrumentationLibrary)}
	ctx, rpcSpan := p.startRPC(metadata.NewIncomingContext(t.Context(), md), "Mac worker lease")
	traceSSHReset(ctx, "DAGGER_MAC_TIMING reset 1000 1120 0\nDAGGER_MAC_TIMING verify 1121 1125 0")
	rpcSpan.End()
	ended := recorder.Ended()
	require.Len(t, ended, 3)
	require.Equal(t, "Reset SSH Mac", ended[0].Name())
	require.Equal(t, 120*time.Millisecond, ended[0].EndTime().Sub(ended[0].StartTime()))
	require.Equal(t, rpcSpan.SpanContext().SpanID(), ended[0].Parent().SpanID())
	require.Equal(t, engineSpan.SpanContext().TraceID(), ended[2].SpanContext().TraceID())
	require.Equal(t, engineSpan.SpanContext().SpanID(), ended[2].Parent().SpanID())
}

func TestStoppedVM(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "lume")
	require.NoError(t, os.WriteFile(bin, []byte(`#!/bin/sh
case "$1 $2" in
  'get seed') printf '[{"name":"seed","status":"stopped"}]' ;;
  'get busy') printf '[{"name":"busy","status":"running"}]' ;;
  'get missing') exit 1 ;;
  'ls --format') printf '[{"name":"seed","status":"stopped"}]' ;;
  *) exit 2 ;;
esac
`), 0700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	require.NoError(t, requireStoppedVM(t.Context(), "seed"))
	require.Equal(t, codes.FailedPrecondition, status.Code(requireStoppedVM(t.Context(), "busy")))
	require.Equal(t, codes.NotFound, status.Code(requireStoppedVM(t.Context(), "missing")))
}

func TestDesktopForwardsVNCAndClosesConnections(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "dagger-vnc-test-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	socket := filepath.Join(dir, "vnc")
	server, err := net.Listen("unix", socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Close() })
	go func() {
		for {
			conn, err := server.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.WriteString(conn, "RFB 003.008\n")
				_, _ = io.Copy(io.Discard, conn)
			}()
		}
	}()
	require.NoError(t, probeDesktop(t.Context(), socket))
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan struct{})
	go func() {
		serveDesktop(ctx, listener, func(ctx context.Context, viewer *net.TCPConn) {
			proxyDesktop(ctx, viewer, socket)
		})
		close(done)
	}()
	conn, err := net.DialTimeout("tcp4", listener.Addr().String(), time.Second)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
	var banner [12]byte
	_, err = io.ReadFull(conn, banner[:])
	require.NoError(t, err)
	require.Equal(t, "RFB 003.008\n", string(banner[:]))
	require.NoError(t, listener.Close())
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("desktop connection still active")
	}
	_, err = io.ReadFull(conn, banner[:])
	require.True(t, errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed), "%v", err)
}
