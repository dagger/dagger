package core

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
)

// TestArtifactChangesPersistence checks that a comparison and one of its
// entries can be stored: an engine that cannot store one result stores none.
func TestArtifactChangesPersistence(t *testing.T) {
	artifact := func(module string) *Artifact {
		return &Artifact{ModuleName: module, Path: []string{module}, TypeName: "Check", LoadFailure: &ModuleLoadFailure{Name: module, Message: "bad syntax"}}
	}
	changes := &ArtifactChanges{
		Affected:  &Artifacts{Entries: []*Artifact{artifact("modified"), artifact("uncomparable")}},
		Removed:   &Artifacts{Entries: []*Artifact{artifact("removed")}},
		Unchanged: 4,
	}
	kinds := []ArtifactChangeKind{ArtifactModified, ArtifactUncomparable, ArtifactRemoved}
	for i, entry := range append(changes.Affected.Entries, changes.Removed.Entries...) {
		changes.Items = append(changes.Items, &ArtifactChange{Kind: kinds[i], Artifact: entry})
	}
	decode := dagql.NewPersistDecodeContext(nil, 0, nil)

	encoded, err := changes.EncodePersistedObject(t.Context(), nil)
	require.NoError(t, err)
	decoded, err := (&ArtifactChanges{}).DecodePersistedObject(t.Context(), decode, encoded.JSON)
	require.NoError(t, err)
	restored := decoded.(*ArtifactChanges)
	require.Equal(t, 4, restored.Unchanged)
	require.Len(t, restored.Affected.Entries, 2)
	require.Len(t, restored.Removed.Entries, 1)
	require.Len(t, restored.Items, 3)
	for i, item := range restored.Items {
		require.Equal(t, kinds[i], item.Kind)
		require.Equal(t, changes.Items[i].Artifact.ModuleName, item.Artifact.ModuleName)
		_, err := item.Reason(t.Context())
		require.ErrorContains(t, err, "not kept")
	}

	encoded, err = changes.Items[2].EncodePersistedObject(t.Context(), nil)
	require.NoError(t, err)
	decoded, err = (&ArtifactChange{}).DecodePersistedObject(t.Context(), decode, encoded.JSON)
	require.NoError(t, err)
	require.Equal(t, ArtifactRemoved, decoded.(*ArtifactChange).Kind)
	require.Equal(t, "removed", decoded.(*ArtifactChange).Artifact.ModuleName)
}
