package core

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/dagger/dagger/engine/macexec"
	"github.com/dagger/dagger/engine/session/mac"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestOpenMacFailureShellUsesHeldLease(t *testing.T) {
	client := &macFailureShellTestClient{}
	action := macexec.Action{
		Root:    "/private/tmp/dagger-mac-container-0123456789abcdef0123456789abcdef/container",
		Workdir: "build",
		Env:     map[string]string{"MODE": "debug"},
	}
	args := []string{"/bin/zsh", "-l"}
	size := &mac.TerminalSize{Rows: 24, Cols: 80}

	stream, err := openMacFailureShell(t.Context(), client, "live-lease", action, args, size)
	require.NoError(t, err)
	require.Same(t, &client.stream, stream)
	require.Equal(t, []string{"live-lease"}, client.metadata.Get(mac.DebugLeaseHeader))
	require.Len(t, client.stream.requests, 1)
	require.Equal(t, &mac.TerminalStart{
		Args: args, InitialSize: size,
		WorkspaceRoot: action.Root, Workdir: action.Workdir, Env: action.Env,
	}, client.stream.requests[0].GetStart())
}

type macFailureShellTestClient struct {
	metadata metadata.MD
	stream   macFailureShellTestStream
}

func (c *macFailureShellTestClient) Terminal(ctx context.Context, _ ...grpc.CallOption) (mac.Interactive_TerminalClient, error) {
	c.metadata, _ = metadata.FromOutgoingContext(ctx)
	return &c.stream, nil
}

type macFailureShellTestStream struct {
	mac.Interactive_TerminalClient
	requests []*mac.TerminalRequest
}

func (s *macFailureShellTestStream) Send(req *mac.TerminalRequest) error {
	s.requests = append(s.requests, req)
	return nil
}

func TestMacTerminalProgressDuringWorkspaceUpload(t *testing.T) {
	for _, fails := range []bool{false, true} {
		name := "ready"
		if fails {
			name = "provider error"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ctx, cancelUpload := context.WithCancelCause(ctx)
			defer cancelUpload(nil)
			source := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(source, "large"), make([]byte, 128<<10), 0600))
			workspace, err := macexec.PrepareWorkspace(ctx, source)
			require.NoError(t, err)

			stream := &gatedMacTerminalStream{ctx: ctx, sending: make(chan struct{}), resume: make(chan struct{}), fails: fails}
			var uploads sync.WaitGroup
			stream.staged = stageMacTerminalWorkspace(macTerminalConnection{stream: stream, workspace: workspace}, cancelUpload, &uploads)
			defer uploads.Wait()
			stderr := &macProgressTestWriter{resume: stream.resume}
			var stdout bytes.Buffer
			var ready *mac.TerminalReady
			code, err := receiveMacTerminalOutput(stream, &stdout, stderr, func(message *mac.TerminalReady) error {
				ready = message
				return nil
			})
			require.Equal(t, "Downloading the macOS image (30%)\r\n", stderr.String())
			if fails {
				require.Equal(t, codes.ResourceExhausted, status.Code(err))
				require.ErrorContains(t, err, "all VM slots are occupied")
				require.Nil(t, ready)
				require.Empty(t, stdout.String())
				return
			}
			require.NoError(t, err)
			require.Equal(t, &mac.TerminalReady{NestedLease: "lease", NestedPort: 123}, ready)
			require.Equal(t, "shell output", stdout.String())
			require.Zero(t, code)
		})
	}
}

type gatedMacTerminalStream struct {
	mac.Interactive_TerminalClient
	ctx     context.Context
	sending chan struct{}
	resume  chan struct{}
	staged  <-chan struct{}
	started bool
	reads   int
	fails   bool
}

func (s *gatedMacTerminalStream) Send(*mac.TerminalRequest) error {
	if !s.started {
		s.started = true
		close(s.sending)
	}
	select {
	case <-s.ctx.Done():
		return s.ctx.Err()
	case <-s.resume:
		if s.fails {
			return io.EOF
		}
		return nil
	}
}

func (s *gatedMacTerminalStream) Recv() (*mac.TerminalResponse, error) {
	s.reads++
	switch s.reads {
	case 1:
		select {
		case <-s.ctx.Done():
			return nil, s.ctx.Err()
		case <-s.sending:
			return &mac.TerminalResponse{Message: &mac.TerminalResponse_Progress{Progress: &mac.TerminalProgress{
				Stage: "Downloading the macOS image", BytesDone: 30, BytesTotal: 100,
			}}}, nil
		}
	case 2:
		select {
		case <-s.ctx.Done():
			return nil, s.ctx.Err()
		case <-s.staged:
			if s.fails {
				return nil, status.Error(codes.ResourceExhausted, "all VM slots are occupied")
			}
			return &mac.TerminalResponse{Message: &mac.TerminalResponse_Ready{Ready: &mac.TerminalReady{NestedLease: "lease", NestedPort: 123}}}, nil
		}
	case 3:
		return &mac.TerminalResponse{Message: &mac.TerminalResponse_Output{Output: []byte("shell output")}}, nil
	case 4:
		return &mac.TerminalResponse{Message: &mac.TerminalResponse_Exit{Exit: 0}}, nil
	default:
		return nil, io.EOF
	}
}

type macProgressTestWriter struct {
	bytes.Buffer
	resume chan struct{}
}

func (w *macProgressTestWriter) Write(p []byte) (int, error) {
	close(w.resume)
	return w.Buffer.Write(p)
}
