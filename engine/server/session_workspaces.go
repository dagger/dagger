package server

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	telemetry "github.com/dagger/otel-go"
	"github.com/opencontainers/go-digest"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/modules"
	"github.com/dagger/dagger/core/schema"
	coresdk "github.com/dagger/dagger/core/sdk"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/util/parallel"
)

// invalidateClientWorkspace drops the calling client's cached workspace
// detection so the next ensureWorkspaceLoaded re-detects it from the host.
//
// Registered as core.SetWorkspaceInvalidator and triggered after a changeset
// export writes workspace config files (e.g. a `dagger setup` migration that
// creates dagger.toml / removes the legacy dagger.json). The per-client cache
// would otherwise serve the pre-migration view for the rest of that client's
// lifetime, so subsequent work in the same session would still see the legacy
// dagger.json and fail.
func (srv *Server) invalidateClientWorkspace(ctx context.Context) error {
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return err
	}
	client.workspaceMu.Lock()
	defer client.workspaceMu.Unlock()
	client.workspaceLoaded = false
	client.workspaceErr = nil
	client.workspace = nil
	client.pendingModules = nil
	return nil
}

// CurrentWorkspace returns the cached workspace for the current client.
func (srv *Server) CurrentWorkspace(ctx context.Context) (*core.Workspace, error) {
	dagql.MarkBindingRead(ctx)
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if client.workspace == nil {
		return nil, fmt.Errorf("%w: workspace not loaded", core.ErrNoCurrentWorkspace)
	}
	return client.workspace, nil
}

// currentWorkspaceReadEpoch returns the workspace owner's read epoch as a
// stable string token, folded by the workspace read resolvers into their host
// reads' per-client cache namespace (see bumpClientWorkspaceReadEpoch). Epoch 0
// (never bumped) maps to "" so untouched sessions keep the client's default
// namespace and share cache entries as before.
func (srv *Server) currentWorkspaceReadEpoch(ctx context.Context) (string, error) {
	client, err := srv.workspaceRuntimeFromContext(ctx)
	if err != nil {
		return "", err
	}
	epoch := client.workspaceReadEpoch.Load()
	if epoch == 0 {
		return "", nil
	}
	return strconv.FormatUint(epoch, 10), nil
}

// bumpClientWorkspaceReadEpoch advances the workspace owner's read epoch, so
// cached host reads (Workspace.file / Workspace.directory) taken before the
// bump are no longer served for the rest of the session. Triggered from
// Workspace.export, after the agent's changes are written to disk, so the next
// read re-reads the live host instead of a stale per-client host.directory
// snapshot cached earlier in the session.
func (srv *Server) bumpClientWorkspaceReadEpoch(ctx context.Context) error {
	client, err := srv.workspaceRuntimeFromContext(ctx)
	if err != nil {
		return err
	}
	client.workspaceReadEpoch.Add(1)
	return nil
}

// workspaceReadEpochOf is the read epoch of a client of the session, or 0 if the
// session runs no such client.
func (sess *daggerSession) workspaceReadEpochOf(clientID string) uint64 {
	sess.clientMu.RLock()
	defer sess.clientMu.RUnlock()
	client, ok := sess.clientRuntimes[clientID]
	if !ok {
		return 0
	}
	return client.workspaceReadEpoch.Load()
}

// executionWorld names what a call made under ctx can read of the workspaces and
// clients it runs with, which its key does not name (dagql.WithExecutionWorld):
//
//   - the workspace bound into ctx, with its edits (core.WorkspaceToContext);
//   - the nearest client that is not a module, which has a host of its own;
//   - the module below that client that declared a workspace of its own, if one
//     did: the current workspace of the client under ctx, and its lock, are the
//     nearest declared or detected above it (workspaceBindingMode);
//   - the client that host reads go through, where that is another one
//     (core.WorkspaceClientContext);
//   - how many times those clients, and the ones like them further up, exported a
//     workspace, since a read made after an export reads other files
//     (bumpClientWorkspaceReadEpoch).
//
// The lock that a context resolves lookups with in place of the workspace's is
// not here: the cache scope that such a context has is in the world already.
//
// It is empty when ctx has no client of a live session, whose call can read none
// of these. It loads nothing, and takes no lock of the cache.
func (srv *Server) executionWorld(ctx context.Context) string {
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return ""
	}
	clients, err := client.daggerSession.ancestorRuntimes(client.clientRecord)
	if err != nil {
		return ""
	}
	var (
		owner, declaring string
		exports          uint64
	)
	// From the session's root client down, so the last of each is the nearest.
	for _, c := range append(clients, client) {
		_, declared := workspaceRefFromClientMetadata(c.clientMetadata)
		switch {
		case c.mod.Self() == nil:
			owner, declaring = c.clientID, ""
		case declared:
			declaring = c.clientID
		default:
			continue
		}
		exports += c.workspaceReadEpoch.Load()
	}
	world := "client=" + owner
	if declaring != "" {
		world += " declared=" + declaring
	}
	if md, err := engine.ClientMetadataFromContext(ctx); err == nil && md.ClientID != client.clientID && md.ClientID != owner {
		world += " host=" + md.ClientID
		if !slices.ContainsFunc(clients, func(c *clientRuntime) bool { return c.clientID == md.ClientID }) {
			exports += client.daggerSession.workspaceReadEpochOf(md.ClientID)
		}
	}
	if ws, ok := core.WorkspaceFromContext(ctx); ok {
		if id, err := ws.ID(); err == nil {
			world += " workspace=" + strconv.FormatUint(id.EngineResultID(), 10)
		} else {
			// The cache holds no entry for it, so nothing but the value names it.
			world += fmt.Sprintf(" workspace=%p", ws.Self())
		}
	}
	if exports > 0 {
		world += " exports=" + strconv.FormatUint(exports, 10)
	}
	return world
}

func canonicalModuleReference(src *core.ModuleSource) string {
	sourceSubpath := src.SourceSubpath
	if sourceSubpath == "" {
		sourceSubpath = src.SourceRootSubpath
	}

	switch src.Kind {
	case core.ModuleSourceKindLocal:
		return filepath.Clean(filepath.Join(src.Local.ContextDirectoryPath, sourceSubpath))
	case core.ModuleSourceKindGit:
		return core.GitRefString(src.Git.CloneRef, sourceSubpath, "")
	default:
		// Fallback for non-local/non-git sources.
		return src.AsString()
	}
}

// ensureWorkspaceLoaded detects the workspace from the client's working directory
// and loads all configured modules onto the dagql server. Called from serveQuery
// (not initializeClientRuntime) because it requires the client's session attachables
// to access the client's filesystem for workspace detection.
func (srv *Server) ensureWorkspaceLoaded(ctx context.Context, client *clientRuntime) error {
	mode, workspaceRef := workspaceBindingMode(client)
	if mode == workspaceBindingInherit {
		return srv.inheritWorkspaceBinding(ctx, client)
	}

	client.workspaceMu.Lock()
	defer client.workspaceMu.Unlock()

	if client.workspaceLoaded {
		return client.workspaceErr
	}
	// The client keeps what is loaded, so the load is no read of the function
	// whose request comes first.
	ctx = dagql.WithoutReadState(ctx)

	// Wait for the client's session attachables to be available.
	// Don't mark as loaded on failure — allow retry on next request.
	if _, err := client.daggerSession.getClientCaller(ctx, client.clientID); err != nil {
		return fmt.Errorf("waiting for client session attachables: %w", err)
	}

	var err error
	switch mode {
	case workspaceBindingDeclared:
		err = srv.loadWorkspaceFromDeclaredRef(ctx, client, workspaceRef)
	case workspaceBindingDetectHost:
		err = srv.loadWorkspaceFromHost(ctx, client)
	default:
		err = fmt.Errorf("unsupported workspace binding mode %q", mode)
	}
	if err != nil {
		client.workspaceErr = err
	}

	client.workspaceLoaded = true
	return client.workspaceErr
}

type workspaceBindingModeType string

const (
	workspaceBindingDeclared   workspaceBindingModeType = "declared"
	workspaceBindingDetectHost workspaceBindingModeType = "detect_host"
	workspaceBindingInherit    workspaceBindingModeType = "inherit"
)

// workspaceBindingMode resolves binding behavior for the current client:
// explicit workspace declaration, own host detection, or parent inheritance.
func workspaceBindingMode(client *clientRuntime) (workspaceBindingModeType, string) {
	if workspaceRef, ok := workspaceRefFromClientMetadata(client.clientMetadata); ok {
		return workspaceBindingDeclared, workspaceRef
	}
	if client.pendingWorkspaceLoad {
		return workspaceBindingDetectHost, ""
	}
	return workspaceBindingInherit, ""
}

// workspaceRefFromClientMetadata returns the explicitly declared workspace
// binding, if present.
func workspaceRefFromClientMetadata(clientMD *engine.ClientMetadata) (string, bool) {
	if clientMD == nil {
		return "", false
	}
	if clientMD.Workspace != nil {
		return *clientMD.Workspace, true
	}
	return "", false
}

// workspaceEnvFromClientMetadata returns the explicitly declared workspace
// environment selection, if present. An explicit empty string means "no env"
// (clients use it to opt a session out of overlay application, e.g. env-scoped
// settings writes that create the env); it matches selectedWorkspaceEnv's
// treatment of empty as not-set.
func workspaceEnvFromClientMetadata(clientMD *engine.ClientMetadata) (string, bool) {
	if clientMD == nil {
		return "", false
	}
	if clientMD.WorkspaceEnv != nil && *clientMD.WorkspaceEnv != "" {
		return *clientMD.WorkspaceEnv, true
	}
	return "", false
}

// inheritWorkspaceBinding copies the nearest available parent workspace binding
// onto the current client. This keeps nested clients aligned with their parent
// workspace for currentWorkspace() resolution.
func (srv *Server) inheritWorkspaceBinding(ctx context.Context, client *clientRuntime) error {
	client.workspaceMu.Lock()
	if client.workspace != nil {
		client.workspaceMu.Unlock()
		return nil
	}
	client.workspaceMu.Unlock()

	ancestors, err := client.daggerSession.ancestorRuntimes(client.clientRecord)
	if err != nil {
		return fmt.Errorf("resolve workspace ancestry: %w", err)
	}
	for i := len(ancestors) - 1; i >= 0; i-- {
		parent := ancestors[i]
		if err := srv.ensureWorkspaceLoaded(ctx, parent); err != nil {
			return err
		}

		parent.workspaceMu.Lock()
		parentWorkspace := parent.workspace
		parent.workspaceMu.Unlock()
		if parentWorkspace == nil {
			continue
		}

		client.workspaceMu.Lock()
		if client.workspace == nil {
			client.workspace = parentWorkspace
		}
		client.workspaceMu.Unlock()
		return nil
	}

	return nil
}

// loadWorkspaceFromHost detects and loads the workspace from the client's host filesystem.
func (srv *Server) loadWorkspaceFromHost(ctx context.Context, client *clientRuntime) error {
	return srv.loadWorkspaceFromHostPath(ctx, client, ".")
}

func (srv *Server) loadWorkspaceFromHostPath(ctx context.Context, client *clientRuntime, hostPath string) error {
	bk := client.daggerSession.engineUtilClient
	cwd, err := bk.AbsPath(ctx, hostPath)
	if err != nil {
		return fmt.Errorf("workspace detection: %w", err)
	}

	resolveLocalRef := func(ws *workspace.Workspace, relPath string) string {
		return filepath.Join(ws.Root, relPath)
	}

	return srv.detectAndLoadWorkspace(ctx, client,
		core.NewCallerStatFS(bk),
		bk.ReadCallerHostFile,
		cwd,
		resolveLocalRef,
		nil,
		true, // isLocal
	)
}

func (srv *Server) loadWorkspaceFromDeclaredRef(ctx context.Context, client *clientRuntime, workspaceRef string) error {
	// Resolve as local path first (relative to the connecting client's cwd).
	// If not found, fall back to parsing as a git workspace ref.
	bk := client.daggerSession.engineUtilClient
	localPath, err := bk.AbsPath(ctx, workspaceRef)
	if err == nil {
		localStat, statErr := bk.StatCallerHostPath(ctx, localPath, true)
		switch {
		case statErr == nil:
			if !localStat.IsDir() {
				return fmt.Errorf("workspace %q: local path is not a directory", workspaceRef)
			}
			return srv.loadWorkspaceFromHostPath(ctx, client, localPath)
		case !isWorkspaceNotFound(statErr):
			return fmt.Errorf("workspace %q: checking local path: %w", workspaceRef, statErr)
		}
	}

	if remoteErr := srv.loadWorkspaceFromRemote(ctx, client, workspaceRef); remoteErr == nil {
		return nil
	} else if err == nil {
		return fmt.Errorf("workspace %q did not resolve as local path or git ref: %w", workspaceRef, remoteErr)
	}
	return fmt.Errorf("workspace %q: resolving local path: %w", workspaceRef, err)
}

func isWorkspaceNotFound(err error) bool {
	return errors.Is(err, os.ErrNotExist) || status.Code(err) == codes.NotFound
}

// loadWorkspaceFromRemote clones a git repo and detects/loads the workspace from it.
func (srv *Server) loadWorkspaceFromRemote(ctx context.Context, client *clientRuntime, remoteRef string) error {
	parsedRef, err := core.ParseWorkspaceRemoteRef(ctx, remoteRef)
	if err != nil {
		return fmt.Errorf("remote workspace %q: parsing git ref: %w", remoteRef, err)
	}

	tree, gitRef, err := core.CloneWorkspaceGitTree(ctx, client.dag, parsedRef)
	if err != nil {
		return fmt.Errorf("remote workspace %q: %w", remoteRef, err)
	}

	resolveLocalRef := func(ws *workspace.Workspace, relPath string) string {
		subPath := filepath.Join(ws.Root, relPath)
		return core.GitRefString(parsedRef.CloneRef, subPath, parsedRef.Version)
	}

	var statFS core.StatFS = &core.DirectoryStatFS{Dir: tree}
	readFile := func(ctx context.Context, path string) ([]byte, error) {
		return core.DirectoryReadFile(ctx, tree, path)
	}
	source := &core.WorkspaceSourceGitRef{Ref: gitRef.Result}
	sparse, err := core.LoadGitWorkspaceSparseTree(ctx, client.dag, gitRef, parsedRef.WorkspaceSubdir)
	switch {
	case err != nil:
		// Nothing needs it: the workspace reads from its full tree.
		slog.Warn("loading the workspace's sparse tree failed; using its full tree", "workspace", remoteRef, "error", err)
	case sparse != nil:
		source.Sparse = sparse
		fs := &core.GitSparseTreeFS{Sparse: sparse, Full: tree}
		statFS, readFile = fs, fs.ReadFile
	}

	return srv.detectAndLoadWorkspaceWithRootfs(ctx, client,
		statFS,
		readFile,
		parsedRef.WorkspaceSubdir,
		resolveLocalRef,
		func(ws *workspace.Workspace) string {
			return remoteWorkspaceAddress(parsedRef.CloneRef, ws.Cwd, parsedRef.Version)
		},
		false, // isLocal
		tree,  // pre-built rootfs for remote
		source,
		// The workspace tree is remote, but user-level config still comes from
		// the caller's host; the key is the declared remote itself.
		client.daggerSession.engineUtilClient.ReadCallerHostFile,
		workspace.NormalizeGitRemote(parsedRef.CloneRef),
	)
}

// detectAndLoadWorkspace is the unified core of workspace detection and module loading
// for local workspaces.
//
//nolint:unparam
func (srv *Server) detectAndLoadWorkspace(
	ctx context.Context,
	client *clientRuntime,
	statFS core.StatFS,
	readFile func(context.Context, string) ([]byte, error),
	cwd string,
	resolveLocalRef func(ws *workspace.Workspace, relPath string) string,
	workspaceAddress func(ws *workspace.Workspace) string,
	isLocal bool,
) error {
	// For local workspaces readFile already reads the caller's host, so it
	// doubles as the user-level config reader.
	return srv.detectAndLoadWorkspaceWithRootfs(ctx, client, statFS, readFile, cwd, resolveLocalRef, workspaceAddress, isLocal, dagql.ObjectResult[*core.Directory]{}, nil, readFile, "")
}

// pendingModule represents a module to be loaded from workspace discovery,
// compat parsing, or -m flags.
type legacyWorkspaceFieldPolicy uint8

const (
	legacyWorkspaceFieldPolicyDirect legacyWorkspaceFieldPolicy = iota
	legacyWorkspaceFieldPolicyRejectAsWorkspace
	legacyWorkspaceFieldPolicyStripCompatMain
)

type pendingModule struct {
	Kind moduleLoadKind

	// Source reference (local path or git URL).
	Ref string

	// Requested pin for git/module refs. Empty means resolve live.
	RefPin string

	// Name override (empty = derive from module).
	Name string

	// WorkspaceDir is the module's workspace-root-relative directory for
	// local sources ("" otherwise). Best-effort loads report it with a load
	// failure so generate can tell whether the run regenerated the module.
	WorkspaceDir string

	// If true, this module is the workspace main: its main-object
	// methods are proxied onto the Query root in addition to its namespaced
	// constructor.
	Main bool

	// If true, this module came from legacy workspace fields whose
	// +defaultPath inputs resolve through DefaultPathContextSourceRef.
	LegacyDefaultPath bool

	// If true, disable find-up when resolving the module source.
	// Used for explicitly-targeted refs whose path is already final.
	DisableFindUp bool

	// Workspace config defaults to apply to the module.
	ConfigDefaults     map[string]any
	DefaultsFromDotEnv bool
	ArgCustomizations  []*modules.ModuleConfigArgument

	// If set, load this module's implementation from Ref but resolve
	// +defaultPath inputs from this source ref instead.
	DefaultPathContextSourceRef string
	DefaultPathContextSourcePin string

	// InGitWorkspace marks a module declared by the config of the session's
	// Git workspace. Its source (WorkspaceDir, when set) and its legacy
	// +defaultPath context (DefaultPathContextWorkspaceDir, when set) load
	// through that workspace, from the tree it already checked out, rather
	// than from Ref and DefaultPathContextSourceRef: each Git ref is another
	// checkout of the same commit, and identifies the files it selects by
	// that commit, so every commit would rebuild every module.
	InGitWorkspace bool
	// DefaultPathContextWorkspaceDir is the workspace-root-relative
	// directory DefaultPathContextSourceRef names.
	DefaultPathContextWorkspaceDir string
	// How legacy workspace-only dagger.json fields should be handled before
	// generic module loading.
	legacyFieldPolicy legacyWorkspaceFieldPolicy

	// For legacy blueprints, the caller module's own .env should still behave
	// like the "inner" env file even though the code now loads from the
	// blueprint source tree.
	LegacyCallerModuleDir string
}

type moduleLoadRequest struct {
	mod pendingModule
}

type resolvedModuleLoad struct {
	primary     dagql.ObjectResult[*core.Module]
	primaryMain bool
	related     []resolvedServedModule
}

type resolvedServedModule struct {
	mod  dagql.ObjectResult[*core.Module]
	main bool
}

type moduleLoadKind string

const (
	moduleLoadKindAmbient moduleLoadKind = "ambient"
	moduleLoadKindExtra   moduleLoadKind = "extra"
)

// loadWorkspaceConfig parses the workspace config and returns the keys the file
// spells out alongside it. Merging an included config needs that presence information,
// and re-reading the file to compute it later would be a second host round trip.
func loadWorkspaceConfig(
	ctx context.Context,
	readFile func(context.Context, string) ([]byte, error),
	ws *workspace.Workspace,
) (*workspace.Config, map[string]bool, error) {
	if ws.ConfigFile == "" {
		return nil, nil, nil
	}
	configPath := filepath.Join(ws.Root, ws.ConfigFile)
	data, err := readFile(ctx, configPath)
	if err != nil {
		if isWorkspaceNotFound(err) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("reading workspace config %s: %w", configPath, err)
	}

	cfg, err := workspace.ParseConfigAt(ctx, data, filepath.Dir(ws.ConfigFile))
	if err != nil {
		return nil, nil, fmt.Errorf("parsing workspace config %s: %w", configPath, err)
	}
	if cfg.Modules == nil {
		cfg.Modules = map[string]workspace.ModuleEntry{}
	}
	explicitKeys, err := workspace.ExplicitConfigKeys(data)
	if err != nil {
		return nil, nil, fmt.Errorf("parsing workspace config %s: %w", configPath, err)
	}
	return cfg, explicitKeys, nil
}

func workspaceConfigPendingModules(
	ws *workspace.Workspace,
	cfg *workspace.Config,
	resolveLocalRef func(ws *workspace.Workspace, relPath string) string,
) []pendingModule {
	if cfg == nil || len(cfg.Modules) == 0 {
		return nil
	}
	configDir := filepath.Dir(ws.ConfigFile)

	names := make([]string, 0, len(cfg.Modules))
	for name := range cfg.Modules {
		names = append(names, name)
	}
	slices.Sort(names)

	pending := make([]pendingModule, 0, len(names))
	sdkProviders := make(map[string]bool, len(cfg.SDKs))
	for _, sdk := range cfg.SDKs {
		sdkProviders[sdk.Module] = true
	}
	for _, name := range names {
		entry := cfg.Modules[name]
		// A built-in SDK install entry (e.g. dang/go written by migration) has a
		// bare runtime name as its source, not a loadable module ref. It exists
		// only to back a top-level [sdks.<name>] entry; the runtime
		// itself resolves in-engine when a consuming module loads. Skip it here so
		// the loader doesn't try to resolve the bare name as a local path.
		if sdkProviders[name] && coresdk.IsBuiltinSDKName(entry.Source) {
			continue
		}
		mod := pendingModule{
			Kind:               moduleLoadKindAmbient,
			Ref:                entry.Source,
			Name:               name,
			Main:               entry.Main,
			LegacyDefaultPath:  entry.LegacyDefaultPath,
			DisableFindUp:      true,
			ConfigDefaults:     entry.Settings,
			DefaultsFromDotEnv: cfg.DefaultsFromDotEnv,
			legacyFieldPolicy:  legacyWorkspaceFieldPolicyRejectAsWorkspace,
		}

		if workspace.IsLocalRef(entry.Source, "") {
			resolved := workspace.ResolveModuleEntrySource(configDir, entry.Source)
			if filepath.IsAbs(resolved) {
				mod.Ref = resolved
			} else {
				mod.Ref = resolveLocalRef(ws, resolved)
				mod.WorkspaceDir = resolved
			}
		}
		if mod.LegacyDefaultPath {
			mod.DefaultPathContextSourceRef = defaultPathContextRefForWorkspace(ws, resolveLocalRef)
			if mod.DefaultPathContextSourceRef != "" {
				mod.DefaultPathContextWorkspaceDir = defaultPathContextDirForWorkspace(ws)
			}
		}

		pending = append(pending, mod)
	}

	return pending
}

func pendingLegacyModule(
	ws *workspace.Workspace,
	resolveLocalRef func(ws *workspace.Workspace, relPath string) string,
	name, source, pin string,
	main bool,
	configDefaults map[string]any,
	argCustomizations []*modules.ModuleConfigArgument,
) pendingModule {
	kind := core.FastModuleSourceKindCheck(source, pin)
	ref := source
	if kind == core.ModuleSourceKindLocal {
		ref = resolveLocalRef(ws, source)
	}

	mod := pendingModule{
		Kind:              moduleLoadKindAmbient,
		Ref:               ref,
		RefPin:            pin,
		Name:              name,
		Main:              main,
		LegacyDefaultPath: true,
		ConfigDefaults:    configDefaults,
		ArgCustomizations: argCustomizations,
		legacyFieldPolicy: legacyWorkspaceFieldPolicyRejectAsWorkspace,
	}
	mod.DefaultPathContextSourceRef = defaultPathContextRefForWorkspace(ws, resolveLocalRef)
	if kind == core.ModuleSourceKindLocal {
		mod.RefPin = ""
		if !filepath.IsAbs(source) {
			mod.WorkspaceDir = filepath.Clean(source)
		}
	}
	return mod
}

func defaultPathContextRefForWorkspace(
	ws *workspace.Workspace,
	resolveLocalRef func(ws *workspace.Workspace, relPath string) string,
) string {
	if ws == nil || resolveLocalRef == nil {
		return ""
	}
	return resolveLocalRef(ws, defaultPathContextDirForWorkspace(ws))
}

// defaultPathContextDirForWorkspace is the workspace-root-relative directory
// legacy +defaultPath inputs resolve from.
func defaultPathContextDirForWorkspace(ws *workspace.Workspace) string {
	if ws.ConfigFile == "" {
		return "."
	}
	return filepath.Dir(filepath.Dir(ws.ConfigFile))
}

func legacyCallerModuleDir(isLocal bool, moduleDir string) string {
	if !isLocal || moduleDir == "" {
		return ""
	}
	return moduleDir
}

// detectAndLoadWorkspaceWithRootfs is the unified core of workspace discovery
// and module gathering.
//
// The workspace model is deliberately layered and this flow should stay
// readable in that order:
//  1. Detect the workspace root.
//  2. Detect native workspace config within that root.
//  3. Detect local lockfile binding within that root.
//  4. Normalize native config or compat dagger.json at this chokepoint.
//  5. Gather modules from the normalized config.
//  6. Load modules later through ensureModulesLoaded.
//
// Compat belongs here: once legacy dagger.json is projected into pending modules
// and effective config, most downstream code should not branch on compat.
//
// It works for both local and remote workspaces, parameterized by the filesystem
// abstraction (statFS/readFile) and reference resolution (resolveLocalRef).
// For remote workspaces, prebuiltRootfs provides the already-cloned git tree.
//
//nolint:gocyclo
func (srv *Server) detectAndLoadWorkspaceWithRootfs(
	ctx context.Context,
	client *clientRuntime,
	statFS core.StatFS,
	readFile func(context.Context, string) ([]byte, error),
	cwd string,
	resolveLocalRef func(ws *workspace.Workspace, relPath string) string,
	workspaceAddress func(ws *workspace.Workspace) string,
	isLocal bool,
	prebuiltRootfs dagql.ObjectResult[*core.Directory],
	prebuiltSource core.WorkspaceSource,
	// hostReadFile reads files from the caller's host regardless of where the
	// workspace tree lives; it serves the user-level config file.
	hostReadFile func(context.Context, string) ([]byte, error),
	// remoteKey is the pre-computed user-config key for remote workspaces.
	// Empty for local workspaces, whose key derives from the git origin.
	remoteKey string,
) error {
	clientMD := client.clientMetadata
	workspaceEnv, hasWorkspaceEnv := workspaceEnvFromClientMetadata(clientMD)

	// --- Detect workspace (pure — no dagger.json knowledge) ---
	pathExists := func(ctx context.Context, path string) (string, bool, error) {
		return core.StatFSExists(ctx, statFS, path)
	}
	var ws *workspace.Workspace
	var err error
	if isLocal {
		ws, err = workspace.Detect(ctx, pathExists, cwd)
	} else {
		ws, err = workspace.DetectInRoot(ctx, pathExists, cwd, ".")
	}
	if err != nil {
		return err
	}

	var wsConfig *workspace.Config
	var wsConfigKeys map[string]bool
	if ws != nil && ws.ConfigFile != "" {
		wsConfig, wsConfigKeys, err = loadWorkspaceConfig(ctx, readFile, ws)
		if err != nil {
			return err
		}
	}

	// --- Compat mode: build the ambient compat workspace from legacy dagger.json ---
	// Once a workspace config is selected, it owns ambient workspace module
	// loading. Legacy dagger.json compatibility remains only when no workspace
	// config is selected.
	var compatWorkspace *workspace.CompatWorkspace
	moduleDir, hasModuleConfig, _ := core.Host{}.FindUp(ctx, statFS, cwd, workspace.LegacyModuleConfigFileName)
	if hasModuleConfig && wsConfig != nil {
		wsDir := filepath.Clean(ws.Root)
		rel, err := filepath.Rel(wsDir, filepath.Clean(moduleDir))
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			moduleDir = ""
			hasModuleConfig = false
		}
	}
	legacyCallerDir := legacyCallerModuleDir(isLocal, moduleDir)
	if wsConfig == nil && hasModuleConfig {
		cfgPath := filepath.Join(moduleDir, workspace.LegacyModuleConfigFileName)
		if data, readErr := readFile(ctx, cfgPath); readErr == nil {
			compatWorkspace, _ = workspace.ParseRuntimeCompatWorkspaceAt(data, cfgPath)
		}
		if compatWorkspace != nil {
			// Only module-consuming clients get the user-facing migration
			// warning: those loading workspace modules, and those loading an
			// explicit module (`dagger call` resolves the cwd module as an
			// extra module). Clients that opted out of module loading (SDK
			// codegen, client generators, internal tooling) would leak it
			// into the calling session's output.
			warnCompat := client.autoLoadWorkspaceModules() || (clientMD != nil && len(clientMD.ExtraModules) > 0)
			if warnCompat && (clientMD == nil || !clientMD.SuppressCompatWorkspaceWarning) {
				msg := legacyWorkspaceCompatMessage(cwd, cfgPath)
				console(ctx, msg)
				slog.Warn(msg,
					"config", cfgPath)
			}
			// Workspace detection found no native root (e.g. a legacy module
			// outside any git repo). Root the ambient compat workspace at the
			// legacy module directory so the module is still served, matching
			// the documented "fall back to the nearest dagger.json" behavior.
			if ws == nil {
				ws, err = workspace.DetectInRoot(ctx, pathExists, cwd, moduleDir)
				if err != nil {
					return err
				}
			}
		}
	}

	// No native workspace and no eligible legacy module: keep a rootless local
	// workspace for context-only APIs, but do not load modules.
	if ws == nil {
		clientMetadata, err := engine.ClientMetadataFromContext(ctx)
		if err != nil {
			return fmt.Errorf("building rootless workspace: client metadata: %w", err)
		}
		coreWS := &core.Workspace{
			Address:  localWorkspaceAddress(cwd, "."),
			Cwd:      ".",
			ClientID: clientMetadata.ClientID,
		}
		coreWS.SetHostPath(cwd)
		coreWS.SetSource(core.NewWorkspaceSourceRootlessLocal(cwd))
		client.workspace = coreWS
		client.pendingModules = nil
		return nil
	}
	if wsConfig == nil && compatWorkspace == nil {
		slog.Info("No workspace modules detected.", "path", ws.Root)
	}

	// Build + cache core.Workspace.
	address := ""
	if workspaceAddress != nil {
		address = workspaceAddress(ws)
	}
	coreWS, err := srv.buildCoreWorkspace(ctx, ws, isLocal, prebuiltRootfs, prebuiltSource, address)
	if err != nil {
		return fmt.Errorf("building workspace: %w", err)
	}
	coreWS.SetCompatWorkspace(compatWorkspace)
	if sess := client.daggerSession; sess != nil && isLocal && ws.HasGitRoot {
		// Remember the checkout's origin as the session first sees it, before
		// any module or agent of this session can have written its .git
		// (see Server.gitPushToOwnerOrigin).
		sess.checkoutOrigins.record(gitPushPolicyKey{owner: coreWS.ClientID, remote: ws.Root}, func() string {
			origin, _ := localWorkspaceGitOrigin(ctx, readFile, ws.Root)
			return origin
		})
	}
	coreWS.SetModuleClients(workspace.ModuleScopeLocalClients(wsConfig, filepath.Dir(ws.ConfigFile)))
	if hasWorkspaceEnv {
		coreWS.SetSelectedEnv(workspaceEnv)
	}
	if err := attachUserWorkspaceOverlay(ctx, clientMD, readFile, hostReadFile, ws, coreWS, remoteKey, isLocal); err != nil {
		return err
	}
	client.workspace = coreWS

	// An included config is the bottom layer: it applies before the user-level
	// overlay and the env overlay, so the current workspace always wins.
	//
	// Resolving here, after client.workspace is set, is what makes a git
	// include's pin land in this workspace's dagger.lock: the lock binding
	// reads the client's workspace.
	includeSource := core.IncludeSource{
		Dag:       client.dag,
		ConfigDir: filepath.Dir(ws.ConfigFile),
		ReadWorkspaceFile: func(ctx context.Context, wsPath string) ([]byte, error) {
			return readFile(ctx, filepath.Join(ws.Root, wsPath))
		},
	}
	effective, configErr := core.ApplyIncludes(ctx, includeSource, wsConfig, wsConfigKeys, coreWS.UserConfigOverlay())
	if configErr == nil {
		wsConfig = effective
	}

	// User-level overrides merge over the repository config before any env
	// overlay so that user-defined environments are selectable. Neither applies
	// over a failed include: they may name modules only it provides, and the
	// include failure is the error to report.
	if overlay := coreWS.UserConfigOverlay(); overlay != nil && configErr == nil {
		wsConfig, err = workspace.ApplyUserOverlay(wsConfig, overlay)
		if err != nil {
			return err
		}
	}

	// Applying the env overlay needs the env to already exist. Config-editing
	// commands (`dagger workspace config --env=X k v`, `dagger module install
	// --env=X ./dep`) name an env they are about to create, and they do not
	// auto-load workspace modules, so for them a missing dagger.toml or an
	// undefined env is normal: skip the overlay rather than fail, and do not
	// open an "applying env" span that would only be marked failed. Clients
	// that auto-load modules still need the env to resolve, and every other
	// overlay error (e.g. an unknown module alias) still fails for both.
	if configErr == nil && hasWorkspaceEnv && (workspace.HasEnv(wsConfig, workspaceEnv) || client.autoLoadWorkspaceModules()) {
		if wsConfig == nil {
			return fmt.Errorf("workspace env %q requires dagger.toml", workspaceEnv)
		}
		if err := func() (rerr error) {
			_, span := core.Tracer(ctx).Start(ctx, fmt.Sprintf("applying env: %s", workspaceEnv))
			defer telemetry.EndWithCause(span, &rerr)
			wsConfig, rerr = workspace.ApplyEnvOverlay(wsConfig, workspaceEnv)
			return rerr
		}(); err != nil {
			return err
		}
	}

	// Completeness is checked on the config the modules load from: an env
	// overlay can still supply a source the base entry leaves out.
	if configErr == nil {
		configErr = workspace.ValidateEffectiveConfig(wsConfig)
	}
	if configErr != nil && client.autoLoadWorkspaceModules() {
		return configErr
	}

	// Keep module definitions available for explicit Workspace API calls,
	// including when automatic loading is disabled by -m core.
	var pending []pendingModule

	pending = workspaceConfigPendingModules(ws, wsConfig, resolveLocalRef)
	if _, ok := prebuiltSource.(*core.WorkspaceSourceGitRef); ok {
		for i := range pending {
			pending[i].InGitWorkspace = true
		}
	}
	resolveCompatRef := resolveLocalRef
	if compatWorkspace != nil {
		configWS := *ws
		configWS.Root = moduleDir
		configWS.Cwd = "."
		resolveCompatRef = func(_ *workspace.Workspace, relPath string) string {
			return resolveLocalRef(&configWS, relPath)
		}
	}

	// (1) Ambient compat-workspace modules projected from legacy dagger.json.
	if compatWorkspace != nil {
		for _, legacyMod := range compatWorkspace.Modules {
			mod := pendingLegacyModule(
				ws,
				resolveCompatRef,
				legacyMod.Name,
				legacyMod.Source,
				legacyMod.Pin,
				legacyMod.Entry.Main,
				legacyMod.Entry.Settings,
				legacyMod.ArgCustomizations,
			)
			if legacyMod.Entry.Main {
				mod.LegacyCallerModuleDir = legacyCallerDir
			}
			pending = append(pending, mod)
		}
		if compatWorkspace.MainModule != nil {
			rel, _ := filepath.Rel(ws.Root, moduleDir)
			mod := pendingModule{
				Kind:              moduleLoadKindAmbient,
				Ref:               resolveLocalRef(ws, rel),
				WorkspaceDir:      rel,
				Name:              compatWorkspace.MainModule.Name,
				Main:              compatWorkspace.MainModule.Entry.Main,
				legacyFieldPolicy: legacyWorkspaceFieldPolicyStripCompatMain,
			}
			pending = append(pending, mod)
		}
	}

	// (2) Extra modules from -m flag are stored separately in
	//     client.pendingExtraModules (already populated from clientMD).
	//     They go through the same loadModule chokepoint in ensureModulesLoaded.

	client.pendingModules = pending
	client.configErr = configErr

	return nil
}

func console(ctx context.Context, msg string, args ...any) {
	if !strings.HasSuffix(msg, "\n") {
		msg += "\n"
	}
	fmt.Fprintf(telemetry.GlobalWriter(ctx, ""), msg, args...)
}

func legacyWorkspaceCompatMessage(cwd, cfgPath string) string {
	relPath := cfgPath
	if rel, err := filepath.Rel(cwd, cfgPath); err == nil {
		relPath = rel
	}
	return fmt.Sprintf("No workspace config found, inferring from %s.\nRun 'dagger workspace migrate' when ready. More info: https://docs.dagger.io/reference/upgrade-to-workspaces", relPath)
}

// buildCoreWorkspace converts the internal workspace detection result into
// the public core.Workspace. For local workspaces, it stores the host path
// (directories are resolved lazily). For remote, it stores the prebuiltRootfs.
func (srv *Server) buildCoreWorkspace(
	ctx context.Context,
	detected *workspace.Workspace,
	isLocal bool,
	prebuiltRootfs dagql.ObjectResult[*core.Directory],
	prebuiltSource core.WorkspaceSource,
	address string,
) (*core.Workspace, error) {
	// Capture the current client ID for routing host filesystem operations.
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("client metadata: %w", err)
	}

	coreWS := &core.Workspace{
		Address:    address,
		Cwd:        detected.Cwd,
		ConfigFile: detected.ConfigFile,
		LockFile:   detected.LockFile,
		ClientID:   clientMetadata.ClientID,
	}
	if coreWS.Address == "" {
		coreWS.Address = localWorkspaceAddress(detected.Root, detected.Cwd)
	}
	if isLocal {
		// Local: store host path only. Directories are resolved lazily
		// via per-call host.directory() in resolveRootfs.
		coreWS.SetHostPath(detected.Root)
		if detected.HasGitRoot {
			coreWS.SetSource(core.NewWorkspaceSourceClientLocal(detected.Root))
		} else {
			coreWS.SetSource(core.NewWorkspaceSourceRootlessLocal(detected.Root))
		}
	} else {
		// Remote: store the cloned git tree.
		coreWS.SetRootfs(prebuiltRootfs)
		if prebuiltSource != nil {
			coreWS.SetSource(prebuiltSource)
		} else {
			coreWS.SetSource(core.NewWorkspaceSourceDirectory(prebuiltRootfs))
		}
	}

	return coreWS, nil
}

// attachUserWorkspaceOverlay resolves the workspace's user-config key (its
// normalized Git remote) and, when the caller's user-level config file has a
// matching [workspaces.*] entry, attaches that overlay to coreWS. The overlay
// is applied to the effective workspace config by module loading and by the
// schema-level config read paths.
func attachUserWorkspaceOverlay(
	ctx context.Context,
	clientMD *engine.ClientMetadata,
	readFile func(context.Context, string) ([]byte, error),
	hostReadFile func(context.Context, string) ([]byte, error),
	ws *workspace.Workspace,
	coreWS *core.Workspace,
	remoteKey string,
	isLocal bool,
) error {
	if clientMD == nil || clientMD.UserConfigPath == "" || hostReadFile == nil {
		return nil
	}
	key := remoteKey
	if key == "" && isLocal && ws.HasGitRoot {
		key = localWorkspaceUserConfigKey(ctx, readFile, ws.Root)
	}
	if key == "" {
		return nil
	}
	coreWS.SetUserConfigKey(key)

	data, err := hostReadFile(ctx, clientMD.UserConfigPath)
	if err != nil {
		if isWorkspaceNotFound(err) {
			return nil
		}
		return fmt.Errorf("reading user config %s: %w", clientMD.UserConfigPath, err)
	}
	userCfg, err := workspace.ParseUserConfig(data)
	if err != nil {
		return fmt.Errorf("parsing user config %s: %w", clientMD.UserConfigPath, err)
	}
	coreWS.SetUserConfigOverlay(userCfg.MatchWorkspaceOverlay(key))
	return nil
}

// localWorkspaceUserConfigKey derives the user-config key for a local
// workspace from its git origin remote, resolved the way `git config --get`
// would see it (include/includeIf directives followed). Best-effort: a
// workspace without a usable origin has no key and matches no user-level
// overrides.
func localWorkspaceUserConfigKey(
	ctx context.Context,
	readFile func(context.Context, string) ([]byte, error),
	root string,
) string {
	origin, ok := localWorkspaceGitOrigin(ctx, readFile, root)
	if !ok {
		return ""
	}
	return workspace.NormalizeGitRemote(origin)
}

// localWorkspaceGitOrigin reads the URL of the origin remote of the local Git
// checkout at root, resolved the way `git config --get` would see it.
func localWorkspaceGitOrigin(
	ctx context.Context,
	readFile func(context.Context, string) ([]byte, error),
	root string,
) (string, bool) {
	data, configPath, gitDir, err := readLocalGitConfig(ctx, readFile, root)
	if err != nil {
		return "", false
	}
	branch := ""
	if headData, herr := readFile(ctx, filepath.Join(gitDir, "HEAD")); herr == nil {
		branch = workspace.GitBranchFromHEAD(headData)
	}
	data = workspace.ResolveGitConfigIncludes(ctx, readFile, workspace.GitConfigState{
		ConfigPath: configPath,
		GitDir:     gitDir,
		Branch:     branch,
	}, data)
	return workspace.GitRemoteURL(data, "origin")
}

// readLocalGitConfig reads <root>/.git/config, following a .git worktree or
// submodule file to its gitdir (and the gitdir's commondir) when .git is not a
// directory. It returns the config contents together with the config file's
// path and the repository's per-worktree gitdir, which include resolution and
// includeIf conditions need.
func readLocalGitConfig(
	ctx context.Context,
	readFile func(context.Context, string) ([]byte, error),
	root string,
) (data []byte, configPath, gitDir string, rerr error) {
	gitDir = filepath.Join(root, ".git")
	configPath = filepath.Join(gitDir, "config")
	data, err := readFile(ctx, configPath)
	if err == nil {
		return data, configPath, gitDir, nil
	}

	gitFileData, ferr := readFile(ctx, filepath.Join(root, ".git"))
	if ferr != nil {
		return nil, "", "", err
	}
	gitDir, ok := workspace.ParseGitDirFile(gitFileData)
	if !ok {
		return nil, "", "", fmt.Errorf("invalid .git file in %s", root)
	}
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(root, gitDir)
	}
	gitDir = filepath.Clean(gitDir)

	configPath = filepath.Join(gitDir, "config")
	if data, cerr := readFile(ctx, configPath); cerr == nil {
		return data, configPath, gitDir, nil
	}
	// Linked worktrees keep the shared config in the common git dir.
	if commonData, cerr := readFile(ctx, filepath.Join(gitDir, "commondir")); cerr == nil {
		commonDir := strings.TrimSpace(string(commonData))
		if commonDir != "" {
			if !filepath.IsAbs(commonDir) {
				commonDir = filepath.Join(gitDir, commonDir)
			}
			configPath = filepath.Join(filepath.Clean(commonDir), "config")
			if data, cerr := readFile(ctx, configPath); cerr == nil {
				return data, configPath, gitDir, nil
			}
		}
	}
	return nil, "", "", err
}

func localWorkspaceAddress(root, workspaceCwd string) string {
	workspaceDir := filepath.Join(root, workspaceCwd)
	return (&url.URL{
		Scheme: "file",
		Path:   filepath.ToSlash(workspaceDir),
	}).String()
}

func remoteWorkspaceAddress(cloneRef, workspaceCwd, version string) string {
	return core.GitRefString(cloneRef, workspaceCwd, version)
}

// ensureModulesLoaded loads pending modules (workspace, compat, and -m) on
// demand. filter picks which pending workspace modules this request needs (nil
// = all); the rest stay pending for a later request or resolver. Loading is
// additive, so narrowing is deferral, not exclusion. Mutex+flags (not
// sync.Once) keep transient failures retriable.
//
// In a best-effort mode, a module that fails to load is skipped with a warning
// instead of failing the whole batch: the demanding operation may be exactly
// what repairs it (dagger generate — e.g. a dagger-module.toml module whose
// committed generated files don't exist yet, which loads only after its SDK
// generator runs), or may have work to do for the modules that did load
// (dagger check). The skipped modules' failure messages are returned so the
// caller can surface them as failed check artifacts. Genuine engine errors (batch
// resolution, arbitration, serving) stay fatal regardless.
func (srv *Server) ensureModulesLoadedMode(ctx context.Context, client *clientRuntime, filter func([]pendingModule) []pendingModule, mode core.ModuleLoadMode) (loadFailures []core.ModuleLoadFailure, _ error) {
	return srv.ensureModulesLoadedModeWithSuccess(ctx, client, filter, mode, nil)
}

// ensureModulesLoadedModeWithSuccess runs onSuccessLocked after a successful
// load while modulesMu is still held. Callers use it for state transitions
// that must be atomic with the load becoming visible to another request.
func (srv *Server) ensureModulesLoadedModeWithSuccess(ctx context.Context, client *clientRuntime, filter func([]pendingModule) []pendingModule, mode core.ModuleLoadMode, onSuccessLocked func()) (loadFailures []core.ModuleLoadFailure, rerr error) {
	// The client keeps what is loaded, so the load is no read of the function
	// that needs the modules first (see EnsureWorkspaceModules).
	ctx = dagql.WithoutReadState(ctx)
	client.modulesMu.Lock()
	defer client.modulesMu.Unlock()
	defer func() {
		if rerr == nil && onSuccessLocked != nil {
			onSuccessLocked()
		}
	}()

	if err := srv.ensureExtraModulesLoadedLocked(ctx, client); err != nil {
		return nil, err
	}

	if len(client.pendingModules) == 0 {
		return nil, nil
	}

	demand := client.pendingModules
	if filter != nil {
		demand = filter(client.pendingModules)
	}
	// Multiple ambient main declarations may dedupe to one module; load
	// everything so the existing conflict detection still runs.
	if len(demand) > 0 && len(pendingWorkspaceMainIndexes(client.pendingModules)) > 1 {
		demand = client.pendingModules
	}

	// A failed module stays pending; surface its recorded error rather than
	// reloading it. Best-effort loads skip it instead, collecting its message.
	if mode.BestEffort() {
		kept := make([]pendingModule, 0, len(demand))
		for _, mod := range demand {
			if err, ok := client.failedModules[moduleProgressName(mod)]; ok {
				client.reportFailedModuleLocked(ctx, mod, err, mode)
				loadFailures = append(loadFailures, moduleLoadFailure(mod, err))
				continue
			}
			kept = append(kept, mod)
		}
		demand = kept
	} else {
		for _, mod := range demand {
			if err, ok := client.failedModules[moduleProgressName(mod)]; ok {
				return nil, err
			}
		}
	}
	if len(demand) == 0 {
		return loadFailures, nil
	}

	// Wait for the client's session attachables to be available.
	// Transient failure — allow retry on next request.
	if _, err := client.daggerSession.getClientCaller(ctx, client.clientID); err != nil {
		return nil, fmt.Errorf("waiting for client session attachables: %w", err)
	}

	loads := gatherModuleLoadRequests(demand, nil)
	resolvedLoads, resolveErrs, err := srv.resolveModuleLoadBatch(ctx, client, loads)
	if err != nil {
		return nil, err
	}
	var firstErr error
	okLoads := make([]moduleLoadRequest, 0, len(loads))
	okResolved := make([]resolvedModuleLoad, 0, len(loads))
	served := make([]pendingModule, 0, len(loads))
	for i, load := range loads {
		if resolveErrs[i] != nil {
			loadErr := moduleLoadErr(load, resolveErrs[i])
			client.recordFailedModule(load.mod, loadErr)
			if mode.BestEffort() {
				client.reportFailedModuleLocked(ctx, load.mod, loadErr, mode)
				loadFailures = append(loadFailures, moduleLoadFailure(load.mod, loadErr))
				continue
			}
			if firstErr == nil {
				firstErr = loadErr
			}
			continue
		}
		okLoads = append(okLoads, load)
		okResolved = append(okResolved, resolvedLoads[i])
		served = append(served, load.mod)
	}
	if firstErr != nil {
		return nil, firstErr
	}

	loads, resolvedLoads = dedupeResolvedModuleLoads(okLoads, okResolved)
	if err := client.arbitrateAmbientMains(loads, resolvedLoads); err != nil {
		return nil, err
	}

	client.stateMu.Lock()
	defer client.stateMu.Unlock()
	if err := srv.serveResolvedModuleLoadsLocked(client, loads, resolvedLoads); err != nil {
		return nil, err
	}
	client.markMainServed(resolvedLoads)
	client.removePendingModules(served)
	return loadFailures, nil
}

// ensureExtraModulesLoadedLocked loads -m modules. They are explicitly
// requested, so they load eagerly with sticky failures (unlike on-demand
// workspace modules). client.modulesMu must be held.
func (srv *Server) ensureExtraModulesLoadedLocked(ctx context.Context, client *clientRuntime) error {
	if client.extraModulesLoaded {
		return client.extraModulesErr
	}
	if len(client.pendingExtraModules) == 0 {
		return nil
	}

	// Wait for the client's session attachables to be available.
	// Transient failure — allow retry on next request.
	if _, err := client.daggerSession.getClientCaller(ctx, client.clientID); err != nil {
		return fmt.Errorf("waiting for client session attachables: %w", err)
	}

	stick := func(err error) error {
		client.extraModulesErr = err
		client.extraModulesLoaded = true
		return err
	}

	loads := gatherModuleLoadRequests(nil, client.pendingExtraModules)
	resolvedLoads, resolveErrs, err := srv.resolveModuleLoadBatch(ctx, client, loads)
	if err != nil {
		return stick(err)
	}
	for i, load := range loads {
		if resolveErrs[i] != nil {
			return stick(moduleLoadErr(load, resolveErrs[i]))
		}
	}

	loads, resolvedLoads = dedupeResolvedModuleLoads(loads, resolvedLoads)
	if err := arbitrateResolvedModuleLoads(loads, resolvedLoads); err != nil {
		return stick(err)
	}

	client.stateMu.Lock()
	defer client.stateMu.Unlock()
	defer client.noteClientModulesLocked(client.servedMods)
	if err := srv.serveResolvedModuleLoadsLocked(client, loads, resolvedLoads); err != nil {
		return stick(err)
	}
	client.markMainServed(resolvedLoads)

	client.extraModulesLoaded = true
	return nil
}

// resolveModuleLoadBatch resolves a batch of module loads in parallel,
// collecting per-load errors in deterministic order.
func (srv *Server) resolveModuleLoadBatch(
	ctx context.Context,
	client *clientRuntime,
	loads []moduleLoadRequest,
) ([]resolvedModuleLoad, []error, error) {
	resolvedLoads := make([]resolvedModuleLoad, len(loads))
	resolveErrs := make([]error, len(loads))

	// Every load in the batch reads the session's Git workspace through one
	// result of it. A module source is then one call however many loads reach
	// it, a dependency they share most of all, so concurrent loads join it
	// rather than each loading it again.
	var gitWS dagql.ObjectResult[*core.Workspace]
	var gitWSErr error
	if slices.ContainsFunc(loads, func(load moduleLoadRequest) bool { return load.mod.InGitWorkspace }) {
		gitWS, gitWSErr = sessionGitWorkspace(ctx, client.dag)
	}

	// Each load starts its own span rather than the job's: the span fails
	// with the load, while the job succeeds, so that every load runs and its
	// error is collected. The span encapsulates the load: its steps show
	// only when the load fails.
	jobs := parallel.New().
		WithTracing(false)
	for i, load := range loads {
		i := i
		load := load
		if load.mod.InGitWorkspace && gitWSErr != nil {
			resolveErrs[i] = fmt.Errorf("resolving module source %q: %w", load.mod.Ref, gitWSErr)
			continue
		}
		jobs = jobs.WithJob(moduleLoadJobName(load), func(ctx context.Context) error {
			ctx, span := core.Tracer(ctx).Start(ctx, moduleLoadJobName(load), telemetry.Encapsulate())
			resolved, err := srv.resolveModuleLoad(ctx, client.dag, gitWS, load)
			telemetry.EndWithCause(span, &err)
			if err != nil {
				resolveErrs[i] = err
				return nil //nolint:nilerr // errors collected for deterministic ordering
			}
			resolvedLoads[i] = resolved
			return nil
		})
	}
	if err := jobs.Run(ctx); err != nil {
		return nil, nil, fmt.Errorf("resolving modules: %w", err)
	}
	return resolvedLoads, resolveErrs, nil
}

// arbitrateAmbientMains picks whether this ambient batch's main
// candidate wins: only when none is served yet (extras outrank ambient).
// Multiple candidates in one batch are a workspace configuration error.
func (client *clientRuntime) arbitrateAmbientMains(loads []moduleLoadRequest, resolved []resolvedModuleLoad) error {
	collapseSameSourceMainNominations(loads, resolved)

	var candidates []int
	for i := range resolved {
		if resolved[i].primaryMain {
			candidates = append(candidates, i)
		}
	}
	if len(candidates) > 1 {
		return mainConflictError(moduleLoadKindAmbient, candidates, loads)
	}
	if client.mainServed {
		for _, i := range candidates {
			resolved[i].primaryMain = false
		}
	}
	return nil
}

// markMainServed flags that a workspace main (primary or blueprint) was
// served, so later ambient candidates are demoted. client.modulesMu must be held.
func (client *clientRuntime) markMainServed(resolved []resolvedModuleLoad) {
	for i := range resolved {
		if resolved[i].primaryMain {
			client.mainServed = true
			return
		}
		for _, related := range resolved[i].related {
			if related.main {
				client.mainServed = true
				return
			}
		}
	}
}

func (client *clientRuntime) recordFailedModule(mod pendingModule, err error) {
	// Cancellation/deadline is the request's fault, not the module's; keep it
	// retriable.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	if client.failedModules == nil {
		client.failedModules = make(map[string]error)
	}
	client.failedModules[moduleProgressName(mod)] = err
}

func (client *clientRuntime) reportFailedModuleLocked(ctx context.Context, mod pendingModule, err error, mode core.ModuleLoadMode) {
	if mode == core.ModuleLoadMetadata || !mode.BestEffort() {
		return
	}
	name := moduleProgressName(mod)
	if client.reportedFailedModules[name] {
		return
	}
	reportSkippedModule(ctx, name, core.LoadFailureCause("", err, mode))

	if _, cached := client.failedModules[name]; cached {
		if client.reportedFailedModules == nil {
			client.reportedFailedModules = make(map[string]bool)
		}
		client.reportedFailedModules[name] = true
	}
}

// removePendingModules drops served modules from the pending set and records
// their names so demand filters still recognize them. Failed modules stay
// pending to keep reporting their error. client.modulesMu must be held.
func (client *clientRuntime) removePendingModules(served []pendingModule) {
	names := make(map[string]struct{}, len(served))
	for _, mod := range served {
		names[moduleProgressName(mod)] = struct{}{}
	}
	remaining := client.pendingModules[:0]
	for _, mod := range client.pendingModules {
		if _, ok := names[moduleProgressName(mod)]; ok {
			if client.servedWorkspaceModuleNames == nil {
				client.servedWorkspaceModuleNames = make(map[string]struct{})
			}
			client.servedWorkspaceModuleNames[moduleProgressName(mod)] = struct{}{}
			continue
		}
		remaining = append(remaining, mod)
	}
	client.pendingModules = remaining
}

// EnsureWorkspaceModules loads the pending workspace modules a selector
// resolver (checks/generators/services) demands. Those fields validate against
// the core schema, so loading waits until resolution where include is native.
// In a best-effort mode, modules that fail to load are skipped with a warning
// instead of failing the operation, and their failure messages are returned
// for the caller to surface (see ensureModulesLoadedMode).
func (srv *Server) EnsureWorkspaceModules(ctx context.Context, include []string, mode core.ModuleLoadMode) ([]core.ModuleLoadFailure, error) {
	client, err := srv.workspaceRuntimeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if client.workspace != nil && !client.workspace.HasContentIdentity() {
		// The modules are of the files on the client's host, for every call that
		// needs them, loaded already or not.
		dagql.MarkExternalRead(ctx)
	}
	client.modulesMu.Lock()
	configErr := client.configErr
	client.modulesMu.Unlock()
	if configErr != nil {
		return nil, configErr
	}
	return srv.ensureModulesLoadedMode(ctx, client, func(mods []pendingModule) []pendingModule {
		// runs under client.modulesMu, which also guards servedWorkspaceModuleNames
		return filterPendingWorkspaceModulesBySelectorInclude(mods, client.servedWorkspaceModuleNames, include)
	}, mode)
}

// canonicalWorkspaceModuleName kebab-normalizes a name or pattern segment for
// comparison, matching the include matchers (ModTreePath.Glob/CliCase) and CLI
// command names: "myMod", "my-mod", "MyMod" are the same module. Glob
// metacharacters survive, so a glob never equals a module name.
func canonicalWorkspaceModuleName(name string) string {
	return core.LatestNamer.CLIName(name)
}

// pendingModuleCliName is the canonical name an include pattern matches against.
func pendingModuleCliName(mod pendingModule) string {
	if mod.Name != "" {
		return canonicalWorkspaceModuleName(mod.Name)
	}
	return canonicalWorkspaceModuleName(moduleProgressName(mod))
}

// knownWorkspaceModuleNames is the canonical-name set of all pending and
// already-served workspace modules.
func knownWorkspaceModuleNames(mods []pendingModule, served map[string]struct{}) map[string]struct{} {
	known := make(map[string]struct{}, len(mods)+len(served))
	for _, mod := range mods {
		known[pendingModuleCliName(mod)] = struct{}{}
	}
	for name := range served {
		known[canonicalWorkspaceModuleName(name)] = struct{}{}
	}
	return known
}

// resolveIncludePatternModules maps each pattern's leading segment (before ':')
// to a known module name. It returns the demanded names and whether any pattern
// matched nothing known; the caller decides the fallback.
func resolveIncludePatternModules(mods []pendingModule, served map[string]struct{}, include []string) (wanted map[string]struct{}, unknown bool) {
	known := knownWorkspaceModuleNames(mods, served)
	wanted = make(map[string]struct{}, len(include))
	for _, pattern := range include {
		modName, _, _ := strings.Cut(pattern, ":")
		modName = canonicalWorkspaceModuleName(modName)
		if _, ok := known[modName]; !ok {
			unknown = true
			continue
		}
		wanted[modName] = struct{}{}
	}
	return wanted, unknown
}

// filterPendingWorkspaceModulesBySelectorInclude selects the modules named by
// `dagger generate`/`check`/`start` patterns ("module" or "module:item"). A
// pattern naming no known module (a workspace-main-proxied item, or a typo)
// selects all, so the usual error surfaces. served modules are recognized but
// contribute nothing to load.
func filterPendingWorkspaceModulesBySelectorInclude(mods []pendingModule, served map[string]struct{}, include []string) []pendingModule {
	if len(mods) == 0 || len(include) == 0 {
		return mods
	}

	wanted, unknown := resolveIncludePatternModules(mods, served, include)
	if unknown {
		return mods
	}

	// Already-served wanted modules contribute nothing; result may be empty.
	filtered := make([]pendingModule, 0, len(mods))
	for _, mod := range mods {
		if _, ok := wanted[pendingModuleCliName(mod)]; ok {
			filtered = append(filtered, mod)
		}
	}
	return filtered
}

// filterPendingWorkspaceModulesForRootFields selects the pending modules a
// request's root fields reference. served modules are recognized without
// loading. failed names modules already recorded as unloadable (see
// clientRuntime.failedModules); the unknown-field fallback skips them.
func filterPendingWorkspaceModulesForRootFields(mods []pendingModule, served map[string]struct{}, failed map[string]error, rootFields []string) []pendingModule {
	if len(mods) == 0 || rootFieldsRequireFullWorkspaceSchema(rootFields) {
		return mods
	}

	servedFields := make(map[string]struct{}, len(served))
	for name := range served {
		for _, field := range core.FieldNameCandidates(name) {
			servedFields[field] = struct{}{}
		}
	}

	selected := make([]bool, len(mods))
	unknownRootField := false
	for _, field := range rootFields {
		if isCoreRootField(field) {
			continue
		}
		if _, ok := servedFields[field]; ok {
			continue
		}
		matched := false
		for i, mod := range mods {
			if slices.Contains(pendingModuleRootFieldNames(mod), field) {
				selected[i] = true
				matched = true
			}
		}
		if !matched {
			// load<Type>FromID can reference a module type without naming the
			// module, so load everything to be safe.
			if strings.HasPrefix(field, "load") && strings.HasSuffix(field, "FromID") {
				return mods
			}
			unknownRootField = true
		}
	}

	if unknownRootField {
		mains := pendingWorkspaceMainIndexes(mods)
		// The fallback is a guess that the unrecognized field might be an
		// main function. A module already recorded as failed can't serve
		// anything, so selecting it would only reproduce its load error — breaking
		// requests that deliberately proceeded without it, like `dagger
		// generate`'s follow-up queries after the generators listing skipped
		// the broken main best-effort. Leave it pending and let GraphQL
		// validation report the unresolved field or type.
		alive := mains[:0]
		for _, i := range mains {
			if _, ok := failed[moduleProgressName(mods[i])]; !ok {
				alive = append(alive, i)
			}
		}
		switch len(alive) {
		case 0:
			// Leave the field unresolved; GraphQL validation will report the real error.
		case 1:
			selected[alive[0]] = true
		default:
			// More than one possible main could serve the field. Preserve the
			// existing behavior, including any conflict error from arbitration.
			return mods
		}
	}

	filtered := make([]pendingModule, 0, len(mods))
	for i, mod := range mods {
		if selected[i] {
			filtered = append(filtered, mod)
		}
	}
	return filtered
}

// filterPendingWorkspaceModulesForScopedRootFields applies the client-declared
// workspace module scope on top of the root-field demand: when the request's
// only full-schema demand is currentTypeDefs, the scope replaces its
// load-everything contribution with the scoped module set. Any other
// full-schema field keeps loading everything, scope untouched. The second
// result reports whether the scope was applied, so the caller can consume it.
func filterPendingWorkspaceModulesForScopedRootFields(mods []pendingModule, served map[string]struct{}, failed map[string]error, rootFields []string, scope string, mainServed bool) ([]pendingModule, bool) {
	if scope == "" || len(mods) == 0 {
		return filterPendingWorkspaceModulesForRootFields(mods, served, failed, rootFields), false
	}

	hasCurrentTypeDefs := false
	remaining := make([]string, 0, len(rootFields))
	for _, field := range rootFields {
		if field == "currentTypeDefs" {
			hasCurrentTypeDefs = true
			continue
		}
		remaining = append(remaining, field)
	}
	if !hasCurrentTypeDefs || rootFieldsRequireFullWorkspaceSchema(remaining) {
		return filterPendingWorkspaceModulesForRootFields(mods, served, failed, rootFields), false
	}

	wanted := make(map[string]struct{})
	for _, mod := range filterPendingWorkspaceModulesForRootFields(mods, served, failed, remaining) {
		wanted[moduleProgressName(mod)] = struct{}{}
	}
	for _, mod := range resolveWorkspaceModuleScope(mods, served, scope, mainServed) {
		wanted[moduleProgressName(mod)] = struct{}{}
	}
	selected := make([]pendingModule, 0, len(wanted))
	for _, mod := range mods {
		if _, ok := wanted[moduleProgressName(mod)]; ok {
			selected = append(selected, mod)
		}
	}
	return selected, true
}

// resolveWorkspaceModuleScope maps the scope token to the pending modules it
// demands: the named module plus the pending main module(s) -- the token
// may be one of their root-proxied functions, and the command tree wants their
// Query-root proxies either way. A token naming nothing known demands the
// main alone when one is pending, or nothing when it is already served;
// with no main to resolve it, everything loads (conservative: the token
// could be anything).
func resolveWorkspaceModuleScope(mods []pendingModule, served map[string]struct{}, scope string, mainServed bool) []pendingModule {
	scopeName := canonicalWorkspaceModuleName(scope)
	_, isModule := knownWorkspaceModuleNames(mods, served)[scopeName]

	selected := make([]pendingModule, 0, len(mods))
	for _, mod := range mods {
		if (!mainServed && mod.Main) || (isModule && pendingModuleCliName(mod) == scopeName) {
			selected = append(selected, mod)
		}
	}
	if !isModule && !mainServed && len(selected) == 0 {
		return mods
	}
	return selected
}

func rootFieldsRequireFullWorkspaceSchema(fields []string) bool {
	for _, field := range fields {
		switch field {
		case "__schema",
			"__type",
			"__schemaJSONFile",
			"__workspaceModule",
			"currentModule",
			// currentTypeDefs returns the full served schema (bare `dagger
			// functions`, the in-engine MCP/LLM tool builder), so it needs
			// every workspace module.
			"currentTypeDefs",
			// env's resolver snapshots the served deps, so it needs every module
			"env":
			return true
		}
	}
	return false
}

func pendingWorkspaceMainIndexes(mods []pendingModule) []int {
	var indexes []int
	for i, mod := range mods {
		if mod.Main {
			indexes = append(indexes, i)
		}
	}
	return indexes
}

func pendingModuleRootFieldNames(mod pendingModule) []string {
	// The constructor is named by the module's rules, which aren't known
	// before it loads: accept the spelling of either.
	if mod.Name != "" {
		return core.FieldNameCandidates(mod.Name)
	}
	return core.FieldNameCandidates(moduleProgressName(mod))
}

func isCoreRootField(field string) bool {
	switch field {
	case "__typename",
		"__schemaJSONFile",
		"__loadInputTypeDef",
		"__function",
		"__functionArg",
		"__functionArgExact",
		"__fieldTypeDef",
		"__fieldTypeDefExact",
		"__enumMemberTypeDef",
		"__enumValueTypeDef",
		"__listTypeDef",
		"__objectTypeDef",
		"__interfaceTypeDef",
		"__inputTypeDef",
		"__scalarTypeDef",
		"__enumTypeDef",
		"__workspaceModule",
		"__bundledDirectory",
		"_clientFilesyncMirror",
		"_httpState",
		"_moduleEntrypointRuntime",
		"_remoteGitMirror",
		"address",
		"blob",
		"cacheVolume",
		"changeset",
		"cloud",
		"container",
		"currentFunctionCall",
		"currentModule",
		// currentNode resolves the receiver of the current module function
		// call, whose module is served to that client by definition
		"currentNode",
		// currentWorkspace's selector resolvers load on demand from their
		// include argument, so the root field demands nothing here
		"currentWorkspace",
		"defaultPlatform",
		"directory",
		"engine",
		"engineVolume",
		// NOTE: "env" is intentionally absent — it needs the full workspace
		// (see rootFieldsRequireFullWorkspaceSchema)
		"envFile",
		"error",
		"file",
		"function",
		"generatedCode",
		"git",
		"host",
		"http",
		// NOTE: "id" is intentionally absent — it is the one name a module
		// function may not take (see Module.validateObjectFunction), and the
		// error saying so only exists once the module is loaded, so a request
		// rooted at `id` has to keep demanding it.
		"json",
		"llm",
		"module",
		"moduleSource",
		"pipeline",
		"schema",
		"secret",
		"setSecret",
		"sourceMap",
		"sshfsVolume",
		"typeDef",
		"version":
		return true
	default:
		return false
	}
}

func (srv *Server) resolveModuleLoad(
	ctx context.Context,
	dag *dagql.Server,
	gitWS dagql.ObjectResult[*core.Workspace],
	load moduleLoadRequest,
) (resolvedModuleLoad, error) {
	primary, err := srv.resolveModule(ctx, dag, gitWS, load.mod)
	if err != nil {
		return resolvedModuleLoad{}, err
	}

	resolved := resolvedModuleLoad{
		primary:     primary,
		primaryMain: load.mod.Main,
	}
	if load.mod.Kind != moduleLoadKindExtra {
		return resolved, nil
	}

	if !primary.Self().Source.Valid || primary.Self().Source.Value.Self() == nil {
		return resolved, nil
	}
	src := primary.Self().Source.Value
	defaultPathContextSrc := src
	if primary.Self().ContextSource.Valid && primary.Self().ContextSource.Value.Self() != nil {
		defaultPathContextSrc = primary.Self().ContextSource.Value
	}

	for i, toolchainSrc := range src.Self().Toolchains {
		if toolchainSrc.Self() == nil {
			continue
		}
		var cfg *modules.ModuleConfigDependency
		if i < len(src.Self().ConfigToolchains) {
			cfg = src.Self().ConfigToolchains[i]
		}
		pending, err := pendingRelatedModule(defaultPathContextSrc, toolchainSrc.Self(), cfg, false)
		if err != nil {
			return resolvedModuleLoad{}, err
		}
		toolchainMod, err := srv.resolveModuleSourceAsModule(ctx, dag, gitWS, toolchainSrc, pending)
		if err != nil {
			return resolvedModuleLoad{}, fmt.Errorf("resolving toolchain module: %w", err)
		}
		resolved.related = append(resolved.related, resolvedServedModule{
			mod:  toolchainMod,
			main: false,
		})
	}

	if src.Self().Blueprint.Self() != nil {
		pending, err := pendingRelatedModule(defaultPathContextSrc, src.Self().Blueprint.Self(), src.Self().ConfigBlueprint, true)
		if err != nil {
			return resolvedModuleLoad{}, err
		}
		blueprintMod, err := srv.resolveModuleSourceAsModule(ctx, dag, gitWS, src.Self().Blueprint, pending)
		if err != nil {
			return resolvedModuleLoad{}, fmt.Errorf("resolving blueprint module: %w", err)
		}
		resolved.related = append(resolved.related, resolvedServedModule{
			mod:  blueprintMod,
			main: true,
		})
		resolved.primaryMain = false
	}

	return resolved, nil
}

// serveResolvedModuleLoadsLocked serves resolved primary modules and their
// related modules (blueprints, toolchains-of-toolchains), skipping any whose
// identity an earlier batch already served. client.stateMu and client.modulesMu
// must be held.
//
// Transitive dependencies are only served for the main module — the one
// the user is interacting with via `dagger call` or `dagger shell`. This is
// needed so the client schema can resolve concrete types behind interfaces
// (e.g. a Mallard backing a Duck). Toolchain deps are NOT served globally;
// each module's deps are available in its own internal schema (mod.Deps) for
// type resolution during function calls.
func (srv *Server) serveResolvedModuleLoadsLocked(client *clientRuntime, loads []moduleLoadRequest, resolved []resolvedModuleLoad) error {
	for i := range loads {
		load := resolved[i]
		key := resolvedModuleLoadIdentity(load.primary)
		if _, ok := client.servedModuleKeys[key]; ok {
			continue
		}
		for _, related := range load.related {
			if err := srv.serveModule(client, core.NewUserMod(related.mod), core.InstallOpts{Main: related.main}); err != nil {
				return fmt.Errorf("error serving related module %s: %w", related.mod.Self().Name(), err)
			}
		}
		if err := srv.serveModule(client, core.NewUserMod(load.primary), core.InstallOpts{Main: load.primaryMain}); err != nil {
			return moduleLoadErr(loads[i], err)
		}
		// For the main module (the one the user targets via dagger call),
		// also serve its direct dependencies so the client schema can resolve
		// concrete types behind interfaces. This mirrors the includeDependencies
		// behavior from `main`. Toolchain/non-main deps stay internal.
		if load.primaryMain {
			for _, dep := range load.primary.Self().Deps.Mods() {
				if err := srv.serveModule(client, dep, core.InstallOpts{SkipConstructor: true}); err != nil {
					return fmt.Errorf("error serving main dependency %s: %w", dep.Name(), err)
				}
			}
		}
		if client.servedModuleKeys == nil {
			client.servedModuleKeys = make(map[string]struct{})
		}
		client.servedModuleKeys[key] = struct{}{}
	}

	return nil
}

func gatherModuleLoadRequests(pending []pendingModule, extras []engine.ExtraModule) []moduleLoadRequest {
	loads := make([]moduleLoadRequest, 0, len(pending)+len(extras))
	for _, mod := range pending {
		loads = append(loads, moduleLoadRequest{mod: mod})
	}
	for _, extra := range extras {
		loads = append(loads, moduleLoadRequest{
			mod: pendingModule{
				Kind: moduleLoadKindExtra,
				Ref:  extra.Ref,
				Name: extra.Name,
				Main: extra.IsMain(),
			},
		})
	}
	return loads
}

func moduleProgressName(mod pendingModule) string {
	if mod.Name != "" {
		return mod.Name
	}
	if mod.Ref != "" {
		return mod.Ref
	}
	return "<unknown>"
}

// moduleLoadJobName names a module load's span the same for both kinds: an
// extra module, one a client asks for with -m, is usually the main module, so
// "extra" would only leak the engine's own vocabulary.
func moduleLoadJobName(load moduleLoadRequest) string {
	return "load module: " + moduleProgressName(load.mod)
}

// reportSkippedModule surfaces a best-effort load failure as its own span,
// named by the module and marked failed, so the TUI renders it like a check
// that did not pass — a concise red row with the error nested — instead of a
// verbose console line. Reveal lifts it into the primary view (e.g. the zoomed
// generators span) and the roll-up attrs collapse the load's internal spans so
// the row stays terse. GenerateSkippedAttr collects it into the persisted
// "SKIPPED MODULES" final report so it survives the live tree collapsing when
// generate exits 0.
//
// cause should come from core.LoadFailureCause so the row carries the failure
// detail (compiler output, corrected hint) itself: its error origins still
// link to the failing exec, but that span is hidden under the internal load
// spans and the plain frontend never follows origins.
func reportSkippedModule(ctx context.Context, name string, cause error) {
	_, span := core.Tracer(ctx).Start(ctx, name,
		telemetry.Reveal(),
		trace.WithAttributes(
			attribute.Bool(telemetry.UIRollUpLogsAttr, true),
			attribute.Bool(telemetry.UIRollUpSpansAttr, true),
			attribute.Bool(telemetryattrs.GenerateSkippedAttr, true),
		),
	)
	telemetry.EndWithCause(span, &cause)
}

// moduleLoadFailure is the API-facing record of a skipped module: its name
// (matching the skipped-module span), its workspace directory (so generate
// can tell whether the run regenerated it) and the described message.
func moduleLoadFailure(mod pendingModule, err error) core.ModuleLoadFailure {
	return core.ModuleLoadFailure{
		Name:       moduleProgressName(mod),
		Dir:        mod.WorkspaceDir,
		Message:    core.DescribeLoadFailure(err, core.ModuleLoadBestEffort),
		Entrypoint: mod.Main,
	}
}

func moduleLoadErr(load moduleLoadRequest, err error) error {
	prefix := "loading module"
	if load.mod.Kind == moduleLoadKindExtra {
		prefix = "loading extra module"
	}
	return fmt.Errorf("%s %q: %w", prefix, load.mod.Ref, err)
}

func mainTierPriority(kind moduleLoadKind) int {
	switch kind {
	case moduleLoadKindExtra:
		return 3
	case moduleLoadKindAmbient:
		return 1
	default:
		return 0
	}
}

func shouldPreferMainNomination(
	currentLoad moduleLoadRequest,
	currentResolved resolvedModuleLoad,
	nextLoad moduleLoadRequest,
	nextResolved resolvedModuleLoad,
) bool {
	if !nextResolved.primaryMain {
		return false
	}
	if !currentResolved.primaryMain {
		return true
	}
	return mainTierPriority(nextLoad.mod.Kind) > mainTierPriority(currentLoad.mod.Kind)
}

func dedupeResolvedModuleLoads(
	loads []moduleLoadRequest,
	resolved []resolvedModuleLoad,
) ([]moduleLoadRequest, []resolvedModuleLoad) {
	if len(loads) <= 1 {
		return loads, resolved
	}

	type dedupedLoad struct {
		index    int
		load     moduleLoadRequest
		resolved resolvedModuleLoad
	}

	seen := make(map[string]int, len(loads))
	deduped := make([]dedupedLoad, 0, len(loads))

	for i := range loads {
		key := resolvedModuleLoadIdentity(resolved[i].primary)
		if existingIdx, ok := seen[key]; ok {
			if shouldPreferMainNomination(deduped[existingIdx].load, deduped[existingIdx].resolved, loads[i], resolved[i]) {
				deduped[existingIdx].index = i
				deduped[existingIdx].load = loads[i]
				deduped[existingIdx].resolved = resolved[i]
			}
			continue
		}
		deduped = append(deduped, dedupedLoad{
			index:    i,
			load:     loads[i],
			resolved: resolved[i],
		})
		seen[key] = len(deduped) - 1
	}

	slices.SortFunc(deduped, func(a, b dedupedLoad) int {
		switch {
		case a.index < b.index:
			return -1
		case a.index > b.index:
			return 1
		default:
			return 0
		}
	})

	dedupLoads := make([]moduleLoadRequest, len(deduped))
	dedupResolved := make([]resolvedModuleLoad, len(deduped))
	for i := range deduped {
		dedupLoads[i] = deduped[i].load
		dedupResolved[i] = deduped[i].resolved
	}

	return dedupLoads, dedupResolved
}

// Nominating one module through several config entries — a symlinked or
// differently spelled path — is redundant, not a conflict, so arbitration must
// not see it as one. Demoted entries stay served under their own names.
func collapseSameSourceMainNominations(loads []moduleLoadRequest, resolved []resolvedModuleLoad) {
	nominated := make(map[string]int, len(resolved))
	for i := range resolved {
		if !resolved[i].primaryMain {
			continue
		}
		key, collapsible := mainNominationIdentity(loads[i], resolved[i])
		if !collapsible {
			continue
		}
		winner, ok := nominated[key]
		if !ok {
			nominated[key] = i
			continue
		}
		if shouldPreferMainNomination(loads[winner], resolved[winner], loads[i], resolved[i]) {
			resolved[winner].primaryMain = false
			nominated[key] = i
			continue
		}
		resolved[i].primaryMain = false
	}
}

func arbitrateResolvedModuleLoads(
	loads []moduleLoadRequest,
	resolved []resolvedModuleLoad,
) error {
	if len(loads) == 0 {
		return nil
	}
	collapseSameSourceMainNominations(loads, resolved)

	candidatesByTier := map[moduleLoadKind][]int{
		moduleLoadKindAmbient: nil,
		moduleLoadKindExtra:   nil,
	}
	for i := range loads {
		if !resolved[i].primaryMain {
			continue
		}
		candidatesByTier[loads[i].mod.Kind] = append(candidatesByTier[loads[i].mod.Kind], i)
	}

	for _, kind := range []moduleLoadKind{moduleLoadKindAmbient, moduleLoadKindExtra} {
		if len(candidatesByTier[kind]) > 1 {
			return mainConflictError(kind, candidatesByTier[kind], loads)
		}
	}

	winner := -1
	for _, kind := range []moduleLoadKind{moduleLoadKindExtra, moduleLoadKindAmbient} {
		if len(candidatesByTier[kind]) == 1 {
			winner = candidatesByTier[kind][0]
			break
		}
	}

	for i := range resolved {
		resolved[i].primaryMain = i == winner
	}

	return nil
}

func mainConflictError(kind moduleLoadKind, indexes []int, loads []moduleLoadRequest) error {
	names := make([]string, 0, len(indexes))
	for _, i := range indexes {
		names = append(names, moduleProgressName(loads[i].mod))
	}
	switch kind {
	case moduleLoadKindAmbient:
		return fmt.Errorf("invalid workspace configuration: multiple distinct ambient main modules: %s", strings.Join(names, ", "))
	case moduleLoadKindExtra:
		return fmt.Errorf("invalid extra-module request: multiple distinct extra-module mains: %s", strings.Join(names, ", "))
	default:
		return fmt.Errorf("multiple distinct main modules: %s", strings.Join(names, ", "))
	}
}

// Redundant only if the nominations would produce the same module apart from
// its name, so settings are in the key: differently configured entries are
// distinct roots and must still conflict. False keeps a nomination whose key
// can't be built, rather than silently demoting it.
func mainNominationIdentity(load moduleLoadRequest, resolved resolvedModuleLoad) (string, bool) {
	self := resolved.primary.Self()
	if self == nil || self.GetSource() == nil {
		return "", false
	}
	mod := load.mod
	// The name override is the one asModule arg that must not affect the key.
	mod.Name = ""
	args, err := asModuleArgsForPendingModule(mod)
	if err != nil {
		return "", false
	}
	parts := make([]string, 0, len(args)+2)
	parts = append(parts, canonicalModuleReference(self.GetSource()), self.GetSource().Pin())
	for _, arg := range args {
		parts = append(parts, arg.String())
	}
	return strings.Join(parts, "|"), true
}

// One source installed under several names is several instances, all of which
// must be served (#14013). Canonicalized as the CLI compares names, so `-m` and
// the workspace entry naming the same module still collapse.
func resolvedModuleLoadIdentity(mod dagql.ObjectResult[*core.Module]) string {
	self := mod.Self()
	if self == nil {
		return ""
	}
	name := canonicalWorkspaceModuleName(self.Name())
	if self.GetSource() == nil {
		return "name:" + name
	}
	return canonicalModuleReference(self.GetSource()) + "|" + self.GetSource().Pin() + "|" + name
}

// resolveModule resolves a module through the dagql pipeline.
// Handles all module sources uniformly: legacy compat modules and -m flag modules.
//
// Legacy settings (LegacyDefaultPath, ArgCustomizations, WorkspaceConfig, etc.)
// are passed as internal args to asModule so they are applied BEFORE the module
// is installed into dagql — mutating the result after Select is incorrect because
// dagql may return a cached (and already-installed) pointer.
func (srv *Server) resolveModule(
	ctx context.Context,
	dag *dagql.Server,
	gitWS dagql.ObjectResult[*core.Workspace],
	mod pendingModule,
) (dagql.ObjectResult[*core.Module], error) {
	var src dagql.ObjectResult[*core.ModuleSource]
	if mod.InGitWorkspace && mod.WorkspaceDir != "" {
		var err error
		src, err = gitWorkspaceModuleSource(ctx, dag, gitWS, mod.WorkspaceDir, false)
		if err != nil {
			return dagql.ObjectResult[*core.Module]{}, fmt.Errorf("resolving module source %q: %w", mod.Ref, err)
		}
	} else {
		srcArgs := []dagql.NamedInput{
			{Name: "refString", Value: dagql.String(mod.Ref)},
		}
		if mod.RefPin != "" {
			srcArgs = append(srcArgs, dagql.NamedInput{Name: "refPin", Value: dagql.String(mod.RefPin)})
		}
		if mod.DisableFindUp {
			srcArgs = append(srcArgs, dagql.NamedInput{Name: "disableFindUp", Value: dagql.Boolean(true)})
		}

		err := dag.Select(ctx, dag.Root(), &src,
			dagql.Selector{Field: "moduleSource", Args: srcArgs},
		)
		if err != nil {
			return dagql.ObjectResult[*core.Module]{}, fmt.Errorf("resolving module source %q: %w", mod.Ref, err)
		}
	}

	if src.Self().UsesLegacyWorkspaceFields() {
		switch mod.legacyFieldPolicy {
		case legacyWorkspaceFieldPolicyDirect:
			return dagql.ObjectResult[*core.Module]{}, src.Self().DirectLegacyWorkspaceLoadError()
		case legacyWorkspaceFieldPolicyStripCompatMain:
			srcCall, err := src.ResultCall()
			if err != nil {
				return dagql.ObjectResult[*core.Module]{}, fmt.Errorf("failed to get module source call for %q: %w", mod.Ref, err)
			}
			stripped, err := dagql.NewObjectResultForCall(src.Self().StripLegacyWorkspaceFields(), dag, srcCall)
			if err != nil {
				return dagql.ObjectResult[*core.Module]{}, fmt.Errorf("failed to strip legacy workspace fields from %q: %w", mod.Ref, err)
			}
			src = stripped
		case legacyWorkspaceFieldPolicyRejectAsWorkspace:
			return dagql.ObjectResult[*core.Module]{}, src.Self().NestedLegacyWorkspaceLoadError()
		}
	}

	return srv.resolveModuleSourceAsModule(ctx, dag, gitWS, src, mod)
}

// pendingRelatedModule adapts a related module of a primary module into the
// existing pendingModule loading path.
//
// Related modules are modules attached through the primary module source's
// blueprint or toolchains. They are resolved separately from regular
// dependencies but still need the same legacy compat handling as modules loaded
// from workspace discovery, such as legacy default-path resolution and
// dagger.json argument customizations.
//
// defaultPathContextSrc is the consuming module source for +defaultPath
// arguments. For a plain module this is the module source itself; for a module
// already resolving +defaultPath through another source, it is that outer
// ContextSource.
func pendingRelatedModule(
	defaultPathContextSrc dagql.ObjectResult[*core.ModuleSource],
	related *core.ModuleSource,
	cfg *modules.ModuleConfigDependency,
	main bool,
) (pendingModule, error) {
	if related == nil {
		return pendingModule{}, fmt.Errorf("missing related module source")
	}
	if related.Kind == core.ModuleSourceKindLocal {
		if _, err := related.LocalContextDirectoryPath(); err != nil {
			return pendingModule{}, err
		}
	}
	if contextSource := defaultPathContextSrc.Self(); contextSource != nil && contextSource.Kind == core.ModuleSourceKindLocal {
		if _, err := contextSource.LocalContextDirectoryPath(); err != nil {
			return pendingModule{}, err
		}
	}
	mod := pendingModule{
		Kind:   moduleLoadKindExtra,
		Ref:    related.AsString(),
		RefPin: related.Pin(),
		Main:   main,
		// LegacyDefaultPath is intentionally not set here. Related modules
		// are loaded as siblings of an explicit -m main: their
		// +defaultPath must resolve against that main's repo (the
		// -m argument), not against the session's currentWorkspace — the
		// latter is the user's CWD, which may be empty, partial, or a
		// different checkout entirely.
	}
	if defaultPathContextSrc.Self() != nil {
		mod.DefaultPathContextSourceRef = defaultPathContextSrc.Self().AsString()
		mod.DefaultPathContextSourcePin = defaultPathContextSrc.Self().Pin()
	}
	if cfg != nil {
		if cfg.Name != "" {
			mod.Name = cfg.Name
		}
		mod.ConfigDefaults = workspace.ExtractConfigDefaults(cfg.Customizations)
		mod.ArgCustomizations = cfg.Customizations
	}
	if main && defaultPathContextSrc.Self() != nil && defaultPathContextSrc.Self().Kind == core.ModuleSourceKindLocal {
		mod.LegacyCallerModuleDir = defaultPathContextSrc.Self().AsString()
	}
	return mod, nil
}

func (srv *Server) resolveModuleSourceAsModule(
	ctx context.Context,
	dag *dagql.Server,
	gitWS dagql.ObjectResult[*core.Workspace],
	src dagql.ObjectResult[*core.ModuleSource],
	mod pendingModule,
) (dagql.ObjectResult[*core.Module], error) {
	if mod.Ref == "" && src.Self() != nil {
		mod.Ref = src.Self().AsString()
	}
	if mod.RefPin == "" && src.Self() != nil {
		mod.RefPin = src.Self().Pin()
	}
	if mod.LegacyCallerModuleDir != "" && mod.Main {
		var err error
		src, err = srv.withLegacyCallerEnvDefaults(ctx, dag, src, mod.LegacyCallerModuleDir)
		if err != nil {
			return dagql.ObjectResult[*core.Module]{}, err
		}
	}

	var contextSource dagql.Optional[core.ModuleSourceID]
	if mod.InGitWorkspace && mod.DefaultPathContextWorkspaceDir != "" {
		contextSrc, err := gitWorkspaceModuleSource(ctx, dag, gitWS, mod.DefaultPathContextWorkspaceDir, true)
		if err != nil {
			return dagql.ObjectResult[*core.Module]{}, fmt.Errorf("resolving +defaultPath context of %q: %w", mod.Ref, err)
		}
		contextSrcID, err := contextSrc.ID()
		if err != nil {
			return dagql.ObjectResult[*core.Module]{}, fmt.Errorf("resolving +defaultPath context of %q: %w", mod.Ref, err)
		}
		contextSource = dagql.Opt(dagql.NewID[*core.ModuleSource](contextSrcID))
		mod.DefaultPathContextSourceRef = ""
		mod.DefaultPathContextSourcePin = ""
	}

	asModuleArgs, err := asModuleArgsForPendingModule(mod)
	if err != nil {
		return dagql.ObjectResult[*core.Module]{}, err
	}
	if contextSource.Valid {
		asModuleArgs = append(asModuleArgs, dagql.NamedInput{Name: "defaultPathContextSource", Value: contextSource})
	}

	var resolved dagql.ObjectResult[*core.Module]
	err = dag.Select(ctx, src, &resolved,
		dagql.Selector{Field: "asModule", Args: asModuleArgs},
	)
	if err != nil {
		return dagql.ObjectResult[*core.Module]{}, err
	}
	return resolved, nil
}

// sessionGitWorkspace returns the session's own Git workspace, which its
// workspace modules load from.
func sessionGitWorkspace(ctx context.Context, dag *dagql.Server) (dagql.ObjectResult[*core.Workspace], error) {
	// currentWorkspace prefers a workspace an enclosing call bound into the
	// context; the session's modules load from the session's own.
	ctx = core.WorkspaceToContext(ctx, dagql.ObjectResult[*core.Workspace]{})
	var ws dagql.ObjectResult[*core.Workspace]
	if err := dag.Select(ctx, dag.Root(), &ws, dagql.Selector{Field: "currentWorkspace"}); err != nil {
		return ws, fmt.Errorf("load current workspace: %w", err)
	}
	return ws, nil
}

// gitWorkspaceModuleSource loads the module source at dir, a
// workspace-root-relative path, through ws, the session's Git workspace.
func gitWorkspaceModuleSource(
	ctx context.Context,
	dag *dagql.Server,
	ws dagql.ObjectResult[*core.Workspace],
	dir string,
	allowNotExists bool,
) (dagql.ObjectResult[*core.ModuleSource], error) {
	args := []dagql.NamedInput{
		{Name: "path", Value: dagql.String(filepath.ToSlash(filepath.Join("/", dir)))},
	}
	if allowNotExists {
		args = append(args, dagql.NamedInput{Name: "allowNotExists", Value: dagql.Boolean(true)})
	}
	var src dagql.ObjectResult[*core.ModuleSource]
	if err := dag.Select(ctx, ws, &src, dagql.Selector{Field: "moduleSource", Args: args}); err != nil {
		return dagql.ObjectResult[*core.ModuleSource]{}, err
	}
	return src, nil
}

func asModuleArgsForPendingModule(mod pendingModule) ([]dagql.NamedInput, error) {
	// Delegates to the shared builder so the workspace main path and the
	// dependency-graph toolchain load path (loadDependencyModules) produce a
	// byte-identical AsModuleVariantDigest salt for the same logical module.
	args, err := schema.BuildLegacyAsModuleArgs(
		mod.Name,
		mod.LegacyDefaultPath,
		mod.DefaultPathContextSourceRef,
		mod.DefaultPathContextSourcePin,
		mod.ConfigDefaults,
		mod.DefaultsFromDotEnv,
		mod.ArgCustomizations,
	)
	if err != nil {
		return nil, fmt.Errorf("build asModule args for %q: %w", mod.Ref, err)
	}
	return args, nil
}

// withLegacyCallerEnvDefaults returns src with the caller's legacy .env, in
// callerModuleDir, merged into its user defaults, or src itself when there
// is none. It is a new source: src may be shared with other clients, whose
// callers' .env differs, so it is never written in place. The new source is
// keyed by src and its user defaults' handle, and carries its own content
// identity, so it is shared only with sources that hold the same defaults.
func (srv *Server) withLegacyCallerEnvDefaults(
	ctx context.Context,
	dag *dagql.Server,
	src dagql.ObjectResult[*core.ModuleSource],
	callerModuleDir string,
) (dagql.ObjectResult[*core.ModuleSource], error) {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return src, fmt.Errorf("get current query for legacy caller env: %w", err)
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return src, fmt.Errorf("get engine client for legacy caller env: %w", err)
	}

	envPath := filepath.Join(callerModuleDir, ".env")
	stat, err := bk.StatCallerHostPath(ctx, envPath, true)
	switch {
	case errors.Is(err, os.ErrNotExist), status.Code(err) == codes.NotFound:
		return src, nil
	case err != nil:
		return src, fmt.Errorf("stat legacy caller env %q: %w", envPath, err)
	case stat.IsDir():
		return src, nil
	}

	callerEnv, err := core.ReadCallerEnvFile(ctx, bk, envPath, stat.Size_)
	if err != nil {
		return src, fmt.Errorf("load legacy caller env %q: %w", envPath, err)
	}
	return mergedLegacyCallerEnvSource(ctx, dag, src, callerEnv)
}

// mergedLegacyCallerEnvSource is src with callerEnv merged into its user
// defaults, attached as a result of its own (see withLegacyCallerEnvDefaults).
func mergedLegacyCallerEnvSource(
	ctx context.Context,
	dag *dagql.Server,
	src dagql.ObjectResult[*core.ModuleSource],
	callerEnv *core.EnvFile,
) (dagql.ObjectResult[*core.ModuleSource], error) {
	srcDigest, err := src.RecipeDigest(ctx)
	if err != nil {
		return src, fmt.Errorf("legacy caller env: module source recipe: %w", err)
	}
	held, err := src.Self().UserDefaultsEnvFile(ctx)
	if err != nil {
		return src, fmt.Errorf("legacy caller env: %w", err)
	}
	merged := src.Self().Clone()
	if err := merged.SetUserDefaults(ctx, core.NewEnvFile(true).WithEnvFiles(held, callerEnv)); err != nil {
		return src, fmt.Errorf("legacy caller env: %w", err)
	}
	args := []*dagql.ResultCallArg{
		{Name: "source", Value: &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindString, StringValue: srcDigest.String()}},
	}
	if merged.UserDefaults.Self() != nil {
		args = append(args, &dagql.ResultCallArg{Name: "userDefaults", Value: &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindString, StringValue: string(merged.UserDefaults.Self().Handle)}})
	}
	inst, err := dagql.NewObjectResultForCall(merged, dag, &dagql.ResultCall{
		Kind:        dagql.ResultCallKindSynthetic,
		SyntheticOp: "legacy_caller_env",
		Type:        dagql.NewResultCallType(merged.Type()),
		Args:        args,
	})
	if err != nil {
		return src, fmt.Errorf("legacy caller env: module source result: %w", err)
	}
	inst, err = inst.WithDigestOver(ctx, func(digests dagql.InputDigests) (digest.Digest, error) {
		identity, _, err := merged.ContentIdentity(ctx, digests)
		return identity, err
	})
	if err != nil {
		return src, fmt.Errorf("legacy caller env: module source identity: %w", err)
	}
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return src, fmt.Errorf("legacy caller env: client metadata: %w", err)
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return src, fmt.Errorf("legacy caller env: engine cache: %w", err)
	}
	attached, err := cache.AttachResult(ctx, clientMetadata.SessionID, dag, inst)
	if err != nil {
		return src, fmt.Errorf("legacy caller env: attach module source: %w", err)
	}
	typed, ok := attached.(dagql.ObjectResult[*core.ModuleSource])
	if !ok {
		return src, fmt.Errorf("legacy caller env: unexpected attached result %T", attached)
	}
	return typed, nil
}
