package mac

import (
	"bufio"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (c *cuaMachines) bootFailure(dir, name string, started time.Time, err error) error {
	err = cuaBootFailure(dir, name, started, err)
	if failure, ok := err.(*macCapacityError); ok && len(failure.holders) == 0 {
		failure.cua = c
	}
	return err
}

func (c *cuaMachines) trackRunning(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running == nil {
		c.running = make(map[string]struct{})
	}
	c.running[name] = struct{}{}
}

func (c *cuaMachines) trackDisposed(name string) {
	c.mu.Lock()
	_, running := c.running[name]
	if !running {
		c.mu.Unlock()
		return
	}
	delete(c.running, name)
	c.nextProbe = time.Now()
	changed := c.replaceCapacitySignal()
	c.mu.Unlock()
	if changed != nil {
		close(changed)
	}
}

func (c *cuaMachines) canCoalesceCapacityProbes() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.running) != 0 || c.probing
}

// A VM outside this process can release a slot without sending a signal.
// Only one waiter probes at a time, with periodic probes as a fallback.
func (c *cuaMachines) waitForCapacityProbe(ctx context.Context, reclaim func(context.Context) bool) (bool, error) {
	const interval = 30 * time.Second
	for ctx.Err() == nil {
		c.mu.Lock()
		now := time.Now()
		if c.nextProbe.IsZero() {
			c.nextProbe = now.Add(interval)
		}
		if !c.probing && !now.Before(c.nextProbe) {
			c.probing = true
			c.nextProbe = now.Add(interval)
			c.mu.Unlock()
			return true, nil
		}
		if c.capacityChanged == nil {
			c.capacityChanged = make(chan struct{})
		}
		changed := c.capacityChanged
		var timer *time.Timer
		var tick <-chan time.Time
		if !c.probing {
			timer = time.NewTimer(time.Until(c.nextProbe))
			tick = timer.C
		}
		c.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-changed:
		case <-tick:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() == nil && reclaim(ctx) {
			return false, nil
		}
	}
	return false, ctx.Err()
}

func (c *cuaMachines) releaseCapacityProbe() {
	c.mu.Lock()
	c.probing = false
	changed := c.replaceCapacitySignal()
	c.mu.Unlock()
	if changed != nil {
		close(changed)
	}
}

// replaceCapacitySignal runs with c.mu held. Its caller closes the old
// channel after unlocking so woken waiters can check admission.
func (c *cuaMachines) replaceCapacitySignal() chan struct{} {
	changed := c.capacityChanged
	c.capacityChanged = nil
	return changed
}

func cuaBootFailure(dir, name string, started time.Time, err error) error {
	// Use the runtime's original VM names when checking which VMs hold capacity.
	cause := err
	if diagnostic, ok := err.(*macVMRuntimeError); ok {
		cause = diagnostic.cause
	}
	rpc := status.Convert(cause)
	message := rpc.Message()
	if reportsMacVMCountLimit(message) || strings.Contains(message, "this Mac is already running its limit of macOS VMs") {
		return &macCapacityError{err: err}
	}
	// The pinned daemon reports the VM limit in a gRPC error message. If
	// it identifies the VMs, query them before making another clone.
	_, listed, ok := strings.Cut(message, "this Mac already runs ")
	if ok {
		_, holders, ok := strings.Cut(listed, " macOS VMs (")
		if names, _, suffix := strings.Cut(holders, "); Apple allows "); ok && suffix && names != "" {
			return &macCapacityError{err: err, holders: strings.Split(names, ", ")}
		}
	}
	// When Lume starts and stops the VM before the daemon's first status
	// check, Cua v0.31.13 can return a generic boot error. Confirm the
	// refusal in Lume's own log for this allocation before retrying.
	vm := "lume VM '" + name + "' "
	switch rpc.Code() {
	case codes.Aborted, codes.Internal:
		if (strings.Contains(message, vm+"never started (") || strings.Contains(message, vm+"stopped while booting")) &&
			cuaLumeCapacityFailure(dir, name, started) {
			return &macCapacityError{err: err}
		}
	}
	return err
}

func cuaLumeCapacityFailure(dir, name string, started time.Time) bool {
	file, err := os.Open(filepath.Join(dir, "home", "vmm", "lume", "serve.log"))
	if err != nil {
		return false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	// Lume can write large JSON responses. Limit the read to the same tail
	// as Cua and ignore long lines without storing them in memory.
	const maxTail = 96 << 20
	size := min(info.Size(), maxTail)
	log := bufio.NewReader(io.NewSectionReader(file, info.Size()-size, size))
	since := started.Truncate(time.Second)
	until := time.Now().Truncate(time.Second)
	for continued := false; ; {
		raw, partial, err := log.ReadLine()
		if err != nil {
			return false
		}
		if !continued && !partial && cuaLumeCapacityLine(string(raw), name, since, until) {
			return true
		}
		continued = partial
	}
}

func cuaLumeCapacityLine(line, name string, since, until time.Time) bool {
	stamp, message, ok := strings.Cut(line, "] ERROR: ")
	if !ok || !strings.HasPrefix(stamp, "[") || !reportsMacVMCountLimit(message) {
		return false
	}
	if !strings.HasPrefix(message, "Failed in VM.run ") && !strings.HasPrefix(message, "Failed to start VM in background task ") {
		return false
	}
	at, err := time.Parse(time.RFC3339, stamp[1:])
	if err != nil || at.Before(since) || at.After(until) {
		return false
	}
	// Lume writes the metadata in arbitrary order. Require exactly one
	// name field so a name inside another VM's error cannot match.
	matched := false
	for field := range strings.FieldsSeq(message) {
		if vm, ok := strings.CutPrefix(field, "name="); ok {
			if matched || vm != name {
				return false
			}
			matched = true
		}
	}
	return matched
}

func (c *cuaMachines) capacityOccupied(ctx context.Context, failure *macCapacityError) bool {
	if len(failure.holders) == 0 {
		return false
	}
	host, _, err := c.init()
	if err != nil {
		return false
	}
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	api, err := host.Connect(check)
	if err != nil {
		return false
	}
	for _, holder := range failure.holders {
		var response CuaRPCSandboxResponse
		if err := api.conn.Invoke(check, cuaSandboxRPC+"GetSandbox", &CuaRPCSandboxRequest{Name: "local:" + holder}, &response); err != nil {
			return false
		}
		vm, err := unpackCuaSandbox(holder, response.Sandbox)
		if err != nil || vm.State != 1 && vm.State != 2 { // provisioning or running
			return false
		}
	}
	return true
}
