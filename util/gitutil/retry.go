package gitutil

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

// RetryConnection runs op again after a failure to reach the git host, with
// bounded backoff: a transient resolver or connection failure should not fail
// the call when the next attempt can succeed.
//
// remote names the remote in logs and must be redacted, as it may contain
// credentials.
func RetryConnection(ctx context.Context, remote string, op func(context.Context) error) error {
	const maxAttempts = 4
	backoff := 250 * time.Millisecond
	for attempt := 1; ; attempt++ {
		err := op(ctx)
		if err == nil || !IsConnectionError(err) || attempt >= maxAttempts || ctx.Err() != nil {
			return err
		}
		slog.WarnContext(ctx, "git remote unreachable; retrying",
			"remote", remote, "attempt", attempt, "backoff", backoff, "error", err)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%w: %w", context.Cause(ctx), err)
		case <-timer.C:
		}
		backoff = min(2*backoff, 5*time.Second)
	}
}
