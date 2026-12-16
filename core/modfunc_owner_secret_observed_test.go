package core

import (
	"context"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
)

// A call that read its owner's secret for an agent, or asked the user a
// question (see declineOwnerSecretReuse), declines reuse of its result
// (dagql.DeclineReuse) and leaves no observed record that a later check or exec
// can take: no other call is answered with the result, so its record has no key
// and ObservedCandidates, which they and CompareCheckRuns take their candidates
// from, lists none. A call that read none and asked nothing leaves its record,
// so the test can't pass for want of one. A result the cache already holds keeps
// the record of the call that made it, and gets none from the call that
// returned it.
func TestOwnerSecretReadLeavesNoObservedCandidate(t *testing.T) {
	var newLease func(engine.ClientLeaseKind, string) *engine.ClientLifecycleLease
	newLease = func(kind engine.ClientLeaseKind, owner string) *engine.ClientLifecycleLease {
		return engine.NewClientLifecycleLease(kind, owner, nil, func(kind engine.ClientLeaseKind, owner string) (*engine.ClientLifecycleLease, error) {
			return newLease(kind, owner), nil
		})
	}
	lease := newLease(engine.ClientLeaseRequest, "test")
	t.Cleanup(lease.Release)
	scope, err := engine.NewClientScope(&engine.ClientMetadata{ClientID: "client", SessionID: "session"}, lease)
	require.NoError(t, err)
	ctx, err := engine.ContextWithClientScope(t.Context(), scope)
	require.NoError(t, err)
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	ctx = dagql.ContextWithCache(ctx, cache)
	srv, err := dagql.NewServer(ctx, &Query{})
	require.NoError(t, err)
	srv.InstallObject(dagql.NewClass[*Agent](srv))

	marked := newFunctionCall(FunctionCall{})
	marked.MarkOwnerSecretRead()
	prompted := newFunctionCall(FunctionCall{})
	prompted.MarkPrompted()
	key := func(name string) digest.Digest { return digest.FromString("observed key of " + name) }
	record := func(name string) *dagql.ObservedRecord {
		return &dagql.ObservedRecord{Key: key(name), Reads: []dagql.ObservedReads{{
			Mount: "0", Source: digest.FromString("source of " + name), Complete: true,
			Looked: []string{"go.mod"}, Digest: digest.FromString("go.mod of " + name),
		}}}
	}
	object := func(ctx context.Context, name string) (dagql.ObjectResult[*Agent], error) {
		return dagql.NewObjectResultForCurrentCall(ctx, srv, &Agent{Handle: name})
	}
	// passes stands for a check that passes, with a result of its own.
	passes := func(name string, fnCall *FunctionCall) dagql.Fields[*Query] {
		return dagql.Fields[*Query]{
			dagql.NodeFunc(name, func(ctx context.Context, _ dagql.ObjectResult[*Query], _ struct{}) (dagql.ObjectResult[*Agent], error) {
				res, err := object(ctx, name)
				if err == nil {
					declineOwnerSecretReuse(ctx, fnCall, res)
					dagql.SetObservedRecord(ctx, record(name))
				}
				return res, err
			}),
		}
	}
	returnsBuild := func(name string, fnCall *FunctionCall) func(context.Context, dagql.ObjectResult[*Query], struct{}) (dagql.ObjectResult[*Agent], error) {
		return func(ctx context.Context, _ dagql.ObjectResult[*Query], _ struct{}) (dagql.ObjectResult[*Agent], error) {
			var built dagql.ObjectResult[*Agent]
			if err := srv.Select(ctx, srv.Root(), &built, dagql.Selector{Field: "build"}); err != nil {
				return built, err
			}
			declineOwnerSecretReuse(ctx, fnCall, built)
			dagql.SetObservedRecord(ctx, record(name))
			return built, nil
		}
	}
	passes("passesUnmarked", newFunctionCall(FunctionCall{})).Install(srv)
	passes("passesMarked", marked).Install(srv)
	passes("passesPrompted", prompted).Install(srv)
	dagql.Fields[*Query]{
		// build stands for an exec's result, held by the cache, with its own
		// run's record.
		dagql.NodeFunc("build", func(ctx context.Context, _ dagql.ObjectResult[*Query], _ struct{}) (dagql.ObjectResult[*Agent], error) {
			res, err := object(ctx, "build")
			if err == nil {
				dagql.SetObservedRecord(ctx, record("build"))
			}
			return res, err
		}),
		// returnsBuild read the owner's secret, and returnsBuildPrompted asked the
		// user a question; each returns build.
		dagql.NodeFunc("returnsBuild", returnsBuild("returnsBuild", marked)),
		dagql.NodeFunc("returnsBuildPrompted", returnsBuild("returnsBuildPrompted", prompted)),
	}.Install(srv)
	for _, field := range []string{"passesUnmarked", "passesMarked", "passesPrompted", "returnsBuild", "returnsBuildPrompted"} {
		var res dagql.ObjectResult[*Agent]
		require.NoError(t, srv.Select(ctx, srv.Root(), &res, dagql.Selector{Field: field}), field)
	}
	candidates := func(name string) []dagql.ObservedCandidate { return cache.ObservedCandidates(ctx, key(name)) }

	require.Len(t, candidates("passesUnmarked"), 1, "a call that read no owner secret leaves its record")
	require.Empty(t, candidates("passesMarked"), "a call that read the owner's secret leaves no candidate")
	require.Empty(t, candidates("passesPrompted"), "a call that asked the user leaves no candidate")
	require.Len(t, candidates("build"), 1, "a held result keeps the record of the call that made it")
	require.Empty(t, candidates("returnsBuild"), "a held result gets no record from the call that returned it")
	require.Empty(t, candidates("returnsBuildPrompted"), "a held result gets no record from the call that asked the user")
}
