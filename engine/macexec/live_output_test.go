package macexec

import (
	"bytes"
	"context"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/dagger/dagger/engine/session/mac"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

type liveOutputClient struct {
	mac.MachinesClient
}

func (liveOutputClient) Connect(ctx context.Context, _ ...grpc.CallOption) (mac.Machines_ConnectClient, error) {
	md, _ := metadata.FromOutgoingContext(ctx)
	name := slices.Concat(md.Get("dagger-mac-lease"), md.Get(mac.OutputChannelHeader))
	return &liveOutputConnect{ctx: ctx, data: []byte(name[0] + ":" + name[1] + "\n")}, nil
}

type liveOutputConnect struct {
	mac.Machines_ConnectClient
	ctx  context.Context
	data []byte
}

func (*liveOutputConnect) CloseSend() error { return nil }

func (s *liveOutputConnect) Recv() (*mac.Bytes, error) {
	if s.data != nil {
		data := s.data
		s.data = nil
		return &mac.Bytes{Data: data}, nil
	}
	<-s.ctx.Done()
	return nil, s.ctx.Err()
}

type liveOutputBuffer struct {
	io.Writer
	writes chan string
}

func (b liveOutputBuffer) Write(data []byte) (int, error) {
	b.writes <- string(data)
	return b.Writer.Write(data)
}

func TestMacOutputStreamsBeforeExecutionFinishesAndCompletesWithoutDuplicates(t *testing.T) {
	received := make(chan string, 4)
	var out, errOut bytes.Buffer
	stdout := &macOutputStream{name: "stdout", dst: liveOutputBuffer{Writer: &out, writes: received}}
	stderr := &macOutputStream{name: "stderr", dst: liveOutputBuffer{Writer: &errOut, writes: received}}
	stop := followMacOutput(t.Context(), macLiveOutput{client: liveOutputClient{}, lease: "lease"}, stdout, stderr)
	t.Cleanup(stop)
	var before []string
	for range 2 {
		select {
		case data := <-received:
			before = append(before, data)
		case <-time.After(3 * time.Second):
			t.Fatal("live output did not arrive before completion")
		}
	}
	require.ElementsMatch(t, []string{"lease:stdout\n", "lease:stderr\n"}, before)
	stop()
	stdout.finish("lease:stdout\nfinal stdout\n")
	stderr.finish("action details\nlease:stderr\nfinal stderr\n")
	require.Equal(t, "lease:stdout\nfinal stdout\n", out.String())
	require.Equal(t, "lease:stderr\naction details\nfinal stderr\n", errOut.String())
}
