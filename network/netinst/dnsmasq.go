package netinst

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dagger/dagger/engine/slog"
)

const (
	// dnsmasqStartTimeout bounds how long a starting dnsmasq has to bind its
	// sockets and write its pidfile.
	dnsmasqStartTimeout = 2 * time.Second
	dnsmasqReadyPoll    = 10 * time.Millisecond
	// dnsmasqStartAttempts bounds how many times a first start that exits
	// before becoming ready is retried before failing engine startup.
	dnsmasqStartAttempts = 3
	dnsmasqRestartMin    = 100 * time.Millisecond
	dnsmasqRestartMax    = 5 * time.Second
)

func InstallDnsmasq(ctx context.Context, name string) error {
	dnsmasqPath, err := exec.LookPath("dnsmasq")
	if err != nil {
		return err
	}

	hostsFile := hostsPath(name)
	if err := createIfNeeded(hostsFile); err != nil {
		return err
	}

	config := dnsmasqConfig{
		Domain:             name + ".local",
		NetworkInterface:   name + "0",
		PidFile:            pidfilePath(name),
		AddnHostsFile:      hostsFile,
		UpstreamResolvFile: upstreamResolvPath,
	}

	dnsmasqConfigFile := dnsmasqConfPath(name)

	if err := writeDnsmasqConfig(dnsmasqConfigFile, config); err != nil {
		return fmt.Errorf("write dnsmasq.conf: %w", err)
	}

	// --log-async keeps dnsmasq answering queries while engine log output is
	// slow or blocked: logging synchronously would block its main loop once
	// the stderr pipe fills.
	return superviseDnsmasq(ctx, dnsmasqPath, []string{
		"--keep-in-foreground",
		"--log-async=100",
		"--log-facility=-",
		"--log-debug",
		"-u", "root",
		"--conf-file=" + dnsmasqConfigFile,
	}, pidfilePath(name))
}

// superviseDnsmasq starts dnsmasq and restarts it if it exits unexpectedly
// while ctx is live, so a failure that used to leave the engine's resolver
// down for the rest of the engine's life recovers on its own.
func superviseDnsmasq(ctx context.Context, dnsmasqPath string, args []string, pidFile string) error {
	logger := slog.Default().With("component", "dnsmasq")
	ready := make(chan error, 1)
	go func() {
		initial := true
		attempts := 0
		backoff := dnsmasqRestartMin
		for {
			if ctx.Err() != nil {
				return
			}

			cmd := exec.CommandContext(ctx,
				dnsmasqPath,
				args...,
			)
			// forward dnsmasq logs to engine logs for debugging
			logWriter := slog.NewLineWriter(logger, slog.LevelDebug)
			cmd.Stdout = logWriter
			cmd.Stderr = logWriter

			if cmd.SysProcAttr == nil {
				cmd.SysProcAttr = &syscall.SysProcAttr{}
			}
			// If the engine dies, dnsmasq should die too
			cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
			// Prevent signals forwarded to the engine's process group from automatically going to dnsmasq.
			// The engine handles signals itself and will kill dnsmasq when/if needed. If we don't do this
			// the engine can receive shutdown signals (SIGTERM/SIGINT/etc.), start a graceful shutdown, but
			// dnsmasq will receive those too and exit immediately, not being around for the engine's
			// graceful shutdown.
			cmd.SysProcAttr.Setpgid = true

			waitErr, err := startDnsmasqProcess(cmd)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				if initial {
					attempts++
					if attempts >= dnsmasqStartAttempts {
						ready <- err
						return
					}
				} else {
					logger.Warn("dnsmasq failed to restart", "error", err)
				}
				if !sleepCtx(ctx, backoff) {
					return
				}
				backoff = min(2*backoff, dnsmasqRestartMax)
				continue
			}

			readyErr := waitDnsmasqReady(ctx, pidFile, cmd.Process.Pid, waitErr)
			if readyErr != nil {
				if ctx.Err() != nil {
					return
				}
				if initial {
					attempts++
					if attempts >= dnsmasqStartAttempts {
						ready <- readyErr
						return
					}
				} else {
					logger.Warn("dnsmasq exited before becoming ready again", "error", readyErr)
				}
				if !sleepCtx(ctx, backoff) {
					return
				}
				backoff = min(2*backoff, dnsmasqRestartMax)
				continue
			}

			if initial {
				initial = false
				ready <- nil
			}
			backoff = dnsmasqRestartMin

			exitErr := <-waitErr
			if ctx.Err() != nil {
				return
			}
			if exitErr != nil {
				logger.Warn("dnsmasq exited unexpectedly; restarting", "error", exitErr)
			} else {
				logger.Warn("dnsmasq exited unexpectedly; restarting")
			}
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = min(2*backoff, dnsmasqRestartMax)
		}
	}()

	select {
	case err := <-ready:
		return err
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// startDnsmasqProcess starts cmd on a thread it stays pinned to while waiting,
// as Pdeathsig requires the thread that started the child to stay alive.
func startDnsmasqProcess(cmd *exec.Cmd) (<-chan error, error) {
	started := make(chan error, 1)
	waitErr := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		if err := cmd.Start(); err != nil {
			started <- fmt.Errorf("start dnsmasq: %w", err)
			return
		}
		started <- nil

		waitErr <- cmd.Wait()
	}()

	if err := <-started; err != nil {
		return nil, err
	}
	return waitErr, nil
}

// waitDnsmasqReady waits until dnsmasq has written pid to pidFile, which it
// does after binding its listening sockets, or until it exits or the timeout
// passes. A process still running at the timeout is taken as ready, as a
// pidfile that cannot be written does not itself mean dnsmasq is not serving.
func waitDnsmasqReady(ctx context.Context, pidFile string, pid int, waitErr <-chan error) error {
	timer := time.NewTimer(dnsmasqStartTimeout)
	defer timer.Stop()
	ticker := time.NewTicker(dnsmasqReadyPoll)
	defer ticker.Stop()
	for {
		if data, err := os.ReadFile(pidFile); err == nil {
			if got, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && got == pid {
				return nil
			}
		}
		select {
		case err := <-waitErr:
			if err == nil {
				return errors.New("dnsmasq exited before becoming ready")
			}
			return fmt.Errorf("dnsmasq exited before becoming ready: %w", err)
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-timer.C:
			return nil
		case <-ticker.C:
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func writeDnsmasqConfig(dnsmasqConfigFile string, config dnsmasqConfig) error {
	if err := os.MkdirAll(filepath.Dir(dnsmasqConfigFile), 0700); err != nil {
		return err
	}

	conf, err := os.OpenFile(dnsmasqConfigFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}

	defer conf.Close()

	tmpl, err := template.New("dnsmasq.conf").Parse(dnsmasqTemplate)
	if err != nil {
		return err
	}

	if err := tmpl.Execute(conf, config); err != nil {
		return err
	}

	return conf.Close()
}

const dnsmasqTemplate = `## WARNING: THIS IS AN AUTOGENERATED FILE
## AND SHOULD NOT BE EDITED MANUALLY AS IT
## LIKELY TO AUTOMATICALLY BE REPLACED.
strict-order
local=/{{.Domain}}/
domain={{.Domain}}
domain-needed
expand-hosts
pid-file={{.PidFile}}
except-interface=lo
interface={{.NetworkInterface}}
addn-hosts={{.AddnHostsFile}}
resolv-file={{.UpstreamResolvFile}}
`

type dnsmasqConfig struct {
	Domain             string
	NetworkInterface   string
	PidFile            string
	AddnHostsFile      string
	UpstreamResolvFile string
}
