package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"regexp"

	"time"

	vm "github.com/dagger/dagger/engine/session/windowsvm"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func liveCommand(c *vm.Command) bool {
	return len(c.Listeners) > 0 || c.Terminal || c.NestedClientId != ""
}

var windowsHostname = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]{0,252}$`)

func validateListeners(cmd *vm.Command) error {
	if len(cmd.Listeners) > 128 {
		return status.Error(codes.InvalidArgument, "too many Windows listeners")
	}
	for _, l := range cmd.Listeners {
		if l.GetAddress() < 1 || l.Address > 254 || l.Port < 1 || l.Port > 65535 {
			return status.Error(codes.InvalidArgument, "invalid Windows service address")
		}
		for _, name := range l.Names {
			if !windowsHostname.MatchString(name) {
				return status.Error(codes.InvalidArgument, "invalid Windows service name")
			}
		}
	}
	return nil
}

// Only a private VM can use the relay. The VM host forwards a single control
// connection to the guest. It never dials an address from the plan.
func runWithBridge(ctx context.Context, guest string, plan *vm.Plan, s vm.Provider_RunServer, run func(context.Context) (string, error)) (string, error) {
	var steps []int
	for i, c := range plan.Commands {
		if liveCommand(c) {
			steps = append(steps, i)
		}
	}
	if len(steps) == 0 {
		return run(ctx)
	}
	if !plan.Exclusive || s == nil {
		return "", errors.New("live Windows commands require Run and a private VM")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, "cua", "sb", "port-forward", "--local", "--json", guest, "44983:44984")
	if err := cmd.Start(); err != nil {
		return "", err
	}
	defer func() { cancel(); _ = cmd.Wait() }()
	done := make(chan error, 1)
	go func() {
		for _, step := range steps {
			if err := forwardCommand(ctx, s, uint32(step)); err != nil {
				done <- err
				cancel()
				return
			}
		}
		done <- nil
	}()
	out, err := run(ctx)
	if err != nil {
		select {
		case relayErr := <-done:
			if relayErr != nil {
				return "", relayErr
			}
		default:
		}
		return "", err
	}
	select {
	case err := <-done:
		return out, err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func forwardCommand(ctx context.Context, s vm.Provider_RunServer, step uint32) error {
	// Wait for step.exe, not just Cua's host-side forwarding listener.
	var conn net.Conn
	for {
		c, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp4", "127.0.0.1:44984")
		if err == nil {
			_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
			if _, err = io.WriteString(c, "PING"); err != nil {
				c.Close()
				continue
			}
			var hello [4]byte
			_, err = io.ReadFull(c, hello[:])
			if err == nil && string(hello[:]) == "DGVM" {
				_ = c.SetReadDeadline(time.Time{})
				conn = c
				break
			}
			c.Close()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(120 * time.Millisecond):
		}
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	send := func(data []byte, end bool) error {
		return s.Send(&vm.Output{Bridge: &vm.Bridge{Step: step, Data: data, End: end}})
	}
	if err := send(nil, false); err != nil {
		return err
	}
	recv := make(chan error, 1)
	go func() {
		for {
			f, err := s.Recv()
			if err != nil {
				recv <- err
				conn.Close()
				return
			}
			b := f.Bridge
			if b == nil || b.Step != step {
				recv <- fmt.Errorf("unexpected relay frame for step %d", step)
				conn.Close()
				return
			}
			if b.End {
				recv <- nil
				return
			}
			// The guest can close its end while the last reply is in flight.
			if _, err := conn.Write(b.Data); err != nil {
				conn.Close()
			}
		}
	}()
	for {
		buf := make([]byte, 32<<10)
		n, err := conn.Read(buf)
		if n > 0 {
			if err := send(buf[:n], false); err != nil {
				return err
			}
		}
		if err != nil {
			break
		}
	}
	if err := send(nil, true); err != nil {
		return err
	}
	select {
	case err := <-recv:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
