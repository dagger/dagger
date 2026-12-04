package mac

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func (g *guest) installCuaWorker(ctx context.Context, host *cuaBootstrap) (rerr error) {
	ctx, span := startSpan(ctx, "Install Cua Mac worker")
	defer endSpan(span, &rerr)

	a := g.cuaAllocation
	// Separate pins from other CLI versions, which can use this cache at
	// the same time. The installer also checks every executable on reuse.
	digest := sha256.Sum256([]byte(installWorker))
	cache := filepath.Join(a.fleet.dir, "workers", fmt.Sprintf("%x", digest))
	if err := makePrivateCuaDir(cache); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(host.setupDir(a.name), "dagger-worker-")
	if err != nil {
		return fmt.Errorf("stage Cua Mac worker in the VM setup share: %w", err)
	}
	defer func() { rerr = errors.Join(rerr, os.RemoveAll(stage)) }()
	// The share's host parent is private. Give the guest build user read
	// access even if its numerical UID differs from the host's.
	if err := os.Chmod(stage, 0755); err != nil {
		return err
	}
	lock, err := lockCua(ctx, filepath.Join(cache, "install.lock"))
	if err != nil {
		return err
	}
	_, err = run(ctx, strings.NewReader(installWorker), "/usr/bin/env", "PATH=/usr/bin:/bin:/usr/sbin:/sbin",
		"/bin/sh", "-s", "--", cache, "", stage)
	if err := errors.Join(err, lock.Close()); err != nil {
		return fmt.Errorf("cache Cua Mac worker on the host: %w", err)
	}

	const installFromShare = `
for source_dir do
  if [ -d "$source_dir" ]; then
    exec /bin/sh -s -- "" "$source_dir"
  fi
done
printf '%s\n' 'Cua Mac worker files are missing from the setup share' >&2
exit 1
`
	name := filepath.Base(stage)
	command := argv([]string{"/bin/sh", "-c", installFromShare, "--",
		"/Volumes/My Shared Files/setup/" + name, "/Volumes/My Shared Files/" + name})
	if _, err := g.run(ctx, command, strings.NewReader(installWorker)); err != nil {
		return fmt.Errorf("install Cua Mac worker from the setup share: %w", err)
	}
	return nil
}
