package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core/gitref"
	"github.com/dagger/dagger/core/modules"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/engineutil"
)

const lockedTestCommit = "0123456789abcdef0123456789abcdef01234567"

// lockedRuntime runs the functions of a lockedModuleTest: plan and build, locked ones, install and
// daily, whose code calls plan by a request of its own, and overDaily, whose code calls daily. The
// result of daily has a TTL.
type lockedRuntime struct {
	*moduleOwnershipRuntime
	f *lockedModuleTest

	mu       sync.Mutex
	planned  []*FunctionCall
	installs int
	// plans is what plan does, if set, in place of returning which of its runs it is.
	plans func(ctx context.Context, run int, call *FunctionCall) (string, error)
	// started is the context of each run of plan, as the engine started it.
	started []context.Context
}

func (r *lockedRuntime) AsRuntime() (Runtime, bool) { return r, true }

func (r *lockedRuntime) CloneForModuleSource(*ModuleSource) SDK { return r }

func (r *lockedRuntime) Runtime(context.Context, *SchemaBuilder, dagql.ObjectResult[*ModuleSource]) (ModuleRuntime, error) {
	return r, nil
}

func (r *lockedRuntime) Call(ctx context.Context, md *engineutil.ExecutionMetadata, call *FunctionCall, mod dagql.ObjectResult[*Module]) error {
	// A request of the function's code carries nothing of ctx but what the call hands on.
	request := call.ContextForRequests(r.f.session(r.f.current))
	switch call.Name {
	case "plan", "build":
		r.mu.Lock()
		r.planned = append(r.planned, call)
		r.started = append(r.started, ctx)
		run := len(r.planned)
		r.mu.Unlock()
		value := fmt.Sprint("plan ", run)
		if r.plans != nil {
			var err error
			if value, err = r.plans(request, run, call); err != nil {
				return err
			}
		}
		return call.ReturnValue(ctx, JSON(fmt.Sprintf("%q", value)))
	case "install", "daily":
		r.mu.Lock()
		r.installs++
		r.mu.Unlock()
		// as Query.currentNode returns it
		value, err := r.f.plan(request, call.ParentTyped().(dagql.AnyObjectResult), "curl")
		if err != nil {
			value = "caught"
		}
		return call.ReturnValue(ctx, JSON(fmt.Sprintf("%q", "with "+value)))
	case "overDaily":
		value, err := r.f.value(request, call.ParentTyped().(dagql.AnyObjectResult), "daily")
		if err != nil {
			return err
		}
		return call.ReturnValue(ctx, JSON(fmt.Sprintf("%q", value)))
	default:
		return r.moduleOwnershipRuntime.Call(ctx, md, call, mod)
	}
}

func (r *lockedRuntime) runs() (plans, installs int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.planned), r.installs
}

// lockedModuleTest is a module with a locked function, for sessions that each have a lock.
type lockedModuleTest struct {
	*moduleOwnershipTest
	runtime *lockedRuntime
	server  *mockServer
	// current is the session that is open, and mod the module that it is served.
	current string
	mod     dagql.ObjectResult[*Module]
}

func newLockedModuleTest(t *testing.T) *lockedModuleTest {
	t.Helper()
	f := &lockedModuleTest{moduleOwnershipTest: newModuleOwnershipTest(t)}
	f.runtime = &lockedRuntime{moduleOwnershipRuntime: f.moduleOwnershipTest.runtime, f: f}
	f.server = f.root.Server.(*moduleObjectTestServer).mockServer
	return f
}

// open opens a session that is served the module, loaded at the version asked for, and has the
// lock, or none.
func (f *lockedModuleTest) open(session string, lock *workspace.Lock, writable bool, version string) context.Context {
	f.t.Helper()
	f.current = session
	f.server.workspaceLock, f.server.lockWritable = lock, writable
	ctx := f.session(session)
	mod := f.module(ctx, "example", moduleOwnershipModuleOpts{git: true})
	src := mod.Self().Source.Value.Self()
	src.SDKImpl = f.runtime
	src.SourceRootSubpath = "."
	src.Git = &GitModuleSource{CloneRef: "https://github.com/acme/module", Commit: lockedTestCommit, RequestedVersion: version}

	attached := func(op string, def *TypeDef) dagql.ObjectResult[*TypeDef] {
		return newTypeDefAttachedResult(f.t, ctx, f.cache, f.dag, op, def)
	}
	str := attached("locked-string", &TypeDef{Kind: TypeDefKindString})
	optional := attached("locked-optional", &TypeDef{Kind: TypeDefKindString, Optional: true})
	list := newTypeDefAttachedResult(f.t, ctx, f.cache, f.dag, "locked-list", &ListTypeDef{ElementTypeDef: str})
	strs := attached("locked-strings", (&TypeDef{}).WithListOf(list))
	plan := NewFunction("plan", str)
	plan.CachePolicy = FunctionCachePolicyLock
	plan.Args = dagql.ObjectResultArray[*FunctionArg]{
		newTypeDefDetachedResult(f.t, f.dag, "locked-arg-packages", NewFunctionArg("packages", strs, "", nil, "", "", nil, nil)),
		newTypeDefDetachedResult(f.t, f.dag, "locked-arg-arch", NewFunctionArg("arch", str, "", JSON(`"x86_64"`), "", "", nil, nil)),
		newTypeDefDetachedResult(f.t, f.dag, "locked-arg-branch", NewFunctionArg("branch", optional, "", nil, "", "", nil, nil)),
	}
	member := newTypeDefDetachedResult(f.t, f.dag, "locked-arch-member", NewEnumMemberTypeDef("Arm", "arm64", "", nil, dagql.ObjectResult[*SourceMap]{}))
	enum := NewEnumTypeDef("Arch", "", dagql.ObjectResult[*SourceMap]{})
	enum.Members = dagql.ObjectResultArray[*EnumMemberTypeDef]{member}
	arch := attached("locked-arch", (&TypeDef{}).WithEnum(newTypeDefDetachedResult(f.t, f.dag, "locked-arch-enum", enum)))
	mod.Self().EnumDefs = dagql.ObjectResultArray[*TypeDef]{arch}
	arches := newTypeDefAttachedResult(f.t, ctx, f.cache, f.dag, "locked-arch-list", &ListTypeDef{ElementTypeDef: arch})
	build := NewFunction("build", str)
	build.CachePolicy = FunctionCachePolicyLock
	build.Args = dagql.ObjectResultArray[*FunctionArg]{
		newTypeDefDetachedResult(f.t, f.dag, "locked-arg-arches", NewFunctionArg("arches", attached("locked-arches", (&TypeDef{}).WithListOf(arches)), "", JSON(`["ARM"]`), "", "", nil, nil)),
	}
	daily := NewFunction("daily", str)
	daily.CacheTTLSeconds = dagql.NonNull(dagql.Int(3600))
	main := mod.Self().ObjectDefs[0].Self().AsObject.Value.Self()
	main.Functions = append(main.Functions,
		newTypeDefDetachedResult(f.t, f.dag, "locked-build", build),
		newTypeDefDetachedResult(f.t, f.dag, "locked-daily", daily),
		newTypeDefDetachedResult(f.t, f.dag, "locked-over-daily", NewFunction("overDaily", str)),
		newTypeDefDetachedResult(f.t, f.dag, "locked-plan", plan),
		newTypeDefDetachedResult(f.t, f.dag, "locked-install", NewFunction("install", str)),
	)
	f.install(ctx, f.dag, mod)
	f.mod = mod
	return ctx
}

func (f *lockedModuleTest) receiver(ctx context.Context, fields ...string) dagql.AnyObjectResult {
	f.t.Helper()
	selectors := make([]dagql.Selector, len(fields))
	for i, field := range fields {
		selectors[i] = dagql.Selector{Field: field}
	}
	var obj dagql.AnyObjectResult
	require.NoError(f.t, f.dag.Select(ctx, f.dag.Root(), &obj, selectors...))
	return obj
}

func (f *lockedModuleTest) plan(ctx context.Context, receiver dagql.AnyObjectResult, packages ...string) (string, error) {
	var value dagql.String
	err := f.dag.Select(ctx, receiver, &value, dagql.Selector{Field: "plan", Args: []dagql.NamedInput{
		{Name: "packages", Value: dagql.ArrayInput[dagql.String](dagql.NewStringArray(packages...))},
	}})
	return value.String(), err
}

// value is what a function of the receiver that takes no arguments returns.
func (f *lockedModuleTest) value(ctx context.Context, receiver dagql.AnyObjectResult, function string) (string, error) {
	var value dagql.String
	err := f.dag.Select(ctx, receiver, &value, dagql.Selector{Field: function})
	return value.String(), err
}

func (f *lockedModuleTest) installed(ctx context.Context) string {
	f.t.Helper()
	value, err := f.value(ctx, f.receiver(ctx, "example"), "install")
	require.NoError(f.t, err)
	return value
}

// lockedInputs are the inputs of the entry of a call of plan.
func lockedInputs(packages ...any) []any {
	return []any{[]any{"arch", "x86_64"}, []any{"branch", nil}, []any{"packages", packages}}
}

func lockOfPlans(t *testing.T, namespace string, values map[string]string) *workspace.Lock {
	t.Helper()
	lock := workspace.NewLock()
	for pkg, value := range values {
		require.NoError(t, lock.SetLookup(namespace, "plan", lockedInputs(pkg), value))
	}
	return lock
}

// A locked function runs once for an entry of the lock, and the function that calls it is
// answered in any later session whose lock has the entry as it was. Neither is where the lock
// has none, or where nothing can be recorded in it.
func TestALockedFunctionRunsOnceForAnEntryOfTheLock(t *testing.T) {
	t.Parallel()
	const namespace = "github.com/acme/module"
	f := newLockedModuleTest(t)
	first := workspace.NewLock()
	for _, tc := range []struct {
		name            string
		lock            *workspace.Lock
		readOnly        bool
		want            string
		plans, installs int
	}{
		{name: "the first session", lock: first, want: "with plan 1", plans: 1, installs: 1},
		{name: "one with the lock it wrote", lock: lockOfPlans(t, namespace, map[string]string{"curl": "plan 1"}), want: "with plan 1"},
		{name: "one that can't write it", lock: lockOfPlans(t, namespace, map[string]string{"curl": "plan 1"}), readOnly: true, want: "with plan 1"},
		{name: "with an entry of another call", lock: lockOfPlans(t, namespace, map[string]string{"curl": "plan 1", "git": "g"}), want: "with plan 1"},
		{name: "another value", lock: lockOfPlans(t, namespace, map[string]string{"curl": "updated"}), want: "with updated", installs: 1},
		{name: "no entry", lock: workspace.NewLock(), want: "with plan 2", plans: 1, installs: 1},
		{name: "no entry, and nowhere to write one", lock: workspace.NewLock(), readOnly: true, want: "with plan 3", plans: 1, installs: 1},
		{name: "the same again", lock: workspace.NewLock(), readOnly: true, want: "with plan 4", plans: 1, installs: 1},
		{name: "no lock", want: "with plan 5", plans: 1, installs: 1},
		{name: "none again", want: "with plan 6", plans: 1, installs: 1},
		{name: "an entry of another address", lock: lockOfPlans(t, "github.com/acme/fork", map[string]string{"curl": "plan 1"}), want: "with plan 7", plans: 1, installs: 1},
		{name: "the first entry is back", lock: lockOfPlans(t, namespace, map[string]string{"curl": "plan 1"}), want: "with plan 1"},
	} {
		plansBefore, installsBefore := f.runtime.runs()
		ctx := f.open(tc.name, tc.lock, tc.lock != nil && !tc.readOnly, "")
		for range 2 {
			require.Equal(t, tc.want, f.installed(ctx), tc.name)
		}
		plans, installs := f.runtime.runs()
		require.Equal(t, tc.plans, plans-plansBefore, "runs of plan: %s", tc.name)
		require.Equal(t, tc.installs, installs-installsBefore, "runs of install: %s", tc.name)
		if tc.readOnly {
			_, recorded := tc.lock.GetLookup(namespace, "plan", lockedInputs("curl"))
			require.Equal(t, tc.plans == 0, recorded, tc.name)
		}
	}
	require.Equal(t, []workspace.LookupEntry{{Namespace: namespace, Operation: "plan", Inputs: lockedInputs("curl"), Value: "plan 1"}}, first.Entries())
}

// The entry says all that the function is given: each argument that it declares, and nothing of
// the object that it is called on.
func TestALockedFunctionIsGivenItsArgumentsAlone(t *testing.T) {
	t.Parallel()
	f := newLockedModuleTest(t)
	lock := workspace.NewLock()
	ctx := f.open("session", lock, true, "")
	made, copied := f.receiver(ctx, "example"), f.receiver(ctx, "example", "copy")
	for _, receiver := range []dagql.AnyObjectResult{made, copied} {
		value, err := f.plan(ctx, receiver, "git", "curl")
		require.NoError(t, err)
		require.Equal(t, "plan 1", value)
	}
	value, err := f.plan(ctx, made, "curl", "git")
	require.NoError(t, err)
	require.Equal(t, "plan 2", value, "the order of a list is a part of it")

	require.Len(t, lock.Entries(), 2)
	for _, call := range f.runtime.planned {
		require.True(t, call.Locked)
		require.JSONEq(t, "{}", string(call.Parent))
		require.Equal(t, "example", call.ParentName)
		require.Nil(t, call.ParentTyped())
	}
}

// A call that leaves an argument out has the entry of one that is given the default, also where
// that is a list of members of an enum of the module's, which the function has other names for.
func TestALockedFunctionLooksUpItsDefaults(t *testing.T) {
	t.Parallel()
	f := newLockedModuleTest(t)
	lock := workspace.NewLock()
	ctx := f.open("session", lock, true, "")
	arch := func(name string) *dagql.EnumValueName { return &dagql.EnumValueName{Enum: "Arch", Name: name} }
	for _, args := range [][]dagql.NamedInput{nil, {{
		Name: "arches", Value: dagql.DynamicArrayInput{Elem: arch(""), Values: []dagql.Input{arch("ARM")}},
	}}} {
		var value dagql.String
		require.NoError(t, f.dag.Select(ctx, f.receiver(ctx, "example"), &value, dagql.Selector{Field: "build", Args: args}))
		require.Equal(t, "plan 1", value.String())
	}
	require.Len(t, f.runtime.planned, 1, "the second call finds the entry of the first")
	require.Len(t, f.runtime.planned[0].InputArgs, 1)
	require.JSONEq(t, `["Arm"]`, string(f.runtime.planned[0].InputArgs[0].Value))
	require.Len(t, lock.Entries(), 1)
	require.Equal(t, []any{[]any{"arches", []any{"Arm"}}}, lock.Entries()[0].Inputs)
}

// Each address that a module is loaded by has entries of its own, in one session as well.
func TestALockedFunctionHasAnEntryForEachAddressOfItsModule(t *testing.T) {
	t.Parallel()
	f := newLockedModuleTest(t)
	lock := workspace.NewLock()
	for i, version := range []string{"", lockedTestCommit, "v1.2.3"} {
		ctx := f.open("session", lock, true, version)
		for range 2 {
			require.Equal(t, fmt.Sprint("with plan ", i+1), f.installed(ctx))
		}
	}
	namespaces := map[string]string{}
	for _, entry := range lock.Entries() {
		namespaces[entry.Namespace] = entry.Value
	}
	require.Equal(t, map[string]string{
		"github.com/acme/module":                     "plan 1",
		"github.com/acme/module@" + lockedTestCommit: "plan 2",
		"github.com/acme/module@v1.2.3":              "plan 3",
	}, namespaces)
}

// What the code of a locked function looks up is what is there now, whatever makes the lookup
// for it, and what starts it finds in the lock what it looks up. A locked function that another
// one calls records nothing.
func TestALockedFunctionLooksUpWhatIsThereNow(t *testing.T) {
	t.Parallel()
	f := newLockedModuleTest(t)
	lock := workspace.NewLock()
	require.NoError(t, lock.SetLookup("github.com/acme/module", "plan", lockedInputs("inner"), "pinned"))
	f.runtime.plans = func(request context.Context, run int, call *FunctionCall) (string, error) {
		require.True(t, dagql.LiveLookups(request))
		_, _, err := clientWorkspaceLockPin(request, "any")
		require.ErrorIs(t, err, errLiveLookups)
		_, err = clientWorkspaceLockIdentity(request)
		require.ErrorIs(t, err, errLiveLookups)
		if slices.ContainsFunc(call.InputArgs, func(arg *FunctionCallArgValue) bool { return string(arg.Value) == `["inner"]` }) {
			return fmt.Sprint("live ", run), nil
		}
		return f.plan(request, f.receiver(request, "example"), "inner")
	}
	ctx := f.open("session", lock, true, "")
	value, err := f.plan(ctx, f.receiver(ctx, "example"), "outer")
	require.NoError(t, err)
	require.Equal(t, "live 2", value)
	for _, started := range f.runtime.started {
		require.False(t, dagql.LiveLookups(started))
	}

	entries := map[string]string{}
	for _, entry := range lock.Entries() {
		entries[fmt.Sprint(entry.Inputs)] = entry.Value
	}
	require.Equal(t, map[string]string{
		"[[arch x86_64] [branch <nil>] [packages [outer]]]": "live 2",
		"[[arch x86_64] [branch <nil>] [packages [inner]]]": "pinned",
	}, entries)

	value, err = f.plan(ctx, f.receiver(ctx, "example"), "inner")
	require.NoError(t, err)
	require.Equal(t, "pinned", value, "what the function was called for live is no answer to a call that isn't")
}

// A function is run for what a locked function looks up live, and for the calls that the lock
// pins lookups for, and neither is answered with the other's. That holds for one whose result
// has a TTL, and for one that calls it and is told nothing of its lookups.
func TestALockedFunctionSharesNoResultWithOtherCalls(t *testing.T) {
	t.Parallel()
	for _, function := range []string{"daily", "overDaily"} {
		for _, pinnedFirst := range []bool{true, false} {
			f := newLockedModuleTest(t)
			f.runtime.plans = func(request context.Context, _ int, call *FunctionCall) (string, error) {
				if slices.ContainsFunc(call.InputArgs, func(arg *FunctionCallArgValue) bool { return string(arg.Value) == `["outer"]` }) {
					return f.value(request, f.receiver(request, "example"), function)
				}
				return "live", nil
			}
			pinned := func(session string) {
				ctx := f.open(session, lockOfPlans(t, "github.com/acme/module", map[string]string{"curl": "pinned"}), true, "")
				value, err := f.value(ctx, f.receiver(ctx, "example"), function)
				require.NoError(t, err)
				require.Equal(t, "with pinned", value, function)
			}
			if pinnedFirst {
				pinned("before")
			}
			ctx := f.open("session", workspace.NewLock(), true, "")
			value, err := f.plan(ctx, f.receiver(ctx, "example"), "outer")
			require.NoError(t, err)
			require.Equal(t, "with live", value, function)
			pinned("after")
			_, runs := f.runtime.runs()
			require.Equal(t, 2, runs, function)
		}
	}
}

// What is keyed by the lock is keyed by what makes the lookups live, where they are.
func TestKeyByWorkspaceLock(t *testing.T) {
	t.Parallel()
	f := newLockedModuleTest(t)
	keyIn := func(ctx context.Context) string {
		req := &dagql.CallRequest{ResultCall: moduleObjectTestSyntheticCall("listing", dagql.String(""))}
		require.NoError(t, KeyByWorkspaceLock(ctx, req))
		key, err := req.RecipeDigest(ctx)
		require.NoError(t, err)
		return key.String()
	}
	ctx := f.open("session", nil, true, "")
	none := keyIn(ctx)
	live := keyIn(dagql.WithLiveLookups(ctx, "one"))
	f.server.workspaceLock = lockOfPlans(t, "github.com/acme/module", map[string]string{"curl": "pinned"})
	locked := keyIn(ctx)
	require.NotEqual(t, none, locked)
	require.NotContains(t, []string{none, locked}, live)
	require.Equal(t, live, keyIn(dagql.WithLiveLookups(ctx, "one")), "the lock pins none of its lookups")
	require.NotEqual(t, live, keyIn(dagql.WithLiveLookups(ctx, "two")))
}

// A call that no entry of the lock can stand for records none, and is made again in the next
// session, as is the function that caught its failure.
func TestALockedFunctionRecordsOnlyWhatTheLockCanHold(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		pkg   string
		plans func(context.Context, int, *FunctionCall) (string, error)
		fails string
	}{
		{name: "it fails", pkg: "curl", plans: func(context.Context, int, *FunctionCall) (string, error) { return "", errors.New("no index") }, fails: "no index"},
		{name: "nothing", pkg: "curl", plans: func(context.Context, int, *FunctionCall) (string, error) { return "", nil }, fails: "empty string"},
		{name: "a credential given", pkg: "https://user:secret@example.com/repo"},
		{name: "a credential returned", pkg: "curl", plans: func(context.Context, int, *FunctionCall) (string, error) {
			return `{"url":"https://token@example.com/curl.apk"}`, nil
		}},
		{name: "the user's answer", pkg: "curl", plans: func(_ context.Context, _ int, call *FunctionCall) (string, error) {
			call.MarkPrompted()
			return "yes", nil
		}},
		{name: "a secret of the session's owner", pkg: "curl", plans: func(_ context.Context, _ int, call *FunctionCall) (string, error) {
			call.MarkOwnerSecretRead()
			return "secret", nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newLockedModuleTest(t)
			f.runtime.plans = tc.plans
			for i := range 2 {
				lock := workspace.NewLock()
				ctx := f.open(fmt.Sprint("session ", i), lock, true, "")
				_, err := f.plan(ctx, f.receiver(ctx, "example"), tc.pkg)
				if tc.fails != "" {
					require.ErrorContains(t, err, tc.fails)
				} else {
					require.NoError(t, err)
				}
				require.Empty(t, lock.Entries())
				plans, _ := f.runtime.runs()
				require.Equal(t, i+1, plans)
			}
			if tc.fails == "" {
				return
			}
			for i := range 2 {
				ctx := f.open(fmt.Sprint("catching session ", i), workspace.NewLock(), true, "")
				require.Equal(t, "with caught", f.installed(ctx))
				_, installs := f.runtime.runs()
				require.Equal(t, i+1, installs)
			}
		})
	}
}

// Of two calls that found no entry and ran at once, both return the value of the first that
// recorded one.
func TestLockedFunctionsThatRunAtOnceReturnOneValue(t *testing.T) {
	t.Parallel()
	f := newLockedModuleTest(t)
	lock := workspace.NewLock()
	f.runtime.plans = func(context.Context, int, *FunctionCall) (string, error) {
		_, err := lock.GetOrSetLookup("github.com/acme/module", "plan", lockedInputs("curl"), "first")
		return "second", err
	}
	ctx := f.open("session", lock, true, "")
	value, err := f.plan(ctx, f.receiver(ctx, "example"), "curl")
	require.NoError(t, err)
	require.Equal(t, "first", value)
}

// An update runs the function that each entry is of again, with the arguments that the entry has,
// and leaves an entry that no call finds by now as it is.
func TestUpdateLockedFunctionEntries(t *testing.T) {
	t.Parallel()
	const namespace = "github.com/acme/module"
	written := workspace.NewLock()
	for _, entry := range []workspace.LookupEntry{
		{Namespace: namespace, Operation: "plan", Inputs: lockedInputs("curl")},
		{Namespace: namespace, Operation: "plan", Inputs: lockedInputs("git", "curl")},
		{Namespace: namespace, Operation: "plan", Inputs: lockedInputs("without arch")[1:]},
		{Namespace: namespace, Operation: "plan", Inputs: append(lockedInputs("with another"), []any{"zone", 1})},
		{Namespace: namespace, Operation: "plan", Inputs: []any{[]any{"arch", "x86_64"}, []any{"branch", nil}, []any{"packages", "no list"}}},
		{Namespace: namespace, Operation: "plan", Inputs: []any{[]any{"arch", "x86_64"}, []any{"branch", nil}, []any{"packages", nil}}},
		{Namespace: namespace, Operation: "plan", Inputs: []any{[]any{"arch", nil}, []any{"branch", nil}, []any{"packages", []any{"no arch"}}}},
		{Namespace: namespace, Operation: "plan", Inputs: lockedInputs(1)},
		{Namespace: namespace, Operation: "install"},
		{Namespace: "./gone", Operation: "plan", Inputs: lockedInputs("curl")},
		{Namespace: workspace.CoreLockNamespace, Operation: workspace.LockOperationOCISHA, Inputs: []any{"docker.io/library/alpine:3"}},
	} {
		require.NoError(t, written.SetLookup(entry.Namespace, entry.Operation, entry.Inputs, "old"))
	}
	data, err := written.Marshal()
	require.NoError(t, err)

	update := func(plans func(packages string) (string, error)) (map[string]string, error) {
		f := newLockedModuleTest(t)
		lock, err := workspace.ParseLock(data)
		require.NoError(t, err)
		f.runtime.plans = func(request context.Context, _ int, call *FunctionCall) (string, error) {
			require.True(t, dagql.LiveLookups(request))
			args := map[string]string{}
			for _, arg := range call.InputArgs {
				args[arg.Name] = string(arg.Value)
			}
			packages := args["packages"]
			require.Equal(t, map[string]string{"arch": `"x86_64"`, "packages": packages}, args)
			return plans(packages)
		}
		dagql.Fields[*Query]{
			dagql.Func("update", func(ctx context.Context, _ *Query, _ struct{}) (dagql.Boolean, error) {
				return true, UpdateLockedFunctionEntries(ctx, lock, lock.Entries(), func(_ context.Context, address string) (mod dagql.ObjectResult[*Module], _ error) {
					if address != namespace {
						return mod, fmt.Errorf("%w: no module at %s", ErrUnsupportedLockEntry, address)
					}
					return f.mod, nil
				})
			}).DoNotCache("It changes the lock."),
		}.Install(f.dag)
		ctx := f.open("session", workspace.NewLock(), true, "")
		var updated dagql.Boolean
		err = f.dag.Select(ctx, f.dag.Root(), &updated, dagql.Selector{Field: "update"})
		values := map[string]string{}
		for _, entry := range lock.Entries() {
			if entry.Value != "old" {
				values[fmt.Sprint(entry.Namespace, "#", entry.Operation, entry.Inputs)] = entry.Value
			}
		}
		require.Len(t, lock.Entries(), len(written.Entries()))
		return values, err
	}

	values, err := update(func(packages string) (string, error) { return "new " + packages, nil })
	require.NoError(t, err)
	require.Equal(t, map[string]string{
		namespace + "#plan[[arch x86_64] [branch <nil>] [packages [curl]]]":     `new ["curl"]`,
		namespace + "#plan[[arch x86_64] [branch <nil>] [packages [git curl]]]": `new ["git","curl"]`,
	}, values)

	_, err = update(func(string) (string, error) { return "", errors.New("no index") })
	require.ErrorContains(t, err, "update "+namespace+"#plan: ")
	require.ErrorContains(t, err, "no index")
	values, err = update(func(string) (string, error) { return "https://token@example.com/curl.apk", nil })
	require.ErrorContains(t, err, "can't hold what the function returned")
	require.Empty(t, values)
}

// An entry's value for an argument is one that a call can give it, as the function is given it, or
// none that the argument has any more.
func TestRecordedInput(t *testing.T) {
	t.Parallel()
	f := newLockedModuleTest(t)
	ctx := dagql.ContextWithCall(f.open("session", nil, true, ""), moduleObjectTestSyntheticCall("update", dagql.String("")))
	fn := &ModuleFunction{mod: f.mod}

	enumDef := f.mod.Self().EnumDefs[0]
	enum := &ModuleEnumType{typeDef: enumDef.Self().AsEnum.Value.Self(), mod: f.mod}
	primitive := func(kind TypeDefKind) *PrimitiveType { return &PrimitiveType{Def: &TypeDef{Kind: kind}} }
	optional := func(inner *PrimitiveType) *NullableType {
		return &NullableType{InnerDef: newTypeDefDetachedResult(t, f.dag, "inner-"+inner.Def.Kind.String(), inner.Def), Inner: inner}
	}
	list := &ListType{Elem: newTypeDefDetachedResult(t, f.dag, "elem", &TypeDef{Kind: TypeDefKindInteger}), Underlying: primitive(TypeDefKindInteger)}
	for _, tc := range []struct {
		typ           ModType
		valid, others []string
	}{
		{primitive(TypeDefKindString), []string{`"a <b>"`, `""`}, []string{`1`, `true`, `["a"]`, `null`}},
		{primitive(TypeDefKindInteger), []string{`0`, `9007199254740993`}, []string{`1.5`, `"1"`, `true`, `null`}},
		{primitive(TypeDefKindFloat), []string{`1`, `1.5`, `1e+21`}, []string{`"1.5"`, `null`}},
		{primitive(TypeDefKindBoolean), []string{`true`, `false`}, []string{`"true"`, `1`, `null`}},
		{optional(primitive(TypeDefKindString)), []string{`"a"`, `null`}, []string{`1`}},
		{list, []string{`[]`, `[1,2]`}, []string{`1`, `["1"]`, `[1,"2"]`, `null`}},
		{enum, []string{`"Arm"`}, []string{`"Gone"`, `1`, `null`}},
		{&ListType{Elem: enumDef, Underlying: enum}, []string{`["Arm"]`}, []string{`["Arm","Gone"]`, `"Arm"`}},
	} {
		recorded := func(value string) any {
			lock := workspace.NewLock()
			require.NoError(t, lock.SetLookup("m", "f", []any{[]any{"arg", json.RawMessage(value)}}, "value"))
			data, err := lock.Marshal()
			require.NoError(t, err)
			lock, err = workspace.ParseLock(data)
			require.NoError(t, err)
			_, given, err := workspace.ParseLookupInputs(lock.Entries()[0].Inputs)
			require.NoError(t, err)
			return given["arg"]
		}
		for _, value := range tc.valid {
			input, err := fn.recordedInput(ctx, tc.typ, recorded(value))
			require.NoError(t, err, "%T %s", tc.typ, value)
			require.JSONEq(t, value, string(input))
		}
		for _, value := range tc.others {
			_, err := fn.recordedInput(ctx, tc.typ, recorded(value))
			require.Error(t, err, "%T %s", tc.typ, value)
		}
	}
}

// An address loads the module again wherever the workspace is, in one spelling, and there is
// none for a module that no address loads there.
func TestModuleSourceAddress(t *testing.T) {
	t.Parallel()
	f := newWorkspaceRelationFixture(t)
	const repo = "https://github.com/acme/repo"
	local := localWorkspace("/src/repo", "client", "")
	remote := gitRefWorkspace(f.gitRef(repo, "refs/heads/main", lockedTestCommit))
	remoteResult, err := dagql.NewObjectResultForCall(remote, func() *dagql.Server {
		srv := newCoreDagqlServerForTest(t, &Query{})
		srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Workspace]{}))
		return srv
	}(), volumeTestCall("workspace", remote))
	require.NoError(t, err)

	git := func(cloneRef, subpath, version string, selector gitref.SelectorType) *ModuleSource {
		return &ModuleSource{Kind: ModuleSourceKindGit, SourceRootSubpath: subpath, Git: &GitModuleSource{
			CloneRef: cloneRef, Commit: lockedTestCommit, Version: "main", RequestedVersion: version, Selector: selector,
		}}
	}
	ofWorkspace := func(cloneRef, commit string) *ModuleSource {
		src := git(cloneRef, "ci/tools", commit, gitref.GitRefSelector)
		src.Git.Commit = commit
		src.Workspace = remoteResult
		return src
	}
	inTreeOf := func(cloneRef, subpath string, selector gitref.SelectorType) *ModuleSource {
		return &ModuleSource{Kind: ModuleSourceKindDir, SourceRootSubpath: subpath, DirSrc: &DirModuleSource{
			OriginAddress: git(cloneRef, "module", "main", selector).Git.TreeAddress(),
		}}
	}
	onHost := func(root, subpath string) *ModuleSource {
		return &ModuleSource{Kind: ModuleSourceKindLocal, SourceRootSubpath: subpath, Local: &LocalModuleSource{ContextDirectoryPath: root}}
	}
	for _, tc := range []struct {
		name string
		src  *ModuleSource
		ws   *Workspace
		want string
	}{
		{"no version", git("github.com/acme/repo", ".", "", gitref.NoSelector), local, "github.com/acme/repo"},
		{"a version", git("github.com/acme/repo", "ci", "v1.2", gitref.ModuleVersionSelector), local, "github.com/acme/repo/ci@v1.2"},
		{"over HTTPS", git(repo+".git", "ci", "", gitref.NoSelector), local, "github.com/acme/repo/ci"},
		{"over SSH", git("ssh://git@github.com/acme/repo", "ci", "", gitref.NoSelector), nil, "github.com/acme/repo/ci"},
		{"in the SCP form", git("git@github.com:acme/repo.git", "ci", "", gitref.NoSelector), nil, "github.com/acme/repo/ci"},
		{"with a credential", git("https://token@github.com/acme/repo", "ci", "", gitref.NoSelector), nil, "github.com/acme/repo/ci"},
		{"of a host that says where its repositories end", git("https://user:token@git.example.com/repo.git", "ci", "v1", gitref.ModuleVersionSelector), nil, "https://git.example.com/repo.git/ci@v1"},
		{"of such a host over SSH", git("ssh://git:secret@git.example.com:2222/repo.git", ".", "", gitref.NoSelector), nil, "ssh://git@git.example.com:2222/repo.git"},
		{"by a Git URL", git("https://token@github.com/acme/repo", "ci", "v1", gitref.GitRefSelector), nil, repo + "#v1:ci"},
		{"of the workspace's own repository, by its address", git(repo, "ci", lockedTestCommit, gitref.ModuleVersionSelector), remote, "github.com/acme/repo/ci@" + lockedTestCommit},

		{"in the tree of a Git module", inTreeOf(repo, "ci", gitref.NoSelector), local, "github.com/acme/repo/ci@" + lockedTestCommit},
		{"at the root of the tree", inTreeOf(repo, ".", gitref.ModuleVersionSelector), nil, "github.com/acme/repo@" + lockedTestCommit},
		{"in the tree of one by a Git URL", inTreeOf("https://token@git.example.com/repo", "ci", gitref.GitRefSelector), local, "https://git.example.com/repo#" + lockedTestCommit + ":ci"},
		{"at the root of such a tree", inTreeOf("https://git.example.com/repo", ".", gitref.GitRefSelector), local, "https://git.example.com/repo#" + lockedTestCommit},

		{"in the workspace on the host", onHost("/src/repo", "ci/tools"), local, "./ci/tools"},
		{"in the workspace of a Git ref", ofWorkspace(repo, lockedTestCommit), remote, "./ci/tools"},
		{"at the workspace's root", onHost("/src/repo", "."), local, "."},
		{"on the host, as a directory", &ModuleSource{Kind: ModuleSourceKindDir, SourceRootSubpath: "ci/tools", DirSrc: &DirModuleSource{OriginHostPath: "/src/repo"}}, local, "./ci/tools"},
		{"in another commit's workspace", ofWorkspace(repo, "89abcdef0123456789abcdef0123456789abcdef"), remote, repo + "#89abcdef0123456789abcdef0123456789abcdef:ci/tools"},

		{"beside the workspace on the host", onHost("/src/other", "."), local, ""},
		{"on the host of a client whose workspace is a Git ref", onHost("/src/repo", "ci"), remote, ""},
		{"on a host without a workspace", onHost("/src/repo", "ci"), nil, ""},
		{"of a directory", &ModuleSource{Kind: ModuleSourceKindDir, SourceRootSubpath: ".", DirSrc: &DirModuleSource{}}, local, ""},
		{"no source", nil, local, ""},
	} {
		require.Equal(t, tc.want, tc.src.addressFrom(tc.ws), tc.name)
	}
	manifest := git(repo, "ci", lockedTestCommit, gitref.NoSelector)
	require.Equal(t, manifest.addressFrom(local), inTreeOf(repo, "ci", gitref.NoSelector).addressFrom(local),
		"a module that a Git module serves has the address of one that it depends on")
}

// A source that is saved and restored has the address it had.
func TestModuleSourcePersistsItsAddress(t *testing.T) {
	t.Parallel()
	for _, src := range []*ModuleSource{
		{Kind: ModuleSourceKindGit, SourceRootSubpath: "ci", Git: &GitModuleSource{CloneRef: "https://github.com/acme/repo", RequestedVersion: "v1", Commit: lockedTestCommit}},
		{Kind: ModuleSourceKindDir, SourceRootSubpath: "ci", DirSrc: &DirModuleSource{OriginAddress: "github.com/acme/repo@" + lockedTestCommit}},
	} {
		encoded, err := src.EncodePersistedObject(t.Context(), nil)
		require.NoError(t, err)
		decoded, err := (&ModuleSource{}).DecodePersistedObject(t.Context(), nil, encoded.JSON)
		require.NoError(t, err)
		require.NotEmpty(t, src.addressFrom(nil))
		require.Equal(t, src.addressFrom(nil), decoded.(*ModuleSource).addressFrom(nil))
	}
}

func TestHoldsURLCredentials(t *testing.T) {
	t.Parallel()
	for value, want := range map[string]bool{
		"https://user:pass@example.com/x":           true,
		"see HTTPS://token@example.com":             true,
		`{"url":"http://token@example.com/x.apk"}`:  true,
		"git+https://token@github.com/acme/x":       true,
		"ssh://git:pass@example.com/x":              true,
		"ssh://git@github.com/acme/x":               false,
		"https://example.com/@scope/x@1.2":          false,
		"https://example.com/x?user=a@b":            false,
		"docker://alpine:3@sha256:abc":              false,
		"pkg:apk/wolfi/curl@8.1":                    false,
		"https://a.example.com x@y https://b.c/x@1": false,
	} {
		require.Equal(t, want, holdsURLCredentials([]any{[]any{"repos", []any{"none", value}}}), value)
	}
	require.False(t, holdsURLCredentials([]any{nil, true}))
}

func TestValidateLockedFunction(t *testing.T) {
	t.Parallel()
	dag := newTypeDefTestDag(t)
	n := 0
	typeOf := func(def *TypeDef) dagql.ObjectResult[*TypeDef] {
		n++
		return newTypeDefDetachedResult(t, dag, fmt.Sprint("type-", n), def)
	}
	listOf := func(elem dagql.ObjectResult[*TypeDef]) dagql.ObjectResult[*TypeDef] {
		n++
		return typeOf((&TypeDef{}).WithListOf(newTypeDefDetachedResult(t, dag, fmt.Sprint("list-", n), &ListTypeDef{ElementTypeDef: elem})))
	}
	str := typeOf(&TypeDef{Kind: TypeDefKindString})
	file := typeOf((&TypeDef{}).WithObjectTypeDef(newTypeDefDetachedResult(t, dag, "file", NewObjectTypeDef("File", "", nil))))
	function := func(ret dagql.ObjectResult[*TypeDef], args ...dagql.ObjectResult[*TypeDef]) *Function {
		fn := NewFunction("plan", ret)
		fn.CachePolicy = FunctionCachePolicyLock
		for i, arg := range args {
			name := fmt.Sprint("arg", i)
			fn.Args = append(fn.Args, newTypeDefDetachedResult(t, dag, fmt.Sprint("arg-", n, name), NewFunctionArg(name, arg, "", nil, "", "", nil, nil)))
		}
		return fn
	}
	mod := &Module{NameField: "renamed", OriginalName: "my-module"}
	main := NewObjectTypeDef("MyModule", "", nil)
	for _, tc := range []struct {
		name  string
		obj   *ObjectTypeDef
		fn    *Function
		fails string
	}{
		{"scalars", main, function(str, str, typeOf(&TypeDef{Kind: TypeDefKindInteger, Optional: true}), typeOf(&TypeDef{Kind: TypeDefKindEnum}), listOf(listOf(str))), ""},
		{"no arguments", main, function(str), ""},
		{"another object's", NewObjectTypeDef("Other", "", nil), function(str), "main object"},
		{"an optional string", main, function(typeOf(&TypeDef{Kind: TypeDefKindString, Optional: true})), "return a string"},
		{"an integer", main, function(typeOf(&TypeDef{Kind: TypeDefKindInteger})), "return a string"},
		{"a file", main, function(str, str, file), `argument "arg1"`},
		{"a list of files", main, function(str, listOf(file)), `argument "arg0"`},
	} {
		err := mod.validateLockedFunction(tc.obj, tc.fn)
		if tc.fails == "" {
			require.NoError(t, err, tc.name)
		} else {
			require.ErrorContains(t, err, tc.fails, tc.name)
		}
	}

	unnamed := (&Query{}).NewModule()
	require.NoError(t, unnamed.validateLockedFunction(main, function(str)), "what an SDK defines has no main object yet")
	require.ErrorContains(t, unnamed.validateLockedFunction(main, function(file)), "return a string")

	withEntrypoint := &Module{NameField: "my-module", OriginalName: "my-module", Source: dagql.NonNull(newTypeDefDetachedResult(t, func() *dagql.Server {
		srv := newCoreDagqlServerForTest(t, &Query{})
		srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*ModuleSource]{}))
		return srv
	}(), "source", &ModuleSource{Entrypoint: &modules.ModuleEntrypointConfig{}}))}
	require.ErrorContains(t, withEntrypoint.validateLockedFunction(main, function(str)), "main object")
	constructed := NewObjectTypeDef("Entry", "", nil)
	constructed.Constructor = dagql.NonNull(newTypeDefDetachedResult(t, dag, "constructor", NewFunction("", str)))
	require.NoError(t, withEntrypoint.validateLockedFunction(constructed, function(str)))
}
