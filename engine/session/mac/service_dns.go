package mac

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
)

//go:embed worker/service-dns.pl
var serviceDNSScript string

func (g *guest) startServiceDNS(ctx context.Context, bindings []*ServiceBinding, rootAuthorized bool) (stop func() error, rerr error) {
	args := []string{"/usr/bin/sudo", "-n", "--"}
	var password string
	if !rootAuthorized && g.config.usesScopedCuaRoot() {
		var err error
		password, err = readBootstrapFile(g.cuaAllocation.keyDir, "password")
		if err != nil {
			return nil, err
		}
		args = []string{"/usr/bin/sudo", "-S", "-k", "-p", "", "--"}
	}
	args = append(args, "/usr/bin/perl", "-e", serviceDNSScript, "--")
	for index, binding := range bindings {
		args = append(args, serviceBindingAddress(index), strings.Join(serviceBindingNames(binding), ","))
	}
	opts, err := g.sshOptions()
	if err != nil {
		return nil, err
	}
	opts = append(opts, "--", g.endpoint, g.leaseScript(argv(args)))

	// Keep SSH open during cancellation so EOF can restore guest DNS before
	// any successful capture. A cleanup timeout makes the guest uncacheable.
	sshCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	cmd := exec.CommandContext(sshCtx, g.sshProgram(), opts...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = 2 * time.Second
	output, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	input, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		_ = output.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		_ = output.Close()
		_ = input.Close()
		return nil, err
	}

	ready, done := make(chan struct{}), make(chan struct{})
	var workerErr error
	go func() {
		defer close(done)
		scanner := bufio.NewScanner(output)
		if scanner.Scan() {
			if scanner.Text() == "READY" {
				close(ready)
			} else {
				workerErr = errors.New("invalid Mac service DNS setup response")
			}
			for scanner.Scan() {
			}
		}
		if err := scanner.Err(); err != nil {
			workerErr = errors.Join(workerErr, err)
			_ = output.Close()
			cancel()
		}
		if err := cmd.Wait(); err != nil {
			workerErr = errors.Join(workerErr, fmt.Errorf("Mac service DNS: %w: %s", err, strings.TrimSpace(stderr.String())))
		}
	}()

	var once sync.Once
	var stopErr error
	cleanup := func() error {
		once.Do(func() {
			defer cancel()
			select {
			case <-done:
				stopErr = errors.Join(errors.New("Mac service DNS exited before cleanup"), workerErr)
				return
			default:
			}
			_ = input.Close()
			timer := time.NewTimer(15 * time.Second)
			defer timer.Stop()
			select {
			case <-done:
				stopErr = workerErr
			case <-timer.C:
				cancel()
				_ = output.Close()
				<-done
				stopErr = errors.New("timed out restoring guest DNS")
			}
		})
		return stopErr
	}
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, cleanup())
		}
	}()
	if password != "" {
		if _, err := io.WriteString(input, password); err != nil {
			return nil, err
		}
	}
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	select {
	case <-ready:
		return cleanup, nil
	case <-done:
		return nil, errors.New("could not start Mac service DNS")
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	case <-timer.C:
		return nil, errors.New("timed out starting Mac service DNS")
	}
}
