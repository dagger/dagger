package daggercmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/engine/client"
	"github.com/spf13/cobra"
)

func newMacCommand() *cobra.Command {
	desktop := &cobra.Command{
		Use:   "desktop",
		Short: "Open a Mac desktop in Screen Sharing",
		Long:  "On a macOS client, open the VM in Screen Sharing through a local VNC tunnel. Press Ctrl+C to close the tunnel and release the desktop.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if runtime.GOOS != "darwin" {
				return errors.New("run this command on macOS")
			}
			return openMacDesktop(cmd)
		},
	}
	setCommandCapabilities(desktop, mayCallEngine, mayRenderPipeline)
	cmd := &cobra.Command{Use: "mac", Short: "Use a native Mac", GroupID: "toolbox"}
	cmd.AddCommand(desktop, newMacSetupCommand(), newMachinePSCommand())
	return cmd
}

func newMacSetupCommand() *cobra.Command {
	var version string
	cmd := &cobra.Command{
		Use:     "setup",
		Short:   "Prepare and test a macOS VM on this Mac",
		Long:    "Run this command on the Mac that will provide VMs. To install Xcode in the VM, specify its version and review the license in an interactive terminal.",
		Example: "  dagger mac setup\n  dagger mac setup --xcode 16.4",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if os.Getenv("DAGGER_MAC_HOST") != "" {
				return errors.New("run setup on the Mac that provides VMs with DAGGER_MAC_HOST unset")
			}
			if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" || client.NestedSession() {
				return errors.New("run setup directly on an Apple silicon Mac")
			}
			if cmd.Flags().Changed("xcode") && strings.TrimSpace(version) == "" {
				return errors.New("specify an Xcode version, for example --xcode 16.4")
			}
			return withMachineEngine(cmd, func(ctx context.Context, dag *dagger.Client) error {
				out, err := checkMacSetup(ctx, core.NewQuery(dag), version)
				if err != nil {
					return err
				}
				_, err = fmt.Fprintln(cmd.OutOrStdout(), strings.TrimSpace(out))
				return err
			})
		},
	}
	cmd.Flags().StringVar(&version, "xcode", "", "Install and verify this Xcode version in the VM")
	setCommandCapabilities(cmd, mayCallEngine, mayRenderPipeline)
	return cmd
}

func checkMacSetup(ctx context.Context, dag *core.Query, version string) (string, error) {
	args := []string{"/usr/bin/sw_vers"}
	if version != "" {
		args = []string{"/usr/bin/xcodebuild", "-version"}
	}
	// A cached command result cannot verify that the provider is ready on this Mac.
	return dag.Mac(core.MacOpts{XcodeVersion: version}).WithExec(args, core.MacContainerWithExecOpts{
		NoCache: true, DisableDaggerInDagger: true,
	}).Stdout(ctx)
}

func openMacDesktop(cmd *cobra.Command) error {
	type credentials struct {
		username string
		password []byte
		err      error
	}
	ready := make(chan credentials, 1)
	defer func() {
		select {
		case login := <-ready:
			clear(login.password)
		default:
		}
	}()
	return withEngine(cmd.Context(), client.Params{
		SkipWorkspaceModules: true,
		DesktopCredentials: func(username string, password []byte, err error) {
			select {
			case ready <- credentials{username, password, err}:
			default:
				clear(password)
			}
		},
	}, func(ctx context.Context, ec *client.Client) error {
		dag := core.NewQuery(ec.Dagger())
		desktop := dag.Mac().Desktop().WithTCPPort("vnc", 0)
		tunnel, err := dag.Host().Tunnel(desktop).Start(ctx)
		if err != nil {
			return err
		}
		endpoint, err := tunnel.Address(ctx, "vnc")
		if err != nil {
			return err
		}
		var login credentials
		select {
		case login = <-ready:
		default:
		}
		defer clear(login.password)

		target, err := macDesktopURL(endpoint, login.username)
		if err != nil {
			return err
		}
		var clipboardChange string
		if len(login.password) != 0 {
			clipboardChange, err = copyMacDesktopPassword(ctx, login.password)
			clear(login.password)
			if err != nil {
				return err
			}
			defer func() { clearMacDesktopPassword(clipboardChange) }()
		}
		if err := exec.CommandContext(ctx, "/usr/bin/open", "-b", "com.apple.ScreenSharing", target).Run(); err != nil {
			return fmt.Errorf("open Screen Sharing: %w", err)
		}
		switch {
		case clipboardChange != "":
			fmt.Fprintln(cmd.OutOrStdout(), "Paste the Mac password into Screen Sharing within 90 seconds.")
		case login.err != nil && !errors.Is(login.err, os.ErrNotExist):
			fmt.Fprintf(cmd.ErrOrStderr(), "Could not read the local Mac login: %v\n", login.err)
		default:
			fmt.Fprintln(cmd.OutOrStdout(), "Enter the Mac login in Screen Sharing.")
		}
		fmt.Fprintln(cmd.OutOrStdout(), "Press Ctrl+C to close the tunnel and release the Mac.")
		if clipboardChange != "" {
			timer := time.NewTimer(90 * time.Second)
			defer timer.Stop()
			select {
			case <-timer.C:
				clearMacDesktopPassword(clipboardChange)
				clipboardChange = ""
			case <-ctx.Done():
			}
		}
		<-ctx.Done()
		return nil
	})
}

func macDesktopURL(endpoint, username string) (string, error) {
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil || host != "127.0.0.1" {
		return "", errors.New("the Mac desktop tunnel must use an IPv4 loopback address")
	}
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil || number == 0 {
		return "", errors.New("the Mac desktop tunnel must use a valid port")
	}
	target := url.URL{Scheme: "vnc", Host: endpoint}
	if username != "" {
		target.User = url.User(username)
	}
	return target.String(), nil
}

//nolint:gosec // The script takes its input through stdin. It contains no password.
const copyDesktopPasswordScript = `
ObjC.import('AppKit')
const board = $.NSPasteboard.generalPasteboard
const data = $.NSFileHandle.fileHandleWithStandardInput.readDataToEndOfFile
const item = $.NSPasteboardItem.alloc.init
item.setDataForType(data, $.NSPasteboardTypeString)
item.setDataForType($.NSData.data, 'org.nspasteboard.ConcealedType')
item.setDataForType($.NSData.data, 'org.nspasteboard.TransientType')
const count = board.clearContents
if (!board.writeObjects($.NSArray.arrayWithObject(item))) throw Error('Cannot copy the Mac password')
String(count)
`

func copyMacDesktopPassword(ctx context.Context, password []byte) (string, error) {
	cmd := exec.CommandContext(ctx, "/usr/bin/osascript", "-l", "JavaScript", "-e", copyDesktopPasswordScript)
	cmd.Stdin = bytes.NewReader(password)
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("copy the Mac password: %w", err)
	}
	count := strings.TrimSpace(string(output))
	if _, err := strconv.ParseUint(count, 10, 64); err != nil {
		return "", errors.New("cannot identify the Mac password on the clipboard")
	}
	return count, nil
}

//nolint:gosec // The script takes its input through stdin. It contains no password.
const clearDesktopPasswordScript = `
ObjC.import('AppKit')
function run(args) {
	const board = $.NSPasteboard.generalPasteboard
	if (String(board.changeCount) === args[0]) board.clearContents
}
`

func clearMacDesktopPassword(count string) {
	if count == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = exec.CommandContext(ctx, "/usr/bin/osascript", "-l", "JavaScript", "-e", clearDesktopPasswordScript, count).Run()
}
