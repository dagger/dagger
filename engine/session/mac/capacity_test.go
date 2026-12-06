package mac

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestMacCapacityRetryReportsOtherFailures(t *testing.T) {
	dir := t.TempDir()
	started := time.Now()
	const name = "dagger-aaaaaaaaaaaaaaaaaaaaaaaaaa"
	capacity := cuaBootFailure(dir, name, started, status.Error(codes.Internal, "this Mac is already running its limit of macOS VMs"))
	diskLimit := status.Error(codes.ResourceExhausted, "disk quota exceeded")
	cleanupFailure := errors.Join(capacity, errors.New("failed to delete the allocation"))
	for _, tc := range []struct {
		name         string
		firstError   error
		wantError    error
		wantAttempts int
	}{
		{
			name:         "VM capacity",
			firstError:   capacity,
			wantAttempts: 2,
		},
		{
			name:         "disk quota",
			firstError:   cuaBootFailure(dir, name, started, diskLimit),
			wantError:    diskLimit,
			wantAttempts: 1,
		},
		{
			name:         "cleanup failure",
			firstError:   cleanupFailure,
			wantError:    cleanupFailure,
			wantAttempts: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts int
			wantGuest := &guest{}
			g, err := acquireMacWhenAvailable(t.Context(), func(context.Context) (*guest, error) {
				attempts++
				if attempts == 1 {
					return nil, tc.firstError
				}
				return wantGuest, nil
			}, func(context.Context) bool { return true }, func(context.Context, *macCapacityError) bool { return false })
			require.Equal(t, tc.wantAttempts, attempts)
			require.ErrorIs(t, err, tc.wantError)
			if tc.wantError == nil {
				require.Same(t, wantGuest, g)
			}
		})
	}
}
