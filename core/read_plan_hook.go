package core

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/util/hashutil"
)

// moduleReadHook is the hook (dagql.ReadPlanHook) of a field that runs a
// function of a module. It says what fixes a call of the function apart from
// the commit it is made at, so that dagql can record what the function reads
// of the commit and answer a call at another one that reads the same
// (dagql.ReadPlanCall).
//
//   - The base is what the function does whatever the commit: the module's
//     static implementation (Module.StaticImplementationDigest), the field,
//     its view and return type, and the arguments that are values.
//   - The slots are the receiver, a module object that carries the commit
//     through the module it holds, when the module is served from a revision
//     of a Git tree (ModuleSource.CarriesRevision), the objects of other such
//     modules that it holds, and the workspaces that it holds or that the call is
//     given, of a Git tree, which are the commit itself, or of a client's host. A
//     workspace that is held and given too is one slot, whose number the content
//     and the arguments hash, and two results that are one workspace are two. A
//     plan makes its calls on what each slot is at the commit of the call.
//   - A workspace that is a directory of the engine is an input.
//   - The other inputs are the receiver's own content, collected as its module
//     is static, and as the modules of the objects it holds are (the same
//     fields at two commits are the same input), and the arguments that are
//     results, which a record is keyed by as any call is. A receiver whose module
//     carries no commit is what the plan takes that input from.
//   - The server and the context make the calls of a plan again as the
//     function makes them, from the module as it is at the commit
//     (ActiveModuleCall), and those that read the world again, by a client that
//     is what the function's own would be (Server.OpenReplayClient).
type moduleReadHook struct {
	fn *ModuleFunction
}

var _ dagql.ReadPlanHook = (*moduleReadHook)(nil)

// newModuleReadHook is the hook of the field of fn.
func newModuleReadHook(fn *ModuleFunction) dagql.ReadPlanHook {
	return &moduleReadHook{fn: fn}
}

// Prepare says what fixes a call of the function that is about to run, or
// nil for a call that can leave no record, one whose inputs a plan cannot
// take. A call of a module that carries no revision, made by a client whose
// workspace is not identified by its content and given no workspace, reads no
// commit of a Git tree, so its exact key answers it at every one, unless it read
// the world (ReadPlanCall.OnlyWorld). dagql asks no hook for a call keyed to its session, as
// one of a function with a cache policy of "session" or "never" is. A call with
// no receiver, the constructor of a module, has no slot: the module it runs in is
// the commit, which a plan makes its calls under (ActiveModuleCall).
func (h *moduleReadHook) Prepare(ctx context.Context, req *dagql.CallRequest) (*dagql.ReadPlanCall, error) {
	fn := h.fn
	mod := fn.mod
	if mod.Self() == nil || fn.metadata == nil {
		return nil, nil
	}
	onlyWorld := !mod.Self().GetSource().CarriesRevision() && !clientWorkspaceHasContentIdentity(ctx)
	srv := dagql.CurrentDagqlServer(ctx)
	static, err := mod.Self().StaticImplementationDigest(ctx)
	if err != nil {
		return nil, err
	}

	// The receiver is the same input at two commits when its content is,
	// whichever commit its module is served from.
	content := NewCollectedContent(new(dagql.HeldDigests))
	content.moduleDigests[mod.Self()] = static
	content.held = &heldObjects{}
	var receiver dagql.AnyResult
	if req.Receiver != nil {
		receiver, err = dagql.ResultOfRef(ctx, srv, req.Receiver)
		if err != nil {
			return nil, fmt.Errorf("load receiver: %w", err)
		}
		obj, ok := dagql.UnwrapAs[*ModuleObject](receiver)
		if !ok {
			return nil, nil
		}
		content.moduleDigests[obj.Module.Self()] = static
		typ := &ModuleObjectType{mod: obj.Module, typeDef: obj.TypeDef}
		if err := typ.CollectContent(ctx, receiver, content); err != nil {
			return nil, fmt.Errorf("collect content of the receiver: %w", err)
		}
		if content.held.uncheckable {
			// the receiver holds an object of another module in two places, which
			// a plan can't tell apart
			return nil, nil
		}
	}

	base := readBase(fn, static, req)
	inputs := []dagql.ReadPlanInput{{Digest: content.Digest()}}
	if !mod.Self().GetSource().CarriesRevision() {
		// It is a slot otherwise. The function can call the object's other methods.
		inputs[0].Result = receiver
	}
	base = base.WithDelim()
	for _, arg := range req.Args {
		if arg == nil {
			continue
		}
		base = base.WithString(arg.Name)
		switch lit := arg.Value; {
		case lit == nil || lit.Kind == dagql.ResultCallLiteralKindNull:
			base = base.WithString("null")
		case lit.Kind == dagql.ResultCallLiteralKindResultRef:
			res, err := dagql.ResultOfRef(ctx, srv, lit.ResultRef)
			if err != nil {
				base.Close()
				return nil, fmt.Errorf("load argument %q: %w", arg.Name, err)
			}
			if ws, ok := dagql.UnwrapAs[*Workspace](res); ok {
				inputs, content.held.results = keyWorkspaceArg(base, inputs, content.held.results, res, ws)
				continue
			}
			base = base.WithString("result")
			inputs = append(inputs, dagql.ReadPlanInput{Result: res})
		case holdsResultRef(lit):
			// a list or an object that holds results is no input a record can
			// be keyed by
			base.Close()
			return nil, nil
		default:
			base = appendReadLiteral(base, lit)
		}
	}
	base = base.WithDelim()
	base, keyable := appendReadImplicitInputs(base, req.ImplicitInputs)
	if !keyable {
		base.Close()
		return nil, nil
	}

	deps, err := h.servedDeps(ctx)
	if err != nil || deps == nil {
		base.Close()
		return nil, err
	}
	call := &dagql.ReadPlanCall{
		BaseSelfDigest: digest.Digest(base.DigestAndClose()),
		NonRevInputs:   inputs,
		// The schema is built when a plan is made again, and from the modules
		// the replay serves at that step, which start as the module's own
		// dependencies (ActiveModuleCall).
		Server: func(ctx context.Context) (*dagql.Server, error) {
			served := deps
			if active, ok := ActiveModuleCallFromContext(ctx); ok {
				served = active.Deps()
			}
			// building the schema is the cache's own work, and no read of the
			// step it is built for, as it is where Prepare plans a call
			server, err := served.Schema(dagql.WithoutReadState(ctx))
			if err != nil {
				return nil, fmt.Errorf("serve the module's schema: %w", err)
			}
			return server, nil
		},
		Context: ReplayContext(mod, deps),
		Client:  replayClient(mod),
		// The lock of the client's workspace is the commit's where the
		// workspace is a Git ref's, which a function's lookups that the lock
		// pins read.
		WorkspaceLockIdentity: clientWorkspaceLockIdentity,
		WorkspaceLockPin:      clientWorkspaceLockPin,
	}
	if receiver != nil && mod.Self().GetSource().CarriesRevision() {
		call.Slots = append(call.Slots, receiver)
	}
	call.Slots = append(call.Slots, content.held.results...)
	call.OnlyWorld = onlyWorld && len(call.Slots) == 0
	return call, nil
}

// readBase starts the base of a call, with what the function does whatever the
// commit before its arguments: its module's static implementation, the type of
// the object it is a method of, the field, its view and its return type. Two
// types of one module can have a method of the same name, which the type tells
// apart. A call with no receiver, as the constructor of a module, is a method
// of no type, whatever the type it returns.
func readBase(fn *ModuleFunction, static digest.Digest, req *dagql.CallRequest) *hashutil.Hasher {
	var receiverType string
	if req.Receiver != nil && fn.objDef != nil {
		receiverType = fn.objDef.Name
	}
	return hashutil.NewHasher().
		WithString("ModuleFunction.read").
		WithString(static.String()).
		WithString(receiverType).
		WithString(req.Field).
		WithString(string(req.View)).
		WithString(fn.metadata.ReturnType.Self().ToType().String())
}

// servedDeps are the modules a function of the module is served, as the
// client it runs in serves them: the module's dependencies, and its own API.
func (h *moduleReadHook) servedDeps(ctx context.Context) (*SchemaBuilder, error) {
	mod := h.fn.mod
	// The modules the client of an SDK entrypoint is served, which are the
	// module's own dependencies unless its entrypoint has more of its own
	// (Module.SDKDeps): a module's process is served a subset of these.
	served := mod.Self().SDKDeps()
	if served == nil {
		return nil, nil
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	deps := served.WithRoot(query)
	if len(mod.Self().ObjectDefs) > 0 {
		deps = deps.Append(NewUserMod(mod))
	}
	return deps.ClientOwned(), nil
}

// replayClient opens the client that a plan of a function of mod makes the reads of
// the world again by (dagql.ReadPlanCall.Client). Its calls are those of the plan
// they are made for, which serves them what it does the others (ActiveModuleCall).
func replayClient(mod dagql.ObjectResult[*Module]) func(context.Context) (func(context.Context) (context.Context, error), func() error, error) {
	return func(ctx context.Context) (func(context.Context) (context.Context, error), func() error, error) {
		query, err := CurrentQuery(ctx)
		if err != nil {
			return nil, nil, err
		}
		as, done, err := query.OpenReplayClient(ctx, mod)
		if err != nil {
			return nil, nil, err
		}
		return func(ctx context.Context) (context.Context, error) {
			active, ok := ActiveModuleCallFromContext(ctx)
			if !ok {
				return nil, errors.New("the client of a plan makes a call outside of one")
			}
			req, err := as(ctx)
			if err != nil {
				return nil, err
			}
			if req, err = withPlanClient(req); err != nil {
				return nil, err
			}
			return WithActiveModuleCall(req, active), nil
		}, done, nil
	}
}

// passObjectThrough declares the result of a method that returns an object of
// its own module, in a module served from a revision, as a handle that passes
// the commit through (ReadMetadata.PassthroughHandle). The object holds its
// module, which is the commit, so a function that calls the method reads
// through the result as it does through the method's receiver, and keeps no
// answer for it: the class of such an object names the module at its commit,
// so it would be another answer at every commit. The call is a step of its own
// plan all the same, made again from the cache alone, and answered by its own
// record.
func passObjectThrough(spec *dagql.FieldSpec, fn *ModuleFunction) {
	if fn.mod.Self() == nil || !fn.mod.Self().GetSource().CarriesRevision() {
		return
	}
	if typ, ok := fn.returnType.(*ModuleObjectType); ok && sameAttachedResult(typ.mod, fn.mod) {
		spec.ReadMetadata.PassthroughHandle = true
	}
}

// Returned says how a call at another commit is given what the function
// returned. It is given as it is, unless it is, or holds, a result that carries
// the commit (holdsCommit says which), or an object that is bound to its
// commit through its module. An object of the function's own module is made
// again for the call (returnedObject).
func (h *moduleReadHook) Returned(ctx context.Context, res dagql.AnyResult, holdsCommit func(dagql.AnyResult) bool, place func(dagql.AnyResult) (dagql.ReadStepRef, bool)) (dagql.ReadReturn, error) {
	if obj, ok := dagql.UnwrapAs[*ModuleObject](res); ok {
		return h.returnedObject(obj, holdsCommit, place)
	}
	return dagql.ReadReturn{Reusable: !holdsTheCommit(res, holdsCommit)}, nil
}

// clientWorkspaceHasContentIdentity is whether the workspace the client of ctx
// is served is identified by its content, a Git ref or a directory of the
// engine, so that a function the client calls can read a commit. It reads
// without taking the read for the function that makes the call. It reports
// true when it cannot tell, so that the call keeps what it would have had.
func clientWorkspaceHasContentIdentity(ctx context.Context) bool {
	ctx = dagql.WithoutReadState(ctx)
	if bound, ok := WorkspaceFromContext(ctx); ok {
		return bound.Self().HasContentIdentity()
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return true
	}
	ws, err := query.Server.CurrentWorkspace(ctx)
	switch {
	case errors.Is(err, ErrNoCurrentWorkspace):
		return false
	case err != nil:
		return true
	}
	return ws.HasContentIdentity()
}

// errLiveLookups is why no plan can tell the lock that the lookups of a function are pinned
// by where none is (dagql.WithLiveLookups). So the function has no record of a call made
// there, and no record of another call answers one.
var errLiveLookups = errors.New("the lookups are made live, and not as the workspace lock says")

// clientWorkspaceLockIdentity identifies the lock that applies to the lookups of
// the client of ctx (Workspace.LockIdentity, hostWorkspaceLockIdentity). It reads
// without taking the read for the function that asks.
func clientWorkspaceLockIdentity(ctx context.Context) (string, error) {
	if dagql.LiveLookups(ctx) {
		return "", errLiveLookups
	}
	ctx = dagql.WithoutReadState(ctx)
	query, err := CurrentQuery(ctx)
	if err != nil {
		return "", err
	}
	ws, err := query.Server.CurrentWorkspace(ctx)
	switch {
	case errors.Is(err, ErrNoCurrentWorkspace):
		return workspaceLockNone, nil
	case err != nil:
		return "", err
	}
	if ws != nil && ws.HostPath() != "" {
		return hostWorkspaceLockIdentity(ctx, query)
	}
	return ws.LockIdentity(ctx)
}

// hostWorkspaceLockIdentity identifies the lock of a workspace on a client's disk
// by what its file pinned when the session read it, as the keys that name the lock do
// (Server.CurrentWorkspaceLockDigest).
func hostWorkspaceLockIdentity(ctx context.Context, query *Query) (string, error) {
	pins, err := query.CurrentWorkspaceLockDigest(ctx)
	if err != nil {
		return "", err
	}
	return hashutil.HashStrings("workspace-lock", "host", pins).String(), nil
}

// NoteWorkspaceLookup notes that the work under ctx looked up what lock, the one of its
// client's workspace or nil if that has none, can pin: value is what it found, in the
// lock or by itself, or "" if it found nothing that the lock pins or would.
func NoteWorkspaceLookup(ctx context.Context, lock *workspace.Lock, operation string, inputs []any, value string) {
	name, err := workspace.LookupName(workspace.CoreLockNamespace, operation, inputs)
	if err != nil {
		// Nothing tells the lookup from the others.
		dagql.MarkWorkspaceLockRead(ctx)
		return
	}
	dagql.MarkWorkspaceLookup(ctx, name, value, lock.PinnedWhenRead(operation, inputs))
}

// clientWorkspaceLockPin is what the lock of the workspace of the client of ctx pins for
// the lookup that NoteWorkspaceLookup noted by that name, and whether it does. It reads
// without taking the read for the function that asks.
func clientWorkspaceLockPin(ctx context.Context, name string) (string, bool, error) {
	if dagql.LiveLookups(ctx) {
		return "", false, errLiveLookups
	}
	ctx = dagql.WithoutReadState(ctx)
	query, err := CurrentQuery(ctx)
	if err != nil {
		return "", false, err
	}
	lock, ok, err := query.CurrentWorkspaceLock(ctx, false)
	if err != nil || !ok {
		return "", false, err
	}
	return lock.NamedLookup(name)
}

// isEncodedCallID is whether a string is the encoded ID of a result, and
// nothing else: an empty string, which decodes as no ID at all, and any string
// that is no ID are values. A string that holds an ID inside a longer text is
// not told.
func isEncodedCallID(s string) bool {
	var id call.ID
	return id.Decode(s) == nil && !collectedContentInvalidID(&id)
}

// isIDValue is whether a value is the ID scalar of a result, which a function
// that declares one as its return type returns, as the string that is its
// encoding is told (isEncodedCallID). An ID scalar that holds no ID is a value.
func isIDValue(val any) bool {
	idv, ok := dagql.UnwrapAs[dagql.IDType](val)
	if !ok {
		return false
	}
	id, err := idv.ID()
	return err == nil && !collectedContentInvalidID(id)
}

// holdsTheCommit is whether a value is, or holds, a result that carries the
// commit, or an object that carries the commit through its module: an object
// of a module, and the checks and generators of one, which hold the module
// object they run on. A workspace is the commit itself, and the cache keeps a
// result for each call that made one although they are one class: the result
// a function holds or returns need not be one the collector knows by number,
// so a workspace is told by its type. An ID names a result by its handle or
// its recipe, so it may name the commit, which the plan cannot tell from the
// ID: the ID scalar a function returns, and the string that is its encoding.
// A changeset holds the two directories it compares, and a list or a nullable
// what it wraps.
func holdsTheCommit(val dagql.Typed, holdsCommit func(dagql.AnyResult) bool) bool {
	if res, ok := val.(dagql.AnyResult); ok {
		if holdsCommit != nil && holdsCommit(res) {
			return true
		}
		val = res.Unwrap()
	}
	switch v := val.(type) {
	case nil:
		return false
	case *ModuleObject, *Check, *Generator, *Workspace:
		return true
	case dagql.String:
		return isEncodedCallID(string(v))
	case *Changeset:
		return (v.Before.Self() != nil && holdsTheCommit(v.Before, holdsCommit)) ||
			(v.After.Self() != nil && holdsTheCommit(v.After, holdsCommit))
	case dagql.Enumerable:
		for i := 1; i <= v.Len(); i++ {
			// The elements of a list of results are results, which the
			// collector knows by their place. The elements of a list of plain
			// values are the values themselves.
			elem, err := v.NthValue(i, nil)
			if err != nil {
				plain, plainErr := v.Nth(i)
				if plainErr != nil || holdsTheCommit(plain, holdsCommit) {
					return true
				}
				continue
			}
			if holdsTheCommit(elem, holdsCommit) {
				return true
			}
		}
		return false
	case dagql.Derefable:
		inner, valid := v.Deref()
		return valid && holdsTheCommit(inner, holdsCommit)
	default:
		return isIDValue(v)
	}
}

// holdsResultRef is whether a literal is, or holds, a result.
func holdsResultRef(lit *dagql.ResultCallLiteral) bool {
	if lit == nil {
		return false
	}
	switch lit.Kind {
	case dagql.ResultCallLiteralKindResultRef:
		return true
	case dagql.ResultCallLiteralKindList:
		return slices.ContainsFunc(lit.ListItems, holdsResultRef)
	case dagql.ResultCallLiteralKindObject:
		return slices.ContainsFunc(lit.ObjectFields, func(field *dagql.ResultCallArg) bool {
			return field != nil && holdsResultRef(field.Value)
		})
	default:
		return false
	}
}

// appendReadImplicitInputs adds the implicit inputs of a call to the key of its
// record, by name and by what they say, as the arguments are. It reports false
// when an input says nothing or holds a result, which no record is keyed by.
func appendReadImplicitInputs(h *hashutil.Hasher, inputs []*dagql.ResultCallArg) (*hashutil.Hasher, bool) {
	for _, input := range inputs {
		if input == nil {
			continue
		}
		h = h.WithString(input.Name)
		if input.Value == nil || holdsResultRef(input.Value) {
			return h, false
		}
		h = appendReadLiteral(h, input.Value)
	}
	return h, true
}

// appendReadLiteral adds a literal that holds no result to a hash.
func appendReadLiteral(h *hashutil.Hasher, lit *dagql.ResultCallLiteral) *hashutil.Hasher {
	if lit == nil {
		return h.WithString("null")
	}
	h = h.WithString(string(lit.Kind))
	switch lit.Kind {
	case dagql.ResultCallLiteralKindBool:
		if lit.BoolValue {
			return h.WithString("true")
		}
		return h.WithString("false")
	case dagql.ResultCallLiteralKindInt:
		return h.WithInt64(lit.IntValue)
	case dagql.ResultCallLiteralKindFloat:
		return h.WithFloat64(lit.FloatValue)
	case dagql.ResultCallLiteralKindString:
		return h.WithString(lit.StringValue)
	case dagql.ResultCallLiteralKindBytes:
		return h.WithBytes(lit.BytesValue...)
	case dagql.ResultCallLiteralKindEnum:
		return h.WithString(lit.EnumValue)
	case dagql.ResultCallLiteralKindDigestedString:
		return h.WithString(lit.DigestedStringDigest.String())
	case dagql.ResultCallLiteralKindList:
		for _, item := range lit.ListItems {
			h = appendReadLiteral(h, item)
		}
		return h.WithDelim()
	case dagql.ResultCallLiteralKindObject:
		for _, field := range lit.ObjectFields {
			if field == nil {
				continue
			}
			h = appendReadLiteral(h.WithString(field.Name), field.Value)
		}
		return h.WithDelim()
	}
	return h
}
