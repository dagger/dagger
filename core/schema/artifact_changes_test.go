package schema

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
)

// TestArtifactChangesVersionGate checks that the views before v1.0.1 have none
// of the artifact comparison API: neither its field nor its types.
func TestArtifactChangesVersionGate(t *testing.T) {
	ctx := context.Background()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, cache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID:  "artifact-changes-schema-client",
		SessionID: "artifact-changes-schema-session",
	})
	srv := &currentTypeDefsTestServer{}
	root := core.NewRoot(srv)
	coreSchemaBase, err := NewCoreSchemaBase(ctx, srv)
	require.NoError(t, err)

	for _, tc := range []struct {
		version string
		has     bool
	}{
		{version: "v1.0.0", has: false},
		{version: "v1.0.1", has: true},
		{version: "v1.0.1-dev-0123abcd", has: true},
	} {
		view := call.View(engine.APIViewVersion(tc.version))
		dag, err := coreSchemaBase.Fork(ctx, root, view)
		require.NoError(t, err)
		schemaJSON, err := getSchemaJSON(nil, nil, dag.View, dag)
		require.NoError(t, err)
		schema := decodeSchemaResponse(t, schemaJSON).Schema

		artifacts := schema.Types.Get("Artifacts")
		require.NotNil(t, artifacts, tc.version)
		require.Equal(t, tc.has, schemaField(artifacts, "changes") != nil, "Artifacts.changes of %s", tc.version)
		for _, name := range []string{"ArtifactChanges", "ArtifactChange", "ArtifactChangeKind"} {
			require.Equal(t, tc.has, schema.Types.Get(name) != nil, "%s of %s", name, tc.version)
		}
	}
}

// TestRecoverPanic checks that a panic on a comparison's goroutine is that
// part's error, and not the end of the process.
func TestRecoverPanic(t *testing.T) {
	ctx := context.Background()
	var listing sync.WaitGroup
	var err error
	listing.Go(func() {
		err = recoverPanic(ctx, func() error { panic("broken artifact") })
	})
	listing.Wait()
	require.ErrorContains(t, err, "broken artifact")

	failed := errors.New("failed")
	require.ErrorIs(t, recoverPanic(ctx, func() error { return failed }), failed)
}

// TestMatchArtifacts checks which artifacts of two selections are paired for
// comparison, and what is said of the others.
func TestMatchArtifacts(t *testing.T) {
	artifact := func(module, name, typeName string) *core.Artifact {
		return &core.Artifact{ModuleName: module, Path: []string{name}, TypeName: typeName}
	}
	unloaded := func(module string) *core.Artifact {
		return &core.Artifact{
			ModuleName:  module,
			Path:        []string{"load"},
			TypeName:    "Check",
			LoadFailure: &core.ModuleLoadFailure{Name: module, Message: "bad syntax\nat line 3"},
		}
	}
	kept := artifact("app", "kept", "Check")
	verdicts, removed := matchArtifacts(
		[]*core.Artifact{
			kept,
			artifact("app", "gone", "Check"),
			artifact("app", "advisor", "Expertise"),
			unloaded("broken-before"),
			artifact("broken-after", "one", "Check"),
		},
		[]*core.Artifact{
			artifact("app", "kept", "Check"),
			artifact("app", "advisor", "Expertise"),
			artifact("app", "new", "Check"),
			artifact("app", "other", "File"),
			// The same name in another module is another artifact.
			artifact("lib", "kept", "Check"),
			artifact("broken-before", "one", "Check"),
			unloaded("broken-after"),
		},
	)

	type said struct {
		kind   core.ArtifactChangeKind
		reason string
		paired bool
	}
	var got []said
	for _, v := range verdicts {
		got = append(got, said{v.kind, v.reason, v.baseline != nil})
	}
	require.Equal(t, []said{
		{paired: true},
		{kind: core.ArtifactUncomparable, reason: "cannot be compared: it takes a conversation, so it has no value of its own"},
		{kind: core.ArtifactAdded, reason: "new check"},
		{kind: core.ArtifactAdded, reason: "new artifact"},
		{kind: core.ArtifactAdded, reason: "new check"},
		// Nothing says a module's artifacts are new if it did not load before,
		// nor that they are gone if it does not load now.
		{kind: core.ArtifactUncomparable, reason: "cannot be compared: it could not be loaded before the change"},
		{kind: core.ArtifactUncomparable, reason: "cannot be compared: bad syntax"},
	}, got)
	require.Same(t, kept, verdicts[0].baseline)
	require.Len(t, removed, 1)
	require.Equal(t, []string{"gone"}, removed[0].Path)
}

// TestComputedOnceForgetsWhatACanceledRequestComputes checks that a value
// computed under a canceled context is computed again.
func TestComputedOnceForgetsWhatACanceledRequestComputes(t *testing.T) {
	var once computedOnce[int]
	computed := 0
	compute := func() int { computed++; return computed }

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	require.Equal(t, 1, once.get(canceled, compute))
	require.Equal(t, 2, once.get(context.Background(), compute))
	require.Equal(t, 2, once.get(context.Background(), compute))
}
