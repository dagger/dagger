package core

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/dagger/dagger/dagql"
)

// The run of a check is good for as long as the result of the check's function is. A
// function that has a TTL and is answered by the cache late in it gives the run what is
// left of it, and not another TTL.
func TestACheckRunStandsAsLongAsTheResultOfItsFunction(t *testing.T) {
	t.Parallel()
	var now atomic.Int64
	now.Store(1_800_000_000)
	f := newModuleOwnershipTest(t, dagql.WithClock(func() time.Time { return time.Unix(now.Load(), 0) }))
	ctx := f.session("check-run")
	mod := f.module(ctx, "example", moduleOwnershipModuleOpts{explicitConstructor: true})
	def := mod.Self().ObjectDefs[0].Self().AsObject.Value.Self()
	fn := def.Functions[0].Self()
	fn.AuthoredReturnType = fn.ReturnType
	fn.CacheTTLSeconds = dagql.NonNull(dagql.Int(100))
	f.install(ctx, f.dag, mod)
	var obj dagql.ObjectResult[*ModuleObject]
	require.NoError(t, (&ModTreeNode{Module: mod, Type: mod.Self().ObjectDefs[0], DagqlServer: f.dag}).DagqlValue(ctx, &obj))
	check := &Check{Receiver: obj, Function: "check", Inputs: []CallInput{{Name: "label", Value: dagql.String("ok")}}}

	runs := 0
	dagql.Fields[*Query]{
		dagql.Func("runsTheCheck", func(ctx context.Context, _ *Query, _ struct{}) (dagql.Boolean, error) {
			runs++
			result, err := check.Run(ctx)
			return dagql.Boolean(err == nil && result.Passed), err
		}),
	}.Install(f.dag)

	require.NoError(t, check.runFunction(ctx))
	for _, step := range []struct {
		after     int64
		runs      int
		functions int
	}{
		{after: 60, runs: 1, functions: 1},
		{after: 39, runs: 1, functions: 1},
		{after: 1, runs: 2, functions: 2},
		{after: 99, runs: 2, functions: 2},
		{after: 1, runs: 3, functions: 3},
	} {
		now.Add(step.after)
		var passed dagql.Boolean
		require.NoError(t, f.dag.Select(ctx, f.dag.Root(), &passed, dagql.Selector{Field: "runsTheCheck"}))
		require.True(t, bool(passed))
		require.Equal(t, step.runs, runs, "%d seconds after the start", now.Load()-1_800_000_000)
		require.Len(t, f.runtime.executed(), 1+step.functions, "the constructor and the check's function")
	}
}

// A function that runs at every call is planned as a check of its own by each, so all who
// read one check share its run, whether together or one after the other. One that is cached,
// and reads what is another at each call, is planned as the same check again, so its run is
// for no other read of it.
func TestTheReadsOfACheckShareItsRun(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		policy FunctionCachePolicy
		live   bool
		runs   int
	}{
		"a function that runs at every call":                        {policy: FunctionCachePolicyNever, runs: 1},
		"one that reads what is another at each call too":           {policy: FunctionCachePolicyNever, live: true, runs: 1},
		"a cached function":                                         {policy: FunctionCachePolicyDefault, runs: 1},
		"a cached function that reads what is another at each call": {policy: FunctionCachePolicyDefault, live: true, runs: 3},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newModuleOwnershipTest(t)
			ctx := f.session("check-reads")
			mod := f.module(ctx, "example", moduleOwnershipModuleOpts{explicitConstructor: true})
			fn := mod.Self().ObjectDefs[0].Self().AsObject.Value.Self().Functions[0].Self()
			fn.AuthoredReturnType = fn.ReturnType
			fn.CachePolicy = tc.policy
			f.install(ctx, f.dag, mod)
			var obj dagql.ObjectResult[*ModuleObject]
			require.NoError(t, (&ModTreeNode{Module: mod, Type: mod.Self().ObjectDefs[0], DagqlServer: f.dag}).DagqlValue(ctx, &obj))
			check := &Check{Receiver: obj, Function: "check", Inputs: []CallInput{{Name: "label", Value: dagql.String("ok")}}}
			dagql.Fields[*Query]{
				dagql.Func("runsTheCheck", func(ctx context.Context, _ *Query, _ struct{}) (dagql.Boolean, error) {
					result, err := check.Run(ctx)
					return dagql.Boolean(err == nil && result.Passed), err
				}),
			}.Install(f.dag)

			before := len(f.runtime.executed())
			started, proceed := make(chan struct{}), make(chan struct{})
			var once sync.Once
			f.runtime.during = func(ctx context.Context) error {
				once.Do(func() { close(started) })
				<-proceed
				if tc.live {
					dagql.MarkLiveRead(ctx)
				}
				return nil
			}
			read := func() error {
				var passed dagql.Boolean
				err := f.dag.Select(ctx, f.dag.Root(), &passed, dagql.Selector{Field: "runsTheCheck"})
				if err == nil && !bool(passed) {
					err = errors.New("the check did not pass")
				}
				return err
			}
			var together errgroup.Group
			first := make(chan struct{})
			together.Go(func() error {
				defer close(first)
				return read()
			})
			select {
			case <-started:
			case <-first:
				require.NoError(t, together.Wait())
				t.Fatal("the check passed without its function")
			}
			together.Go(read)
			close(proceed)
			require.NoError(t, together.Wait())
			require.NoError(t, read())
			require.Len(t, f.runtime.executed(), before+tc.runs)
		})
	}
}
