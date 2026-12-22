package snapshots_test

import (
	"testing"

	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/stretchr/testify/require"
)

func TestSnapshotDescriptionSurvivesRestart(t *testing.T) {
	for _, description := range []string{"RUN echo hello", ""} {
		t.Run(description, func(t *testing.T) {
			ctx := t.Context()
			store := testutil.NewStore(t)
			ref, owner := store.Build(t, nil, "file", "immutable")
			id := ref.SnapshotID()
			require.NoError(t, ref.(bkcache.RefMetadata).SetDescription(description))
			require.NoError(t, ref.Release(ctx))

			// The snapshot may stay unopened for an entire engine lifetime.
			for range 2 {
				store.Reload(t)
				require.NoError(t, store.Manager.AttachLease(ctx, owner, id))
			}
			opCtx, release := operationLease(t, store)
			defer release()
			reopened, err := store.Manager.LeaseExistingSnapshot(opCtx, id)
			require.NoError(t, err)
			defer func() { require.NoError(t, reopened.Release(ctx)) }()
			require.Equal(t, description, reopened.(bkcache.RefMetadata).GetDescription())
		})
	}
}
