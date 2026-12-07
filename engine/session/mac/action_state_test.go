package mac

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type machineCommitStream struct {
	Machines_LeaseServer
	recv func() (*LeaseRequest, error)
}

func (s machineCommitStream) Recv() (*LeaseRequest, error) {
	return s.recv()
}

func TestMachineCaptureRequiresExplicitCommitAndEOF(t *testing.T) {
	for _, tc := range []struct {
		name     string
		messages []*LeaseRequest
		last     error
		code     codes.Code
	}{
		{name: "close without commit", last: io.EOF, code: codes.OK},
		{name: "cancel before commit", last: context.Canceled, code: codes.Unknown},
		{name: "mutate lease during commit", messages: []*LeaseRequest{{CaptureMachine: true, Root: true}}, last: io.EOF, code: codes.InvalidArgument},
		{name: "cancel after commit", messages: []*LeaseRequest{{CaptureMachine: true}}, last: context.Canceled, code: codes.Unknown},
		{name: "duplicate commit", messages: []*LeaseRequest{{CaptureMachine: true}, {CaptureMachine: true}}, last: io.EOF, code: codes.InvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := machineCommitStream{recv: func() (*LeaseRequest, error) {
				if len(tc.messages) == 0 {
					return nil, tc.last
				}
				r := tc.messages[0]
				tc.messages = tc.messages[1:]
				return r, nil
			}}
			// These interrupted streams must return before using a guest.
			p := &Provider{}
			err := p.commitMachineState(t.Context(), stream, nil, nil, func() error {
				t.Fatal("the provider completed an invalid commit")
				return nil
			})
			require.Equal(t, tc.code, status.Code(err))
			if errors.Is(tc.last, context.Canceled) {
				require.ErrorIs(t, err, context.Canceled)
			}
		})
	}
}

func TestMachineCaptureRollsBackWithoutReportingAfterFailedRelease(t *testing.T) {
	releaseErr := errors.New("release failed")
	deleteErr := errors.New("checkpoint deletion failed")
	var calls []string
	err := completeMachineCommit(func() error {
		calls = append(calls, "release")
		return releaseErr
	}, func() error {
		t.Fatal("reported a machine state after release failed")
		return nil
	}, func() error {
		calls = append(calls, "rollback")
		return deleteErr
	})
	require.ErrorIs(t, err, releaseErr)
	require.ErrorIs(t, err, deleteErr)
	require.Equal(t, []string{"release", "rollback"}, calls)
}

func TestMachineCaptureRollsBackAfterClientDisconnect(t *testing.T) {
	var calls []string
	err := completeMachineCommit(func() error {
		calls = append(calls, "release")
		return nil
	}, func() error {
		calls = append(calls, "report")
		return context.Canceled
	}, func() error {
		calls = append(calls, "rollback")
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, []string{"release", "report", "rollback"}, calls)
}

func TestPrivateMacLeasePolicy(t *testing.T) {
	cua := machine{Provider: "cua"}
	p := &Provider{host: "test", machines: map[string]machine{
		"ssh":     {Provider: "ssh", AllowRoot: true},
		"cua":     cua,
		"default": {Provider: "cua", managedDefault: true},
		"lume":    {Provider: "lume"},
	}}
	for _, tc := range []struct {
		request *LeaseRequest
		code    codes.Code
	}{
		{request: &LeaseRequest{Environment: "cua", PrivateMachine: true, CaptureMachine: true}, code: codes.OK},
		{request: &LeaseRequest{Environment: "cua", PrivateMachine: true, Secrets: map[string]string{"TOKEN": "x"}}, code: codes.OK},
		{request: &LeaseRequest{Environment: "cua", PrivateMachine: true, CaptureMachine: true, Secrets: map[string]string{"TOKEN": "x"}}, code: codes.InvalidArgument},
		{request: &LeaseRequest{Environment: "cua", PrivateMachine: true, Affinity: "retained"}, code: codes.InvalidArgument},
		{request: &LeaseRequest{Environment: "cua", PrivateMachine: true, Root: true}, code: codes.PermissionDenied},
		{request: &LeaseRequest{Environment: "default", PrivateMachine: true, Root: true}, code: codes.OK},
		{request: &LeaseRequest{Environment: "lume", PrivateMachine: true, CaptureMachine: true}, code: codes.FailedPrecondition},
		{request: &LeaseRequest{Environment: "ssh", PrivateMachine: true}, code: codes.FailedPrecondition},
	} {
		require.Equal(t, tc.code, status.Code(p.checkPrivateLease(tc.request)), tc.request.Environment)
	}
}

func TestMacActionStateCollectionRespectsAgeAndActiveReaders(t *testing.T) {
	catalog := snapshotCatalog(t.TempDir())
	ref := actionStateRef{catalog: catalog}
	now := time.Now()
	expired := durableVMNamePrefix + strings.Repeat("A", 26)
	incomplete := durableVMNamePrefix + strings.Repeat("B", 26)
	recent := durableVMNamePrefix + strings.Repeat("C", 26)
	for _, state := range []durableState{
		{ID: expired, Environment: "test", Ready: true},
		{ID: incomplete, Environment: "test"},
		{ID: recent, Environment: "test", Ready: true},
	} {
		require.NoError(t, catalog.write(state.ID, state))
	}
	old := now.Add(-2 * durableStateIdleTime)
	require.NoError(t, os.Chtimes(catalog.path(expired), old, old))
	abandoned := now.Add(-2 * unsettledLumeCloneAge)
	require.NoError(t, os.Chtimes(catalog.path(incomplete), abandoned, abandoned))

	lock := ref.lock(expired)
	require.NoError(t, lockSnapshot(t.Context(), lock, true))
	t.Cleanup(func() { _ = lock.Close() })
	var removed []string
	remove := func(_ context.Context, id string) error {
		removed = append(removed, id)
		return nil
	}
	ref.collectActionStates(t.Context(), now, remove)
	require.FileExists(t, catalog.path(expired))
	require.NoError(t, lock.Close())
	ref.collectActionStates(t.Context(), now, remove)
	require.ElementsMatch(t, []string{expired, incomplete}, removed)
	require.NoFileExists(t, catalog.path(expired))
	require.NoFileExists(t, catalog.path(incomplete))
	require.FileExists(t, catalog.path(recent))
}
