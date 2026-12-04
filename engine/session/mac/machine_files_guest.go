package mac

import (
	"context"
	_ "embed"
	"fmt"
	"io"
)

//go:embed worker/machine-files.pl
var machineFilesScript string

// applyMachineFiles runs as the guest login user. VM disposal drops its
// changes. An exclusive SSH lease keeps a journal until reservation reset.
func (g *guest) applyMachineFiles(ctx context.Context, home bool, archive io.Reader) error {
	base := "/"
	if home {
		base = `"$HOME"`
	}
	journal := ""
	if g.config.Provider == "ssh" {
		journal = reservation + "/lease/machine-files"
	}
	// The archive is created by macexec from a Dagger Directory. Extract it
	// into a new directory first so tar never sees existing guest symlinks.
	script := `set -eu
umask 077
stage=$(/usr/bin/mktemp -d /private/tmp/dagger-overlay.XXXXXXXX)
trap '/bin/rm -rf "$stage"' EXIT
/usr/bin/tar -xpf - --no-same-owner -C "$stage"
/bin/cat >/dev/null
/usr/bin/perl -e ` + quote(machineFilesScript) + ` -- apply "$stage" ` + base + " " + quote(journal)
	if journal != "" {
		// A disconnected SSH process can outlive its client. Serialize the
		// complete mutation with rollback, and check ownership inside the lock.
		script = "exec " + argv([]string{"/usr/bin/lockf", "-k", reservation + "/lock", "/bin/sh", "-c", g.leaseScript(script)})
	}
	if _, err := g.run(ctx, script, archive); err != nil {
		return fmt.Errorf("copy files into the Mac guest: %w", err)
	}
	return nil
}
