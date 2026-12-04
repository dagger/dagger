//go:build unix

package mac

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

func TestLumeDesktopAndTerminalLaunchHeadless(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "run-args")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "lume"), []byte(`#!/bin/sh
case "$1" in
  get) printf '[{"name":"seed","status":"stopped"}]' ;;
  ls) printf '[]' ;;
  clone|stop|delete) exit 0 ;;
  run)
    printf '%s\n' "$@" > "$DAGGER_TEST_LUME_ARGS"
    printf '%s\n' 'stop before launch' >&2
    exit 1
    ;;
  *) exit 2 ;;
esac
`), 0o700))
	// Only the fake process is reachable, even if a real Lume is installed.
	t.Setenv("PATH", dir)
	t.Setenv("DAGGER_CONFIG", filepath.Join(dir, "config.toml"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	t.Setenv("DAGGER_TEST_LUME_ARGS", argsFile)

	p := NewProvider(t.Context(), "test-host")
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	p.machines["test"] = machine{
		Provider: "lume", Image: "seed", AllowTerminal: true, DesktopPort: 5900,
	}
	desktop := &initialMacInteractiveStream[DesktopRequest, DesktopResponse]{
		ctx: t.Context(), request: &DesktopRequest{Environment: "test"},
	}
	terminal := &initialMacInteractiveStream[TerminalRequest, TerminalResponse]{
		ctx: t.Context(), request: &TerminalRequest{Message: &TerminalRequest_Start{Start: &TerminalStart{
			Environment: "test", Args: []string{"/bin/sh"}, InitialSize: &TerminalSize{Rows: 24, Cols: 80},
		}}},
	}
	for _, tc := range []struct {
		name string
		run  func() error
	}{
		{"desktop", func() error { return p.Desktop(desktop) }},
		{"terminal", func() error { return p.Terminal(terminal) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorContains(t, tc.run(), "stop before launch")
			raw, err := os.ReadFile(argsFile)
			require.NoError(t, err)
			require.NoError(t, os.Remove(argsFile))
			args := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
			require.GreaterOrEqual(t, len(args), 2)
			require.Equal(t, "run", args[0])
			require.NotEmpty(t, args[1])
			require.Equal(t, []string{
				"--detach", "--display", "none", "--vnc", "disabled", "--no-clipboard-device",
			}, args[2:])
		})
	}
}

type initialMacInteractiveStream[Request, Response any] struct {
	grpc.ServerStream
	ctx     context.Context
	request *Request
}

func (s *initialMacInteractiveStream[Request, Response]) Context() context.Context {
	return s.ctx
}

func (s *initialMacInteractiveStream[Request, Response]) Recv() (*Request, error) {
	return s.request, nil
}

func (s *initialMacInteractiveStream[Request, Response]) Send(*Response) error {
	panic("response sent before the guest starts")
}
