package mac

import (
	"context"
	"errors"
	"strings"
	"time"

	dagtel "github.com/dagger/otel-go"
	"github.com/gofrs/flock"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func reportsMacVMCountLimit(message string) bool {
	return strings.Contains(message, "The maximum supported number of active virtual machines has been reached") ||
		strings.Contains(message, "The number of virtual machines exceeds the limit")
}

type macCapacityError struct {
	err     error
	holders []string
	cua     *cuaMachines
}

func (e *macCapacityError) Error() string { return e.err.Error() }
func (e *macCapacityError) Unwrap() error { return e.err }

// A joined cleanup failure must be reported even if the boot also ran out of
// capacity. Retrying a failed cleanup can strand another allocation.
func macCapacityFailure(err error) *macCapacityError {
	failure, _ := retryableMacFailure(err).(*macCapacityError)
	return failure
}

func retryableMacFailure(err error) error {
	for err != nil {
		if err == errCuaSSHSetupTimeout {
			return err
		}
		switch e := err.(type) {
		case *macCapacityError:
			return e
		case interface{ Unwrap() []error }:
			causes := e.Unwrap()
			if len(causes) != 1 {
				return nil
			}
			err = causes[0]
		default:
			err = errors.Unwrap(err)
		}
	}
	return nil
}

func acquireMacWhenAvailable(
	ctx context.Context,
	acquire func(context.Context) (*guest, error),
	reclaim func(context.Context) bool,
	occupied func(context.Context, *macCapacityError) bool,
) (*guest, error) {
	nested := len(metadata.ValueFromIncomingContext(ctx, NestedMacAncestorHeader)) != 0
	delay := time.Second
	retriedSSHSetup := false
	retriedNestedCapacity := false
	var probe *cuaMachines
	var waiter *flock.Flock
	defer func() {
		if waiter != nil {
			_ = waiter.Close()
		}
		if probe != nil {
			probe.releaseCapacityProbe()
		}
	}()
	for ctx.Err() == nil {
		g, err := acquire(ctx)
		if probe != nil {
			probe.releaseCapacityProbe()
			probe = nil
		}
		if errors.Is(err, errSharedMacDraining) {
			// The parent command may still hold the draining VM.
			if nested {
				return nil, status.Error(codes.FailedPrecondition, "cannot start a nested Mac command while the shared VM is stopping")
			}
			if err := waitMacRetry(ctx, 100*time.Millisecond); err != nil {
				return nil, err
			}
			continue
		}
		retryable := retryableMacFailure(err)
		if retryable == errCuaSSHSetupTimeout && !retriedSSHSetup {
			retriedSSHSetup = true
			trace.SpanFromContext(ctx).AddEvent("Retry Mac VM after SSH setup timeout")
			continue
		}
		failure, ok := retryable.(*macCapacityError)
		if !ok {
			return g, err
		}
		// Reclaim an idle VM once. Waiting for capacity could block on the parent command.
		if nested {
			if !retriedNestedCapacity && ctx.Err() == nil && reclaim(ctx) {
				retriedNestedCapacity = true
				continue
			}
			return nil, err
		}
		if waiter == nil {
			// Accounting must not prevent allocation.
			waiter, _ = registerCapacityWaiter(ctx)
		}
		probe, err = waitForMacCapacity(ctx, failure, delay, reclaim, occupied)
		if err != nil {
			return nil, err
		}
		delay = min(2*delay, 15*time.Second)
	}
	return nil, ctx.Err()
}

func waitForMacCapacity(
	ctx context.Context,
	failure *macCapacityError,
	delay time.Duration,
	reclaim func(context.Context) bool,
	occupied func(context.Context, *macCapacityError) bool,
) (_ *cuaMachines, rerr error) {
	ctx, span := startSpan(ctx, "Wait for Mac VM capacity", dagtel.Reveal())
	defer endSpan(span, &rerr)
	// Reclaim only when capacity is needed. Poll between attempts so
	// release by another client can unblock us without a local signal.
	if ctx.Err() != nil || reclaim(ctx) {
		return nil, ctx.Err()
	}
	if c := failure.cua; c != nil && c.canCoalesceCapacityProbes() {
		admitted, err := c.waitForCapacityProbe(ctx, reclaim)
		if admitted {
			return c, err
		}
		return nil, err
	}
	for {
		if err := waitMacRetry(ctx, delay); err != nil {
			return nil, err
		}
		if reclaim(ctx) || !occupied(ctx, failure) {
			return nil, ctx.Err()
		}
	}
}

func waitMacRetry(ctx context.Context, delay time.Duration) error {
	select {
	case <-ctx.Done():
	case <-time.After(delay):
	}
	return ctx.Err()
}
