package mac

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Only the VM host can select the installers and authorize setup. The
// engine sees the environment identity, never a host path or installer.
type xcodeSetup struct {
	Archive, ArchiveSHA256                   string
	SimulatorRuntime, SimulatorRuntimeSHA256 string
	LicenseAccepted                          bool
}

func (x *xcodeSetup) validate() error {
	if !x.LicenseAccepted {
		return errors.New("the VM host must authorize Xcode license acceptance in machines.xcode before setup")
	}
	if !filepath.IsAbs(x.Archive) || !validMacFileDigest(x.ArchiveSHA256) {
		return errors.New("configure an absolute Xcode .xip path and its SHA-256 in machines.xcode")
	}
	if x.SimulatorRuntime != "" || x.SimulatorRuntimeSHA256 != "" {
		if !filepath.IsAbs(x.SimulatorRuntime) || !validMacFileDigest(x.SimulatorRuntimeSHA256) {
			return errors.New("configure an absolute simulator runtime .dmg path and its SHA-256 in machines.xcode")
		}
	}
	return nil
}

// Keep installation separate from the command cache. A CLI upgrade can
// replace the worker in a fork without repeating a multi-gigabyte install.
func (c *cuaMachines) bootXcode(ctx context.Context, m machine, name string, dedicated bool) (*guest, error) {
	catalog, err := openActionStateCatalog("cua")
	if err != nil {
		return nil, err
	}
	key := "recipe-" + actionStateHash(m.Image, m.Revision, m.XcodeVersion, m.XcodeBuild,
		fmt.Sprint(m.CPUs), fmt.Sprint(m.MemoryMiB), configureCuaSSH)
	guard := catalog.lock(key)
	if err := lockSnapshot(ctx, guard, false); err != nil {
		return nil, errors.Join(err, guard.Close())
	}
	entry, err := catalog.read(key)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, errors.Join(err, guard.Close())
	}
	ref, pin, err := lockCapturedActionState(ctx, m, key, entry.ID, false)
	if status.Code(err) == codes.NotFound {
		entry.ID, err = c.prepareXcode(ctx, m, catalog, key)
		if err == nil {
			ref, pin, err = lockCapturedActionState(ctx, m, key, entry.ID, false)
		}
	}
	if pin != nil {
		defer pin.Close()
	}
	// Other requests may fork the same immutable checkpoint in parallel.
	if err := errors.Join(err, guard.Close()); err != nil {
		return nil, err
	}
	return c.forkActionState(ctx, m, entry.ID, name, ref.catalog, dedicated)
}

func (c *cuaMachines) prepareXcode(ctx context.Context, base machine, catalog snapshotCatalog, key string) (string, error) {
	if base.Xcode.Archive == "" {
		setup, err := c.downloadXcode(ctx, base.XcodeVersion)
		if err != nil {
			return "", err
		}
		base.Xcode = setup
	}
	// Capture before any user command runs. No privileges from a pending
	// command belong to this checkpoint.
	base.privateAction, base.sharedContainer, base.sharedWorker = true, false, false
	base.actionStateRoot = false
	g, err := c.bootBase(ctx, base, cuaGuestPrefix+strings.ToLower(rand.Text()), true)
	if err != nil {
		return "", err
	}
	state, err := captureCuaActionState(ctx, g, key)
	if err != nil {
		return "", errors.Join(err, g.release(ctx))
	}
	err = completeMachineCommit(
		func() error { return g.release(ctx) },
		func() error { return catalog.write(key, durableState{ID: state.Id, Ready: true}) },
		func() error { return discardActionState(ctx, g, state.Id) },
	)
	return state.Id, err
}

func (g *guest) installXcode(ctx context.Context, host *cuaBootstrap) (rerr error) {
	ctx, span := startSpan(ctx, "Install Xcode "+g.config.XcodeVersion)
	defer endSpan(span, &rerr)
	terminalProvisioningStage(ctx, "Preparing Xcode "+g.config.XcodeVersion)
	x := g.config.Xcode
	if err := x.validate(); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(host.setupDir(g.vm), "dagger-xcode-")
	if err != nil {
		return err
	}
	defer func() { rerr = errors.Join(rerr, os.RemoveAll(stage)) }()
	if err := os.Chmod(stage, 0755); err != nil {
		return err
	}
	if err := stageXcodeFile(ctx, stage, "Xcode.xip", x.Archive, x.ArchiveSHA256); err != nil {
		return err
	}
	if x.SimulatorRuntime != "" {
		if err := stageXcodeFile(ctx, stage, "iOS.dmg", x.SimulatorRuntime, x.SimulatorRuntimeSHA256); err != nil {
			return err
		}
	}
	setup := fmt.Sprintf("stage=%s\nsimulator=%t\n", quote(filepath.Base(stage)), x.SimulatorRuntime != "")
	if err := g.runPrivateSetup(ctx, setup+installXcodeScript); err != nil {
		return fmt.Errorf("install Xcode in the Mac VM: %w", err)
	}
	if x.SimulatorRuntime != "" {
		// Check availability as the account that will run the tests.
		if _, err := g.run(ctx, `/usr/bin/xcrun simctl list runtimes available | /usr/bin/grep -q '^iOS '`, nil); err != nil {
			return fmt.Errorf("no available iOS runtime after Xcode setup: %w", err)
		}
	}
	return nil
}

func stageXcodeFile(ctx context.Context, dir, name, src, expected string) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open %s on the VM host: %w", name, err)
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("expected a regular file for %s", name)
	}
	out, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	hash := sha256.New()
	stop := context.AfterFunc(ctx, func() { _ = in.Close() })
	defer stop()
	_, err = io.Copy(io.MultiWriter(out, hash), in)
	if err := errors.Join(ctx.Err(), err, out.Close()); err != nil {
		return err
	}
	if fmt.Sprintf("%x", hash.Sum(nil)) != expected {
		return fmt.Errorf("SHA-256 mismatch for %s on the VM host", name)
	}
	return nil
}

const installXcodeScript = `
set -eu
share="/Volumes/My Shared Files/setup/$stage"
if [ ! -d "$share" ]; then share="/Volumes/My Shared Files/$stage"; fi
cd /Applications
/usr/bin/xip --expand "$share/Xcode.xip"
/usr/bin/codesign --verify -R='anchor apple and identifier "com.apple.dt.Xcode"' /Applications/Xcode.app
/usr/bin/xcode-select --switch /Applications/Xcode.app/Contents/Developer
/usr/bin/xcodebuild -license accept
/usr/bin/xcodebuild -runFirstLaunch
if [ "$simulator" = true ]; then
  /usr/bin/xcodebuild -importPlatform "$share/iOS.dmg"
fi
`
