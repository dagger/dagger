package mac

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const sharedGuestWorkerRoot = sharedContainerWorkerDir + "/shared"

//go:embed worker/shared-cluster.libsonnet
var sharedWorkerCluster string

//go:embed worker/start-shared.sh
var startSharedWorker string

func (g *guest) installSharedWorkerGate(ctx context.Context) (rerr error) {
	cli, err := nestedCLI()
	if err != nil {
		return err
	}
	stage := g.dir + "-worker-cli"
	if _, err := g.runOnProviderLease(ctx, "umask 077; set -C; /bin/cat > "+quote(stage), io.NewSectionReader(cli.file, 0, cli.size)); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		_, err := g.runOnProviderLease(cleanup, "/bin/rm -f -- "+quote(stage), nil)
		rerr = errors.Join(rerr, err)
	}()
	const script = `
set -eu
umask 022
src=$1
worker=$2
digest=$3
test "$(/usr/bin/shasum -a 256 "$src" | /usr/bin/awk '{print $1}')" = "$digest"
/usr/bin/install -o root -g wheel -m 0555 "$src" "$worker/dagger"
test "$(/usr/bin/shasum -a 256 "$worker/dagger" | /usr/bin/awk '{print $1}')" = "$digest"
/bin/cat > "$worker/cluster.libsonnet" <<'DAGGER_CLUSTER'
`
	config := script + cluster + "\nDAGGER_CLUSTER\n" +
		"/bin/cat > \"$worker/shared-cluster.libsonnet\" <<'DAGGER_SHARED_CLUSTER'\n" + sharedWorkerCluster + "\nDAGGER_SHARED_CLUSTER\n" +
		"/bin/cat > \"$worker/start-shared.sh\" <<'DAGGER_SHARED_START'\n" + startSharedWorker + "\nDAGGER_SHARED_START\n"
	_, err = g.runSharedContainerSetup(ctx, []string{"/bin/sh", "-c", config, "mac-worker", stage, sharedContainerWorkerDir, cli.digest})
	return err
}

func (g *guest) startSharedWorkerServices(ctx context.Context, state string) error {
	casMiB := g.config.CASSizeMiB
	if casMiB == 0 {
		casMiB = 4096
	}
	start := []string{"/usr/bin/env",
		"DAGGER_MAC_SHARED_WORKER=" + sharedGuestWorkerRoot, "DAGGER_MAC_SHARED_SLOTS=" + strconv.Itoa(sharedWorkerSlots),
		"DAGGER_MAC_CAS_MIB=" + strconv.FormatUint(uint64(casMiB), 10), "MAC_STATE=" + state,
		"/bin/sh", path.Join(sharedContainerWorkerDir, "start-shared.sh"), sharedContainerWorkerDir}
	if _, err := g.runSharedContainerSetup(ctx, start); err != nil {
		return fmt.Errorf("start shared Mac Buildbarn services: %w", err)
	}
	return nil
}

func (g *guest) startPersistentWorker(ctx context.Context) error {
	// An interrupted open can create a lease even if its response is lost.
	// Cleanup must contact the gate from this point onward.
	g.sharedContainer.workerOpened = true
	for {
		g.sharedContainer.workerBusy = false
		slot, err := g.sharedWorkerControl(ctx, "open")
		if err == nil {
			idx, err := strconv.Atoi(slot)
			if err != nil || idx < 0 || idx >= sharedWorkerSlots || strconv.Itoa(idx) != slot {
				return errors.New("invalid shared Mac runner slot")
			}
			g.sharedContainer.workerSlot = slot
			api := path.Join(sharedGuestWorkerRoot, "admin", "api")
			return g.openTunnelAt(ctx, g.providerEndpoint(), api)
		}
		if !strings.Contains(err.Error(), "all shared Mac runner slots are occupied") {
			return err
		}
		g.sharedContainer.workerBusy = true
		if len(metadata.ValueFromIncomingContext(ctx, NestedMacAncestorHeader)) != 0 {
			return status.Error(codes.FailedPrecondition, "no shared Mac runner slot is available for a nested action")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (g *guest) sharedWorkerControl(ctx context.Context, action string) (string, error) {
	request, err := json.Marshal(sharedWorkerControl{Action: action, ID: g.id})
	if err != nil {
		return "", err
	}
	command := []string{path.Join(sharedContainerWorkerDir, "dagger"), "internal-mac-worker-control",
		sharedGuestWorkerRoot, string(request)}
	key := "/private/var/db/dagger-mac-ssh/" + g.sharedContainer.name
	switch action {
	case "open":
		// An open that arrives after revocation must leave the slot untouched.
		command = append([]string{"/usr/bin/lockf", "-k", sharedContainerUsersLock, "/bin/sh", "-c",
			`test -f "$1" || exit 75; shift; exec "$@"`, "mac-worker", key}, command...)
	case "drain":
		// Revoke access under the account lock, then let the gate drain while
		// unrelated leases create and remove their own accounts.
		command = append([]string{"/bin/sh", "-c",
			`/usr/bin/lockf -k "$1" /bin/rm -f -- "$2" || exit; shift 2; exec "$@"`,
			"mac-worker", sharedContainerUsersLock, key}, command...)
	}
	return g.runSharedContainerSetup(ctx, command)
}
