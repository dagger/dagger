package mac

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dagger/dagger/engine/snapshots"
)

// The standalone Cua CLI release omits its network gateway. This upstream
// release contains the gateway used with the pinned daemon. Extract only it.
const (
	gatewayReleaseURL = "https://github.com/trycua/cua/releases/download/cua-spaces-v0.41.53/cua-spaces-0.41.53-darwin-universal.dmg"
	gatewayDiskHash   = "192d6d3b57cc1c32a815d92002d82da7ee91e150aab7168f73ef01b1cb6855f4"
	gatewayBinaryHash = "9906c17d62b1759afe2f03f3f85deca78af0c74094b8a17fb058f71b44302c51"
	gatewayDiskSize   = 332637636
	gatewayAdapter    = "dagger-adapter-v2"
)

func prepareCUAGateway(ctx context.Context, stateDir string) (string, error) {
	dir := filepath.Join(stateDir, "gateway", gatewayBinaryHash)
	if err := makePrivateCuaDir(dir); err != nil {
		return "", err
	}
	bin := filepath.Join(dir, "cua-netgw")
	if !validCuaExecutable(bin, gatewayBinaryHash) {
		if err := installCUAGateway(ctx, dir, bin); err != nil {
			return "", fmt.Errorf("install Mac VM network gateway: %w", err)
		}
	}
	cli, err := os.Executable()
	if err != nil {
		return "", err
	}
	// The daemon can outlive this Dagger installation. Keep its adapter at a
	// stable path even if the user moves the CLI or installs a new release.
	stage, err := os.MkdirTemp(dir, ".adapter-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	adapter := filepath.Join(dir, gatewayAdapter)
	next := filepath.Join(stage, "dagger-adapter")
	if err := os.Link(cli, next); err != nil {
		if err := exec.CommandContext(ctx, "/bin/cp", cli, next).Run(); err != nil {
			return "", fmt.Errorf("cache Mac VM network gateway adapter: %w", err)
		}
	}
	if err := os.Rename(next, adapter); err != nil {
		return "", err
	}
	wrapper := filepath.Join(dir, "dagger-netgw")
	script := cuaGatewayLauncher(dir)
	next = filepath.Join(stage, "launcher")
	if err := os.WriteFile(next, []byte(script), 0700); err != nil {
		return "", err
	}
	return wrapper, os.Rename(next, wrapper)
}

func cuaGatewayLauncher(dir string) string {
	// Cua starts a gateway before booting each guest. Configure its SSH
	// ingress before publishing readiness or opening any network listeners.
	return "#!/bin/sh\nset -eu\n[ \"$#\" -eq 2 ] && [ \"$1\" = -config ] || exit 2\n" +
		"exec " + quote(filepath.Join(dir, gatewayAdapter)) + " internal-cua-gateway \"$2\" " + quote(filepath.Join(dir, "cua-netgw")) + "\n"
}

// The running daemon resolves the stable launcher path for every new VM.
// Refresh old launchers without restarting it or touching existing gateways.
func refreshCUAGateway(ctx context.Context, stateDir string) error {
	dir := filepath.Join(stateDir, "gateway", gatewayBinaryHash)
	data, err := os.ReadFile(filepath.Join(dir, "dagger-netgw"))
	if err == nil && string(data) == cuaGatewayLauncher(dir) {
		adapter, err := os.Stat(filepath.Join(dir, gatewayAdapter))
		if err == nil && adapter.Mode().IsRegular() && adapter.Mode().Perm()&0100 != 0 {
			return nil
		}
	}
	_, err = prepareCUAGateway(ctx, stateDir)
	return err
}

func installCUAGateway(ctx context.Context, dir, bin string) (rerr error) {
	ctx, span := startSpan(ctx, "Download Mac VM network gateway")
	defer endSpan(span, &rerr)
	defer sanitizeMacVMError(&rerr)
	stage, err := os.MkdirTemp(dir, ".install-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gatewayReleaseURL, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("download the Mac VM network gateway: %w", macVMDownloadError(err))
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return fmt.Errorf("download the Mac VM network gateway: %s", resp.Status)
	}
	body := snapshots.NewProgressReader(ctx, "Mac VM network gateway", gatewayDiskSize, resp.Body)
	defer body.Close()
	image := filepath.Join(stage, "gateway.dmg")
	f, err := os.OpenFile(image, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, hash), io.LimitReader(body, gatewayDiskSize+1))
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	if n != gatewayDiskSize || hex.EncodeToString(hash.Sum(nil)) != gatewayDiskHash {
		return errors.New("the Mac VM network gateway disk image digest does not match")
	}
	mount := filepath.Join(stage, "volume")
	if err := os.Mkdir(mount, 0700); err != nil {
		return err
	}
	// A canceled attach can return after the volume mounted. Always unmount
	// it with its own deadline before removing the temporary directory.
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if out, err := exec.CommandContext(cleanup, "/usr/bin/hdiutil", "detach", mount).CombinedOutput(); err != nil && rerr == nil {
			rerr = fmt.Errorf("detach the network gateway disk image: %w: %s", err, out)
		}
	}()
	if out, err := exec.CommandContext(ctx, "/usr/bin/hdiutil", "attach", "-readonly", "-nobrowse", "-noautoopen", "-mountpoint", mount, image).CombinedOutput(); err != nil {
		return fmt.Errorf("mount the network gateway disk image: %w: %s", err, out)
	}
	source := filepath.Join(mount, "Cua Spaces.app", "Contents", "MacOS", "cua-netgw")
	tmp := filepath.Join(stage, "cua-netgw")
	if err := exec.CommandContext(ctx, "/bin/cp", source, tmp).Run(); err != nil {
		return fmt.Errorf("extract gateway: %w", err)
	}
	if err := os.Chmod(tmp, 0700); err != nil {
		return err
	}
	if !validCuaExecutable(tmp, gatewayBinaryHash) {
		return errors.New("the Mac VM network gateway executable digest does not match")
	}
	return os.Rename(tmp, bin)
}

type cuaGatewayConfig struct {
	Listen struct {
		VFKit string `json:"vfkit"`
	} `json:"listen"`
	Forwards []struct{ Host, Guest string } `json:"forwards"`
}

func readCUAGateway(path string) ([]byte, cuaGatewayConfig, string, error) {
	var config cuaGatewayConfig
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, config, "", err
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, config, "", err
	}
	nic, ok := strings.CutPrefix(config.Listen.VFKit, "unixgram://")
	if !ok || !filepath.IsAbs(nic) || filepath.Base(nic) != "net.sock" {
		return nil, config, "", errors.New("invalid Mac VM network socket")
	}
	dir := filepath.Dir(nic)
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, config, "", err
	}
	uid, known := defaultMacOwner(info)
	if !info.IsDir() || info.Mode().Perm() != 0700 || !known || uid != os.Getuid() {
		return nil, config, "", errors.New("the Mac VM network socket requires a private directory")
	}
	return data, config, filepath.Join(dir, "ssh.sock"), nil
}

// ConfigureCUAGateway runs as a subprocess of the local Cua daemon. Cua
// normally publishes password-based SSH from public images on host TCP. Its
// network gateway also supports authenticated-by-filesystem Unix ingress.
func ConfigureCUAGateway(path string) error {
	data, config, socket, err := readCUAGateway(path)
	if err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	// Cua normally joins its default network tree. Replace that membership
	// with an ingress that only this VM's owner can use.
	var guestIP string
	var forwards []map[string]string
	for _, forward := range config.Forwards {
		ip, port, err := net.SplitHostPort(forward.Guest)
		if err != nil {
			return err
		}
		switch port {
		case "22":
			if guestIP != "" || net.ParseIP(ip) == nil {
				return errors.New("invalid Mac VM SSH forward")
			}
			guestIP = ip
		case "3211":
			// Cua can check its token-protected guest service for readiness.
			forwards = append(forwards, map[string]string{"host": forward.Host, "guest": forward.Guest})
		default:
			return fmt.Errorf("unexpected VM port in Mac VM network gateway: %s", port)
		}
	}
	if guestIP == "" {
		return errors.New("the Mac VM network gateway has no SSH endpoint for the VM")
	}
	// Give only the CLI a route into this VM. The peer entry is a private
	// local identity. It does not refer to another VM or expose a listener.
	peers := filepath.Join(filepath.Dir(socket), "dagger-peers.json")
	const peerConfig = `{"version":1,"self":"198.19.0.2","ingress":true,"peers":{"198.19.0.1":"unavailable"}}`
	if err := os.WriteFile(peers, []byte(peerConfig), 0600); err != nil {
		return err
	}
	raw["tree"], err = json.Marshal(map[string]string{"peers": peers, "ingress": socket, "guest_ip": guestIP})
	if err != nil {
		return err
	}
	raw["forwards"], err = json.Marshal(forwards)
	if err != nil {
		return err
	}
	out, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	return os.WriteFile(path+".dagger", out, 0600)
}

// RunCUAGateway keeps the pinned network gateway tied to the directories Cua
// creates for this VM and this boot. Cua v0.31.13 removes those directories on
// deletion and restart, but leaves the gateway running.
func RunCUAGateway(ctx context.Context, config, binary string) error {
	_, _, socket, err := readCUAGateway(config)
	if err != nil {
		return err
	}
	vmDir, runDir := filepath.Dir(config), filepath.Dir(socket)
	vm, err := os.Stat(vmDir)
	if err != nil {
		return err
	}
	run, err := os.Stat(runDir)
	if err != nil {
		return err
	}
	if err := ConfigureCUAGateway(config); err != nil {
		return err
	}
	current := func() bool {
		vmNow, vmErr := os.Stat(vmDir)
		runNow, runErr := os.Stat(runDir)
		return vmErr == nil && runErr == nil && os.SameFile(vm, vmNow) && os.SameFile(run, runNow)
	}
	if !current() {
		return errors.New("the Mac VM runtime removed the network gateway directories before startup")
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "-config", config+".dagger")
	cmd.Dir = vmDir
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 2 * time.Second
	parent := os.Getppid()
	if err := cmd.Start(); err != nil {
		return err
	}
	finished := make(chan error, 1)
	go func() { finished <- cmd.Wait() }()
	stop := func() {
		cancel()
		<-finished
	}
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	// The pinned Cua daemon kills the wrapper if its PID file has not
	// appeared in 15 seconds. Reap our child before that deadline.
	startup := time.Now().Add(12 * time.Second)
	ready := false
	pidFile := filepath.Join(vmDir, "netgw.pid")
	pid := strconv.Itoa(cmd.Process.Pid)
	for {
		select {
		case err := <-finished:
			if ctx.Err() != nil {
				return nil
			}
			return err
		case <-ctx.Done():
			stop()
			return nil
		case <-ticker.C:
			if os.Getppid() != parent || !current() {
				stop()
				return nil
			}
			if !ready {
				data, err := os.ReadFile(pidFile)
				ready = err == nil && strings.TrimSpace(string(data)) == pid
				if !ready && time.Now().After(startup) {
					stop()
					return errors.New("the Mac VM network gateway did not report that it was ready")
				}
			}
		}
	}
}

func dialCUAGuestSSH(ctx context.Context, home, vmName string) (net.Conn, error) {
	if filepath.Base(vmName) != vmName || vmName == "." || vmName == ".." || vmName == "" {
		return nil, errors.New("invalid Mac VM name")
	}
	_, _, socket, err := readCUAGateway(filepath.Join(home, "vmm", "lume", vmName, "netgw.json"))
	if err != nil {
		return nil, err
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(5 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err = conn.SetDeadline(deadline); err == nil {
		_, err = io.WriteString(conn, "CUATREE 1 198.19.0.1 22\n")
	}
	var ack [3]byte
	if err == nil {
		_, err = io.ReadFull(conn, ack[:])
	}
	if err == nil && string(ack[:]) != "OK\n" {
		err = errors.New("the Mac VM network gateway could not reach SSH on the VM")
	}
	if err == nil {
		err = conn.SetDeadline(time.Time{})
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}
