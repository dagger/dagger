package schema

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
)

// A resolver that stands for the calls it made (a listing, a module load) is
// reused only as far as those calls are: it isn't reused at all when one of
// them declined reuse of its result, in its own session or another.
func TestResolverOverCallsThatDeclinedReuseIsNotReused(t *testing.T) {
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
	srv, err := dagql.NewServer(ctx, &core.Query{})
	require.NoError(t, err)
	srv.InstallObject(dagql.NewClass[*core.Agent](srv))

	var mu sync.Mutex
	runs := map[string]int{}
	run := func(name string) int {
		mu.Lock()
		defer mu.Unlock()
		runs[name]++
		return runs[name]
	}
	count := func(name string) int {
		mu.Lock()
		defer mu.Unlock()
		return runs[name]
	}
	object := func(ctx context.Context, name string) (dagql.ObjectResult[*core.Agent], error) {
		return dagql.NewObjectResultForCurrentCall(ctx, srv, &core.Agent{Handle: fmt.Sprintf("%s-%d", name, run(name))})
	}
	// read is what a resolver over calls reads: the calls it makes, one that
	// declines reuse of its result or one that doesn't.
	read := func(ctx context.Context, field string) error {
		var res dagql.ObjectResult[*core.Agent]
		return srv.Select(ctx, srv.Root(), &res, dagql.Selector{Field: field})
	}
	dagql.Fields[*core.Query]{
		dagql.NodeFunc("asks", func(ctx context.Context, _ dagql.ObjectResult[*core.Query], _ struct{}) (dagql.ObjectResult[*core.Agent], error) {
			dagql.DeclineReuse(ctx)
			return object(ctx, "asks")
		}),
		dagql.NodeFunc("reads", func(ctx context.Context, _ dagql.ObjectResult[*core.Query], _ struct{}) (dagql.ObjectResult[*core.Agent], error) {
			return object(ctx, "reads")
		}),
		// asksThenFails declines reuse and then fails, as a prompt that is
		// cancelled does.
		dagql.NodeFunc("asksThenFails", func(ctx context.Context, _ dagql.ObjectResult[*core.Query], _ struct{}) (dagql.ObjectResult[*core.Agent], error) {
			dagql.DeclineReuse(ctx)
			return dagql.ObjectResult[*core.Agent]{}, errors.New("the prompt was cancelled")
		}),
		dagql.NodeFunc("fails", func(ctx context.Context, _ dagql.ObjectResult[*core.Query], _ struct{}) (dagql.ObjectResult[*core.Agent], error) {
			return dagql.ObjectResult[*core.Agent]{}, errors.New("the read failed")
		}),
		// expandsAndFails lists over a call that declined reuse and failed, and
		// fails itself.
		dagql.NodeFunc("expandsAndFails", func(ctx context.Context, _ dagql.ObjectResult[*core.Query], _ struct{}) (dagql.ObjectResult[*core.Agent], error) {
			return keptExpansion(ctx, func(ctx context.Context) (dagql.ObjectResult[*core.Agent], error) {
				return dagql.ObjectResult[*core.Agent]{}, read(ctx, "asksThenFails")
			})
		}),
		dagql.NodeFunc("loadsAndFails", func(ctx context.Context, _ dagql.ObjectResult[*core.Query], _ struct{}) (res dagql.ObjectResult[*core.Agent], err error) {
			resolverCtx := ctx
			ctx, scopes := dagql.WithCallScopes(ctx)
			defer func() { keepWithWhatItRead(resolverCtx, scopes, "test load", err) }()
			return res, read(ctx, "asksThenFails")
		}),
		// catchesFailedAsk and catchesFailedRead keep a fallback when the call
		// they read fails, one that declined reuse or one that didn't.
		dagql.NodeFunc("expandsFailedAsk", func(ctx context.Context, _ dagql.ObjectResult[*core.Query], _ struct{}) (dagql.ObjectResult[*core.Agent], error) {
			return keptExpansion(ctx, func(ctx context.Context) (dagql.ObjectResult[*core.Agent], error) {
				_ = read(ctx, "asksThenFails")
				return object(ctx, "expandsFailedAsk")
			})
		}),
		dagql.NodeFunc("expandsFailedRead", func(ctx context.Context, _ dagql.ObjectResult[*core.Query], _ struct{}) (dagql.ObjectResult[*core.Agent], error) {
			return keptExpansion(ctx, func(ctx context.Context) (dagql.ObjectResult[*core.Agent], error) {
				_ = read(ctx, "fails")
				return object(ctx, "expandsFailedRead")
			})
		}),
		dagql.NodeFunc("loadsFailedAsk", func(ctx context.Context, _ dagql.ObjectResult[*core.Query], _ struct{}) (res dagql.ObjectResult[*core.Agent], err error) {
			resolverCtx := ctx
			ctx, scopes := dagql.WithCallScopes(ctx)
			defer func() { keepWithWhatItRead(resolverCtx, scopes, "test load", err) }()
			_ = read(ctx, "asksThenFails")
			return object(ctx, "loadsFailedAsk")
		}),
		dagql.NodeFunc("loadsFailedRead", func(ctx context.Context, _ dagql.ObjectResult[*core.Query], _ struct{}) (res dagql.ObjectResult[*core.Agent], err error) {
			resolverCtx := ctx
			ctx, scopes := dagql.WithCallScopes(ctx)
			defer func() { keepWithWhatItRead(resolverCtx, scopes, "test load", err) }()
			_ = read(ctx, "fails")
			return object(ctx, "loadsFailedRead")
		}),
		dagql.NodeFunc("expandsAsks", func(ctx context.Context, _ dagql.ObjectResult[*core.Query], _ struct{}) (dagql.ObjectResult[*core.Agent], error) {
			return keptExpansion(ctx, func(ctx context.Context) (dagql.ObjectResult[*core.Agent], error) {
				if err := read(ctx, "asks"); err != nil {
					return dagql.ObjectResult[*core.Agent]{}, err
				}
				return object(ctx, "expandsAsks")
			})
		}),
		dagql.NodeFunc("expandsReads", func(ctx context.Context, _ dagql.ObjectResult[*core.Query], _ struct{}) (dagql.ObjectResult[*core.Agent], error) {
			return keptExpansion(ctx, func(ctx context.Context) (dagql.ObjectResult[*core.Agent], error) {
				if err := read(ctx, "reads"); err != nil {
					return dagql.ObjectResult[*core.Agent]{}, err
				}
				return object(ctx, "expandsReads")
			})
		}),
		dagql.NodeFunc("loadsAsks", func(ctx context.Context, _ dagql.ObjectResult[*core.Query], _ struct{}) (res dagql.ObjectResult[*core.Agent], err error) {
			resolverCtx := ctx
			ctx, scopes := dagql.WithCallScopes(ctx)
			defer func() { keepWithWhatItRead(resolverCtx, scopes, "test load", err) }()
			if err := read(ctx, "asks"); err != nil {
				return res, err
			}
			return object(ctx, "loadsAsks")
		}),
		dagql.NodeFunc("loadsReads", func(ctx context.Context, _ dagql.ObjectResult[*core.Query], _ struct{}) (res dagql.ObjectResult[*core.Agent], err error) {
			resolverCtx := ctx
			ctx, scopes := dagql.WithCallScopes(ctx)
			defer func() { keepWithWhatItRead(resolverCtx, scopes, "test load", err) }()
			if err := read(ctx, "reads"); err != nil {
				return res, err
			}
			return object(ctx, "loadsReads")
		}),
	}.Install(srv)

	for _, tc := range []struct {
		field  string
		reused bool
	}{
		{"expandsAsks", false},
		{"loadsAsks", false},
		{"expandsReads", true},
		{"loadsReads", true},
		// A resolver that catches the failure of a call that declined reuse,
		// and keeps a fallback, doesn't keep it for other calls.
		{"expandsFailedAsk", false},
		{"loadsFailedAsk", false},
		{"expandsFailedRead", true},
		{"loadsFailedRead", true},
	} {
		t.Run(tc.field, func(t *testing.T) {
			for range 2 {
				require.NoError(t, read(ctx, tc.field))
			}
			if tc.reused {
				require.Equal(t, 1, count(tc.field), "a resolver over calls that didn't decline reuse is reused")
			} else {
				require.Equal(t, 2, count(tc.field), "a resolver over a call that declined reuse runs for every call")
			}
		})
	}
	require.Equal(t, 4, count("asks"), "the call that declined reuse ran every time it was read")
	require.Equal(t, 1, count("reads"), "a call that didn't is read once")

	// A resolver that fails over a call that declined reuse, and fails, still
	// stands for it: the caller that catches its error learns it.
	for _, field := range []string{"expandsAndFails", "loadsAndFails"} {
		t.Run(field, func(t *testing.T) {
			scoped, scopes := dagql.WithCallScopes(ctx)
			require.Error(t, read(scoped, field))
			require.True(t, scopes.ReuseDeclined(), "the failed resolver declined reuse")
		})
	}
	scoped, scopes := dagql.WithCallScopes(ctx)
	require.Error(t, read(scoped, "fails"))
	require.False(t, scopes.ReuseDeclined(), "a failed call that didn't decline reuse says nothing")
}
