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
	"strings"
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
)

func prepareCUAGateway(ctx context.Context, stateDir string) (string, error) {
	dir := filepath.Join(stateDir, "gateway", gatewayBinaryHash)
	if err := makePrivateCuaDir(dir); err != nil {
		return "", err
	}
	bin := filepath.Join(dir, "cua-netgw")
	if !validCuaExecutable(bin, gatewayBinaryHash) {
		if err := installCUAGateway(ctx, dir, bin); err != nil {
			return "", fmt.Errorf("install Cua network gateway: %w", err)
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
	adapter := filepath.Join(dir, "dagger-adapter-v1")
	next := filepath.Join(stage, "dagger-adapter")
	if err := os.Link(cli, next); err != nil {
		if err := exec.CommandContext(ctx, "/bin/cp", cli, next).Run(); err != nil {
			return "", fmt.Errorf("cache Cua gateway adapter: %w", err)
		}
	}
	if err := os.Rename(next, adapter); err != nil {
		return "", err
	}
	// Cua starts a gateway before booting each guest. Configure its SSH
	// ingress before publishing readiness or opening any network listeners.
	wrapper := filepath.Join(dir, "dagger-netgw")
	script := "#!/bin/sh\nset -eu\n[ \"$#\" -eq 2 ] && [ \"$1\" = -config ] || exit 2\n" +
		quote(adapter) + " internal-cua-gateway \"$2\"\nexec " + quote(bin) + " -config \"$2.dagger\"\n"
	next = filepath.Join(stage, "launcher")
	if err := os.WriteFile(next, []byte(script), 0700); err != nil {
		return "", err
	}
	return wrapper, os.Rename(next, wrapper)
}

func installCUAGateway(ctx context.Context, dir, bin string) (rerr error) {
	ctx, span := startSpan(ctx, "download Cua network gateway")
	defer endSpan(span, &rerr)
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
		return err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return fmt.Errorf("download %s: %s", gatewayReleaseURL, resp.Status)
	}
	body := snapshots.NewProgressReader(ctx, "Cua network gateway", gatewayDiskSize, resp.Body)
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
		return errors.New("the Cua network gateway disk image digest mismatch")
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
			rerr = fmt.Errorf("detach Cua disk image: %w: %s", err, out)
		}
	}()
	if out, err := exec.CommandContext(ctx, "/usr/bin/hdiutil", "attach", "-readonly", "-nobrowse", "-noautoopen", "-mountpoint", mount, image).CombinedOutput(); err != nil {
		return fmt.Errorf("mount Cua disk image: %w: %s", err, out)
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
		return errors.New("the Cua network gateway executable digest mismatch")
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
		return nil, config, "", errors.New("invalid Cua network socket")
	}
	dir := filepath.Dir(nic)
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, config, "", err
	}
	uid, known := defaultMacOwner(info)
	if !info.IsDir() || info.Mode().Perm() != 0700 || !known || uid != os.Getuid() {
		return nil, config, "", errors.New("the Cua network socket requires a private directory")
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
				return errors.New("invalid Cua SSH forward")
			}
			guestIP = ip
		case "3211":
			// Cua can check its token-protected guest service for readiness.
			forwards = append(forwards, map[string]string{"host": forward.Host, "guest": forward.Guest})
		default:
			return fmt.Errorf("unexpected guest port in Cua gateway: %s", port)
		}
	}
	if guestIP == "" {
		return errors.New("the Cua gateway has no guest SSH endpoint")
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

func dialCUAGuestSSH(ctx context.Context, home, vmName string) (net.Conn, error) {
	if filepath.Base(vmName) != vmName || vmName == "." || vmName == ".." || vmName == "" {
		return nil, errors.New("invalid Cua VM name")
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
		err = errors.New("the Cua gateway could not reach guest SSH")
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
