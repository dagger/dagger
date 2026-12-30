package core

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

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
