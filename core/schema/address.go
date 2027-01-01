package schema

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/distribution/reference"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/dagger/core/internal/legacyref"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/util/gitutil"
)

// resolveModuleRef resolves a DAG address in the address's workspace. A value
// without the dag:// scheme keeps its external meaning: it is never looked up
// in the workspace. See hack/designs/collections-issue.md, section 4, "Scheme".
//
// typeName is the GraphQL type the caller loads; a different artifact type is
// an error. The legacy client schema keeps its <module>:<function> lookup.
func resolveModuleRef(ctx context.Context, address *core.Address, typeName string, dest any) (bool, error) {
	addr := address.Value
	ws := address.BoundWorkspace
	if isExternalAddress(address) {
		return false, nil
	}
	if !dagaddress.IsAddress(addr) {
		return resolveLegacyModuleRef(ctx, addr, dest)
	}
	if ws.Self() == nil {
		return true, fmt.Errorf("resolve %q: a DAG address needs a workspace; use Workspace.resolve", addr)
	}
	parsed, err := dagaddress.Parse(addr)
	if err != nil {
		return true, err
	}
	caller := ctx
	ctx, err = withWorkspaceClientContext(ctx, ws.Self())
	if err != nil {
		return true, err
	}
	ctx = core.WorkspaceToContext(ctx, ws)
	old := legacyref.From(addr, parsed)
	include := old.Include()
	// A matrix without a path loads only the modules that can supply it. A
	// short type key names no module, so when a narrowed load matches nothing,
	// resolve against every module.
	var matrices []string
	if parsed.Path == "" && parsed.Matrix != "" {
		matrices = []string{parsed.Matrix}
	}
	artifact, schema, err := resolveWorkspaceArtifactIn(ctx, ws, parsed, addr, include, matrices)
	if (include != nil || matrices != nil) && errors.Is(err, core.ErrNoArtifactMatch) {
		artifact, schema, err = resolveWorkspaceArtifactIn(ctx, ws, parsed, addr, nil, nil)
	}
	if err != nil {
		return true, err
	}
	if err := artifact.AssertType(ctx, parsed.Types); err != nil {
		return true, fmt.Errorf("resolve %q: %w", addr, err)
	}
	if artifact.TypeName != typeName {
		return true, fmt.Errorf("resolve %q: artifact is a %s, not a %s", addr, artifact.TypeName, typeName)
	}

	// Detect cycles on the canonical address, so spellings of one artifact
	// cannot evade the guard during nested module construction.
	normalized, err := artifact.URI(false)
	if err != nil {
		return true, err
	}
	ctx, err = core.WithArtifactReference(ctx, normalized)
	if err != nil {
		return true, err
	}

	if err := artifact.Evaluate(ctx, dest); err != nil {
		return true, fmt.Errorf("resolve %q: %w", addr, err)
	}
	if old != nil {
		old.Resolved(caller, ws, ws.Self().Address, typeName, old.Message(normalized, schema.AllPaths, schema.CompleteSchema, typeName))
	}
	return true, nil
}

// isExternalAddress reports whether the address keeps its external meaning,
// such as an image reference, without any lookup of a module reference: it
// has no dag:// scheme, and it is bound to a workspace, external-only, or has
// another scheme.
func isExternalAddress(address *core.Address) bool {
	addr := address.Value
	return !dagaddress.IsAddress(addr) &&
		(strings.Contains(addr, "://") || address.BoundWorkspace.Self() != nil || address.ExternalOnly)
}

// hasModuleRefScope reports whether a decoder that skips legacy module
// references (the git decoders) must still try resolveModuleRef: always with
// a workspace, and always for a DAG address, so that one without a workspace
// fails instead of falling through to a local path on the caller's host.
func hasModuleRefScope(address *core.Address) bool {
	return address.BoundWorkspace.Self() != nil || dagaddress.IsAddress(address.Value)
}

// resolveWorkspaceArtifactIn is Workspace.artifacts(include: include,
// matrices).filterUri(uri).one(). A matrix include narrows module loading to
// the modules that can supply it (core.MatrixSuppliers).
func resolveWorkspaceArtifactIn(ctx context.Context, ws dagql.ObjectResult[*core.Workspace], parsed *dagaddress.Address, uri string, include, matrices []string) (*core.Artifact, *core.Artifacts, error) {
	// Share discovery across calls that resolve an address in this session.
	artifacts, err := (&workspaceSchema{}).sessionArtifacts(ctx, ws, include, matrices)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve %q: %w", uri, err)
	}
	if err := checkArtifactAddressWorkspace(artifacts.Entries, parsed, uri); err != nil {
		return nil, nil, err
	}
	artifact, err := artifacts.ResolveURI(ctx, parsed)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve %q: %w", uri, err)
	}
	return artifact, artifacts, nil
}

// resolveLegacyModuleRef retains the current-client lookup and single-field
// syntax used before Workspace.resolve.
func resolveLegacyModuleRef(ctx context.Context, addr string, dest any) (bool, error) {
	module, rest, qualified := strings.Cut(addr, ":")
	if !qualified {
		if !workspace.IsShortFormModuleRef(addr) {
			return false, nil
		}
		main, found := workspaceMainModuleName(ctx)
		if !found {
			return false, nil
		}
		module, rest = main, addr
	} else if module == "" || rest == "" {
		return false, nil
	}
	srv := dagql.CurrentDagqlServer(ctx)
	if srv == nil {
		return false, nil
	}
	srv = srv.Canonical()
	// The module may name its constructor by the legacy or the latest rules
	// (whichever its engine version selects), so try both spellings.
	moduleField, spec, exists := rootFieldSpec(srv, module)
	if !exists {
		// Selector commands may have loaded only the consumer of this module.
		refreshed, installed, err := demandLoadInstalledModule(ctx, module)
		if !installed {
			return false, nil
		}
		if err != nil {
			return true, fmt.Errorf("resolve module reference %q: load module %q: %w", addr, module, err)
		}
		srv = refreshed.Canonical()
		moduleField, spec, exists = rootFieldSpec(srv, module)
		if !exists {
			return false, nil
		}
	}
	// Core fields such as git and container are not installed modules.
	if spec.Module == nil {
		return false, nil
	}
	if strings.Contains(rest, ":") {
		return true, fmt.Errorf("invalid module reference %q: only %s:<function> is supported today (a single function segment); got extra segments in %q", addr, module, rest)
	}
	functionField := core.FieldNameCandidates(rest)[0]
	var functionSpec dagql.FieldSpec
	functionExists := false
	if objType, exists := srv.ObjectType(spec.Type.Type().Name()); exists {
		for _, candidate := range core.FieldNameCandidates(rest) {
			if functionSpec, functionExists = objType.FieldSpec(candidate, srv.View); functionExists {
				functionField = candidate
				break
			}
		}
	}
	if !qualified && !functionExists {
		return false, nil
	}
	var functionArgs []dagql.NamedInput
	if functionExists {
		functionArgs = core.WithBoundWorkspaceArgs(ctx, srv, functionSpec.Args.Inputs(srv.View), nil)
	}
	selectors := []dagql.Selector{
		{Field: moduleField, Args: core.WithBoundWorkspaceArgs(ctx, srv, spec.Args.Inputs(srv.View), nil)},
		{Field: functionField, Args: functionArgs},
	}

	// Normalize names so case variants cannot evade cycle detection during
	// nested module construction.
	normalized := moduleField + ":" + functionField
	ctx, err := core.WithArtifactReference(ctx, normalized)
	if err != nil {
		return true, err
	}

	if err := srv.Select(ctx, srv.Root(), dest, selectors...); err != nil {
		return true, fmt.Errorf("resolve module reference %q (module %q): %w", addr, module, err)
	}
	return true, nil
}

// rootFieldSpec finds the Query field a module name refers to, trying each
// spelling a module's naming rules may give it (see
// core.FieldNameCandidates).
func rootFieldSpec(srv *dagql.Server, name string) (string, dagql.FieldSpec, bool) {
	candidates := core.FieldNameCandidates(name)
	for _, candidate := range candidates {
		if spec, ok := srv.Root().ObjectType().FieldSpec(candidate, srv.View); ok {
			return candidate, spec, true
		}
	}
	return candidates[0], dagql.FieldSpec{}, false
}

// demandLoadInstalledModule loads and serves the named workspace module when
// the workspace config installs it but the current command has not loaded it
// (selector verbs narrow module loading to the modules their patterns name).
//
// Returns installed=false when the name is not an installed workspace module —
// the caller's normal address decoding should run unchanged. When installed,
// err reports the load outcome and srv is the refreshed schema served to the
// current client (which now carries the module as a root field).
func demandLoadInstalledModule(ctx context.Context, name string) (srv *dagql.Server, installed bool, err error) {
	q, ws, cfg, ok := currentWorkspaceConfig(ctx)
	if !ok {
		return nil, false, nil
	}
	// Only the workspace-owning client may trigger module loads from address
	// resolution. A module client must never demand-load workspace siblings
	// into its own session — modules only see their declared dependencies,
	// and this gate keeps a bare string from becoming a capability grant.
	md, _ := engine.ClientMetadataFromContext(ctx)
	if md == nil || md.ClientID != ws.ClientID {
		return nil, false, nil
	}
	for installedName := range cfg.Modules {
		if core.SameCLIName(installedName, name) {
			installed = true
			break
		}
	}
	if !installed {
		return nil, false, nil
	}
	// Strict (non-best-effort) load: the consumer's constructor requires this
	// module, so a load failure is that resolution's real error. This does not
	// undo best-effort operations like `dagger generate`: their own initial
	// best-effort pass records a failed module, EnsureWorkspaceModules returns
	// the recorded error here without reloading, and ModTree runs nodes
	// without fail-fast — so only the node that genuinely needs the broken
	// module fails, and repair generators keep running.
	if _, err := q.Server.EnsureWorkspaceModules(ctx, []string{name}, core.ModuleLoadStrict); err != nil {
		return nil, true, err
	}
	deps, err := q.Server.CurrentServedDeps(ctx)
	if err != nil {
		return nil, true, err
	}
	srv, err = deps.Schema(ctx)
	if err != nil {
		return nil, true, err
	}
	return srv, true, nil
}

// currentWorkspaceConfig returns the current query with its workspace and
// config, or ok=false when there is none (errors are deliberately discarded).
func currentWorkspaceConfig(ctx context.Context) (q *core.Query, ws *core.Workspace, cfg *workspace.Config, ok bool) {
	q, _ = core.CurrentQuery(ctx)
	if q == nil {
		return nil, nil, nil, false
	}
	ws, _ = q.Server.CurrentWorkspace(ctx)
	if ws == nil {
		return nil, nil, nil, false
	}
	cfg, _ = workspaceConfigWithCompatFallback(ctx, ws)
	if cfg == nil {
		return nil, nil, nil, false
	}
	return q, ws, cfg, true
}

// workspaceMainModuleName returns the install name of the workspace main module.
func workspaceMainModuleName(ctx context.Context) (string, bool) {
	_, _, cfg, ok := currentWorkspaceConfig(ctx)
	if !ok {
		return "", false
	}
	for name, entry := range cfg.Modules {
		if entry.Main {
			return name, true
		}
	}
	return "", false
}

// isBareRefShaped reports whether addr looks like a module reference in the
// old "<module>:<function>" form: exactly one ":", no "://", and no "/". A
// value without the dag:// scheme keeps its external meaning in v1, so a string
// that fails external decoding most often meant a workspace artifact; callers
// wrap the fallback error with moduleRefHint.
func isBareRefShaped(addr string) bool {
	if strings.Contains(addr, "://") || strings.Contains(addr, "/") {
		return false
	}
	return strings.Count(addr, ":") == 1
}

// moduleRefHint builds the near-miss hint appended to fallback errors for
// bare-ref-shaped addresses. Kept identical between the .service() and
// .container() decoders.
func moduleRefHint(address *core.Address) string {
	module, _, _ := strings.Cut(address.Value, ":")
	if address.BoundWorkspace.Self() == nil {
		return fmt.Sprintf("no installed module matches %q; check the [modules.X] keys in dagger.toml", module)
	}
	return "to use another module's output, run 'dagger list -a -f link' and copy its DAG link"
}

type addressSchema struct{}

// addressRequestedCacheInput is the cache input of Address.directory and
// Address.file: dagql.RequestedCacheInput("noCache"), except that a
// model-supplied address gets a namespace of its own, as Query.git does (see
// gitPerClientInput). Its remote git lookup may carry the agent owner's
// credentials, or go through the bound workspace's repository, so its result
// must not answer the same client's ordinary lookup of the same address.
// Every other lookup keeps its call digest.
var addressRequestedCacheInput = agentAddressScopedInput(dagql.RequestedCacheInput("noCache"))

var _ SchemaResolvers = &addressSchema{}

func (s *addressSchema) Install(srv *dagql.Server) {
	dagql.Fields[*core.Query]{
		dagql.Func("address", s.legacyAddress).FollowsFromInputs().
			View(BeforeVersion("v1.0.0-0")).
			Doc(`initialize an address to load directories, containers, secrets or other object types.`),
		dagql.Func("address", s.address).FollowsFromInputs().
			View(AfterVersion("v1.0.0-0")).
			Doc("Resolve external references only."),
	}.Install(srv)

	dagql.Fields[*core.Address]{
		dagql.Func("value", s.value).
			Doc(`The address value`),
		dagql.NodeFuncWithDynamicInputs("container", s.container, s.containerDynamicInputs).World(dagql.WorldInherited).
			Reevaluate().
			Doc(`Load a container from the address.`).
			Args(noLockArg("image tag")),
		dagql.NodeFunc("directory", s.directory).
			WithInput(gitLiveInput(addressRequestedCacheInput)).World(dagql.WorldInherited).
			Doc(`Load a directory from the address.`).
			Args(append(copyFilterArgs(), noLockArg("git ref"))...),
		dagql.NodeFunc("file", s.file).
			WithInput(gitLiveInput(addressRequestedCacheInput)).World(dagql.WorldInherited).
			Doc(`Load a file from the address.`).
			Args(append(copyFilterArgs(), noLockArg("git ref"))...),
		dagql.NodeFunc("gitRef", s.gitRef).
			WithInput(gitLiveInput(gitPerClientInput)).World(dagql.WorldInherited).
			Doc(`Load a git ref (branch, tag or commit) from the address.`).
			Args(noLockArg("git ref")),
		dagql.NodeFunc("gitRepository", s.gitRepository).
			WithInput(gitPerClientInput).World(dagql.WorldInherited).
			Doc(`Load a git repository from the address.`),
		dagql.NodeFunc("secret", s.secret).
			WithInput(dagql.PerCallInput).World(dagql.WorldInherited).
			Doc(`Load a secret from the address.`),
		dagql.NodeFunc("service", s.service).
			WithInput(dagql.PerClientInput).World(dagql.WorldInherited).
			Doc(`Load a service from the address.`),
		dagql.NodeFunc("socket", s.socket).
			WithInput(dagql.PerCallInput).World(dagql.WorldInherited).
			Doc(`Load a local socket from the address.`),
		dagql.NodeFunc("volume", s.volume).
			View(AfterVersion("v1.0.0-0")).
			WithInput(dagql.PerCallInput).World(dagql.WorldInherited).
			Doc(`Load a volume from the address.`),
		dagql.NodeFunc("workspace", s.workspace).
			View(AfterVersion("v1.0.0-0")).
			WithInput(dagql.PerCallInput).World(dagql.WorldInherited).
			Doc(`Load a workspace from a module reference.`),
	}.Install(srv)
}

func (s *addressSchema) value(ctx context.Context, parent *core.Address, args struct{}) (string, error) {
	return parent.Value, nil
}

func (s *addressSchema) address(ctx context.Context, root *core.Query, args struct {
	Value dagql.String
},
) (*core.Address, error) {
	return newAddress(args.Value.String())
}

func newAddress(addr string) (*core.Address, error) {
	if addr == "" {
		return nil, fmt.Errorf("resource cannot have empty address")
	}
	return &core.Address{Value: addr, ExternalOnly: true}, nil
}

func (s *addressSchema) legacyAddress(ctx context.Context, root *core.Query, args struct{ Value dagql.String }) (*core.Address, error) {
	addr, err := s.address(ctx, root, args)
	if err == nil {
		addr.ExternalOnly = false
	}
	return addr, err
}

type loadFileArgs struct {
	core.CopyFilter
	HostDirCacheConfig
	AddressLookupArgs
}

// AddressLookupArgs are the arguments of the Address loaders whose external
// forms name a mutable reference — an image tag, a git ref — that the
// workspace lockfile may pin.
type AddressLookupArgs struct {
	// NoLock resolves the reference live, like noLock on Container.from and
	// GitRepository.ref: neither reading a pin nor recording one.
	NoLock bool `name:"noLock" default:"false"`
}

// noLockArg documents AddressLookupArgs.NoLock for a loader resolving what.
func noLockArg(what string) dagql.Argument {
	return dagql.Arg("noLock").
		View(AfterVersion("v1.0.0-beta.15")).
		Doc(
			`Resolve the address's `+what+` live, ignoring the workspace lockfile: neither read a pinned value nor record one.`,
			`A DAG address is unaffected: its module evaluates as usual.`,
		)
}

// copyFilterArgs lists the loadDirectoryArgs/loadFileArgs arguments that
// precede noLock, so that patching noLock's docs (dagql.Field.Args moves
// patched args first) keeps the schema's argument order.
func copyFilterArgs() []dagql.Argument {
	return []dagql.Argument{
		dagql.Arg("exclude"),
		dagql.Arg("include"),
		dagql.Arg("gitignore"),
		dagql.Arg("noCache"),
	}
}

func (s *addressSchema) file(
	ctx context.Context,
	r dagql.ObjectResult[*core.Address],
	args loadFileArgs,
) (
	inst dagql.ObjectResult[*core.File],
	err error,
) {
	var q []dagql.Selector
	addr := r.Self().Value
	if matched, err := resolveModuleRef(ctx, r.Self(), "File", &inst); matched {
		return inst, err
	}
	gitURL, err := gitutil.ParseURL(addr)
	if err == nil {
		// Remote file
		q = queryRemoteGitRoot(gitURL, args.NoLock)
		if gitURL.Fragment == nil || gitURL.Fragment.Subdir == "" {
			return inst, fmt.Errorf("no file path specified within git repository")
		}
		q = append(q, dagql.Selector{
			Field: "file",
			Args: []dagql.NamedInput{
				{
					Name:  "path",
					Value: dagql.NewString(gitURL.Fragment.Subdir),
				},
			},
		})
		if err := selectRemoteGitAddress(ctx, r.Self(), gitURL, &inst, q); err != nil {
			return inst, err
		}
		return inst, nil
	} else {
		ws := r.Self().BoundWorkspace
		inCheckout, err := checkoutAddressPath(ctx, ws, getLocalPath(addr))
		if err != nil {
			return inst, err
		}
		if inCheckout != "" {
			return workspaceAddressFile(ctx, ws, inCheckout)
		}
		// Local file
		q = []dagql.Selector{
			{
				Field: "host",
			},
			{
				Field: "file",
				Args: []dagql.NamedInput{
					{
						Name:  "path",
						Value: dagql.NewString(getLocalPath(addr)),
					},
				},
			},
		}
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	if err := srv.Select(ctx, srv.Root(), &inst, q...); err != nil {
		return inst, err
	}
	return inst, nil
}

type loadDirectoryArgs struct {
	core.CopyFilter
	HostDirCacheConfig
	AddressLookupArgs
}

// workspaceAddressDirectory reads the directory a local address names from the
// workspace standing for the checkout, as a +defaultPath is read.
func workspaceAddressDirectory(
	ctx context.Context,
	ws dagql.ObjectResult[*core.Workspace],
	path string,
	filter core.CopyFilter,
) (inst dagql.ObjectResult[*core.Directory], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	// The same arguments as the host's, whose path is the workspace's here.
	host := queryLocalDirectory(path, filter)[1]
	if err := srv.Select(ctx, ws, &inst, dagql.Selector{Field: "directory", Args: host.Args}); err != nil {
		return inst, fmt.Errorf("read %q from the workspace: %w", path, err)
	}
	return core.KeyDirectoryByContent(ctx, inst)
}

// workspaceAddressFile is workspaceAddressDirectory for a file.
func workspaceAddressFile(
	ctx context.Context,
	ws dagql.ObjectResult[*core.Workspace],
	path string,
) (inst dagql.ObjectResult[*core.File], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	if err := srv.Select(ctx, ws, &inst, dagql.Selector{
		Field: "file",
		Args:  []dagql.NamedInput{{Name: "path", Value: dagql.NewString(path)}},
	}); err != nil {
		return inst, fmt.Errorf("read %q from the workspace: %w", path, err)
	}
	return core.KeyFileByContent(ctx, inst)
}

func queryLocalDirectory(path string, filter core.CopyFilter) []dagql.Selector {
	args := []dagql.NamedInput{
		{
			Name:  "path",
			Value: dagql.NewString(getLocalPath(path)),
		},
	}
	if len(filter.Exclude) > 0 {
		args = append(args, dagql.NamedInput{
			Name:  "exclude",
			Value: dagql.ArrayInput[dagql.String](dagql.NewStringArray(filter.Exclude...)),
		})
	}
	if len(filter.Include) > 0 {
		args = append(args, dagql.NamedInput{
			Name:  "include",
			Value: dagql.ArrayInput[dagql.String](dagql.NewStringArray(filter.Include...)),
		})
	}
	if filter.Gitignore {
		args = append(args, dagql.NamedInput{
			Name:  "gitignore",
			Value: dagql.Boolean(true),
		})
	}
	return []dagql.Selector{
		{Field: "host"},
		{Field: "directory", Args: args},
	}
}

func (s *addressSchema) directory(
	ctx context.Context,
	r dagql.ObjectResult[*core.Address],
	args loadDirectoryArgs,
) (
	inst dagql.ObjectResult[*core.Directory],
	err error,
) {
	var q []dagql.Selector
	addr := r.Self().Value
	if matched, err := resolveModuleRef(ctx, r.Self(), "Directory", &inst); matched {
		return inst, err
	}
	gitURL, err := gitutil.ParseURL(addr)
	if err == nil {
		// Remote directory (using git remote)
		q = queryRemoteGitRoot(gitURL, args.NoLock)
		if gitURL.Fragment != nil && gitURL.Fragment.Subdir != "" {
			q = append(q, dagql.Selector{
				Field: "directory",
				Args: []dagql.NamedInput{
					{
						Name:  "path",
						Value: dagql.NewString(gitURL.Fragment.Subdir),
					},
				},
			})
		}
		if err := selectRemoteGitAddress(ctx, r.Self(), gitURL, &inst, q); err != nil {
			return inst, err
		}
		return inst, nil
	} else {
		ws := r.Self().BoundWorkspace
		inCheckout, err := checkoutAddressPath(ctx, ws, addr)
		if err != nil {
			return inst, err
		}
		if inCheckout != "" {
			return workspaceAddressDirectory(ctx, ws, inCheckout, args.CopyFilter)
		}
		q = queryLocalDirectory(addr, args.CopyFilter)
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	if err := srv.Select(ctx, srv.Root(), &inst, q...); err != nil {
		return inst, err
	}
	return inst, nil
}

func queryRemoteGitRef(gitURL *gitutil.GitURL, noLock bool) []dagql.Selector {
	q := queryRemoteGitRepository(gitURL)
	var lookupArgs []dagql.NamedInput
	if noLock {
		lookupArgs = append(lookupArgs, dagql.NamedInput{Name: "noLock", Value: dagql.Boolean(true)})
	}
	// Default to repo head
	if gitURL.Fragment == nil || gitURL.Fragment.Ref == "" {
		q = append(q, dagql.Selector{
			Field: "head",
			Args:  lookupArgs,
		})
	} else {
		q = append(q, dagql.Selector{
			Field: "ref",
			Args: append([]dagql.NamedInput{
				{
					Name:  "name",
					Value: dagql.NewString(gitURL.Fragment.Ref),
				},
			}, lookupArgs...),
		})
	}
	return q
}

// Build a query for selecting the root of a repo from a git url
// The subdir path is left to the caller to process (might be a file or directory)
func queryRemoteGitRoot(gitURL *gitutil.GitURL, noLock bool) []dagql.Selector {
	q := queryRemoteGitRef(gitURL, noLock)
	q = append(q, dagql.Selector{
		Field: "tree",
	})
	return q
}

// selectRemoteGitAddress selects q, a query rooted at Query.git for gitURL.
//
// A ref an agent's model supplied on the remote of the workspace bound to its
// conversation resolves through the repository that workspace already reads
// that remote with instead (see agentWorkspaceGitRepo), so reading another
// branch of the agent's own repository needs no new credentials or approval.
func selectRemoteGitAddress(ctx context.Context, addr *core.Address, gitURL *gitutil.GitURL, dest any, q []dagql.Selector) error {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return err
	}
	if core.IsAgentAddressResolution(ctx) {
		if repo, name, ok := agentWorkspaceGitRepo(ctx, addr, gitURL); ok {
			return srv.Select(ctx, repo, dest, withRefName(q[1:], name)...)
		}
	}
	return srv.Select(ctx, srv.Root(), dest, q...)
}

// agentWorkspaceGitRepo returns the repository to resolve gitURL's ref in, and
// the name to resolve there, when gitURL names a ref on the remote of the
// address's bound workspace, over any transport.
//
// That is the remote repository behind the workspace's own (core.GitUpstream):
// the workspace's repository itself when it is remote (e.g. a checkout of a
// remote ref), or the remote owned storage was derived from (e.g. a snapshot
// of the owner's checkout, or a remote workspace after a commit), with the
// credentials the workspace was built with. Either way the read reaches only a
// remote the workspace could already read. Owned storage without an upstream
// does not qualify: the address then takes the normal Query.git path.
//
// The URL names the remote, so a named ref (a branch, a tag, HEAD, a
// fully-qualified ref, or a revision of one) resolves there, never as a
// same-named local branch of owned storage, which GitRepository.ref would
// prefer. A commit names the same commit wherever it is stored, so one the
// workspace's own objects hold (unpushed commits included) resolves from them;
// see workspaceCommitName.
//
// Only an explicit ref qualifies: the workspace repository's HEAD is the
// checkout, not the remote's default branch.
func agentWorkspaceGitRepo(ctx context.Context, addr *core.Address, gitURL *gitutil.GitURL) (_ dagql.ObjectResult[*core.GitRepository], name string, _ bool) {
	var none dagql.ObjectResult[*core.GitRepository]
	if gitURL.Fragment == nil || gitURL.Fragment.Ref == "" || addr.BoundWorkspace.Self() == nil {
		return none, "", false
	}
	name = gitURL.Fragment.Ref
	src, ok := addr.BoundWorkspace.Self().BaseSource().(*core.WorkspaceSourceGitRef)
	if !ok || src.Ref.Self() == nil {
		return none, "", false
	}
	repo := src.Ref.Self().Repo
	if repo.Self() == nil || !namesRepository(repo.Self(), gitURL) {
		return none, "", false
	}
	upstream := core.GitUpstream(repo)
	if upstream.Self() == nil {
		return none, "", false
	}
	if upstream.Self() == repo.Self() {
		// The workspace's repository is the remote itself.
		return repo, name, true
	}
	if !namesRepository(upstream.Self(), gitURL) {
		return none, "", false
	}
	if local, ok := workspaceCommitName(ctx, repo.Self(), upstream.Self(), name); ok {
		return repo, local, true
	}
	return upstream, name, true
}

// workspaceCommitName returns the name to resolve in owned storage repo when
// name is a commit (optionally followed by revision suffixes) that repo should
// resolve itself rather than its upstream.
//
// A full SHA is left to repo: GitRepository.ref resolves it locally when the
// storage holds the commit, and through the upstream otherwise. An abbreviated
// SHA is expanded against repo's objects here and returned in full, so no
// local branch named like the prefix can shadow it; a prefix also naming one
// of the upstream's refs is that ref, as named refs win over prefixes in git.
// Anything else resolves through the upstream.
func workspaceCommitName(ctx context.Context, repo, upstream *core.GitRepository, name string) (string, bool) {
	rev, err := gitutil.ParseRevision(name)
	if err != nil {
		// Let the upstream report the syntax error.
		return "", false
	}
	switch {
	case gitutil.IsCommitSHA(rev.Base):
		return name, true
	case gitutil.IsCommitSHAPrefix(rev.Base):
		if remote, err := upstream.LoadRemote(ctx); err == nil {
			if _, err := remote.Lookup(rev.Base); err == nil {
				return "", false
			}
		}
		sha, err := repo.ResolveShortSHA(ctx, rev.Base)
		if err != nil {
			return "", false
		}
		return sha + strings.TrimPrefix(rev.Expr, rev.Base), true
	}
	return "", false
}

// namesRepository reports whether gitURL names repo's own URL, over any
// transport.
func namesRepository(repo *core.GitRepository, gitURL *gitutil.GitURL) bool {
	if !repo.URL.Valid {
		return false
	}
	repoURL, err := gitutil.ParseURL(repo.URL.Value.String())
	return err == nil && gitutil.SameRepository(repoURL, gitURL)
}

// withRefName returns q, whose first selector is GitRepository.ref, resolving
// name instead.
func withRefName(q []dagql.Selector, name string) []dagql.Selector {
	if len(q) == 0 || q[0].Field != "ref" {
		return q
	}
	q = slices.Clone(q)
	q[0].Args = slices.Clone(q[0].Args)
	for i, arg := range q[0].Args {
		if arg.Name == "name" {
			q[0].Args[i].Value = dagql.NewString(name)
		}
	}
	return q
}

// Convert an address to an absolute local path:
// - file:// is stripped if needed
func getLocalPath(path string) string {
	// file://PATH -> PATH
	return strings.TrimPrefix(path, "file://")
}

// containerDynamicInputs keys Address.container like the lookup it makes. An
// external address loads its image through Container.from, so it shares that
// call's scope: a tag resolves once per session and workspace lock, and every
// evaluation of a module setting set to it gets the same container. A tag the
// workspace lock pins resolves to the pinned image in any session, so it is
// keyed by the pin instead. A DAG address or a legacy module reference runs a
// function that may give a new result each time, so it stays per call, as
// does an address Container.from can't parse, whose error the lookup reports.
func (s *addressSchema) containerDynamicInputs(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Address],
	args AddressLookupArgs,
	req *dagql.CallRequest,
) error {
	if isExternalAddress(parent.Self()) {
		pin, err := lockedImagePin(ctx, parent.Self().Value, args, req)
		if err != nil {
			return err
		}
		if pin != "" {
			return req.SetImplicitInput(ctx, addressImagePinInput, dagql.NewString(pin))
		}
		scope, err := fromSessionScopeInput.Resolver(ctx, map[string]dagql.Input{
			"address": dagql.NewString(parent.Self().Value),
		})
		if err == nil {
			return req.SetImplicitInput(ctx, fromSessionScopeInput.Name, scope)
		}
	}
	perCall, err := dagql.PerCallInput.Resolver(ctx, nil)
	if err != nil {
		return err
	}
	return req.SetImplicitInput(ctx, dagql.PerCallInput.Name, perCall)
}

const addressImagePinInput = "imagePin"

// lockedImagePin returns the digest the workspace lock pins an image tag to,
// when Container.from would load the tag through that pin: the address names
// a tag, and neither noLock, a lock refresh, nor the call's API view sets the
// lock aside. It returns "" otherwise, including for an address that names
// only a repository, whose lookup may select its latest release instead.
func lockedImagePin(ctx context.Context, address string, args AddressLookupArgs, req *dagql.CallRequest) (string, error) {
	if args.NoLock {
		return "", nil
	}
	ref, err := reference.ParseNormalizedNamed(address)
	if err != nil {
		// Keyed as before, the lookup reports the address it can't parse.
		return "", nil //nolint:nilerr // deliberate: no pin, not a failure
	}
	if reference.IsNameOnly(ref) {
		return "", nil
	}
	if _, canonical := ref.(reference.Canonical); canonical {
		return "", nil
	}
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return "", err
	}
	// The lock applies as the call's API view allows.
	ctx = dagql.ContextWithCall(ctx, req.ResultCall)
	lookupLock, err := lookupLockForAPI(ctx, query, workspace.LockOperationOCISHA)
	if err != nil {
		return "", err
	}
	resolution, err := resolveLookupFromLoadedLock(ctx, lookupLock, workspace.LockOperationOCISHA,
		workspace.LookupInputs([]any{reference.TagNameOnly(ref).String()}))
	return resolution.Pin, err
}

func (s *addressSchema) container(
	ctx context.Context,
	r dagql.ObjectResult[*core.Address],
	args AddressLookupArgs,
) (
	inst dagql.ObjectResult[*core.Container],
	err error,
) {
	addr := r.Self().Value
	if matched, err := resolveModuleRef(ctx, r.Self(), "Container", &inst); matched {
		// A DAG address, or a matched legacy module reference, must not
		// fall through to image interpretation when evaluation fails.
		return inst, err
	}
	if call := dagql.CurrentCall(ctx); call != nil && slices.ContainsFunc(call.ImplicitInputs, func(input *dagql.ResultCallArg) bool {
		return input != nil && input.Name == addressImagePinInput
	}) {
		// The key names what the lock pins the image to, which its planning looked up.
		ctx = dagql.WithWorkspaceLockKeyed(ctx)
	}
	fromArgs := []dagql.NamedInput{
		{
			Name:  "address",
			Value: dagql.NewString(addr),
		},
	}
	if args.NoLock {
		fromArgs = append(fromArgs, dagql.NamedInput{Name: "noLock", Value: dagql.Boolean(true)})
	}
	q := []dagql.Selector{
		{
			Field: "container",
		},
		{
			Field: "from",
			Args:  fromArgs,
		},
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	// Desugar through the canonical server so workspace main proxies on the
	// outer Query root cannot shadow the core container constructor.
	coreSrv := srv.Canonical()
	err = coreSrv.Select(ctx, coreSrv.Root(), &inst, q...)
	if err != nil {
		// A bare-ref-shaped address that fell through to image resolution and
		// failed may be a mistyped module reference. Use the same view-aware
		// hint as the .service() decoder.
		if isBareRefShaped(addr) && (!r.Self().ExternalOnly || r.Self().BoundWorkspace.Self() != nil) {
			return inst, fmt.Errorf("%w (%s)", err, moduleRefHint(r.Self()))
		}
		return inst, err
	}
	return inst, nil
}

func (s *addressSchema) gitRepository(
	ctx context.Context,
	r dagql.ObjectResult[*core.Address],
	args struct{},
) (
	inst dagql.ObjectResult[*core.GitRepository],
	err error,
) {
	var q []dagql.Selector
	if hasModuleRefScope(r.Self()) {
		if matched, err := resolveModuleRef(ctx, r.Self(), "GitRepository", &inst); matched {
			return inst, err
		}
	}
	addr := r.Self().Value
	gitURL, err := gitutil.ParseURL(addr)
	if err == nil {
		// Remote repository
		if gitURL.Fragment != nil {
			if gitURL.Fragment.Ref != "" {
				return inst, fmt.Errorf("git repository address cannot contain ref")
			}
			if gitURL.Fragment.Subdir != "" {
				return inst, fmt.Errorf("git repository address cannot contain subdir")
			}
		}
		q = queryRemoteGitRepository(gitURL)
	} else {
		// Local repository
		q = queryLocalGitRepository(getLocalPath(addr))
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	if err := srv.Select(ctx, srv.Root(), &inst, q...); err != nil {
		return inst, err
	}
	return inst, nil
}

func queryLocalGitRepository(path string) []dagql.Selector {
	return []dagql.Selector{
		{
			Field: "host",
		},
		{
			Field: "directory",
			Args: []dagql.NamedInput{
				{
					Name:  "path",
					Value: dagql.NewString(path),
				},
			},
		},
		{
			Field: "asGit",
		},
	}
}

func queryLocalGitRef(path, ref string) []dagql.Selector {
	q := queryLocalGitRepository(path)
	if ref == "" {
		q = append(q, dagql.Selector{
			Field: "head",
		})
	} else {
		q = append(q, dagql.Selector{
			Field: "ref",
			Args: []dagql.NamedInput{
				{
					Name:  "name",
					Value: dagql.NewString(ref),
				},
			},
		})
	}
	return q
}

func queryRemoteGitRepository(gitURL *gitutil.GitURL) []dagql.Selector {
	return []dagql.Selector{
		{
			Field: "git",
			Args: []dagql.NamedInput{
				{
					Name:  "url",
					Value: dagql.NewString(gitURL.Remote()),
				},
			},
		},
	}
}

func (s *addressSchema) gitRef(
	ctx context.Context,
	r dagql.ObjectResult[*core.Address],
	args AddressLookupArgs,
) (
	inst dagql.ObjectResult[*core.GitRef],
	err error,
) {
	var q []dagql.Selector
	if hasModuleRefScope(r.Self()) {
		if matched, err := resolveModuleRef(ctx, r.Self(), "GitRef", &inst); matched {
			return inst, err
		}
	}
	addr := r.Self().Value
	gitURL, err := gitutil.ParseURL(addr)
	if err == nil {
		// Remote ref
		if gitURL.Fragment != nil && gitURL.Fragment.Subdir != "" {
			return inst, fmt.Errorf("git ref address cannot contain subdir")
		}
		q = queryRemoteGitRef(gitURL, args.NoLock)
		if err := selectRemoteGitAddress(ctx, r.Self(), gitURL, &inst, q); err != nil {
			return inst, err
		}
		return inst, nil
	} else {
		// Local ref
		path, ref, _ := strings.Cut(addr, "#")
		q = queryLocalGitRef(getLocalPath(path), ref)
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	err = srv.Select(ctx, srv.Root(), &inst, q...)
	if err != nil {
		return inst, err
	}
	return inst, nil
}

func (s *addressSchema) secret(
	ctx context.Context,
	r dagql.ObjectResult[*core.Address],
	args struct{},
) (
	inst dagql.ObjectResult[*core.Secret],
	err error,
) {
	var cacheKey string
	if r.Self().BoundWorkspace.Self() != nil {
		if matched, err := resolveModuleRef(ctx, r.Self(), "Secret", &inst); matched {
			return inst, err
		}
	}
	addr := r.Self().Value
	if !hasSecretScheme(addr) {
		if core.Supports(ctx, secretSchemeRequiredVersion) {
			// The value is not echoed: a value without a scheme is often a
			// plaintext secret pasted where its reference belongs.
			return inst, errors.New(missingSecretSchemeMessage)
		}
		addr = legacySecretAddress(addr)
	}

	// Parse the address to separate the base address from query parameters
	addrWithoutQuery, queryValsStr, ok := strings.Cut(addr, "?")
	if ok && len(queryValsStr) > 0 {
		// Parse the query parameters from the address
		queryVals, err := url.ParseQuery(queryValsStr)
		if err != nil {
			return inst, err
		}
		// Extract the cacheKey parameter if present and remove it from the query
		if ckey := queryVals.Get("cacheKey"); ckey != "" {
			cacheKey = ckey
			queryVals.Del("cacheKey")
			queryValsStr = queryVals.Encode()
			// Reconstruct the address without the cacheKey parameter
			if len(queryValsStr) > 0 {
				addr = fmt.Sprintf("%s?%s", addrWithoutQuery, queryValsStr)
			} else {
				addr = addrWithoutQuery
			}
		}
	}
	q := selectSecret(addr, cacheKey)
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	err = srv.Select(ctx, srv.Root(), &inst, q...)
	if err != nil {
		return inst, err
	}
	return inst, nil
}

// secretSchemeRequiredVersion is the API version from which a secret address
// must name its provider with a full scheme (env://NAME, file://PATH,
// cmd://COMMAND, ...). Clients and modules on earlier API versions keep the
// shorthands that legacySecretAddress expands.
const secretSchemeRequiredVersion = "v1.0.0-0"

const missingSecretSchemeMessage = "secret address must name its provider with a scheme, such as env://NAME, file://PATH or cmd://COMMAND"

// hasSecretScheme reports whether addr starts with a "<provider>://" scheme,
// where the provider is a URI scheme name (a letter, then letters, digits,
// "+", "-" or ".").
func hasSecretScheme(addr string) bool {
	scheme, rest, ok := strings.Cut(addr, ":")
	if !ok || scheme == "" || !strings.HasPrefix(rest, "//") {
		return false
	}
	for i, r := range scheme {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
		case i > 0 && (r >= '0' && r <= '9' || r == '+' || r == '-' || r == '.'):
		default:
			return false
		}
	}
	return true
}

// legacySecretAddress expands the secret address shorthands of API versions
// before secretSchemeRequiredVersion: a bare NAME reads the environment
// variable NAME (env://NAME), and <provider>:VALUE means <provider>://VALUE.
// An address that already has a scheme is returned unchanged.
func legacySecretAddress(addr string) string {
	scheme, rest, ok := strings.Cut(addr, ":")
	if !ok {
		return "env://" + addr
	}
	if strings.HasPrefix(rest, "//") {
		return addr
	}
	return scheme + "://" + rest
}

func selectSecret(addr, cacheKey string) []dagql.Selector {
	sel := dagql.Selector{
		Field: "secret",
		Args: []dagql.NamedInput{
			{Name: "uri", Value: dagql.NewString(addr)},
		},
	}
	if cacheKey != "" {
		sel.Args = append(sel.Args, dagql.NamedInput{
			Name:  "cacheKey",
			Value: dagql.Opt(dagql.String(cacheKey)),
		})
	}
	return []dagql.Selector{sel}
}

func (s *addressSchema) service(
	ctx context.Context,
	r dagql.ObjectResult[*core.Address],
	args struct{},
) (
	inst dagql.ObjectResult[*core.Service],
	err error,
) {
	var (
		host     string
		ports    dagql.ArrayInput[dagql.InputObject[core.PortForward]]
		protocol core.NetworkProtocol
	)
	addr := r.Self().Value
	// A DAG address, or a matched legacy module reference, must not
	// fall through to tcp:///udp:// interpretation when evaluation fails.
	if matched, err := resolveModuleRef(ctx, r.Self(), "Service", &inst); matched {
		return inst, err
	}
	// wrapFallback annotates fallback URL/host-port parse failures for
	// bare-ref-shaped addresses with the same view-aware hint as .container().
	wrapFallback := func(err error) error {
		if isBareRefShaped(addr) && (!r.Self().ExternalOnly || r.Self().BoundWorkspace.Self() != nil) {
			return fmt.Errorf("%w (%s)", err, moduleRefHint(r.Self()))
		}
		return err
	}
	u, err := url.Parse(addr)
	if err != nil {
		return inst, wrapFallback(err)
	}
	h, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		return inst, wrapFallback(err)
	}
	nPort, err := strconv.Atoi(port)
	if err != nil {
		return inst, wrapFallback(err)
	}
	host = h
	switch u.Scheme {
	case "tcp":
		protocol = core.NetworkProtocolTCP
	case "udp":
		protocol = core.NetworkProtocolUDP
	default:
		return inst, wrapFallback(fmt.Errorf("unsupported service address: %q. Must be a valid tcp:// or udp:// URL", u.Scheme))
	}
	portInputAny, err := (dagql.InputObject[core.PortForward]{}).Decoder().DecodeInput(map[string]any{
		"frontend": nPort,
		"backend":  nPort,
		"protocol": string(protocol),
	})
	if err != nil {
		return inst, fmt.Errorf("decode service address port forward input: %w", err)
	}
	portInput, ok := portInputAny.(dagql.InputObject[core.PortForward])
	if !ok {
		return inst, fmt.Errorf("decode service address port forward input: unexpected input %T", portInputAny)
	}
	ports = append(ports, portInput)
	q := []dagql.Selector{
		{
			Field: "host",
		},
		{
			Field: "service",
			Args: []dagql.NamedInput{
				{
					Name:  "host",
					Value: dagql.NewString(host),
				},
				{
					Name:  "ports",
					Value: ports,
				},
			},
		},
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	err = srv.Select(ctx, srv.Root(), &inst, q...)
	if err != nil {
		return inst, err
	}
	return inst, nil
}

func (s *addressSchema) workspace(
	ctx context.Context,
	r dagql.ObjectResult[*core.Address],
	args struct{},
) (
	inst dagql.ObjectResult[*core.Workspace],
	err error,
) {
	addr := r.Self().Value
	if matched, err := resolveModuleRef(ctx, r.Self(), "Workspace", &inst); matched {
		return inst, err
	}
	return inst, fmt.Errorf("workspace address %q must be a DAG address such as dag://#Provider.workspace", addr)
}

func (s *addressSchema) volume(
	ctx context.Context,
	r dagql.ObjectResult[*core.Address],
	args struct{},
) (
	inst dagql.ObjectResult[*core.Volume],
	err error,
) {
	query, srv, err := currentRootQuery(ctx)
	if err != nil {
		return inst, err
	}
	if err := query.RequireMainClient(ctx); err != nil {
		return inst, err
	}

	addr := r.Self().Value
	if matched, err := resolveModuleRef(ctx, r.Self(), "Volume", &inst); matched {
		return inst, err
	}

	u, err := url.Parse(addr)
	if err != nil {
		return inst, fmt.Errorf("parse volume address: %w", err)
	}
	if u.Scheme == "engine-volume" {
		parsed, err := parseEngineVolumeAddress(addr)
		if err != nil {
			return inst, err
		}
		argsList := []dagql.NamedInput{
			{Name: "name", Value: dagql.NewString(parsed.Name)},
		}
		if parsed.HasSubdir {
			argsList = append(argsList, dagql.NamedInput{
				Name:  "subdir",
				Value: dagql.Opt(dagql.NewString(parsed.Subdir)),
			})
		}
		err = srv.Select(ctx, srv.Root(), &inst, dagql.Selector{
			Field: "engineVolume",
			Args:  argsList,
		})
		return inst, err
	}
	if u.Scheme != "sshfs" {
		return inst, fmt.Errorf("unsupported volume address %q: must use sshfs:// or engine-volume://", addr)
	}

	parsed, err := parseSSHFSVolumeAddress(addr)
	if err != nil {
		return inst, err
	}

	privateKey, err := loadAddressSecret(ctx, srv, parsed.PrivateKeyAddr)
	if err != nil {
		return inst, fmt.Errorf("load volume privateKey secret: %w", err)
	}
	privateKeyID, err := privateKey.ID()
	if err != nil {
		return inst, fmt.Errorf("get volume privateKey ID: %w", err)
	}

	argsList := []dagql.NamedInput{
		{Name: "endpoint", Value: dagql.NewString(parsed.Endpoint)},
		{Name: "privateKey", Value: dagql.NewID[*core.Secret](privateKeyID)},
	}
	if parsed.KnownHostsAddr != "" {
		knownHosts, err := loadAddressSecret(ctx, srv, parsed.KnownHostsAddr)
		if err != nil {
			return inst, fmt.Errorf("load volume knownHosts secret: %w", err)
		}
		knownHostsID, err := knownHosts.ID()
		if err != nil {
			return inst, fmt.Errorf("get volume knownHosts ID: %w", err)
		}
		argsList = append(argsList, dagql.NamedInput{
			Name:  "knownHosts",
			Value: dagql.Opt(dagql.NewID[*core.Secret](knownHostsID)),
		})
	}
	if parsed.CacheKey != "" {
		argsList = append(argsList, dagql.NamedInput{
			Name:  "cacheKey",
			Value: dagql.Opt(dagql.NewString(parsed.CacheKey)),
		})
	}
	if parsed.InsecureSkipHostKeyCheck {
		argsList = append(argsList, dagql.NamedInput{
			Name:  "insecureSkipHostKeyCheck",
			Value: dagql.Boolean(true),
		})
	}
	if parsed.FollowSymlinks {
		argsList = append(argsList, dagql.NamedInput{
			Name:  "followSymlinks",
			Value: dagql.Boolean(true),
		})
	}

	err = srv.Select(ctx, srv.Root(), &inst, dagql.Selector{
		Field: "sshfsVolume",
		Args:  argsList,
	})
	if err != nil {
		return inst, err
	}
	return inst, nil
}

type engineVolumeAddress struct {
	Name      string
	Subdir    string
	HasSubdir bool
}

func parseEngineVolumeAddress(addr string) (engineVolumeAddress, error) {
	var parsed engineVolumeAddress
	u, err := url.Parse(addr)
	if err != nil {
		return parsed, fmt.Errorf("parse volume address: %w", err)
	}
	if u.Scheme != "engine-volume" {
		return parsed, fmt.Errorf("unsupported volume address %q: must use engine-volume://", addr)
	}
	if u.Opaque != "" || u.Host == "" {
		return parsed, fmt.Errorf("engine volume address must put the name after engine-volume://")
	}
	if u.User != nil {
		return parsed, fmt.Errorf("engine volume address must not include user information")
	}
	if u.Fragment != "" {
		return parsed, fmt.Errorf("volume address must not include a fragment")
	}
	if u.RawPath != "" {
		return parsed, fmt.Errorf("engine volume address name must not use percent encoding")
	}
	if u.ForceQuery {
		return parsed, fmt.Errorf("engine volume address must not include an empty query")
	}

	queryVals, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return parsed, fmt.Errorf("parse engine volume address query: %w", err)
	}
	if values, ok := queryVals["subdir"]; ok {
		if len(values) != 1 {
			return parsed, fmt.Errorf("engine volume address query parameter %q must be specified once", "subdir")
		}
		parsed.HasSubdir = true
		parsed.Subdir = values[0]
		delete(queryVals, "subdir")
	}
	if len(queryVals) > 0 {
		return parsed, fmt.Errorf("unsupported volume address query parameter %q", firstQueryKey(queryVals))
	}

	parsed.Name = u.Host + u.Path
	if err := core.ValidateEngineVolumeName(parsed.Name); err != nil {
		return engineVolumeAddress{}, err
	}
	if parsed.HasSubdir {
		if err := core.ValidateEngineVolumeSubdir(parsed.Subdir); err != nil {
			return engineVolumeAddress{}, err
		}
	}
	return parsed, nil
}

func currentRootQuery(ctx context.Context) (*core.Query, *dagql.Server, error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, nil, err
	}
	query, ok := dagql.UnwrapAs[*core.Query](srv.Root())
	if !ok {
		return nil, nil, fmt.Errorf("dagql root is not Query")
	}
	return query, srv, nil
}

type sshfsVolumeAddress struct {
	Endpoint                 string
	PrivateKeyAddr           string
	KnownHostsAddr           string
	CacheKey                 string
	InsecureSkipHostKeyCheck bool
	FollowSymlinks           bool
}

func parseSSHFSVolumeAddress(addr string) (sshfsVolumeAddress, error) {
	var parsed sshfsVolumeAddress
	u, err := url.Parse(addr)
	if err != nil {
		return parsed, fmt.Errorf("parse volume address: %w", err)
	}
	if u.Scheme != "sshfs" {
		return parsed, fmt.Errorf("unsupported volume address %q: must use sshfs://", addr)
	}
	if u.Fragment != "" {
		return parsed, fmt.Errorf("volume address must not include a fragment")
	}
	queryVals := u.Query()

	parsed.PrivateKeyAddr = queryVals.Get("privateKey")
	if parsed.PrivateKeyAddr == "" {
		return parsed, fmt.Errorf("volume address missing privateKey query parameter")
	}
	queryVals.Del("privateKey")

	parsed.KnownHostsAddr = queryVals.Get("knownHosts")
	queryVals.Del("knownHosts")

	parsed.CacheKey = queryVals.Get("cacheKey")
	queryVals.Del("cacheKey")

	if raw := queryVals.Get("insecureSkipHostKeyCheck"); raw != "" {
		parsed.InsecureSkipHostKeyCheck, err = strconv.ParseBool(raw)
		if err != nil {
			return parsed, fmt.Errorf("parse insecureSkipHostKeyCheck: %w", err)
		}
	}
	queryVals.Del("insecureSkipHostKeyCheck")

	if raw := queryVals.Get("followSymlinks"); raw != "" {
		parsed.FollowSymlinks, err = strconv.ParseBool(raw)
		if err != nil {
			return parsed, fmt.Errorf("parse followSymlinks: %w", err)
		}
	}
	queryVals.Del("followSymlinks")

	if len(queryVals) > 0 {
		return parsed, fmt.Errorf("unsupported volume address query parameter %q", firstQueryKey(queryVals))
	}

	// Query.sshfsVolume validates the SSHFS endpoint structure after the
	// address-only query parameters have been stripped.
	u.RawQuery = ""
	parsed.Endpoint = u.String()
	return parsed, nil
}

func (s *addressSchema) socket(
	ctx context.Context,
	r dagql.ObjectResult[*core.Address],
	args struct{},
) (
	inst dagql.ObjectResult[*core.Socket],
	err error,
) {
	if r.Self().BoundWorkspace.Self() != nil {
		if matched, err := resolveModuleRef(ctx, r.Self(), "Socket", &inst); matched {
			return inst, err
		}
	}
	addr := r.Self().Value
	path := strings.TrimPrefix(addr, "unix://")
	q := []dagql.Selector{
		{
			Field: "host",
		},
		{
			Field: "unixSocket",
			Args: []dagql.NamedInput{
				{
					Name:  "path",
					Value: dagql.NewString(path),
				},
			},
		},
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	err = srv.Select(ctx, srv.Root(), &inst, q...)
	if err != nil {
		return inst, err
	}
	return inst, nil
}

func loadAddressSecret(ctx context.Context, srv *dagql.Server, addr string) (dagql.ObjectResult[*core.Secret], error) {
	var inst dagql.ObjectResult[*core.Secret]
	if err := srv.Select(ctx, srv.Root(), &inst,
		dagql.Selector{
			Field: "address",
			Args: []dagql.NamedInput{
				{Name: "value", Value: dagql.NewString(addr)},
			},
		},
		dagql.Selector{
			Field: "secret",
		},
	); err != nil {
		return inst, err
	}
	return inst, nil
}

func firstQueryKey(vals url.Values) string {
	keys := make([]string, 0, len(vals))
	for key := range vals {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		return ""
	}
	return keys[0]
}
