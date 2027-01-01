package core

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/dagger/dagger/core/gitref"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/engine/vcs"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/dagger/dagger/util/parallel"
)

// Locked functions (FunctionCachePolicyLock).
//
// A locked function is a lookup, as the resolution of an image's tag is: it finds what its
// arguments select in the world as it is, and the workspace's lock pins what it found. A call
// returns what the lock has for it, and runs the function only where the lock has nothing,
// which records what that returned. `dagger lock update` runs it again.
//
// The lock has to say all that decides the value, so that whoever has the lock can find it
// again: the module, by an address that loads it (Module.lockNamespace), the function, and
// each of its arguments. So the function is given no more than those: its receiver is empty
// (FunctionCall.Locked), its arguments are values, and what it looks up itself, with the
// other lookups that the lock pins, is what is there now, and no entry of the lock's
// (dagql.WithLiveLookups).

// lockNamespaceInput is the name of the input of a function's key that says which entries of
// the workspace's lock are those of its module (Module.lockNamespace).
const lockNamespaceInput = "lockNamespace"

func (fn *Function) locked() bool {
	return fn.CachePolicy == FunctionCachePolicyLock
}

// hasLockedFunction is whether the module has a locked function.
func (mod *Module) hasLockedFunction() bool {
	for _, def := range mod.ObjectDefs {
		if !def.Self().AsObject.Valid {
			continue
		}
		for fn := range def.Self().AsObject.Value.Self().functions() {
			if fn.locked() {
				return true
			}
		}
	}
	return false
}

// validateLockedFunction says why fn, a function of obj, can't be a locked one, if it can't.
func (mod *Module) validateLockedFunction(obj *ObjectTypeDef, fn *Function) error {
	invalid := func(format string, args ...any) error {
		return fmt.Errorf("object %q function %q has the cache policy %q: %s", obj.OriginalName, fn.OriginalName, FunctionCachePolicyLock, fmt.Sprintf(format, args...))
	}
	// The module that an SDK puts its objects in has no name yet. The objects are validated again
	// when they are added to the one that has.
	if named := cmp.Or(mod.OriginalName, mod.NameField) != ""; named && !mod.isMainObject(obj) {
		return invalid("only a function of the module's main object can")
	}
	if ret := fn.ReturnType.Self(); ret.Kind != TypeDefKindString || ret.Optional {
		return invalid("it must return a string, which the workspace's lock holds")
	}
	for _, argRes := range fn.Args {
		arg := argRes.Self()
		typeDef := arg.TypeDef.Self()
		for typeDef.Kind == TypeDefKindList {
			typeDef = typeDef.AsList.Value.Self().ElementTypeDef.Self()
		}
		switch typeDef.Kind {
		case TypeDefKindString, TypeDefKindInteger, TypeDefKindFloat, TypeDefKindBoolean, TypeDefKindScalar, TypeDefKindEnum:
		default:
			return invalid("the workspace's lock holds its arguments, and argument %q is no scalar or list of scalars", arg.OriginalName)
		}
	}
	return nil
}

// lockNamespaceImplicitInput puts the namespace of the module's entries in the workspace's lock
// into the keys of all of its functions. The keys name the module by its implementation, which
// is one for all the addresses that it can be loaded by, while a call of a locked function, by
// whichever of them, is a lookup of another entry for each.
func (mod *Module) lockNamespaceImplicitInput() dagql.ImplicitInput {
	return dagql.ImplicitInput{
		Name: lockNamespaceInput,
		Resolver: func(ctx context.Context, _ map[string]dagql.Input) (dagql.Input, error) {
			namespace, err := mod.lockNamespace(ctx)
			if err != nil {
				return nil, err
			}
			return dagql.NewString(namespace), nil
		},
	}
}

// lockNamespace is the namespace that the entries of the module's locked functions have in the
// lock of the workspace that the client of ctx is at: an address that loads the module there,
// as whoever wrote it asked for it. So it has no version where none was asked for: what the
// lock pins of a module's functions stands while the module moves on.
//
// It is empty for a module that no address loads wherever the workspace is, such as one of a
// directory that a function made, or one on a host and outside of the workspace.
func (mod *Module) lockNamespace(ctx context.Context) (string, error) {
	// The key of the call that asks has all that the answer says.
	ctx = dagql.WithoutReadState(ctx)
	query, err := CurrentQuery(ctx)
	if err != nil {
		return "", err
	}
	ws, err := query.Server.CurrentWorkspace(ctx)
	if err != nil && !errors.Is(err, ErrNoCurrentWorkspace) {
		return "", fmt.Errorf("the workspace of the lock: %w", err)
	}
	return mod.GetSource().addressFrom(ws), nil
}

// addressFrom is the address that loads the source again where ws is the workspace, in the one
// spelling of all that do, or "" if there is none that does wherever ws is.
func (src *ModuleSource) addressFrom(ws *Workspace) string {
	if src == nil {
		return ""
	}
	switch src.Kind {
	case ModuleSourceKindGit:
		if src.isOfGitWorkspace(ws) {
			return workspaceModuleAddress(src.SourceRootSubpath)
		}
		return src.Git.address(src.SourceRootSubpath)
	case ModuleSourceKindLocal:
		root, err := src.LocalContextDirectoryPath()
		if err != nil {
			// It is on the host of another client than those who have the workspace.
			return ""
		}
		return hostModuleAddress(ws, filepath.Join(root, src.SourceRootSubpath))
	case ModuleSourceKindDir:
		switch {
		case src.DirSrc == nil:
			return ""
		case src.DirSrc.OriginAddress != "":
			return addressInTree(src.DirSrc.OriginAddress, src.SourceRootSubpath)
		case src.DirSrc.OriginHostPath != "":
			return hostModuleAddress(ws, filepath.Join(src.DirSrc.OriginHostPath, src.SourceRootSubpath))
		default:
			return ""
		}
	default:
		return ""
	}
}

// isOfGitWorkspace is whether the source was loaded from the tree that ws is of, a workspace of
// a Git ref.
func (src *ModuleSource) isOfGitWorkspace(ws *Workspace) bool {
	if ws == nil || src.Workspace.Self() == nil {
		return false
	}
	ref, ok := ws.SourceGitRef()
	if !ok || ref.Self().Ref == nil || ref.Self().Repo.Self() == nil || !ref.Self().Repo.Self().URL.Valid {
		return false
	}
	return ref.Self().Ref.SHA == src.Git.Commit && ref.Self().Repo.Self().URL.Value.String() == src.Git.CloneRef
}

// hostModuleAddress is the address of the module in the directory dir of a host from ws, if ws
// is on the host and holds it.
func hostModuleAddress(ws *Workspace, dir string) string {
	if ws == nil || ws.HostPath() == "" {
		return ""
	}
	rel, err := filepath.Rel(ws.HostPath(), dir)
	if err != nil || !filepath.IsLocal(rel) {
		return ""
	}
	return workspaceModuleAddress(rel)
}

// workspaceModuleAddress is the address of a module in the directory dir of a workspace, from
// its root.
func workspaceModuleAddress(dir string) string {
	dir = filepath.ToSlash(filepath.Clean(dir))
	if dir == "." {
		return dir
	}
	return "./" + dir
}

// address is the address of the module in the directory dir of the repository, at the version
// that the source was asked for by.
func (src *GitModuleSource) address(dir string) string {
	remote := withoutURLCredentials(src.CloneRef)
	if src.Selector == gitref.GitRefSelector {
		return gitref.GitURLRefString(remote, dir, src.RequestedVersion)
	}
	// A module address names a repository of a known host whatever it is reached by. Where the
	// repository of another ends is known by its spelling, or by what the host says.
	if normalized := workspace.NormalizeGitRemote(remote); normalized != "" {
		if root, err := vcs.RepoRootForImportPathStatic(normalized); err == nil && root.Root == normalized {
			remote = normalized
		}
	}
	return GitRefString(remote, dir, src.RequestedVersion)
}

// TreeAddress is the address of the root of the repository at the commit of the source, whether
// or not a module is there: addressInTree makes those of the modules in the tree of it.
func (src *GitModuleSource) TreeAddress() string {
	pinned := src.Clone()
	pinned.RequestedVersion = src.Commit
	return pinned.address(".")
}

// addressInTree is the address of the module in the directory dir of the tree at root, a
// GitModuleSource.TreeAddress.
func addressInTree(root, dir string) string {
	dir = filepath.ToSlash(filepath.Clean(dir))
	if dir == "." {
		return root
	}
	if strings.Contains(root, "#") {
		return root + ":" + dir
	}
	version := strings.LastIndex(root, "@")
	return root[:version] + "/" + dir + root[version:]
}

// lockedLookup is what the workspace's lock has an entry for: a call of a locked function.
type lockedLookup struct {
	namespace string
	operation string
	// inputs are the arguments, each with its name, as the function is given them.
	inputs []any
}

// lockedLookup is the lookup that a call of the function with the arguments is. It names every
// argument that the function declares, those left out too, so that no entry of the lock changes
// its meaning when a later version of the module has another default.
func (fn *ModuleFunction) lockedLookup(namespace string, args []*FunctionCallArgValue) (*lockedLookup, error) {
	given := make(map[string]any, len(args))
	for _, arg := range args {
		decoder := json.NewDecoder(bytes.NewReader(arg.Value))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err != nil {
			return nil, fmt.Errorf("decode argument %q: %w", arg.Name, err)
		}
		given[arg.Name] = value
	}
	lookup := &lockedLookup{namespace: namespace, operation: fn.metadata.Name}
	for _, arg := range fn.metadata.Args {
		lookup.inputs = append(lookup.inputs, []any{arg.Self().Name, given[arg.Self().OriginalName]})
	}
	return lookup, nil
}

// note notes on the work under ctx that the lock of its client's workspace has value for the
// lookup. An entry that the call itself recorded counts as well: only one who has it is
// answered as the call was, and whoever has none makes the lookup.
func (l *lockedLookup) note(ctx context.Context, value string) error {
	name, err := workspace.LookupName(l.namespace, l.operation, l.inputs)
	if err != nil {
		return err
	}
	dagql.MarkWorkspaceLookup(ctx, name, value, true)
	return nil
}

// callLocked is Call for a locked function.
func (fn *ModuleFunction) callLocked(ctx context.Context, execMD *engineutil.ExecutionMetadata, args []*FunctionCallArgValue) (dagql.AnyResult, error) {
	if dagql.LiveLookups(ctx) {
		// Another locked function makes the lookup for a value of its own.
		dagql.MarkWorkspaceLockRead(ctx)
		_, _, result, err := fn.runLocked(ctx, execMD, args)
		return result, err
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	lock, err := LoadWorkspaceLookupLock(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("the lock of %s: %w", fn.metadata.Name, err)
	}
	namespace, err := fn.mod.Self().lockNamespace(ctx)
	if err != nil {
		return nil, err
	}
	lookup, err := fn.lockedLookup(namespace, args)
	if err != nil {
		return nil, err
	}
	if namespace != "" {
		if value, ok := lock.Lock.GetLookup(namespace, lookup.operation, lookup.inputs); ok {
			if err := lookup.note(ctx, value); err != nil {
				return nil, err
			}
			return fn.lockedResult(ctx, value)
		}
	}

	value, recordable, result, err := fn.runLocked(ctx, execMD, args)
	if err != nil || !recordable || namespace == "" || lock.ReadOnly || holdsURLCredentials(lookup.inputs) {
		// Nothing says for a later call that it would return the same.
		dagql.MarkUnverifiableRead(ctx)
		return result, err
	}
	recorded, err := lock.GetOrSetLookup(namespace, lookup.operation, lookup.inputs, value)
	if err != nil {
		return nil, fmt.Errorf("record %s in the workspace lock: %w", fn.metadata.Name, err)
	}
	if err := lookup.note(ctx, recorded); err != nil {
		return nil, err
	}
	if recorded == value {
		return result, nil
	}
	return fn.lockedResult(ctx, recorded)
}

// lockedResult is value, which the lock has for a call of the function, as what the function
// returned.
func (fn *ModuleFunction) lockedResult(ctx context.Context, value string) (dagql.AnyResult, error) {
	return fn.returnType.ConvertFromSDKResult(ctx, value)
}

// runLocked runs the function with the arguments, whatever the lock has, and returns its value
// and whether a lock can hold it, which a value that depends on more than the lookup can't.
func (fn *ModuleFunction) runLocked(
	ctx context.Context,
	execMD *engineutil.ExecutionMetadata,
	args []*FunctionCallArgValue,
) (value string, recordable bool, result dagql.AnyResult, _ error) {
	fnCall := newFunctionCall(FunctionCall{
		Parent:    JSON("{}"),
		InputArgs: args,
		Locked:    true,
	})
	result, err := fn.run(ctx, execMD, fnCall)
	if err != nil {
		return "", false, nil, err
	}
	str, ok := dagql.UnwrapAs[dagql.String](result)
	if !ok {
		return "", false, nil, fmt.Errorf("function %q returned %T instead of a string", fn.metadata.Name, result)
	}
	value = str.String()
	if value == "" {
		return "", false, nil, fmt.Errorf("function %q returned an empty string, which the workspace's lock can't hold", fn.metadata.Name)
	}
	recordable = !fnCall.Prompted() && !fnCall.OwnerSecretRead()
	if holdsURLCredentials(value) {
		slog.Warn("what a function returned is not recorded in the workspace lock: it holds a URL with credentials",
			"module", fn.mod.Self().Name(), "function", fn.metadata.Name)
		recordable = false
	}
	return value, recordable, result, nil
}

// UpdateLockedFunctionEntries runs the functions that entries, which are of the lock, have what
// they returned of again, as UpdateWorkspaceLockEntries does the other lookups, and sets what
// they return now. load loads the module at an address, for work under ctx.
func UpdateLockedFunctionEntries(
	ctx context.Context,
	lock *workspace.Lock,
	entries []workspace.LookupEntry,
	load func(ctx context.Context, address string) (dagql.ObjectResult[*Module], error),
) error {
	jobs := parallel.New().WithContextualTracer(true).WithFailFast(true)
	for _, entry := range entries {
		if !isLockedFunctionEntry(entry) {
			continue
		}
		selector := WorkspaceLockEntrySelector(entry)
		jobs = jobs.WithJob(selector, func(ctx context.Context) error {
			mod, err := load(ctx, entry.Namespace)
			var value string
			if err == nil {
				value, err = runLockedFunctionEntry(ctx, mod, entry)
			}
			if err != nil {
				if ignoreUnsupportedLockEntry(ctx, entry, err) {
					return nil
				}
				return fmt.Errorf("update %s: %w", selector, err)
			}
			return lock.SetLookup(entry.Namespace, entry.Operation, entry.Inputs, value)
		})
	}
	return jobs.Run(ctx)
}

// runLockedFunctionEntry runs the function of the module that the entry has a call of, and
// returns what it returned. No call finds an entry of a function that the module doesn't have,
// or whose arguments are others by now, or of other types.
func runLockedFunctionEntry(ctx context.Context, mod dagql.ObjectResult[*Module], entry workspace.LookupEntry) (string, error) {
	var metadata *Function
	main, ok := mod.Self().MainObject()
	if ok {
		for fn := range main.functions() {
			if fn.locked() && fn.Name == entry.Operation {
				metadata = fn
			}
		}
	}
	if metadata == nil {
		return "", fmt.Errorf("%w: the module has no function %q with the cache policy %s", ErrUnsupportedLockEntry, entry.Operation, FunctionCachePolicyLock)
	}

	fn, err := NewModFunction(ctx, mod, main, metadata)
	if err != nil {
		return "", err
	}
	_, given, err := workspace.ParseLookupInputs(entry.Inputs)
	if err != nil {
		return "", err
	}
	var args []*FunctionCallArgValue
	for _, argRes := range metadata.Args {
		arg := argRes.Self()
		value, ok := given[arg.Name]
		if !ok {
			return "", fmt.Errorf("%w: it has no value for the argument %q", ErrUnsupportedLockEntry, arg.Name)
		}
		input, err := fn.recordedInput(ctx, fn.args[arg.Name].modType, value)
		if err != nil {
			return "", fmt.Errorf("%w: its value for the argument %q: %w", ErrUnsupportedLockEntry, arg.Name, err)
		}
		if value == nil && arg.DefaultValue == nil {
			// left out, as the caller did
			continue
		}
		args = append(args, &FunctionCallArgValue{Name: arg.OriginalName, Value: input})
	}
	if len(given) != len(metadata.Args) {
		return "", fmt.Errorf("%w: it has a value for an argument that the function doesn't take", ErrUnsupportedLockEntry)
	}

	execMD, err := functionExecutionMetadata(ctx)
	if err != nil {
		return "", err
	}
	value, recordable, _, err := fn.runLocked(ctx, execMD, args)
	if err != nil {
		return "", err
	}
	if !recordable {
		return "", errors.New("the workspace's lock can't hold what the function returned: it has credentials in it, or depends on an answer or a secret of the user's")
	}
	return value, nil
}

// recordedInput is the value that an entry of the lock has for an argument of the type, as the
// function is given it. It fails if no call gives the function that value: the entry is of
// when the argument had another type.
func (fn *ModuleFunction) recordedInput(ctx context.Context, typ ModType, value any) (JSON, error) {
	recorded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	// Core enum values are spelled as the module's own schema spells them.
	ctx = fn.mod.Self().contextWithSDKView(ctx)
	typed, err := typ.ConvertFromSDKResult(ctx, value)
	if err != nil {
		return nil, err
	}
	if typed == nil {
		return nil, errors.New("it can't be null")
	}
	input, err := typ.ConvertToSDKInput(ctx, typed.Unwrap())
	if err != nil {
		return nil, err
	}
	given, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(given, recorded) {
		return nil, fmt.Errorf("a call gives it %s and not %s", given, recorded)
	}
	return recorded, nil
}

// urlCredentials matches the start of a URL that has credentials in it. The user of an SSH URL
// is part of its address.
var urlCredentials = regexp.MustCompile(`(?i)\b(?:(?:https?|ftps?)://[^/?#\s"'@]+@|(?:ssh|sftp|git)://[^/?#\s"'@:]*:[^/?#\s"'@]*@)`)

// holdsURLCredentials is whether a string in value, a JSON value, has a URL with credentials,
// which no lock may hold: a lock is committed.
func holdsURLCredentials(value any) bool {
	switch value := value.(type) {
	case string:
		return urlCredentials.MatchString(value)
	case []any:
		for _, elem := range value {
			if holdsURLCredentials(elem) {
				return true
			}
		}
	}
	return false
}

// withoutURLCredentials is the URL of a Git remote less the credentials in it.
func withoutURLCredentials(remote string) string {
	parsed, err := gitutil.ParseURL(remote)
	if err != nil || parsed.User == nil {
		// One that names no protocol has no place for them.
		return remote
	}
	switch parsed.Scheme {
	case gitutil.HTTPProtocol, gitutil.HTTPSProtocol:
		return parsed.RedactedRemote()
	}
	parsed.User = url.User(parsed.User.Username())
	return parsed.Remote()
}

// isMainObject is whether obj, an object that the module defines, is its main one
// (MainObject).
func (mod *Module) isMainObject(obj *ObjectTypeDef) bool {
	if src := mod.GetSource(); src != nil && src.Entrypoint != nil {
		return obj.Constructor.Valid
	}
	return mod.Namer().DeclaredNameIndex(cmp.Or(mod.OriginalName, mod.NameField), []string{obj.OriginalName}) >= 0
}

// lookUpLive has the calls that the function's code makes find what is there now, and not what
// the lock pins (dagql.WithLiveLookups). What they read is nothing to the cached call whose
// resolver runs under ctx: its value stands as long as the lock has it.
func (fnCall *FunctionCall) lookUpLive(ctx context.Context) {
	fnCall.runContext = dagql.CurrentRunContext(dagql.WithLiveLookups(dagql.WithoutReadState(ctx), rand.Text()))
}
