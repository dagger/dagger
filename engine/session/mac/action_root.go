package mac

import (
	"context"
	"fmt"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const scopedRootRule = "/private/etc/sudoers.d/dagger-mac-action"

func actionRootDenied() error {
	return status.Error(codes.PermissionDenied, "enable allowRoot in the trusted Mac configuration to run this action as root")
}

func (m machine) allowsPrivateRoot() bool {
	return m.AllowRoot || m.Provider == "cua" && m.managedDefault
}

func (m machine) usesScopedCuaRoot() bool {
	// A private VM's random password also authorizes provider setup. The
	// lease policy separately controls whether an action may run as root.
	return m.Provider == "cua" && m.privateAction
}

func (g *guest) configureActionRoot(ctx context.Context, root bool) error {
	noRoot := "test ! -e " + quote(scopedRootRule) + " && test ! -L " + quote(scopedRootRule) +
		" && ! /usr/bin/sudo -n -- /usr/bin/true >/dev/null 2>&1"
	if _, err := g.runOnLease(ctx, noRoot, nil); err != nil {
		return fmt.Errorf("verify the private Mac action does not inherit unrestricted passwordless sudo: %w", err)
	}
	if !root {
		return nil
	}
	// The account stays in the admin group, with a random VM password.
	// Authenticate as that account only over the provider's pinned SSH
	// connection. Action processes never receive that password.
	script := "set -eu\numask 077\nprintf '%s\\n' " +
		quote(cuaGuestUser+" ALL=(ALL) NOPASSWD: ALL") + " > " + quote(scopedRootRule) +
		"\n/bin/chmod 0440 " + quote(scopedRootRule) + "\n/usr/sbin/visudo -c >/dev/null"
	if err := g.runPrivateSetup(ctx, script); err != nil {
		return fmt.Errorf("enable root for the private Mac action: %w", err)
	}
	return nil
}

// runPrivateSetup authenticates provider setup on a private VM over its pinned SSH connection.
func (g *guest) runPrivateSetup(ctx context.Context, script string) error {
	password, err := g.scopedCuaPassword()
	if err != nil {
		return err
	}
	cmd := []string{"/usr/bin/sudo", "-S", "-k", "-p", "", "--", "/bin/sh", "-c", script}
	_, err = g.runOnLease(ctx, argv(cmd), strings.NewReader(password))
	return err
}

func (g *guest) revokeActionRoot(ctx context.Context) error {
	cmd := "set -eu\n/usr/bin/sudo -n -- /bin/rm -f " + quote(scopedRootRule) + "\n/usr/bin/sudo -K"
	if _, err := g.runOnLease(ctx, cmd, nil); err != nil {
		return fmt.Errorf("remove temporary private Mac root permission: %w", err)
	}
	return g.configureActionRoot(ctx, false)
}
