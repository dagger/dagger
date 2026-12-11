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

	dagtel "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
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
	if err := g.provisionSharedWorkerAccounts(ctx); err != nil {
		return err
	}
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

func (g *guest) provisionSharedWorkerAccounts(ctx context.Context) (rerr error) {
	ctx, span := startSpan(ctx, "Create shared Mac slot accounts", dagtel.Internal())
	defer endSpan(span, &rerr)
	span.SetAttributes(attribute.Int("dagger.mac.worker.slots", sharedWorkerSlots))
	_, err := g.runSharedContainerSetup(ctx, []string{"/usr/bin/lockf", "-k", sharedContainerUsersLock, "/bin/sh", "-c",
		createSharedWorkerAccounts, "mac-worker-accounts", strconv.Itoa(sharedWorkerSlots), sharedGuestWorkerRoot})
	if err != nil {
		return fmt.Errorf("create shared Mac slot accounts: %w", err)
	}
	return nil
}

func (g *guest) startPersistentWorker(ctx context.Context) (rerr error) {
	ctx, span := startSpan(ctx, "Acquire shared Mac runner slot", dagtel.Internal())
	defer endSpan(span, &rerr)
	var wait trace.Span
	defer func() {
		if wait != nil {
			endSpan(wait, &rerr)
		}
	}()
	// An interrupted open can create a lease even if its response is lost.
	// Cleanup must contact the gate from this point onward.
	g.sharedContainer.workerOpened = true
	for {
		g.sharedContainer.workerBusy = false
		response, err := g.sharedWorkerControl(ctx, "open")
		if err == nil {
			if wait != nil {
				wait.End()
				wait = nil
			}
			slot, err := parseSharedWorkerSlot(response)
			if err != nil {
				return err
			}
			g.sharedContainer.workerSlot = slot
			g.sharedContainer.name = sharedWorkerAccount(slot)
			span.SetAttributes(attribute.String("dagger.mac.worker.slot", slot),
				attribute.String("dagger.mac.worker.account", g.sharedContainer.name))
			_, address, ok := strings.Cut(g.providerEndpoint(), "@")
			if !ok || address == "" {
				return errors.New("invalid shared Mac VM SSH endpoint")
			}
			g.endpoint = "ssh://" + g.sharedContainer.name + "@" + address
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
		if wait == nil {
			_, wait = startSpan(ctx, "Wait for Mac runner slot", dagtel.Reveal())
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func parseSharedWorkerSlot(response string) (string, error) {
	// SSH can print a multiplexing diagnostic alongside a valid response.
	slot := ""
	for line := range strings.SplitSeq(response, "\n") {
		value, found := strings.CutPrefix(line, sharedWorkerSlotResult)
		if !found {
			continue
		}
		idx, err := strconv.Atoi(value)
		if slot != "" || err != nil || idx < 0 || idx >= sharedWorkerSlots || strconv.Itoa(idx) != value {
			return "", errors.New("invalid shared Mac runner slot")
		}
		slot = value
	}
	if slot == "" {
		return "", errors.New("missing shared Mac runner slot")
	}
	return slot, nil
}

func (g *guest) sharedWorkerControl(ctx context.Context, action string) (string, error) {
	request := sharedWorkerControl{Action: action, ID: g.id, Retire: action == "drain" && g.sharedContainer.retire}
	if action == "open" {
		request.Workspace = g.sharedContainer.root
		request.PublicKey = g.sharedContainer.publicKey
	}
	data, err := json.Marshal(request)
	if err != nil {
		return "", err
	}
	command := []string{path.Join(sharedContainerWorkerDir, "dagger"), "internal-mac-worker-control",
		sharedGuestWorkerRoot, string(data)}
	return g.runSharedContainerSetup(ctx, command)
}
