package mac

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// Lume can attach the VM's virtual NIC to a private user-mode network.
// Forward SSH on loopback. The guest needs no route to the host or LAN.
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
	dir, err := os.MkdirTemp("/tmp", "dagger-net-")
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
	if err = gw.process.Start(); err != nil {
		return nil, fmt.Errorf("start cua-netgw: %w", err)
	}
	go func() { gw.done <- gw.process.Wait(); close(gw.done) }()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for {
		if _, err = os.Stat(filepath.Join(dir, "ready")); err == nil {
			return gw, nil
		}
		select {
		case err := <-gw.done:
			if err != nil {
				return nil, fmt.Errorf("cua-netgw exited before startup: %w", err)
			}
			return nil, errors.New("cua-netgw exited before startup")
		case <-timer.C:
			return nil, errors.New("timed out starting cua-netgw")
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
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
	if _, err := run(ctx, nil, "lume", args...); err != nil {
		return err
	}
	wait, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	var last error
	for wait.Err() == nil {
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
	return fmt.Errorf("wait for guest SSH: %w", errors.Join(wait.Err(), last))
}
