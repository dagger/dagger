package macexec

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/dagger/dagger/engine/session/mac"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

func TestMacLeaseSignalsCleanCompletion(t *testing.T) {
	tests := []struct {
		name     string
		shared   bool
		action   error
		canceled bool
		close    bool
	}{
		{name: "shared success", shared: true, close: true},
		{name: "shared failure", shared: true, action: errors.New("download failed")},
		{name: "shared canceled", shared: true, canceled: true},
		{name: "legacy success", close: true},
		{name: "legacy failure", action: errors.New("download failed"), close: true},
		{name: "legacy canceled", canceled: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.canceled {
				cancel()
			}
			stream := &testMacLeaseStream{receives: 1}
			require.NoError(t, finishLease(ctx, stream, tc.shared, tc.action == nil))
			require.Equal(t, tc.close, stream.closed)
			if tc.close {
				require.Equal(t, 2, stream.receives, "wait for provider cleanup")
			} else {
				require.Equal(t, 1, stream.receives, "cancel without a clean completion signal")
			}
		})
	}
}

func TestMacRunNegotiatesSharedRelease(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header metadata.MD
		close  bool
	}{
		{name: "new provider", header: metadata.Pairs(mac.SharedLeaseHeader, "1")},
		{name: "legacy provider", close: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := &testMacLeaseStream{header: tc.header}
			client := &testMacClient{stream: stream}
			action := Action{Args: []string{"/usr/bin/true"}, Workdir: "."}
			lease := &mac.LeaseRequest{Secrets: map[string]string{"TOKEN": "test"}}
			err := Run(t.Context(), client, lease, action, nil, t.TempDir())
			require.ErrorContains(t, err, "provider did not supply the Mac secret file")
			md, _ := metadata.FromOutgoingContext(client.ctx)
			require.Equal(t, []string{"1"}, md.Get(mac.SafeReuseHeader))
			require.Equal(t, tc.close, stream.closed)
			require.ErrorIs(t, client.ctx.Err(), context.Canceled)
		})
	}
}

func TestMacRunNegotiatesSharedContainer(t *testing.T) {
	root := "/private/tmp/dagger-mac-container-00112233445566778899aabbccddeeff/container"
	sharedHeaders := metadata.Pairs(mac.SharedLeaseHeader, "1", mac.SharedContainerHeader, "1")
	privateHeaders := metadata.Pairs(mac.PrivateMachineHeader, "1")
	for _, tc := range []struct {
		name    string
		headers metadata.MD
		state   string
		optIn   bool
		debug   bool
		wantOpt bool
		wantErr string
	}{
		{"isolated provider", sharedHeaders, "", true, false, true, "did not approve the nested Dagger session"},
		{"shared checkpoint", sharedHeaders, "checkpoint", true, false, true, "did not approve the nested Dagger session"},
		{"old provider", privateHeaders, "checkpoint", true, false, true, "did not approve the nested Dagger session"},
		{"unrequested sharing", sharedHeaders, "", false, false, false, "does not support private VM leases"},
		{"debug session", privateHeaders, "", true, true, false, "did not approve the nested Dagger session"},
		{"legacy sharing", metadata.Pairs(mac.SharedLeaseHeader, "1"), "", true, false, true, "does not support private VM leases"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.optIn {
				ctx = WithSharedContainer(ctx)
			}
			if tc.debug {
				ctx = WithFailureShell(ctx, func(context.Context, mac.InteractiveClient, string, Action, error) error {
					t.Fatal("unexpected failure shell")
					return nil
				})
			}
			stream := &testMacLeaseStream{header: tc.headers, ready: &mac.LeaseResponse{Id: "test", NestedSessionPort: 12345}}
			client := &testMacClient{stream: stream}
			err := Run(ctx, client, &mac.LeaseRequest{PrivateMachine: true, State: tc.state},
				Action{Args: []string{"/usr/bin/true"}, Workdir: ".", Root: root}, nil, t.TempDir())
			require.ErrorContains(t, err, tc.wantErr)
			md, _ := metadata.FromOutgoingContext(client.ctx)
			if tc.wantOpt {
				require.Equal(t, []string{root}, md.Get(mac.SharedContainerHeader))
			} else {
				require.Empty(t, md.Get(mac.SharedContainerHeader))
			}
		})
	}
}

type testMacClient struct {
	mac.MachinesClient
	ctx    context.Context
	stream *testMacLeaseStream
}

func (c *testMacClient) Lease(ctx context.Context, _ ...grpc.CallOption) (mac.Machines_LeaseClient, error) {
	c.ctx = ctx
	return c.stream, nil
}

type testMacLeaseStream struct {
	mac.Machines_LeaseClient
	header   metadata.MD
	ready    *mac.LeaseResponse
	closed   bool
	receives int
}

func (*testMacLeaseStream) Send(*mac.LeaseRequest) error { return nil }

func (s *testMacLeaseStream) Recv() (*mac.LeaseResponse, error) {
	s.receives++
	if s.receives == 1 {
		if s.ready != nil {
			return s.ready, nil
		}
		return &mac.LeaseResponse{Id: "test"}, nil
	}
	return nil, io.EOF
}

func (s *testMacLeaseStream) CloseSend() error {
	s.closed = true
	return nil
}

func (s *testMacLeaseStream) Header() (metadata.MD, error) { return s.header, nil }
