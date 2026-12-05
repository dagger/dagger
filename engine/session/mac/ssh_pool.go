package mac

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// Keep reservations across client disconnects and guest reboots. The short
// lockf lock serializes updates; the reservation remains until reset succeeds.
const reservation = "/Users/Shared/.dagger-mac-leases"

const sshPoolBusy = 75
const sshPoolQuarantined = 76
const sshPoolDraining = 77

const acquireReservation = `
[ ! -f "$pool/cancelled/$id" ] || exit 76
if [ -d "$pool/lease" ]; then
    [ -f "$pool/lease/ready" ] || exit 76
    [ ! -e "$pool/lease/draining" ] || exit 75
    [ -n "$sharing" ] && [ "$sharing" = "$(cat "$pool/lease/sharing")" ] || exit 75
else
    mkdir "$pool/lease"
    mkdir "$pool/lease/active" "$pool/lease/workspaces"
    printf '%s\n' "$sharing" > "$pool/lease/sharing"
    reset_and_verify || exit 76
    touch "$pool/lease/ready"
fi
touch "$pool/lease/workspaces/$id"
touch "$pool/lease/active/$id"
if [ -n "$owner_trace" ]; then
    (printf '%s\n' "$owner_trace" > "$pool/lease/active/$id") 2>/dev/null || :
fi
`

const releaseReservation = `
[ -f "$pool/lease/active/$id" ] || exit 0
# Closing a tunnel does not prove that its workspace processes stopped. Stop
# accepting new tenants until the last lease can reset the entire machine.
touch "$pool/lease/draining"
set -- "$pool"/lease/active/*
if [ "$#" -gt 1 ]; then
    rm "$pool/lease/active/$id"
    exit 0
fi
rm -f "$pool/lease/ready"
if [ -d "$pool/lease/machine-files" ]; then
    restore_machine_files || exit 76
fi
reset_and_verify || exit 76
for workspace in "$pool"/lease/workspaces/*; do
    id=${workspace##*/}
    case "$id" in
        ''|*[!A-Z2-7]*) exit 76 ;;
    esac
    rm -rf "$work_prefix$id"
done
rm -r "$pool/lease"
`

const cancelReservation = `
mkdir -p "$pool/cancelled"
touch "$pool/cancelled/$id"
` + releaseReservation

const confirmReservationRelease = `
[ -f "$pool/lease/workspaces/$id" ] || exit 0
[ -f "$pool/lease/ready" ] || exit 76
exit 77
`

func (g *guest) updateReservation(ctx context.Context, shared, script string) (rerr error) {
	ctx, span := startSpan(ctx, "Update SSH Mac reservation")
	defer endSpan(span, &rerr)
	const init = `
set -eu
umask 077
pool=$1
shift
mkdir "$pool" 2>/dev/null || test -d "$pool"
test ! -L "$pool" && test -O "$pool"
exec /usr/bin/lockf -k -t 0 "$pool/lock" /bin/sh -s -- "$pool" "$@"
`
	body := reservationScript(argv(g.config.Reset), g.config.verifyScript(), script)
	output, err := g.run(ctx, argv([]string{"/bin/sh", "-c", init, "mac-reservation", reservation, g.id, shared, "/private/tmp/dagger-mac-", ownerTraceID(ctx)}), strings.NewReader(body))
	traceSSHReset(ctx, output)
	return err
}

const resetChecks = `
stamp() {
    /usr/bin/perl -MTime::HiRes=clock_gettime,CLOCK_MONOTONIC -e 'printf "%.0f", clock_gettime(CLOCK_MONOTONIC)*1000'
}
observe() {
    step=$1
    shift
    start=$(stamp) || start=
    result=0
    "$@" || result=$?
    end=$(stamp) || end=
    if [ -n "$start" ] && [ -n "$end" ]; then
        printf '\nDAGGER_MAC_TIMING %s %s %s %s\n' "$step" "$start" "$end" "$result"
    fi
    return "$result"
}
reset_and_verify() {
    observe reset reset_mac && observe verify verify_mac
}
`

func reservationScript(reset, verify, operation string) string {
	return "set -eu\numask 077\npool=$1\nid=$2\nsharing=$3\nwork_prefix=$4\nowner_trace=${5:-}\n" +
		"reset_mac() {\n" + reset + "\n}\n" +
		"verify_mac() {\n" + verify + "\n}\n" +
		"restore_machine_files() { /usr/bin/perl -e " + quote(machineFilesScript) + " -- restore '' '' \"$pool/lease/machine-files\"; }\n" +
		resetChecks + operation
}

func traceSSHReset(ctx context.Context, output string) {
	parent := trace.SpanFromContext(ctx)
	if !parent.IsRecording() {
		return
	}
	type measurement struct {
		name       string
		start, end int64
		failed     bool
	}
	var stages []measurement
	for line := range strings.SplitSeq(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 5 || fields[0] != "DAGGER_MAC_TIMING" {
			continue
		}
		var name string
		switch fields[1] {
		case "reset":
			name = "Reset SSH Mac"
		case "verify":
			name = "Verify SSH Mac"
		default:
			continue
		}
		start, errStart := strconv.ParseInt(fields[2], 10, 64)
		end, errEnd := strconv.ParseInt(fields[3], 10, 64)
		if errStart == nil && errEnd == nil && start <= end {
			stages = append(stages, measurement{name, start, end, fields[4] != "0"})
		}
	}
	if len(stages) == 0 {
		return
	}
	// Keep the durations from the Mac. Anchor its monotonic measurements
	// to a client-side timestamp so the trace does not require clock sync.
	now := time.Now()
	guestEnd := stages[len(stages)-1].end
	tracer := parent.TracerProvider().Tracer(instrumentationLibrary)
	for _, stage := range stages {
		start := now.Add(time.Duration(stage.start-guestEnd) * time.Millisecond)
		end := now.Add(time.Duration(stage.end-guestEnd) * time.Millisecond)
		_, span := tracer.Start(ctx, stage.name, trace.WithTimestamp(start))
		if stage.failed {
			span.SetStatus(codes.Error, "guest check failed")
		}
		span.End(trace.WithTimestamp(end))
	}
}

func (g *guest) leaseScript(script string) string {
	if g.parent != nil {
		return g.parent.leaseScript(script)
	}
	if g.vm == "" {
		// A delayed SSH command must still own a lease when it starts.
		active := reservation + "/lease/active/" + g.id
		return "test -f " + quote(active) + " || exit 75\n" + script
	}
	return script
}

func (g *guest) runOnLease(ctx context.Context, script string, input io.Reader) (string, error) {
	return g.run(ctx, g.leaseScript(script), input)
}

func (m machine) reserve(ctx context.Context, environment string, exclusive bool) (_ *guest, rerr error) {
	ctx, span := startSpan(ctx, "Claim SSH Mac")
	defer endSpan(span, &rerr)
	attempts := 0
	defer func() { span.SetAttributes(attribute.Int("dagger.mac.claim_attempts", attempts)) }()
	shared := ""
	if !exclusive && m.TrustDomain != "" {
		shared = environment
	}
	for {
		var failures []error
		busy := false
		for _, addr := range m.Endpoints {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			g := newGuest(m)
			g.endpoint = addr
			attempts++
			err := g.updateReservation(ctx, shared, acquireReservation)
			if err == nil {
				return g, nil
			}
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				switch exit.ExitCode() {
				case sshPoolBusy:
					busy = true
					continue
				case sshPoolQuarantined:
					failures = append(failures, fmt.Errorf("quarantined Mac after reset or verification failed: %w", err))
					continue
				}
			}
			// An interrupted connection can lose the reservation reply after
			// publishing the owner. Release only if our token is present.
			failures = append(failures, errors.Join(err, g.retireReservation(ctx, cancelReservation)))
		}
		if !busy {
			return nil, fmt.Errorf("no available Mac in pool: %w", errors.Join(failures...))
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (g *guest) releaseReservation(parent context.Context) error {
	if err := g.retireReservation(parent, releaseReservation); err != nil {
		return err
	}
	// A successful release means a verified reset completed. While shared
	// tenants drain, other releases can still take the reservation lock.
	if g.config.TrustDomain == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 35*time.Minute)
	defer cancel()
	for {
		err := g.updateReservation(ctx, "", confirmReservationRelease)
		if err == nil {
			return nil
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != sshPoolDraining && exit.ExitCode() != sshPoolBusy {
			return fmt.Errorf("verify SSH Mac release: %w", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for shared SSH Mac cleanup: %w", ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

func (g *guest) retireReservation(parent context.Context, operation string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 3*time.Minute)
	defer cancel()
	for {
		err := g.updateReservation(ctx, "", operation)
		if err == nil {
			return nil
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != sshPoolBusy {
			return fmt.Errorf("quarantined Mac after cleanup failed: %w", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out releasing the Mac reservation: %w", ctx.Err())
		case <-time.After(time.Second):
		}
	}
}
