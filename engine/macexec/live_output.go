package macexec

import (
	"context"
	"io"
	"sync"

	"github.com/dagger/dagger/engine/session/mac"
	"google.golang.org/grpc/metadata"
)

type macLiveOutput struct {
	client mac.MachinesClient
	lease  string
}

type macOutputStream struct {
	name string
	dst  io.Writer
	sent int
}

func (s *macOutputStream) follow(ctx context.Context, live macLiveOutput) {
	ctx = metadata.AppendToOutgoingContext(ctx, "dagger-mac-lease", live.lease, mac.OutputChannelHeader, s.name)
	stream, err := live.client.Connect(ctx)
	if err != nil {
		return
	}
	if err := stream.CloseSend(); err != nil {
		return
	}
	for {
		chunk, err := stream.Recv()
		if err != nil {
			return
		}
		n, err := s.dst.Write(chunk.GetData())
		s.sent += n
		if err != nil {
			return
		}
	}
}

func followMacOutput(parent context.Context, live macLiveOutput, stdout, stderr *macOutputStream) func() {
	if live.client == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(parent)
	var workers sync.WaitGroup
	workers.Go(func() { stdout.follow(ctx, live) })
	workers.Go(func() { stderr.follow(ctx, live) })
	return func() {
		cancel()
		workers.Wait()
	}
}

func (s *macOutputStream) finish(output string) {
	// Buildbarn's complete stdout/stderr is authoritative. Supply bytes
	// missed by an unavailable tap, a short command, or a broken connection.
	remaining := output[min(s.sent, len(output)):]
	for len(remaining) != 0 {
		const maxRecord = 16 << 10
		part := remaining[:min(maxRecord, len(remaining))]
		if _, err := io.WriteString(s.dst, part); err != nil {
			return
		}
		remaining = remaining[len(part):]
	}
}
