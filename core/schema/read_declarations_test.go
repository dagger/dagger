package schema

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
)

// A field that reads the commit its caller runs at from outside its inputs
// says how a plan of what a module function read can make the call again, or
// leaves the function that calls it with no record. This is the list of the
// core fields that say, so that a field that loses its declaration is noticed.
// A field added to one of the objects below declares nothing until it is
// listed here, which leaves a function that calls it with no record.
func TestCoreFieldsDeclareWhatTheyReadOfTheCommit(t *testing.T) {
	ctx := context.Background()
	baseCache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, baseCache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID:  "read-declarations-client",
		SessionID: "read-declarations-session",
	})
	srv := &currentTypeDefsTestServer{}
	root := core.NewRoot(srv)
	coreSchemaBase, err := NewCoreSchemaBase(ctx, srv)
	require.NoError(t, err)

	spec := func(t *testing.T, dag *dagql.Server, object, field string) dagql.ReadMetadata {
		t.Helper()
		var typ dagql.ObjectType
		if object == "Query" {
			typ = dag.Root().ObjectType()
		} else {
			var ok bool
			typ, ok = dag.ObjectType(object)
			require.True(t, ok, object)
		}
		fieldSpec, ok := typ.FieldSpec(field, dag.View)
		require.True(t, ok, "%s.%s", object, field)
		return fieldSpec.ReadMetadata
	}

	t.Run("the current module and its fields", func(t *testing.T) {
		dag, err := coreSchemaBase.Fork(ctx, root, "v1.0.0")
		require.NoError(t, err)

		// the handle to the module the function is served from
		require.Equal(t, dagql.ReadMetadata{AmbientHandle: true, PassthroughHandle: true}, spec(t, dag, "Query", "currentModule"))

		// what the module's implementation fixes: the same at every commit
		// whose module has the same implementation digest
		for _, field := range []string{"name", "sourceSubpath", "naming", "source", "contextDirectory", "generatedContextDirectory"} {
			require.Equal(t, dagql.ReadMetadata{StaticImplementationField: true}, spec(t, dag, "CurrentModule", field), field)
		}

		// what is not: the dependencies and the Git ref read the commit
		// from outside their inputs, and the working directory is the
		// client's own
		for _, field := range []string{"dependencies", "gitRef"} {
			require.Equal(t, dagql.ReadMetadata{}, spec(t, dag, "CurrentModule", field), field)
		}
		// what the call made itself is no read of the world
		for _, field := range []string{"workdir", "workdirFile"} {
			require.Equal(t, dagql.ReadMetadata{World: dagql.WorldNeutral}, spec(t, dag, "CurrentModule", field), field)
		}
	})

	t.Run("the current workspace", func(t *testing.T) {
		dag, err := coreSchemaBase.Fork(ctx, root, "v1.0.0")
		require.NoError(t, err)

		// the handle to the workspace the function is served from, which the
		// session keys to itself: a call at another commit makes it again in
		// its own session
		require.Equal(t, dagql.ReadMetadata{AmbientHandle: true, PassthroughHandle: true}, spec(t, dag, "Query", "currentWorkspace"))
		// the same workspace, seen from one of its directories
		require.Equal(t, dagql.ReadMetadata{PassthroughHandle: true}, spec(t, dag, "Workspace", "withWorkdir"))
	})

	t.Run("what the call's own key fixes", func(t *testing.T) {
		dag, err := coreSchemaBase.Fork(ctx, root, "v1.0.0")
		require.NoError(t, err)
		for _, field := range []string{"currentFunctionCall", "currentNode"} {
			require.Equal(t, dagql.ReadMetadata{CallIdentity: true}, spec(t, dag, "Query", field), field)
		}
	})

	t.Run("loading a result from its ID", func(t *testing.T) {
		dag, err := coreSchemaBase.Fork(ctx, root, "v1.0.0")
		require.NoError(t, err)
		require.Equal(t, dagql.ReadMetadata{HandleIdentity: true}, spec(t, dag, "Query", "node"))
		require.Equal(t, dagql.ReadMetadata{HandleIdentity: true}, spec(t, dag, "Directory", "id"))

		// a view of the API that loads by the per-type ID scalars
		legacy, err := coreSchemaBase.Fork(ctx, root, "v0.20.8")
		require.NoError(t, err)
		require.Equal(t, dagql.ReadMetadata{HandleIdentity: true}, spec(t, legacy, "Query", "loadDirectoryFromID"))
	})
}

// repeatableFields are the fields that a plan may call again (dagql.ReadMetadata.Repeatable).
// What they do besides reading is what checking a plan does, for a function that may not
// have run, so each is here because it was looked at: it runs no command and no function,
// but for those of an SDK built into the engine, and writes nothing.
var repeatableFields = []string{
	"Directory.asModuleSource",
	"GitCommit.ancestorReleaseTag",
	"GitCommit.releaseTag",
	"GitRef.targetCommit",
	"GitRepository.__resolvedRef",
	"GitRepository.branch",
	"GitRepository.branches",
	"GitRepository.commit",
	"GitRepository.head",
	"GitRepository.latest",
	"GitRepository.ref",
	"GitRepository.tag",
	"GitRepository.tags",
	"Query.__gitRepository",
	"Query.git",
	"Query.http",
	"Query.moduleSource",
}

// plannedReadsFields are the fields that a plan may plan again (dagql.ReadMetadata.PlannedReads),
// by a hook that does no more than read.
var plannedReadsFields = []string{
	"GitCommit.tree",
	"GitRef.tree",
	"WorkspaceGit.directory",
}

// fieldsOfEveryView calls visit for each field of the core schema, in the views that
// between them have every one, those that were renamed or removed included.
func fieldsOfEveryView(ctx context.Context, t *testing.T, visit func(view call.View, field string, spec *dagql.FieldSpec)) {
	t.Helper()
	srv := &currentTypeDefsTestServer{}
	root := core.NewRoot(srv)
	coreSchemaBase, err := NewCoreSchemaBase(ctx, srv)
	require.NoError(t, err)
	for _, view := range []call.View{"v0.11.0", "v0.12.7", "v0.18.0", "v0.20.8", "v0.21.6", "v1.0.0-beta.10", "v1.0.0-beta.26", "v1.0.0", ""} {
		dag, err := coreSchemaBase.Fork(ctx, root, view)
		require.NoError(t, err)
		for name := range dag.SchemaForView(view).Types {
			typ, ok := dag.ObjectType(name)
			if !ok {
				continue
			}
			for _, spec := range typ.FieldSpecs(view) {
				visit(view, name+"."+spec.Name, &spec)
			}
		}
	}
}

// ownerReadFields are the fields that a plan may call again as the client that calls the
// function (dagql.ReadMetadata.ReadsOwner): each reads the workspace or the checkout it is
// a field of from that one's own client, whichever client asks.
var ownerReadFields = []string{
	"GitRepository.asWorkspace",
	"GitRepository.uncommitted",
	"Workspace.directory",
	"Workspace.file",
	"Workspace.findRoots",
	"Workspace.findUp",
	"Workspace.git",
	"Workspace.glob",
	"Workspace.search",
	"WorkspaceGit.directory",
	"WorkspaceGit.head",
	"WorkspaceGit.uncommitted",
}

func TestCoreFieldsThatAPlanMayCallAgain(t *testing.T) {
	ctx := context.Background()
	baseCache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, baseCache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID:  "repeatable-declarations-client",
		SessionID: "repeatable-declarations-session",
	})
	repeatable, ownerReads, planned := map[string]struct{}{}, map[string]struct{}{}, map[string]struct{}{}
	fieldsOfEveryView(ctx, t, func(_ call.View, field string, spec *dagql.FieldSpec) {
		if spec.ReadMetadata.Repeatable {
			repeatable[field] = struct{}{}
		}
		if spec.ReadMetadata.ReadsOwner {
			ownerReads[field] = struct{}{}
		}
		if spec.ReadMetadata.PlannedReads {
			planned[field] = struct{}{}
			require.NotNil(t, spec.GetDynamicInput, field)
		}
	})
	require.Equal(t, repeatableFields, slices.Sorted(maps.Keys(repeatable)))
	require.Equal(t, ownerReadFields, slices.Sorted(maps.Keys(ownerReads)))
	require.Equal(t, plannedReadsFields, slices.Sorted(maps.Keys(planned)))
}

// worldHooksThatKeyByInputs are the fields whose dynamic input hook keys a call
// by what its inputs name, and never to its session.
var worldHooksThatKeyByInputs = []string{
	"Artifacts.items",
	"Container.withExec",
	"Container.withMountedCache",
	"CurrentModule.gitRef",
	"Directory.dockerBuild",
	"Directory.withPlatform",
	"File.chown",
	"GitCommit.tree",
	"GitRef.__fullCheckout",
	"GitRef.__hydrateRepository",
	"GitRef.__nativeCommitBase",
	"GitRef.__taggedCheckout",
	"GitRef.tree",
	"LLM.withCompactionInstructions",
	"LLM.withSkills",
	"LLM.withSystemPrompt",
	"LLM.withTools",
	"Query._moduleEntrypointRuntime",
	"Query.cacheVolume",
	"Query.container",
	"SourceMap.url",
	"WorkspaceGit.directory",
}

// A field that is keyed to its session, or not cached, says what a call of it
// tells a module function that calls it, of the world outside the function's key
// (dagql.ReadMetadata.World). Nothing else would say why the call is made again,
// and a function that calls a field that says nothing is taken to have read what
// nothing can check. A field added to the core schema fails this test until it
// says. A hook can key a call to its session too, so a field with one says as
// well, or is listed above.
func TestCoreFieldsSayWhatTheyReadOfTheWorld(t *testing.T) {
	ctx := context.Background()
	baseCache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, baseCache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID:  "world-declarations-client",
		SessionID: "world-declarations-session",
	})
	hooks := map[string]bool{}
	fieldsOfEveryView(ctx, t, func(view call.View, field string, spec *dagql.FieldSpec) {
		keyed := &dagql.ResultCall{}
		for _, input := range spec.ImplicitInputs {
			keyed.ImplicitInputs = append(keyed.ImplicitInputs, &dagql.ResultCallArg{
				Name:  input.Name,
				Value: &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindString, StringValue: "session"},
			})
		}
		if spec.ReadMetadata.DeclaresWorld() {
			require.NotContains(t, worldHooksThatKeyByInputs, field, "%s says what it reads", field)
			return
		}
		if spec.GetDynamicInput != nil {
			hooks[field] = true
		}
		listed := spec.GetDynamicInput == nil || slices.Contains(worldHooksThatKeyByInputs, field)
		if spec.DoNotCache != "" || keyed.SessionBound() || !listed {
			t.Errorf("%s (view %q) is keyed to its session, not cached, or keyed by a hook, and does not say what it reads of the world (dagql.Field.World)", field, view)
		}
	})
	for _, field := range worldHooksThatKeyByInputs {
		require.Contains(t, hooks, field, "%s is no field with a hook", field)
	}
}
