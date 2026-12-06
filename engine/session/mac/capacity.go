package mac

import (
	"context"
	"errors"
	"strings"
	"time"
)

func reportsMacVMCountLimit(message string) bool {
	return strings.Contains(message, "The maximum supported number of active virtual machines has been reached") ||
		strings.Contains(message, "The number of virtual machines exceeds the limit")
}

type macCapacityError struct {
	err     error
	holders []string
}

func (e *macCapacityError) Error() string { return e.err.Error() }
func (e *macCapacityError) Unwrap() error { return e.err }

// A joined cleanup failure must be reported even if the boot also ran out of
// capacity. Retrying a failed cleanup can strand another allocation.
func macCapacityFailure(err error) *macCapacityError {
	for err != nil {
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
	delay := time.Second
	for ctx.Err() == nil {
		g, err := acquire(ctx)
		if errors.Is(err, errSharedMacDraining) {
			if err := waitMacRetry(ctx, 100*time.Millisecond); err != nil {
				return nil, err
			}
			continue
		}
		failure := macCapacityFailure(err)
		if failure == nil {
			return g, err
		}
		if err := waitForMacCapacity(ctx, failure, delay, reclaim, occupied); err != nil {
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
) (rerr error) {
	ctx, span := startSpan(ctx, "Wait for Mac guest capacity")
	defer endSpan(span, &rerr)
	// Reclaim only when capacity is needed. Poll between attempts so
	// release by another client can unblock us without a local signal.
	if ctx.Err() != nil || reclaim(ctx) {
		return ctx.Err()
	}
	for {
		if err := waitMacRetry(ctx, delay); err != nil {
			return err
		}
		if reclaim(ctx) || !occupied(ctx, failure) {
			return ctx.Err()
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
