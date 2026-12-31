package core

import (
	"context"
	"crypto/rand"
	"fmt"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
)

// entrypointRuntimeCallKey is the context key of the function call that a
// module entrypoint's runtime is selected for.
type entrypointRuntimeCallKey struct{}

// ModuleEntrypointRuntime returns the container that the runtime member of mod's
// entrypoint declares, built (Query._moduleEntrypointRuntime), for fnCall, a call
// of mod whose resolver runs under ctx. The container is one for all the calls of
// the module's implementation, whichever session makes them.
//
// The entrypoint runs as mod itself: what it can read of mod beyond the
// implementation is in the key too (SetEntrypointRuntimeInputs).
//
// What fnCall returns can derive from the container in ways its result doesn't
// show, such as a string read from it. So the result requires the session
// resources that the container does, and fnCall is marked as the evaluation is
// (FunctionCall.madeFor).
func ModuleEntrypointRuntime(
	ctx context.Context,
	mod dagql.ObjectResult[*Module],
	fnCall *FunctionCall,
) (inst dagql.ObjectResult[*Container], _ error) {
	dag, err := CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("module entrypoint runtime: current dagql server: %w", err)
	}
	scoped, err := ImplementationScopedModule(ctx, mod)
	if err != nil {
		return inst, err
	}
	scopedID, err := scoped.ID()
	if err != nil {
		return inst, fmt.Errorf("module entrypoint runtime: implementation ID: %w", err)
	}
	modID, err := mod.ID()
	if err != nil {
		return inst, fmt.Errorf("module entrypoint runtime: module ID: %w", err)
	}
	err = dag.Select(context.WithValue(ctx, entrypointRuntimeCallKey{}, fnCall), dag.Root(), &inst, dagql.Selector{
		Field: "_moduleEntrypointRuntime",
		Args: []dagql.NamedInput{
			{Name: "implementation", Value: dagql.Opt(dagql.NewID[*Module](scopedID))},
			{Name: "module", Value: dagql.Opt(dagql.NewID[*Module](modID))},
		},
	})
	if err != nil {
		return inst, err
	}
	return inst, dagql.RequireSessionResourcesOf(ctx, inst)
}

// The names of what a module's entrypoint runtime is keyed on besides the
// module's implementation (see SetEntrypointRuntimeInputs).
const (
	entrypointRuntimeNameInput    = "moduleName"
	entrypointRuntimeVersionInput = "engineVersion"
)

// workspaceLockInput is the name of the input that KeyByWorkspaceLock sets.
const workspaceLockInput = "workspaceLock"

// KeyByWorkspaceLock puts the lock of the workspace of ctx's client into the cache
// identity of req, for a call that other sessions are answered with and whose work makes
// lookups that the lock pins. The function that makes the call has read all of the lock
// then, so this is for work that is worth it, and the call's resolver runs under
// dagql.WithWorkspaceLockKeyed. It is the lock as the session read it: a lookup that the
// session itself makes and records, for any call, would otherwise change the key of the
// session's next call.
//
// Where the lookups are made live, the lock pins none of them, and the key names their scope
// instead (dagql.KeyByLiveLookups).
func KeyByWorkspaceLock(ctx context.Context, req *dagql.CallRequest) error {
	if dagql.LiveLookups(ctx) {
		return dagql.KeyByLiveLookups(ctx, req)
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return err
	}
	lockDigest, err := query.CurrentWorkspaceLockDigest(ctx)
	if err != nil {
		// As for declared clients: a lock that can't be read must not fail
		// calls that look nothing up in it, nor let what is built meanwhile
		// be reused.
		lockDigest = "unreadable:" + rand.Text()
	}
	if lockDigest == "" {
		return nil
	}
	return req.SetImplicitInput(ctx, workspaceLockInput, dagql.NewString(lockDigest))
}

// SetEntrypointRuntimeInputs puts into the cache identity of req, a selection
// of Query._moduleEntrypointRuntime for the implementation of mod, what else the
// runtime member of mod's entrypoint can depend on:
//
//   - The name mod is loaded under and the version its API is served at. The
//     implementation is one for all the names, while the member can read how
//     the engine names the module's declarations (CurrentModule.naming).
//   - The clients declared for mod, as for its function calls: the member can
//     serve them, and the config that declares them can sit outside mod's
//     files.
//   - The workspace's lock, whose pins decide what the images and git refs that
//     the member names are, and which can sit outside mod's files too
//     (KeyByWorkspaceLock).
//
// Like a function call, it is joined only by calls that the same agent makes, or
// that none does (agentConcurrencyKey).
func SetEntrypointRuntimeInputs(ctx context.Context, mod *Module, req *dagql.CallRequest) error {
	src := mod.GetSource()
	if src == nil {
		return fmt.Errorf("module %q has no source", mod.Name())
	}
	agentConcurrencyKey(ctx, req)
	if err := req.SetImplicitInput(ctx, entrypointRuntimeNameInput, dagql.NewString(src.ModuleName)); err != nil {
		return err
	}
	if err := req.SetImplicitInput(ctx, entrypointRuntimeVersionInput, dagql.NewString(src.EngineVersion)); err != nil {
		return err
	}
	if err := KeyByWorkspaceLock(ctx, req); err != nil {
		return err
	}
	return setDeclaredClientsInputs(ctx, mod, req)
}

// EvalEntrypointRuntime runs eval, which evaluates the runtime member of a
// module's entrypoint as the function call it is given, for the resolver of
// Query._moduleEntrypointRuntime running under ctx. Every session's calls of the
// module get the container, as they get a function's cached result, so its
// evaluation is run as a function's is (ModuleFunction.Call):
//
//   - Its requests are made under the resolver's call.
//   - It stops when the session whose client it works through begins closing,
//     rather than running on while other sessions wait for it.
//   - The container requires what the evaluation borrowed of the session's
//     resources.
//   - It answers no other session when it computed over a mixed run
//     (dagql.NoteOverMixedRun), and neither does the function call that the
//     container was made for.
//   - The container isn't reused when the evaluation asked the user something
//     or read its owner's secret, and neither is the result of the function
//     call that it was made for. A function that returns a container and read
//     such a secret lets others with the secret reuse it, but this container is
//     given to calls whose results wouldn't say that they derive from it.
func EvalEntrypointRuntime(
	ctx context.Context,
	member string,
	eval func(context.Context, *FunctionCall) (ctr dagql.ObjectResult[*Container], declared bool, err error),
) (dagql.ObjectResult[*Container], bool, error) {
	fnCall := newFunctionCall(FunctionCall{Name: member})
	fnCall.madeFor, _ = ctx.Value(entrypointRuntimeCallKey{}).(*FunctionCall)
	defer func() { declineOwnerSecretReuse(ctx, fnCall, nil) }()
	fnCall.runUnder(ctx)
	fnCall.trackBorrowingUnder(ctx)
	// The collector under ctx, if one is checking what the evaluation reads
	// (dagql.WithStaticReadCheck), was taken by runUnder: the member's requests
	// carry it. What the engine does itself to evaluate the member, such as
	// loading the container the member returned, is no read of the member.
	evalCtx, stop := engine.StopWhenSessionCloses(dagql.WithoutReadState(ctx))
	ctr, declared, err := eval(evalCtx, fnCall)
	stop()
	if borrowErr := fnCall.requireBorrowed(ctx); borrowErr != nil {
		return ctr, false, borrowErr
	}
	fnCall.noteOverMixedRun(ctx)
	return ctr, declared && err == nil, err
}
