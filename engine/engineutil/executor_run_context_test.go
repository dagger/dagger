package engineutil

import (
	"context"
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

// runContextTestResolver resolves no type: the results of the test are integers.
type runContextTestResolver struct{}

func (runContextTestResolver) ObjectType(string) (dagql.ObjectType, bool) { return nil, false }

func (runContextTestResolver) ScalarType(string) (dagql.ScalarType, bool) { return nil, false }

// The requests of a process in an exec are new requests, which carry nothing of
// the work that runs the exec. The exec's metadata hands them that work, which
// core captured as it ran the exec, so the cache's wait graph can tell that the
// requests wait under it.
func TestExecutionMetadataRequestsAreMadeUnderTheWorkThatRunsTheExec(t *testing.T) {
	ctx := engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{ClientID: "client", SessionID: "session"})
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, cache)
	t.Cleanup(func() {
		require.NoError(t, cache.ReleaseSession(ctx, "session"))
		require.NoError(t, cache.WaitSessionRelease(ctx, "session"))
	})
	frame := &dagql.ResultCall{Kind: dagql.ResultCallKindField, Type: dagql.NewResultCallType(dagql.Int(0).Type()), Field: "runs-an-exec"}
	var work dagql.RunContext
	_, err = cache.GetOrInitCall(ctx, "session", runContextTestResolver{}, &dagql.CallRequest{ResultCall: frame}, func(ctx context.Context) (dagql.AnyResult, error) {
		// What core takes as it runs the exec.
		work = dagql.CurrentRunContext(ctx)
		return dagql.NewResultForCall(dagql.NewInt(1), frame)
	})
	require.NoError(t, err)
	require.False(t, work.WithoutWork() == work, "the work of a cached call is a run")

	md := &ExecutionMetadata{RunContext: work}
	require.True(t, dagql.CurrentRunContext(md.ContextForRequests(t.Context())) == work, "the request is made under the work that runs the exec")

	// An exec with none leaves what the request carries.
	own := dagql.ContextWithRunContext(t.Context(), work)
	require.True(t, dagql.CurrentRunContext((&ExecutionMetadata{}).ContextForRequests(own)) == work)
	require.True(t, dagql.CurrentRunContext((*ExecutionMetadata)(nil).ContextForRequests(own)) == work)
}
