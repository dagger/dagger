package dagql

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql/call"
)

// codeArgEngine is an engine with a module loaded, whose process is a field that
// takes the module as an argument, as withExec does: a hook gives it the module
// where the caller doesn't.
type codeArgEngine struct {
	*adoptTest
	module AnyResult
	// hooked and ran count the runs of the field's hook and of the process.
	hooked, ran int
}

// newCodeArgEngine loads the module from source. Each load is a run of its own,
// and they all carry one implementation digest. With marked, the argument is
// declared to be code.
func newCodeArgEngine(t *testing.T, name, source string, marked bool) *codeArgEngine {
	t.Helper()
	e := &codeArgEngine{adoptTest: newAdoptTest(t, filepath.Join(t.TempDir(), name+".db"))}
	type processArgs struct {
		ModuleContext Optional[ID[*adoptTestValue]] `name:"moduleContext" internal:"true"`
	}
	process := NodeFuncWithDynamicInputs("process", func(ctx context.Context, _ ObjectResult[*adoptTestValue], _ processArgs) (ObjectResult[*adoptTestValue], error) {
		e.ran++
		made := &adoptTestValue{
			partTestValue: partTestValue{Name: "value", Parts: map[string]partTestState{"snapshot": {}}},
			steps:         &adoptTestSteps{name: "process on " + name},
		}
		made.run("snapshot")
		return NewObjectResultForCurrentCall(ctx, e.srv, made)
	}, func(ctx context.Context, _ ObjectResult[*adoptTestValue], args processArgs, req *CallRequest) error {
		e.hooked++
		if args.ModuleContext.Valid {
			return nil
		}
		id, err := e.module.ID()
		if err != nil {
			return err
		}
		return req.SetArgInput(ctx, "moduleContext", Opt(NewID[*adoptTestValue](id)), false)
	}).IsPersistable()
	if marked {
		process = process.Args(Arg("moduleContext").Code())
	}
	Fields[*adoptTestValue]{process}.Install(e.srv)

	e.module = e.sel(e.sel(nil, source), "lazy")
	e.evaluate(e.module)
	implementation := digest.FromString("the module's implementation")
	require.NoError(t, e.c.TeachContentDigest(e.ctx, e.module, implementation, call.ExtraDigestLabelLookupOnly))
	return e
}

// namings are the digests by which e takes the call frame, or its module: its K,
// its held digest and its term's last input.
func (e *codeArgEngine) namings(t *testing.T, frame *ResultCall) []digest.Digest {
	t.Helper()
	key, err := e.c.callKey(frame)
	require.NoError(t, err)
	held, err := new(HeldDigests).OfCall(e.ctx, frame)
	require.NoError(t, err)
	_, refs, err := frame.selfDigestAndInputRefs(e.c)
	require.NoError(t, err)
	require.Len(t, refs, 2)
	module, err := refs[1].inputValue(e.c)
	require.NoError(t, err)
	return []digest.Digest{key, held, module}
}

// Two engines load one module, each in a run of its own. An argument that is the
// module's code gives both one call of its process, so an engine that receives
// the other's result finds it. It does so for a call loaded from an ID as well,
// which no hook runs for. An argument that isn't marked goes by its value, which
// is the engine's own run.
func TestCodeArgumentGoesByTheImplementation(t *testing.T) {
	t.Parallel()
	for _, marked := range []bool{true, false} {
		t.Run(fmt.Sprintf("marked=%t", marked), func(t *testing.T) {
			t.Parallel()
			first, second := newCodeArgEngine(t, "first", "x", marked), newCodeArgEngine(t, "second", "y", marked)
			theirs := first.sel(first.sel(nil, "base"), "process")
			landed := landingTestMerge(t, second.ctx, second.c, exportTestBundle(t, first.ctx, first.c, theirs))
			answer := landed[first.id(theirs)]
			require.NotZero(t, answer)

			// The ID is of the call over the second engine's module, and comes from an
			// engine that isn't the second, which hasn't made the call yet.
			third := newCodeArgEngine(t, "third", "y", marked)
			original := third.sel(third.sel(nil, "base"), "process")
			id, err := original.RecipeID(third.ctx)
			require.NoError(t, err)
			loaded, err := second.srv.Load(second.ctx, id)
			require.NoError(t, err)
			require.Equal(t, marked, second.id(loaded) == answer, "loaded from an ID")
			require.Equal(t, marked, second.hooked == 0, "the ID's call was found as it is written")

			ours := second.sel(second.sel(nil, "base"), "process")
			require.Equal(t, marked, second.id(ours) == answer, "selected")
			require.Equal(t, marked, second.ran == 0)
			// Every name of the call takes the module in the same way, also where the
			// call is written inline in an ID, at a cache that holds none of it.
			frame := func(res AnyResult) *ResultCall { return res.cacheSharedResult().loadResultCall() }
			fresh := newCodeArgEngine(t, "fresh", "z", marked)
			inline, err := resultCallFromRecipeIDInput(fresh.ctx, id, recipeCallMemo{})
			require.NoError(t, err)
			held, written := third.namings(t, frame(original)), fresh.namings(t, inline)
			for i, naming := range first.namings(t, frame(theirs)) {
				require.Equal(t, marked, naming == held[i], "naming %d", i)
				require.Equal(t, marked, naming == written[i], "naming %d, written inline", i)
			}
		})
	}
}

// A process runs over a module's code, and yet each run of it is a value of its
// own: an engine that has made one doesn't take another engine's run for it, and
// what is computed over the two stays apart.
func TestRunsOverCodeArgumentStayApart(t *testing.T) {
	t.Parallel()
	first, second := newCodeArgEngine(t, "first", "x", true), newCodeArgEngine(t, "second", "y", true)
	theirs := first.sel(first.sel(nil, "base"), "process")
	ours := second.sel(second.sel(nil, "base"), "process")
	landed := landingTestMerge(t, second.ctx, second.c, exportTestBundle(t, first.ctx, first.c, theirs))
	theirID := landed[first.id(theirs)]
	require.NotZero(t, theirID)
	require.NotEqual(t, second.id(ours), theirID)
	require.False(t, landingTestInClass(second.c, second.id(ours), theirID))
	require.False(t, landingTestInClass(second.c, theirID, second.id(ours)))
}
