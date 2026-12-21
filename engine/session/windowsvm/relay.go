package windowsvm

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"

	"golang.org/x/net/http2"
)

// ServeCommand runs a scoped reverse HTTP/2 connection for a single command.
// The guest can select a stream index, never an arbitrary network address.
func ServeCommand(ctx context.Context, s Provider_RunClient, step uint32, h http.Handler) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	server, pipe := net.Pipe()
	defer pipe.Close()
	go func() {
		defer server.Close()
		(&http2.Server{}).ServeConn(server, &http2.ServeConnOpts{Context: ctx, Handler: h}) //nolint:staticcheck // The relay serves a single pipe without a listener.
	}()
	send := make(chan error, 1)
	go func() {
		for {
			buf := make([]byte, 32<<10)
			n, err := pipe.Read(buf)
			if n > 0 {
				if err := s.Send(&Input{Bridge: &Bridge{Step: step, Data: buf[:n]}}); err != nil {
					send <- err
					pipe.Close()
					return
				}
			}
			if err != nil {
				if err == io.EOF || errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe) {
					err = nil
				}
				send <- err
				return
			}
		}
	}()
	for {
		f, err := s.Recv()
		if err != nil {
			return err
		}
		if f.Bridge == nil || f.Bridge.Step != step {
			return errors.New("unexpected Windows relay frame")
		}
		if f.Bridge.End {
			break
		}
		if _, err := pipe.Write(f.Bridge.Data); err != nil {
			return err
		}
	}
	pipe.Close()
	if err := <-send; err != nil {
		return err
	}
	return s.Send(&Input{Bridge: &Bridge{Step: step, End: true}})
}
