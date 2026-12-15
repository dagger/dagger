package mac

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestNestedMacAcquisitionRejectsDrainingVM(t *testing.T) {
	pool := sharedMacPool{dir: t.TempDir(), key: strings.Repeat("a", 64), cua: &cuaMachines{}}
	vm := sharedMacVM{Name: lumeSharedPrefix + strings.Repeat("b", 26), Ready: true, Draining: true}
	require.NoError(t, pool.write(vm))
	parent, err := pool.ref(vm.Name, "op-"+strings.Repeat("C", 26))
	require.NoError(t, err)
	t.Cleanup(func() { _ = parent.lock.Close() })

	ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs(NestedMacAncestorHeader, "1"))
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	g, ref, err := pool.acquireWhenAvailable(ctx, &Provider{}, machine{Provider: "cua"}, "", nil)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "shared VM is stopping")
	require.Nil(t, g)
	require.Nil(t, ref)
}

func TestMacAcquisitionRetriesDrainingVM(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	wantGuest := &guest{}
	var attempts int
	g, err := acquireMacWhenAvailable(ctx, func(context.Context) (*guest, error) {
		attempts++
		if attempts == 1 {
			return nil, errSharedMacDraining
		}
		return wantGuest, nil
	}, nil, nil)
	require.NoError(t, err)
	require.Same(t, wantGuest, g)
	require.Equal(t, 2, attempts)
}

func TestMacCapacityRetryReportsOtherFailures(t *testing.T) {
	dir := t.TempDir()
	started := time.Now()
	const name = "dagger-aaaaaaaaaaaaaaaaaaaaaaaaaa"
	capacity := cuaBootFailure(dir, name, started, status.Error(codes.Internal, "this Mac is already running its limit of macOS VMs"))
	secondCapacity := fmt.Errorf("retry: %w", capacity)
	diskLimit := status.Error(codes.ResourceExhausted, "disk quota exceeded")
	cleanupFailure := errors.Join(capacity, errors.New("failed to delete the allocation"))
	for _, tc := range []struct {
		name         string
		nested       bool
		firstError   error
		secondError  error
		canReclaim   bool
		wantError    error
		wantAttempts int
		wantReclaims int
	}{
		{
			name:         "VM capacity",
			firstError:   capacity,
			canReclaim:   true,
			wantAttempts: 2,
			wantReclaims: 1,
		},
		{
			name:         "nested request at capacity",
			nested:       true,
			firstError:   capacity,
			wantError:    capacity,
			wantAttempts: 1,
			wantReclaims: 1,
		},
		{
			name:         "nested request reclaims an idle VM",
			nested:       true,
			firstError:   capacity,
			canReclaim:   true,
			wantAttempts: 2,
			wantReclaims: 1,
		},
		{
			name:         "nested request still at capacity after reclaiming an idle VM",
			nested:       true,
			firstError:   capacity,
			secondError:  secondCapacity,
			canReclaim:   true,
			wantError:    secondCapacity,
			wantAttempts: 2,
			wantReclaims: 1,
		},
		{
			name:         "nested request with capacity",
			nested:       true,
			wantAttempts: 1,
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
			ctx := t.Context()
			if tc.nested {
				ctx = metadata.NewIncomingContext(ctx, metadata.Pairs(NestedMacAncestorHeader, "1"))
			}
			var attempts, reclaims int
			wantGuest := &guest{}
			g, err := acquireMacWhenAvailable(ctx, func(context.Context) (*guest, error) {
				attempts++
				if attempts == 1 && tc.firstError != nil {
					return nil, tc.firstError
				}
				if attempts == 2 && tc.secondError != nil {
					return nil, tc.secondError
				}
				return wantGuest, nil
			}, func(context.Context) bool {
				reclaims++
				return tc.canReclaim
			}, func(context.Context, *macCapacityError) bool {
				t.Error("the request must return without waiting for capacity")
				return false
			})
			require.Equal(t, tc.wantAttempts, attempts)
			require.Equal(t, tc.wantReclaims, reclaims)
			require.ErrorIs(t, err, tc.wantError)
			if tc.wantError == nil {
				require.Same(t, wantGuest, g)
			}
		})
	}
}

func TestMacAcquisitionRetriesCuaSSHSetupTimeoutOnce(t *testing.T) {
	timeout := fmt.Errorf("wait for Cua SSH: %w", errCuaSSHSetupTimeout)
	secondTimeout := fmt.Errorf("wait for the second Cua guest: %w", errCuaSSHSetupTimeout)
	cleanupFailure := errors.Join(timeout, errors.New("failed to delete the allocation"))
	for _, tc := range []struct {
		name          string
		failures      []error
		cancelOnFirst bool
		wantError     error
		wantAttempts  int
	}{
		{
			name:         "fresh guest succeeds",
			failures:     []error{timeout},
			wantAttempts: 2,
		},
		{
			name:         "fresh guest also times out",
			failures:     []error{timeout, secondTimeout},
			wantError:    secondTimeout,
			wantAttempts: 2,
		},
		{
			name:         "cleanup fails",
			failures:     []error{cleanupFailure},
			wantError:    cleanupFailure,
			wantAttempts: 1,
		},
		{
			name:         "unrelated deadline expires",
			failures:     []error{context.DeadlineExceeded},
			wantError:    context.DeadlineExceeded,
			wantAttempts: 1,
		},
		{
			name:          "caller cancels during setup",
			failures:      []error{timeout},
			cancelOnFirst: true,
			wantError:     context.Canceled,
			wantAttempts:  1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var attempts int
			wantGuest := &guest{}
			g, err := acquireMacWhenAvailable(ctx, func(context.Context) (*guest, error) {
				if attempts == 0 && tc.cancelOnFirst {
					cancel()
				}
				attempts++
				if attempts <= len(tc.failures) {
					return nil, tc.failures[attempts-1]
				}
				return wantGuest, nil
			}, func(context.Context) bool {
				t.Error("SSH setup must not trigger capacity reclamation")
				return true
			}, func(context.Context, *macCapacityError) bool { return false })
			require.Equal(t, tc.wantAttempts, attempts)
			require.ErrorIs(t, err, tc.wantError)
			if tc.wantError == nil {
				require.Same(t, wantGuest, g)
			}
		})
	}
}
