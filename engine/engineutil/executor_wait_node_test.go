package engineutil

import (
	"context"
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

// waitNodeTestResolver resolves no type: the results of the test are integers.
type waitNodeTestResolver struct{}

func (waitNodeTestResolver) ObjectType(string) (dagql.ObjectType, bool) { return nil, false }

func (waitNodeTestResolver) ScalarType(string) (dagql.ScalarType, bool) { return nil, false }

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
	var node dagql.WaitNode
	_, err = cache.GetOrInitCall(ctx, "session", waitNodeTestResolver{}, &dagql.CallRequest{ResultCall: frame}, func(ctx context.Context) (dagql.AnyResult, error) {
		// What core takes as it runs the exec.
		node = dagql.CurrentWaitNode(ctx)
		return dagql.NewResultForCall(dagql.NewInt(1), frame)
	})
	require.NoError(t, err)
	require.False(t, node.IsZero(), "the work of a cached call is a node")

	md := &ExecutionMetadata{WaitNode: node}
	require.True(t, dagql.CurrentWaitNode(md.ContextForRequests(t.Context())) == node, "the request runs the work that runs the exec")

	// An exec with no node leaves what the request carries.
	own := dagql.ContextWithWaitNode(t.Context(), node)
	require.True(t, dagql.CurrentWaitNode((&ExecutionMetadata{}).ContextForRequests(own)) == node)
	require.True(t, dagql.CurrentWaitNode((*ExecutionMetadata)(nil).ContextForRequests(own)) == node)
}
