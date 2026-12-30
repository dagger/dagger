package core

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/engineutil"
)

// A run of an exec has metadata of its own, made from the stored metadata,
// which the exec's inputs fix. The stored metadata lives as long as the exec's
// lazy state, so it must not take on what names the run: the work that runs it,
// the span it reports to, the digest its call has when it ends. A run that
// followed another would otherwise start from the one before.
func TestContainerExecRunMetadataLeavesTheStoredMetadataAsItWas(t *testing.T) {
	ctx, srv := declineReuseTestServer(t)

	processSpan := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1},
		SpanID:     trace.SpanID{2},
		TraceFlags: trace.FlagsSampled,
	})
	moduleProcess := newFunctionCall(FunctionCall{Name: "build"})
	moduleProcess.SetModuleProcess()
	moduleProcess.SetProcessCallDigest("xxh3:process")
	moduleProcess.SetProcessSpanContext(processSpan)
	query := &Query{Server: &mockServer{functionCall: moduleProcess}}
	processEnv := []string{ModuleCallDigestEnv + "=xxh3:process"}
	mounts := ContainerMounts{
		{Target: "/cache", CacheSource: &CacheMountSource{}},
		{Target: "/tmp", TmpfsSource: &TmpfsMountSource{}},
	}

	type runs struct {
		stored, before engineutil.ExecutionMetadata
		run, again     *engineutil.ExecutionMetadata
		plain          *engineutil.ExecutionMetadata
		own            *engineutil.ExecutionMetadata
		nothing        *engineutil.ExecutionMetadata
		madeUnder      dagql.RunContext
		runBy          context.Context
	}
	var got runs
	dagql.Fields[*Query]{
		dagql.NodeFunc("makesRunMetadata", func(ctx context.Context, _ dagql.ObjectResult[*Query], _ struct{}) (res dagql.ObjectResult[*Agent], err error) {
			recipe, err := dagql.CurrentCall(ctx).RecipeDigest(ctx)
			if err != nil {
				return res, err
			}
			stored := &engineutil.ExecutionMetadata{
				CallDigest:         recipe,
				RedirectStdoutPath: "/out",
				HostAliases:        map[string][]string{"host": {"alias"}},
			}
			got.before = *stored
			got.stored = *stored
			got.runBy = ctx
			got.madeUnder = dagql.CurrentRunContext(dagql.ContextWithCallerRecipe(ctx, "xxh3:caller")).WithoutWork()
			state := &ContainerExecState{madeUnder: got.madeUnder}
			args := []string{"echo", "hi"}
			got.run = state.runMetadata(ctx, query, stored, processEnv, args, mounts)
			got.again = state.runMetadata(ctx, query, stored, processEnv, args, mounts)
			got.plain = state.runMetadata(ctx, query, stored, nil, args, mounts)
			own := &ContainerExecState{FunctionCall: moduleProcess}
			got.own = own.runMetadata(ctx, query, stored, processEnv, args, mounts)
			got.nothing = state.runMetadata(ctx, query, nil, processEnv, args, mounts)
			// What the stored metadata is after all of it.
			got.stored = *stored
			// The copy of the maps is the run's own.
			got.run.HostAliases["host"][0] = "changed by the run"
			return res, errors.New("the exec ended")
		}),
	}.Install(srv)
	var res dagql.ObjectResult[*Agent]
	require.Error(t, srv.Select(ctx, srv.Root(), &res, dagql.Selector{Field: "makesRunMetadata"}))

	t.Run("the stored metadata is as the inputs left it", func(t *testing.T) {
		require.Equal(t, got.before, got.stored)
		require.Equal(t, []string{"alias"}, got.stored.HostAliases["host"], "a run's edit of the stored maps")
	})

	t.Run("a run has what the inputs fix, and what only it knows", func(t *testing.T) {
		require.Equal(t, "/out", got.run.RedirectStdoutPath)
		require.Equal(t, []string{"echo", "hi"}, got.run.ProfArgs)
		require.Equal(t, 1, got.run.CacheMounts, "the cache mount, not the tmpfs")
		request := got.run.ContextForRequests(t.Context())
		require.Equal(t, "xxh3:caller", dagql.CallerRecipe(request).String())
		require.False(t, got.run.RunContext == got.madeUnder, "the call that made the exec has no work left")
		require.True(t, got.run.RunContext == got.madeUnder.WithWorkOf(got.runBy), "the work that runs the exec")
		require.NotNil(t, got.run.ContentPreferredDigest, "the digest of the call that owns the exec")
	})

	t.Run("a module process reports to its call's span and its function's error", func(t *testing.T) {
		require.True(t, got.run.FunctionErrorFile)
		require.Equal(t, processSpan, got.run.UserFacingSpanCtx)
	})

	t.Run("an exec that is not the module process gets neither", func(t *testing.T) {
		require.False(t, got.plain.FunctionErrorFile)
		require.NotEqual(t, processSpan, got.plain.UserFacingSpanCtx)
		require.False(t, got.own.FunctionErrorFile, "a function runtime's exec has its call already")
	})

	t.Run("each run has its own metadata", func(t *testing.T) {
		require.NotSame(t, got.run, got.again)
		require.NotSame(t, got.run, got.plain)
	})

	t.Run("an exec without metadata has none", func(t *testing.T) {
		require.Nil(t, got.nothing)
	})
}
