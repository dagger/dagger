package mac

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Lume can attach the VM's virtual NIC to a private user-mode network.
// Forward SSH on loopback. The VM needs no route to the host or LAN.
// In this mode the stopped image must already contain the worker binaries.
type lumeGateway struct {
	dir, socket, endpoint string
	process               *exec.Cmd
	done                  chan error
}

func (g *lumeGateway) close() {
	if g == nil {
		return
	}
	if g.process != nil && g.process.Process != nil {
		_ = g.process.Process.Kill()
		<-g.done
	}
	_ = os.RemoveAll(g.dir)
}

func startLumeGateway(ctx context.Context, vm, user string) (_ *lumeGateway, rerr error) {
	raw, err := run(ctx, nil, "lume", "get", vm, "--format", "json")
	if err != nil {
		return nil, err
	}
	var vms []struct {
		MAC string `json:"macAddress"`
	}
	if err = json.Unmarshal([]byte(raw), &vms); err != nil {
		return nil, err
	}
	if len(vms) != 1 {
		return nil, fmt.Errorf("expected one cloned VM, got %d", len(vms))
	}
	if _, err := net.ParseMAC(vms[0].MAC); err != nil {
		return nil, fmt.Errorf("invalid MAC address for Lume clone: %w", err)
	}
	// The network device uses a Unix datagram socket with a short path.
	dir := sharedGatewayDir(vm)
	if dir == "" {
		dir, err = os.MkdirTemp("/tmp", "dagger-net-")
	} else {
		err = os.Mkdir(dir, 0700)
	}
	if err != nil {
		return nil, err
	}
	gw := &lumeGateway{dir: dir, socket: filepath.Join(dir, "link"), done: make(chan error, 1)}
	defer func() {
		if rerr != nil {
			gw.close()
		}
	}()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	local := listener.Addr().String()
	if err := listener.Close(); err != nil {
		return nil, err
	}
	gw.endpoint = "ssh://" + user + "@" + local
	conf := map[string]any{
		"subnet": "172.16.0.0/29", "gateway_ip": "172.16.0.1", "gateway_mac": "5a:94:ef:e4:0c:dd", "dhcp": true,
		"static_leases": map[string]string{"172.16.0.2": vms[0].MAC},
		"forwards":      []map[string]string{{"host": local, "guest": "172.16.0.2:22"}},
		"listen":        map[string]string{"vfkit": "unixgram://" + gw.socket}, "rules": "rules.json", "pid_file": "ready",
	}
	data, err := json.Marshal(conf)
	if err != nil {
		return nil, err
	}
	configPath := filepath.Join(dir, "gateway.json")
	if err = os.WriteFile(configPath, data, 0600); err != nil {
		return nil, err
	}
	if err = os.WriteFile(filepath.Join(dir, "rules.json"), []byte(`{"version":1,"rules":[],"default_accept":false}`), 0600); err != nil {
		return nil, err
	}
	gw.process = exec.Command("cua-netgw", "-config", configPath)
	if sharedGatewayDir(vm) != "" {
		// Shared VMs and their gateway can survive the first provider's exit.
		if err := detachSharedGateway(gw.process); err != nil {
			return nil, err
		}
	}
	if err = gw.process.Start(); err != nil {
		return nil, fmt.Errorf("start the Mac VM network gateway: %w", macVMError(err))
	}
	go func() { gw.done <- gw.process.Wait(); close(gw.done) }()
	if sharedGatewayDir(vm) != "" {
		if err := os.WriteFile(filepath.Join(dir, "owner"), []byte(strconv.Itoa(gw.process.Process.Pid)), 0600); err != nil {
			return nil, err
		}
	}
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for {
		if _, err = os.Stat(filepath.Join(dir, "ready")); err == nil {
			return gw, nil
		}
		select {
		case err := <-gw.done:
			if err != nil {
				return nil, fmt.Errorf("the Mac VM network gateway exited before startup: %w", err)
			}
			return nil, errors.New("the Mac VM network gateway exited before startup")
		case <-timer.C:
			return nil, errors.New("timed out starting the Mac VM network gateway")
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func sharedGatewayDir(vm string) string {
	id, shared := strings.CutPrefix(vm, lumeSharedPrefix)
	if shared && affinityID.MatchString(id) {
		return filepath.Join("/tmp", "dagger-net-"+id)
	}
	return ""
}

// The independent provider which releases a VM may not own its child process.
// Check the PID and VM-specific command line before signaling that process.
func closeSharedGateway(ctx context.Context, vm string) error {
	dir := sharedGatewayDir(vm)
	if dir == "" {
		return nil
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return fmt.Errorf("invalid shared Lume network directory %q", dir)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "owner"))
	if errors.Is(err, os.ErrNotExist) {
		// Recover if the first provider died just after starting the gateway.
		raw, err = os.ReadFile(filepath.Join(dir, "ready"))
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil {
		if err := stopSharedGateway(ctx, dir, string(raw)); err != nil {
			return err
		}
	}
	return os.RemoveAll(dir)
}

func stopSharedGateway(ctx context.Context, dir, rawPID string) error {
	pid, err := strconv.Atoi(strings.TrimSpace(rawPID))
	if err != nil || pid < 2 {
		return errors.New("invalid PID in shared Lume network directory")
	}
	// BusyBox ps does not support the Darwin arguments. On Linux check
	// the exact argument vector, including paths with spaces.
	if runtime.GOOS == "linux" {
		data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		argv := strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
		if len(argv) != 3 || filepath.Base(argv[0]) != "cua-netgw" || argv[1] != "-config" || argv[2] != filepath.Join(dir, "gateway.json") {
			return nil
		}
		return killSharedGateway(pid)
	}
	command, err := run(ctx, nil, "/bin/ps", "-ww", "-p", strconv.Itoa(pid), "-o", "command=")
	if err != nil {
		// ps returns no rows when the process has already exited.
		if sharedGatewayExited(pid) {
			return nil
		}
		return err
	}
	bin, found := strings.CutSuffix(strings.TrimSpace(command), " -config "+filepath.Join(dir, "gateway.json"))
	if !found || filepath.Base(bin) != "cua-netgw" {
		return nil
	}
	return killSharedGateway(pid)
}

func (g *guest) runLume(ctx context.Context) error {
	args := []string{"run", g.vm, "--detach", "--display", "none", "--vnc", "disabled", "--no-clipboard-device"}
	switch g.config.Network {
	case "", "nat":
	case "gateway":
		var err error
		g.gateway, err = startLumeGateway(ctx, g.vm, g.config.User)
		if err != nil {
			return err
		}
		args = append(args, "--network", "gateway:"+g.gateway.socket)
		g.endpoint = g.gateway.endpoint
	default:
		return fmt.Errorf("unknown Lume network %q", g.config.Network)
	}
	if output, err := run(ctx, nil, "lume", args...); err != nil {
		if failure := lumeRunFailure(output); failure != nil {
			return failure
		}
		return err
	}
	var bootLog string
	if home, err := os.UserHomeDir(); err == nil {
		// Lume names the detached log after the unique VM allocated by this call.
		bootLog = filepath.Join(home, "Library", "Logs", "lume", g.vm+".log")
	}
	return g.waitForLumeSSH(ctx, bootLog)
}

func (g *guest) waitForLumeSSH(ctx context.Context, bootLog string) error {
	wait, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	var last error
	for wait.Err() == nil {
		if err := lumeBootFailure(bootLog); err != nil {
			return err
		}
		if g.gateway == nil {
			raw, err := run(wait, nil, "lume", "get", g.vm, "--format", "json")
			var details []struct {
				IP string `json:"ipAddress"`
			}
			if err == nil && json.Unmarshal([]byte(raw), &details) == nil && len(details) == 1 && net.ParseIP(details[0].IP) != nil {
				g.endpoint = g.config.User + "@" + details[0].IP
			}
		}
		if g.endpoint != "" {
			if _, last = g.run(wait, "true", nil); last == nil {
				return g.verify(ctx)
			}
		}
		select {
		case <-wait.Done():
		case <-time.After(time.Second):
		}
	}
	return fmt.Errorf("wait for SSH on the VM: %w", errors.Join(wait.Err(), last))
}

func lumeBootFailure(bootLog string) error {
	info, err := os.Lstat(bootLog)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return nil
	}
	file, err := os.Open(bootLog)
	if err != nil {
		return nil
	}
	defer file.Close()
	// Inspect only the end of this allocation's boot log. Other log errors can
	// describe recoverable initialization issues, so match the final failure.
	buffer := make([]byte, min(info.Size(), 16*1024))
	n, err := file.ReadAt(buffer, info.Size()-int64(len(buffer)))
	if err != nil && !errors.Is(err, io.EOF) {
		return nil
	}
	return lumeRunFailure(string(buffer[:n]))
}

func lumeRunFailure(output string) error {
	if reportsMacVMCountLimit(output) {
		return &macCapacityError{err: status.Error(codes.ResourceExhausted, "the macOS host reached its limit for active VMs")}
	}
	for line := range strings.SplitSeq(output, "\n") {
		if _, message, ok := strings.Cut(line, "ERROR: Failed to run VM error="); ok {
			return fmt.Errorf("boot Lume Mac: %s", message)
		}
	}
	return nil
}
