//go:build unix

package mac

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTerminalRelaysInputSizeAndExit(t *testing.T) {
	fakeTerminalSSH(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	g := &guest{vm: "test", dir: t.TempDir()}
	workdir := filepath.Join(g.dir, "workspace", "files here")
	require.NoError(t, os.MkdirAll(workdir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "input.txt"), []byte("staged"), 0o600))
	req := &TerminalStart{
		InitialSize: &TerminalSize{Rows: 21, Cols: 81},
		Workdir:     "files here",
		Env:         map[string]string{"SHELL_TEST": "a 'quoted' $(literal)"},
		Args: []string{"/bin/sh", "-c", `
			/bin/stty size
			printf 'env=%s file=%s\n' "$SHELL_TEST" "$(/bin/cat input.txt)"
			IFS= read -r line
			/bin/stty size
			printf 'input=%s\n' "$line"
			exit 7
		`},
	}
	stream := newTerminalTestStream(ctx)
	done := make(chan error, 1)
	go func() { done <- g.serveTerminal(ctx, req, stream, false, "") }()
	var out strings.Builder
	for !strings.Contains(out.String(), "file=staged") {
		out.Write(stream.next(t).GetOutput())
	}
	require.Contains(t, out.String(), "21 81")
	require.Contains(t, out.String(), "env=a 'quoted' $(literal) file=staged")

	stream.input <- &TerminalRequest{Message: &TerminalRequest_Resize{Resize: &TerminalSize{Rows: 37, Cols: 99}}}
	stream.input <- &TerminalRequest{Message: &TerminalRequest_Input{Input: []byte("hello\n")}}
	for {
		msg := stream.next(t)
		if exit, ok := msg.Message.(*TerminalResponse_Exit); ok {
			require.EqualValues(t, 7, exit.Exit)
			break
		}
		out.Write(msg.GetOutput())
	}
	require.Contains(t, out.String(), "37 99")
	require.Contains(t, out.String(), "input=hello")
	require.NoError(t, <-done)
}

func TestTerminalCancellationStopsSSH(t *testing.T) {
	fakeTerminalSSH(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	g := &guest{vm: "test"}
	req := &TerminalStart{
		InitialSize: &TerminalSize{Rows: 21, Cols: 81},
		Args:        []string{"/bin/sh", "-c", "echo ready; exec /bin/sleep 120"},
	}
	stream := newTerminalTestStream(ctx)
	done := make(chan error, 1)
	go func() { done <- g.serveTerminal(ctx, req, stream, false, "") }()
	var out strings.Builder
	for !strings.Contains(out.String(), "ready") {
		out.Write(stream.next(t).GetOutput())
	}
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(3 * time.Second):
		t.Fatal("terminal did not stop after cancellation")
	}
}

func TestTerminalArchiveReadsOnlyWorkspaceFrames(t *testing.T) {
	stream := newTerminalTestStream(t.Context())
	stream.input <- &TerminalRequest{Message: &TerminalRequest_Archive{Archive: []byte("first")}}
	stream.input <- &TerminalRequest{Message: &TerminalRequest_Archive{Archive: []byte("second")}}
	stream.input <- &TerminalRequest{Message: &TerminalRequest_ArchiveEnd{ArchiveEnd: true}}
	input := &TerminalRequest{Message: &TerminalRequest_Input{Input: []byte("terminal")}}
	stream.input <- input
	archive := &terminalArchive{ctx: t.Context(), recv: stream.Recv}
	got, err := io.ReadAll(archive)
	require.NoError(t, err)
	require.Equal(t, "firstsecond", string(got))
	require.Same(t, input, <-stream.input)
}

func fakeTerminalSSH(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "ssh"), []byte(`#!/bin/sh
while [ "$#" -gt 0 ] && [ "$1" != "--" ]; do shift; done
shift 2
exec /bin/sh -c "$1"
`), 0o700))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

type terminalTestStream struct {
	Interactive_TerminalServer
	ctx    context.Context
	input  chan *TerminalRequest
	output chan *TerminalResponse
}

func newTerminalTestStream(ctx context.Context) *terminalTestStream {
	return &terminalTestStream{
		ctx: ctx, input: make(chan *TerminalRequest, 8), output: make(chan *TerminalResponse, 8),
	}
}

func (s *terminalTestStream) Recv() (*TerminalRequest, error) {
	select {
	case req := <-s.input:
		return req, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func (s *terminalTestStream) Send(res *TerminalResponse) error {
	if out, ok := res.Message.(*TerminalResponse_Output); ok {
		res = &TerminalResponse{Message: &TerminalResponse_Output{Output: append([]byte(nil), out.Output...)}}
	}
	select {
	case s.output <- res:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func (s *terminalTestStream) next(t *testing.T) *TerminalResponse {
	t.Helper()
	select {
	case res := <-s.output:
		return res
	case <-s.ctx.Done():
		t.Fatal("terminal stopped responding")
		return nil
	}
}
