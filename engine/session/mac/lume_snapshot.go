package mac

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type vmState struct {
	Name       string `json:"name"`
	OS         string `json:"os"`
	Status     string `json:"status"`
	SavedState bool   `json:"savedState"`
}

func (vm vmState) activeMac() bool {
	return strings.EqualFold(vm.OS, "macos") && (vm.Status == "running" || vm.Status == "starting" || vm.Status == "provisioning")
}

func listLumeVMs(ctx context.Context) ([]vmState, error) {
	raw, err := run(ctx, nil, "lume", "ls", "--format", "json")
	if err != nil {
		return nil, err
	}
	var states []vmState
	if err := json.Unmarshal([]byte(raw), &states); err != nil {
		return nil, fmt.Errorf("read Lume VM list: %w", err)
	}
	return states, nil
}

func vmExists(ctx context.Context, name string) (bool, error) {
	states, err := listLumeVMs(ctx)
	if err != nil {
		return false, err
	}
	for _, state := range states {
		if state.Name == name {
			return true, nil
		}
	}
	return false, nil
}

func lumeCapacityOccupied(ctx context.Context, _ *macCapacityError) bool {
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	states, err := listLumeVMs(check)
	if err != nil {
		return false
	}
	active := 0
	for _, vm := range states {
		if vm.activeMac() {
			active++
		}
	}
	// Apple Virtualization permits two active macOS VMs per host. Lume
	// may not list VMs from other installations or other VM software.
	return active >= 2
}

func stoppedVM(ctx context.Context, name string) (bool, error) {
	raw, err := run(ctx, nil, "lume", "get", name, "--format", "json")
	if err != nil {
		if exists, listErr := vmExists(ctx, name); listErr == nil && !exists {
			return false, status.Error(codes.NotFound, "Lume Mac state disappeared")
		}
		return false, err
	}
	var states []vmState
	if err := json.Unmarshal([]byte(raw), &states); err != nil {
		return false, fmt.Errorf("read Lume VM status: %w", err)
	}
	if len(states) != 1 || states[0].Name != name {
		return false, status.Error(codes.FailedPrecondition, "Lume did not return the requested Mac state")
	}
	return states[0].Status == "stopped" && !states[0].SavedState, nil
}

func requireStoppedVM(ctx context.Context, name string) error {
	stopped, err := stoppedVM(ctx, name)
	if err != nil {
		return err
	}
	if !stopped {
		return status.Error(codes.FailedPrecondition, "Lume Mac state must be stopped")
	}
	return nil
}

func (g *guest) shutdown(ctx context.Context) error {
	return g.shutdownForSnapshot(ctx, func(ctx context.Context) (bool, error) {
		return stoppedVM(ctx, g.vm)
	})
}

func (g *guest) shutdownForSnapshot(ctx context.Context, stoppedVM func(context.Context) (bool, error)) (rerr error) {
	ctx, span := startSpan(ctx, "Shut down Mac for snapshot")
	defer endSpan(span, &rerr)
	wait, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	// Ask macOS to flush all filesystems and stop its services. Lume's stop
	// command can force power off when its timeout expires.
	_, err := g.run(wait, "sync && /usr/bin/sudo -n -- /sbin/shutdown -h now", nil)
	if err != nil {
		var exit *exec.ExitError
		// Shutdown can break the SSH connection before it sends an exit code.
		if !errors.As(err, &exit) || exit.ExitCode() != 255 {
			return fmt.Errorf("shut down the prepared Mac: %w", err)
		}
	}
	for {
		stopped, err := stoppedVM(wait)
		if err != nil {
			return fmt.Errorf("verify Mac shutdown: %w", err)
		}
		if stopped {
			return nil
		}
		select {
		case <-wait.Done():
			return fmt.Errorf("wait for prepared Mac shutdown: %w", wait.Err())
		case <-time.After(time.Second):
		}
	}
}

func (g *guest) dispose(parent context.Context) (rerr error) {
	parent, span := startSpan(context.WithoutCancel(parent), "Delete Lume Mac")
	defer endSpan(span, &rerr)
	defer g.gateway.close()
	ctx, cancel := context.WithTimeout(parent, 3*time.Minute)
	defer cancel()
	if a := g.lumeAllocation; a != nil {
		defer func() { rerr = errors.Join(rerr, a.close()) }()
		return a.lease.dispose(ctx, func() error { return g.deleteLume(ctx) })
	}
	return g.deleteLume(ctx)
}

func (g *guest) deleteLume(ctx context.Context) (rerr error) {
	if g.gateway == nil {
		defer func() { rerr = errors.Join(rerr, closeSharedGateway(ctx, g.vm)) }()
	}
	// A failed clone may already have created a VM directory. Delete the
	// allocation by its unique name, even when boot did not complete.
	_, _ = run(ctx, nil, "lume", "stop", g.vm, "--force")
	if _, err := run(ctx, nil, "lume", "delete", g.vm, "--force"); err != nil {
		exists, checkErr := vmExists(ctx, g.vm)
		if checkErr != nil || exists {
			return errors.Join(err, checkErr)
		}
	}
	return nil
}

func (g *guest) clone(ctx context.Context, parent string) (rerr error) {
	ctx, span := startSpan(ctx, "Clone Lume Mac")
	defer endSpan(span, &rerr)
	_, err := run(ctx, nil, "lume", "clone", parent, g.vm)
	return err
}

func (g *guest) bootLume(ctx context.Context) (rerr error) {
	ctx, span := startSpan(ctx, "Boot Lume Mac")
	defer endSpan(span, &rerr)
	return g.runLume(ctx)
}
