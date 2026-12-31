package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"

	workspacepkg "github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/opencontainers/go-digest"
	"github.com/vektah/gqlparser/v2/ast"
)

// workspaceInvalidator drops the cached per-client workspace detection so the
// next access re-detects from the host. Set by engine/server (which owns the
// per-client cache); nil in contexts without a server, where invalidation is a
// no-op.
var workspaceInvalidator func(context.Context) error

// SetWorkspaceInvalidator registers the hook used to drop the current client's
// cached workspace detection. Mirrors SetModuleSourceSDKLoader.
func SetWorkspaceInvalidator(fn func(context.Context) error) {
	workspaceInvalidator = fn
}

// InvalidateCurrentWorkspace drops the calling client's cached workspace
// detection so the next access re-detects it from the host. Used after writing
// workspace config files to the host (e.g. applying a migration changeset),
// since the per-client cache would otherwise keep serving the pre-write view
// for the lifetime of the client — which, under nested execution, spans more
// than one session.
func InvalidateCurrentWorkspace(ctx context.Context) error {
	if workspaceInvalidator == nil {
		return nil
	}
	return workspaceInvalidator(ctx)
}

// workspaceReadEpoch hooks expose the calling client's "workspace read epoch":
// a monotonically bumped token folded into cached host reads (Workspace.file /
// Workspace.directory) so a single long-lived session can invalidate them when
// the workspace's on-disk content changes out from under it.
//
// host.directory reads are cached per client for the client's whole lifetime
// (dagql.PerClientInput), so within one session — such as a `dagger agent`
// conversation — a file read earlier in the session keeps returning its
// original snapshot even after the agent's edits are exported to disk. Bumping
// the epoch on Workspace.export gives subsequent reads (and the host baseline
// the next export diffs against) a fresh per-client cache namespace, so they
// re-read the (now updated) host instead of the stale snapshot.
//
// Both hooks are registered by engine/server (which owns the per-client cache);
// nil in contexts without a server, where the epoch is empty and bumping is a
// no-op.
var (
	workspaceReadEpochGetter func(context.Context) (string, error)
	workspaceReadEpochBumper func(context.Context) error
)

// SetWorkspaceReadEpochHooks registers the getter/bumper used to scope and
// invalidate a client's cached workspace host reads. Mirrors
// SetWorkspaceInvalidator.
func SetWorkspaceReadEpochHooks(
	get func(context.Context) (string, error),
	bump func(context.Context) error,
) {
	workspaceReadEpochGetter = get
	workspaceReadEpochBumper = bump
}

// WorkspaceReadEpoch returns the calling client's current workspace read epoch,
// or "" when no server has registered the hook (nothing to scope by).
func WorkspaceReadEpoch(ctx context.Context) (string, error) {
	if workspaceReadEpochGetter == nil {
		return "", nil
	}
	return workspaceReadEpochGetter(ctx)
}

// BumpWorkspaceReadEpoch advances the calling client's workspace read epoch so
// cached host reads made before the bump are no longer served. A no-op when no
// server has registered the hook.
func BumpWorkspaceReadEpoch(ctx context.Context) error {
	if workspaceReadEpochBumper == nil {
		return nil
	}
	return workspaceReadEpochBumper(ctx)
}

// Workspace represents a detected workspace in the dagql schema.
type Workspace struct {
	// source is the private backing source for workspace filesystem and git
	// behavior. It is intentionally not exposed through GraphQL.
	source WorkspaceSource

	// rootfs is the pre-fetched root filesystem for remote workspaces.
	// Internal only — not exposed in GraphQL. Local workspaces resolve
	// directories lazily via per-call host.directory() instead.
	rootfs dagql.ObjectResult[*Directory]

	// mounts is an in-engine directory tree holding content attached via
	// Workspace.withMountedDirectory/withMountedFile, keyed by
	// workspace-root-relative mount path. Internal only — not a GraphQL field,
	// but persisted and dependency-tracked like rootfs. Nil when the workspace
	// has no mounts. It is intentionally kept separate from the overlay
	// changeset so mounted content is readable and editable through the normal
	// workspace file tools but is never treated as a pending change or
	// exported.
	mounts dagql.ObjectResult[*Directory]

	// mountPoints lists the workspace-root-relative paths at which content is
	// mounted, sorted and deduplicated. Reads at or under a mount point
	// resolve from mounts (shadowing the source), and edits there apply to
	// mounts instead of the overlay.
	mountPoints []string

	// outside is the filesystem around the project, as an in-engine workspace
	// of its own: files an agent keeps that are not the project's, and mounts
	// that stay out of it. Only code that puts the project somewhere other than
	// "/" (projectRoot) can address it. Like mounts, it is persisted and
	// dependency-tracked, and is never part of the workspace's changes, commits
	// or exports. Nil when never written.
	outside dagql.ObjectResult[*Workspace]

	// projectRoot is where the project sits in that filesystem, or empty for
	// "/". It holds within one function: a workspace is passed to a module,
	// returned from one and bound to a conversation with the project at "/".
	projectRoot string

	// compatWorkspace stores the originating compat-workspace projection when
	// this workspace was loaded from a legacy dagger.json instead of an explicit
	// dagger.toml. Internal only.
	compatWorkspace *workspacepkg.CompatWorkspace

	// userConfigKey is the normalized Git remote key identifying this
	// workspace in user-level config. Empty when the workspace has no usable
	// remote. Internal only.
	userConfigKey string

	// userConfigOverlay is the user-level config overlay matched for this
	// workspace by userConfigKey. Not a GraphQL field: a live workspace reads
	// it once at session load, and value workspaces carry it in their recipe
	// via Workspace.__withUserConfigOverlay (see Workspace.withUserConfig).
	userConfigOverlay *workspacepkg.UserWorkspaceOverlay

	// selectedEnv is the dagger.toml environment selected when this workspace
	// was loaded. It travels with the workspace when the workspace is passed to
	// an SDK, whose nested client does not inherit the parent client's ambient
	// workspace selection.
	selectedEnv string

	// moduleClients maps a module scope path to the local client targets its
	// config declares, as read when this workspace was loaded. Internal only.
	moduleClients map[string][]string

	// clientModules are the modules the loading client served beside the
	// workspace's own, with -m or through the API, when a workspace that holds
	// its own content was loaded. Artifact discovery depends on them, so they
	// are part of the workspace's identity, and discovery through this
	// workspace sees no others. Internal only.
	clientModules []WorkspaceClientModule

	Address    string `field:"true" doc:"Canonical Dagger address of the workspace location, or an opaque identity for synthetic workspaces."`
	Cwd        string
	ConfigFile string

	// LockFile is the selected lockfile path relative to the workspace root.
	// It is independent from ConfigFile: compat config and missing native config
	// can still have a writable local lockfile.
	LockFile string

	// ClientID is the ID of the client that created this workspace.
	// Used to route host filesystem operations through the correct session
	// when the workspace is passed to a module function.
	ClientID string

	// hostPath is the host filesystem path for the workspace boundary.
	// Internal only (not in GraphQL schema). Empty for remote workspaces.
	// Used by workspace filesystem operations that need host access.
	hostPath string
}

// WorkspaceSource is the private backing source for a Workspace.
//
// It is exported only so schema/server packages can pass source values around;
// the unexported method keeps implementations local to core.
type WorkspaceSource interface {
	workspaceSource()
}

type WorkspaceSourceClientLocal struct {
	HostPath string
}

func (*WorkspaceSourceClientLocal) workspaceSource() {}

type WorkspaceSourceRootlessLocal struct {
	HostPath string
}

func (*WorkspaceSourceRootlessLocal) workspaceSource() {}

type WorkspaceSourceDirectory struct {
	Root dagql.ObjectResult[*Directory]
}

func (*WorkspaceSourceDirectory) workspaceSource() {}

type WorkspaceSourceGitRef struct {
	Ref dagql.Result[*GitRef]
	// Sparse holds the part of the tree module loading reads, so that reading
	// it doesn't make the full checkout. It only serves reads faster: it's not
	// part of the workspace's identity, and a workspace without one reads
	// everything from its tree. It's persisted with the workspace, since an
	// engine can use a workspace's record in place of the one it loaded.
	Sparse *GitSparseTree
}

func (*WorkspaceSourceGitRef) workspaceSource() {}

type WorkspaceSourceOverlay struct {
	Base WorkspaceSource
	// TouchedPaths is the cumulative set of workspace-relative paths the
	// overlay's edits affect. Set only for host-backed (client-local) overlays,
	// where it sizes the sparse diff base: Changes.After is the accumulated
	// edits applied to an empty base (the delta root — it never references the
	// host tree) and Changes.Before is host.directory including only these
	// paths, so forcing the changeset syncs just the touched files instead of
	// uploading the whole workspace. Value/git/rootless overlays leave this nil
	// and diff full in-engine trees (nothing to upload).
	TouchedPaths []string
	// SeededPaths is the subset of TouchedPaths whose pre-existing workspace
	// content the overlay folded into Changes.After, for edits that build on
	// what a path already holds (see overlayEdit's readsExisting). Every later
	// edit re-seeds them from the base it diffs against: content the caller
	// never wrote, left pinned here, comes back reported as modified the moment
	// they edit that file on disk.
	SeededPaths []string
	Changes     dagql.ObjectResult[*Changeset]
}

func (*WorkspaceSourceOverlay) workspaceSource() {}

func NewWorkspaceSourceClientLocal(hostPath string) WorkspaceSource {
	return &WorkspaceSourceClientLocal{
		HostPath: hostPath,
	}
}

func NewWorkspaceSourceRootlessLocal(hostPath string) WorkspaceSource {
	return &WorkspaceSourceRootlessLocal{
		HostPath: hostPath,
	}
}

func NewWorkspaceSourceDirectory(root dagql.ObjectResult[*Directory]) WorkspaceSource {
	return &WorkspaceSourceDirectory{
		Root: root,
	}
}

func NewWorkspaceSourceGitRef(ref dagql.Result[*GitRef]) WorkspaceSource {
	return &WorkspaceSourceGitRef{
		Ref: ref,
	}
}

func NewWorkspaceSourceOverlay(
	base WorkspaceSource,
	touchedPaths []string,
	seededPaths []string,
	changes dagql.ObjectResult[*Changeset],
) WorkspaceSource {
	if overlay, ok := base.(*WorkspaceSourceOverlay); ok {
		base = overlay.Base
	}
	// The caller accumulates TouchedPaths and SeededPaths (union with the
	// parent overlay's) before constructing, so they are already cumulative
	// here.
	return &WorkspaceSourceOverlay{
		Base:         base,
		TouchedPaths: touchedPaths,
		SeededPaths:  seededPaths,
		Changes:      changes,
	}
}

func (ws *Workspace) Source() WorkspaceSource {
	if ws == nil {
		return nil
	}
	if ws.source != nil {
		return ws.source
	}
	if ws.hostPath != "" {
		return NewWorkspaceSourceClientLocal(ws.hostPath)
	}
	if ws.rootfs.Self() != nil {
		return NewWorkspaceSourceDirectory(ws.rootfs)
	}
	return nil
}

func (ws *Workspace) SetSource(src WorkspaceSource) {
	ws.source = src
}

func (ws *Workspace) SourceDirectory() (dagql.ObjectResult[*Directory], bool) {
	if ws == nil {
		return dagql.ObjectResult[*Directory]{}, false
	}
	switch src := ws.Source().(type) {
	case *WorkspaceSourceDirectory:
		if src.Root.Self() != nil {
			return src.Root, true
		}
	case *WorkspaceSourceGitRef:
		if ws.rootfs.Self() != nil {
			return ws.rootfs, true
		}
	case *WorkspaceSourceOverlay:
		if _, local := src.Base.(*WorkspaceSourceClientLocal); local {
			// Host-backed overlays store no full tree: Changes.After is the
			// edits applied to an empty base (sparse), not host + edits.
			// Reads resolve per-call against the host instead (see
			// schema.resolveHostOverlayRootfs).
			return dagql.ObjectResult[*Directory]{}, false
		}
		if changes := src.Changes.Self(); changes != nil && changes.After.Self() != nil {
			return changes.After, true
		}
	}
	if ws.rootfs.Self() != nil {
		return ws.rootfs, true
	}
	return dagql.ObjectResult[*Directory]{}, false
}

// GitSparseTree returns the sparse tree of a Git workspace without edits.
func (ws *Workspace) GitSparseTree() (*GitSparseTree, bool) {
	src, ok := ws.Source().(*WorkspaceSourceGitRef)
	if !ok || src.Sparse == nil {
		return nil, false
	}
	return src.Sparse, true
}

// LockIdentity identifies the lock that applies to the lookups of a client served
// this workspace, as a string that is the same for two workspaces that give them
// the same lock (dagql.ReadPlanCall.WorkspaceLockIdentity). A workspace has none
// to read when it has no lock path, or is not a Git ref's: its lookups are live.
// The lock of a Git ref's workspace is the file its commit holds (see
// GitSparseTree.LockIdentity), and it fails where the lists can't say which.
// It fails for a host's workspace, whose lock is a file on the client's disk
// that no commit decides.
func (ws *Workspace) LockIdentity(ctx context.Context) (string, error) {
	switch {
	case ws != nil && ws.HostPath() != "":
		return "", errors.New("the lock is a file of the client's host")
	case ws == nil || ws.LockFile == "":
		return workspaceLockNone, nil
	}
	if _, ok := ws.Source().(*WorkspaceSourceGitRef); !ok {
		return workspaceLockNone, nil
	}
	sparse, ok := ws.GitSparseTree()
	if !ok {
		return "", errors.New("the workspace has no sparse tree to tell its lock from")
	}
	identity, ok := sparse.LockIdentity(ctx, ws.LockFile)
	if !ok {
		return "", errors.New("the sparse tree's lists do not tell which lock the workspace holds")
	}
	return identity, nil
}

// GitSparseTreeFS returns where to stat and read this workspace's tree
// without making its checkout, if it has a sparse tree.
func (ws *Workspace) GitSparseTreeFS() (*GitSparseTreeFS, bool) {
	sparse, ok := ws.GitSparseTree()
	if !ok {
		return nil, false
	}
	return &GitSparseTreeFS{Sparse: sparse, Full: ws.rootfs}, true
}

func (ws *Workspace) SourceGitRef() (dagql.Result[*GitRef], bool) {
	ref, ok := workspaceSourceGitRef(ws.Source())
	return ref, ok
}

func workspaceSourceGitRef(src WorkspaceSource) (dagql.Result[*GitRef], bool) {
	switch src := src.(type) {
	case *WorkspaceSourceGitRef:
		if src.Ref.Self() != nil {
			return src.Ref, true
		}
	case *WorkspaceSourceOverlay:
		return workspaceSourceGitRef(src.Base)
	}
	return dagql.Result[*GitRef]{}, false
}

func (ws *Workspace) OverlayChanges() (dagql.ObjectResult[*Changeset], bool) {
	overlay, ok := ws.Source().(*WorkspaceSourceOverlay)
	if !ok || overlay.Changes.Self() == nil {
		return dagql.ObjectResult[*Changeset]{}, false
	}
	return overlay.Changes, true
}

// ClientLocalBase reports whether the workspace's base source is the client's
// local git-rooted host directory. False for rootless local workspaces (which
// also carry a host path but must not read through it) and for value/git
// workspaces.
func (ws *Workspace) ClientLocalBase() bool {
	if ws == nil {
		return false
	}
	_, ok := ws.BaseSource().(*WorkspaceSourceClientLocal)
	return ok
}

// OverlayDeltaRoot returns a host-backed overlay's accumulated edits applied to
// an empty base — the changeset's After side, which never references the host
// tree — or false if this workspace has no such overlay (a pristine workspace,
// or a value/git/rootless overlay whose After is a full tree).
func (ws *Workspace) OverlayDeltaRoot() (dagql.ObjectResult[*Directory], bool) {
	if !ws.ClientLocalBase() {
		return dagql.ObjectResult[*Directory]{}, false
	}
	overlay, ok := ws.Source().(*WorkspaceSourceOverlay)
	if !ok {
		return dagql.ObjectResult[*Directory]{}, false
	}
	changes := overlay.Changes.Self()
	if changes == nil || changes.After.Self() == nil {
		return dagql.ObjectResult[*Directory]{}, false
	}
	return changes.After, true
}

// OverlayTouchedPaths returns the cumulative set of workspace-relative paths the
// overlay's edits affect, used to size the sparse diff base.
func (ws *Workspace) OverlayTouchedPaths() []string {
	overlay, ok := ws.Source().(*WorkspaceSourceOverlay)
	if !ok {
		return nil
	}
	return overlay.TouchedPaths
}

// OverlaySeededPaths returns the cumulative set of workspace-relative paths
// whose pre-existing content the overlay folded into its changeset's after
// side, which every later edit has to refresh from the base it diffs against.
func (ws *Workspace) OverlaySeededPaths() []string {
	overlay, ok := ws.Source().(*WorkspaceSourceOverlay)
	if !ok {
		return nil
	}
	return overlay.SeededPaths
}

// OverlayPathTouched reports whether the overlay's edits affect the given
// workspace-relative path, either directly or via a touched parent directory.
func (ws *Workspace) OverlayPathTouched(p string) bool {
	p = path.Clean(filepath.ToSlash(p))
	for _, touched := range ws.OverlayTouchedPaths() {
		touched = path.Clean(filepath.ToSlash(touched))
		if touched == "." || p == touched || strings.HasPrefix(p, touched+"/") {
			return true
		}
	}
	return false
}

func (ws *Workspace) BaseSource() WorkspaceSource {
	src := ws.Source()
	if overlay, ok := src.(*WorkspaceSourceOverlay); ok {
		return overlay.Base
	}
	return src
}

func (ws *Workspace) LocalSourceHostPath() (string, bool) {
	if ws == nil {
		return "", false
	}
	switch src := ws.BaseSource().(type) {
	case *WorkspaceSourceClientLocal:
		return src.HostPath, src.HostPath != ""
	case *WorkspaceSourceRootlessLocal:
		return src.HostPath, src.HostPath != ""
	default:
		return "", false
	}
}

func (ws *Workspace) ExportHostPath() (string, error) {
	if ws == nil {
		return "", fmt.Errorf("workspace is required")
	}
	switch src := ws.BaseSource().(type) {
	case *WorkspaceSourceClientLocal:
		if src.HostPath == "" {
			return "", fmt.Errorf("workspace export requires a local Git workspace")
		}
		return src.HostPath, nil
	case *WorkspaceSourceRootlessLocal:
		return "", fmt.Errorf("workspace export requires a local Git workspace")
	case *WorkspaceSourceGitRef:
		return "", fmt.Errorf("cannot export a remote Git workspace")
	case *WorkspaceSourceDirectory:
		return "", fmt.Errorf("cannot export a synthetic workspace")
	case nil:
		return "", fmt.Errorf("workspace export requires a local Git workspace")
	default:
		return "", fmt.Errorf("cannot export workspace source %T", src)
	}
}

func (ws *Workspace) IsValueWorkspace() bool {
	if ws == nil || ws.ClientID != "" {
		return false
	}
	switch ws.Source().(type) {
	case *WorkspaceSourceDirectory, *WorkspaceSourceGitRef, *WorkspaceSourceOverlay:
		return true
	default:
		return false
	}
}

// Rootfs returns the pre-fetched root filesystem directory for remote workspaces.
// Returns a zero value for local workspaces (they resolve lazily).
func (ws *Workspace) Rootfs() dagql.ObjectResult[*Directory] {
	if root, ok := ws.SourceDirectory(); ok {
		return root
	}
	return ws.rootfs
}

// SetRootfs sets the pre-fetched root filesystem (used by remote workspace setup).
func (ws *Workspace) SetRootfs(r dagql.ObjectResult[*Directory]) {
	ws.rootfs = r
}

// HostPath returns the internal host filesystem path for the workspace boundary.
// Returns empty string for remote workspaces (read-only).
func (ws *Workspace) HostPath() string {
	return ws.hostPath
}

// SetHostPath sets the internal host filesystem path.
func (ws *Workspace) SetHostPath(p string) {
	ws.hostPath = p
}

func (ws *Workspace) UserConfigKey() string {
	if ws == nil {
		return ""
	}
	return ws.userConfigKey
}

func (ws *Workspace) SetUserConfigKey(key string) {
	ws.userConfigKey = key
}

func (ws *Workspace) UserConfigOverlay() *workspacepkg.UserWorkspaceOverlay {
	if ws == nil {
		return nil
	}
	return ws.userConfigOverlay
}

func (ws *Workspace) SetUserConfigOverlay(overlay *workspacepkg.UserWorkspaceOverlay) {
	ws.userConfigOverlay = overlay
}

// WorkspaceClientModule is a module a client served beside its workspace's
// own, identified by its content.
type WorkspaceClientModule struct {
	Name   string        `json:"name"`
	Digest digest.Digest `json:"digest"`
	Main   bool          `json:"main,omitempty"`
}

func (ws *Workspace) ClientModules() []WorkspaceClientModule {
	if ws == nil {
		return nil
	}
	return ws.clientModules
}

func (ws *Workspace) SetClientModules(mods []WorkspaceClientModule) {
	ws.clientModules = mods
}

// ReadConfigFile reads the workspace config or a file it includes.
// Prefer the workspace overlay to the underlying host file.
func (ws *Workspace) ReadConfigFile(ctx context.Context, name string) ([]byte, error) {
	data, err := ws.readConfigFile(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("reading config: %w", err)
	}
	return data, nil
}

func (ws *Workspace) readConfigFile(ctx context.Context, name string) ([]byte, error) {
	if fs, ok := ws.GitSparseTreeFS(); ok {
		return fs.ReadFile(ctx, name)
	}
	if dir, ok := ws.SourceDirectory(); ok && dir.Self() != nil {
		return DirectoryReadFile(ctx, dir, name)
	}
	if ws.HostPath() == "" {
		root := ws.Rootfs()
		if root.Self() == nil {
			return nil, fmt.Errorf("workspace has no host path or rootfs")
		}
		return DirectoryReadFile(ctx, root, name)
	}
	if delta, ok := ws.OverlayDeltaRoot(); ok && ws.OverlayPathTouched(name) {
		return DirectoryReadFile(ctx, delta, name)
	}
	ctx, err := WorkspaceClientContext(ctx, ws)
	if err != nil {
		return nil, err
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return nil, fmt.Errorf("engine client: %w", err)
	}
	return bk.ReadCallerHostFile(ctx, filepath.Join(ws.HostPath(), name))
}

// ConfigEnvironment returns the environment selected for configuration reads.
func (ws *Workspace) ConfigEnvironment(ctx context.Context) (string, bool) {
	if ws != nil && ws.IsValueWorkspace() {
		return ws.SelectedEnv(), ws.SelectedEnv() != ""
	}
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err == nil && clientMetadata.WorkspaceEnv != nil && *clientMetadata.WorkspaceEnv != "" {
		return *clientMetadata.WorkspaceEnv, true
	}
	if ws != nil && ws.SelectedEnv() != "" {
		return ws.SelectedEnv(), true
	}
	return "", false
}

func (ws *Workspace) SelectedEnv() string {
	if ws == nil {
		return ""
	}
	return ws.selectedEnv
}

func (ws *Workspace) SetSelectedEnv(name string) {
	ws.selectedEnv = name
}

// ModuleClients returns the local client targets the workspace config declares
// for the module scope at modulePath, both workspace-root-relative.
func (ws *Workspace) ModuleClients(modulePath string) []string {
	if ws == nil {
		return nil
	}
	return ws.moduleClients[modulePath]
}

func (ws *Workspace) SetModuleClients(clients map[string][]string) {
	ws.moduleClients = clients
}

// MountsDir returns the directory tree holding mounted content, keyed by
// workspace-root-relative mount path, or false when the workspace has no
// mounts.
func (ws *Workspace) MountsDir() (dagql.ObjectResult[*Directory], bool) {
	if ws == nil || ws.mounts.Self() == nil {
		return dagql.ObjectResult[*Directory]{}, false
	}
	return ws.mounts, true
}

// WithMountsDir returns a copy of the workspace with its mounts tree replaced
// by newMounts and its mount points kept: an edit to content beneath the
// existing mounts.
func (ws *Workspace) WithMountsDir(newMounts dagql.ObjectResult[*Directory]) *Workspace {
	cp := ws.Clone()
	cp.mounts = newMounts
	return cp
}

// Outside returns the workspace of the files outside the project, or false when
// nothing was ever put there.
func (ws *Workspace) Outside() (dagql.ObjectResult[*Workspace], bool) {
	if ws == nil || ws.outside.Self() == nil {
		return dagql.ObjectResult[*Workspace]{}, false
	}
	return ws.outside, true
}

func (ws *Workspace) WithOutside(outside dagql.ObjectResult[*Workspace]) *Workspace {
	cp := ws.Clone()
	cp.outside = outside
	return cp
}

// ProjectRoot is where the project sits in the workspace's filesystem, or
// empty for "/".
func (ws *Workspace) ProjectRoot() string {
	if ws == nil {
		return ""
	}
	return ws.projectRoot
}

func (ws *Workspace) WithProjectRoot(root string) *Workspace {
	cp := ws.Clone()
	cp.projectRoot = root
	return cp
}

// WorkspaceAtDefaultRoot returns ws with its project at "/", as every
// workspace that crosses into or out of a module has it.
func WorkspaceAtDefaultRoot(ctx context.Context, srv *dagql.Server, ws dagql.ObjectResult[*Workspace]) (dagql.ObjectResult[*Workspace], error) {
	if ws.Self().ProjectRoot() == "" {
		return ws, nil
	}
	// No View: this is engine-internal plumbing, whatever the caller's view.
	err := srv.Select(ctx, ws, &ws, dagql.Selector{
		Field: "withRoot",
		Args:  []dagql.NamedInput{{Name: "path", Value: dagql.NewString("/")}},
	})
	return ws, err
}

// OutsideWorkspace returns the workspace of the files outside ws's project. One
// that was never written holds an empty /tmp, as any system does.
func OutsideWorkspace(ctx context.Context, srv *dagql.Server, ws *Workspace) (outside dagql.ObjectResult[*Workspace], _ error) {
	if outside, ok := ws.Outside(); ok {
		return outside, nil
	}
	err := srv.Select(ctx, srv.Root(), &outside,
		dagql.Selector{Field: "directory"},
		dagql.Selector{Field: "withNewDirectory", Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.NewString("tmp")},
			{Name: "permissions", Value: dagql.NewInt(0o777)},
		}},
		dagql.Selector{Field: "asWorkspace"},
	)
	return outside, err
}

// WorkspaceWithOutside returns ws with the given workspace of files outside
// its project.
func WorkspaceWithOutside(ctx context.Context, srv *dagql.Server, ws, outside dagql.ObjectResult[*Workspace]) (dagql.ObjectResult[*Workspace], error) {
	outsideID, err := outside.ID()
	if err != nil {
		return ws, err
	}
	err = srv.Select(ctx, ws, &ws, dagql.Selector{
		Field: "__withOutside",
		Args:  []dagql.NamedInput{{Name: "source", Value: dagql.NewID[*Workspace](outsideID)}},
	})
	return ws, err
}

// conversationWorkspace prepares a workspace to be bound to a conversation in
// place of prev. Files outside the project are the conversation's rather than
// the project's: a workspace that has none of its own, such as another
// repository's checkout, takes prev's.
func conversationWorkspace(ctx context.Context, srv *dagql.Server, prev, ws dagql.ObjectResult[*Workspace]) (dagql.ObjectResult[*Workspace], error) {
	ws, err := WorkspaceAtDefaultRoot(ctx, srv, ws)
	if err != nil {
		return ws, err
	}
	if _, has := ws.Self().Outside(); has {
		return ws, nil
	}
	outside, ok := prev.Self().Outside()
	if !ok {
		return ws, nil
	}
	return WorkspaceWithOutside(ctx, srv, ws, outside)
}

// IsMountPoint reports whether a workspace-root-relative path is exactly one
// of the workspace's mount points.
func (ws *Workspace) IsMountPoint(resolvedPath string) bool {
	if ws == nil {
		return false
	}
	_, found := slices.BinarySearch(ws.mountPoints, filepath.ToSlash(resolvedPath))
	return found
}

// WithMounted returns a copy of the workspace with the given mounted content
// tree and the workspace-root-relative path recorded as a mount point,
// keeping the mount point list sorted and deduplicated.
func (ws *Workspace) WithMounted(newMounts dagql.ObjectResult[*Directory], path string) *Workspace {
	cp := ws.Clone()
	cp.mounts = newMounts
	p := filepath.ToSlash(path)
	if i, found := slices.BinarySearch(cp.mountPoints, p); !found {
		cp.mountPoints = slices.Insert(cp.mountPoints, i, p)
	}
	return cp
}

// WithoutMountedAt returns a copy of the workspace with the given mounts tree
// and every mount point at or under the workspace-root-relative path removed.
func (ws *Workspace) WithoutMountedAt(newMounts dagql.ObjectResult[*Directory], path string) *Workspace {
	cp := ws.Clone()
	cp.mounts = newMounts
	p := filepath.ToSlash(path)
	cp.mountPoints = slices.DeleteFunc(cp.mountPoints, func(target string) bool {
		return p == "." || target == p || strings.HasPrefix(target, p+"/")
	})
	if len(cp.mountPoints) == 0 {
		cp.mounts = dagql.ObjectResult[*Directory]{}
	}
	return cp
}

// MountPoints returns the sorted workspace-root-relative mount paths.
func (ws *Workspace) MountPoints() []string {
	if ws == nil {
		return nil
	}
	return slices.Clone(ws.mountPoints)
}

// MountedPath reports whether a workspace-root-relative path is at or under
// one of the workspace's mount points.
func (ws *Workspace) MountedPath(resolvedPath string) bool {
	if ws == nil {
		return false
	}
	p := filepath.ToSlash(resolvedPath)
	for _, mp := range ws.mountPoints {
		if p == mp || strings.HasPrefix(p, mp+"/") {
			return true
		}
	}
	return false
}

// HasMountsUnder reports whether any mount point lies strictly below the given
// workspace-root-relative path.
func (ws *Workspace) HasMountsUnder(resolvedPath string) bool {
	if ws == nil || len(ws.mountPoints) == 0 {
		return false
	}
	p := filepath.ToSlash(resolvedPath)
	if p == "." || p == "" {
		return true
	}
	for _, mp := range ws.mountPoints {
		if strings.HasPrefix(mp, p+"/") {
			return true
		}
	}
	return false
}

// CompatWorkspace returns the internal compat-workspace provenance for this
// workspace. Nil means this workspace was not loaded from legacy compat mode.
func (ws *Workspace) CompatWorkspace() *workspacepkg.CompatWorkspace {
	return ws.compatWorkspace
}

// SetCompatWorkspace sets the internal compat-workspace provenance.
func (ws *Workspace) SetCompatWorkspace(compat *workspacepkg.CompatWorkspace) {
	ws.compatWorkspace = compat
}

func (*Workspace) Type() *ast.Type {
	return &ast.Type{
		NamedType: "Workspace",
		NonNull:   true,
	}
}

func (*Workspace) TypeDescription() string {
	return "A Dagger workspace detected from the current working directory or constructed from a Directory."
}

var _ dagql.PersistedObject = (*Workspace)(nil)
var _ dagql.PersistedObjectDecoder = (*Workspace)(nil)
var _ dagql.HasDependencyResults = (*Workspace)(nil)

type persistedWorkspacePayload struct {
	RootfsResultID  uint64                        `json:"rootfsResultID,omitempty"`
	MountsResultID  uint64                        `json:"mountsResultID,omitempty"`
	MountPoints     []string                      `json:"mountPoints,omitempty"`
	OutsideResultID uint64                        `json:"outsideResultID,omitempty"`
	ProjectRoot     string                        `json:"projectRoot,omitempty"`
	Source          *persistedWorkspaceSource     `json:"source,omitempty"`
	CompatWorkspace *workspacepkg.CompatWorkspace `json:"compatWorkspace,omitempty"`
	Address         string                        `json:"address,omitempty"`
	Cwd             string                        `json:"cwd,omitempty"`
	ConfigFile      string                        `json:"configFile,omitempty"`
	LockFile        string                        `json:"lockFile,omitempty"`
	ClientID        string                        `json:"clientID,omitempty"`
	HostPath        string                        `json:"hostPath,omitempty"`
	SelectedEnv     string                        `json:"selectedEnv,omitempty"`
	ModuleClients   map[string][]string           `json:"moduleClients,omitempty"`
	ClientModules   []WorkspaceClientModule       `json:"clientModules,omitempty"`

	UserConfigKey string `json:"userConfigKey,omitempty"`
	// UserConfigOverlay is encoded with EncodeUserWorkspaceOverlay, which
	// keeps setting values' types.
	UserConfigOverlay string `json:"userConfigOverlay,omitempty"`

	// Decode-only names from main's pre-workspace-selection payload.
	LegacyPath       string `json:"path,omitempty"`
	LegacyConfigPath string `json:"configPath,omitempty"`
}

type persistedWorkspaceSource struct {
	Kind                string                    `json:"kind"`
	RootResultID        uint64                    `json:"rootResultID,omitempty"`
	GitRefResultID      uint64                    `json:"gitRefResultID,omitempty"`
	SparseResultID      uint64                    `json:"sparseResultID,omitempty"`
	SparseListsResultID uint64                    `json:"sparseListsResultID,omitempty"`
	ChangesID           uint64                    `json:"changesID,omitempty"`
	TouchedPaths        []string                  `json:"touchedPaths,omitempty"`
	SeededPaths         []string                  `json:"seededPaths,omitempty"`
	HostPath            string                    `json:"hostPath,omitempty"`
	Base                *persistedWorkspaceSource `json:"base,omitempty"`
}

const (
	persistedWorkspaceSourceClientLocal = "clientLocal"
	persistedWorkspaceSourceRootless    = "rootlessLocal"
	persistedWorkspaceSourceDirectory   = "directory"
	persistedWorkspaceSourceGitRef      = "gitRef"
	persistedWorkspaceSourceOverlay     = "overlay"
)

func encodePersistedWorkspaceSource(enc *dagql.PersistEncodeContext, src WorkspaceSource) (*persistedWorkspaceSource, error) {
	switch src := src.(type) {
	case *WorkspaceSourceClientLocal:
		return &persistedWorkspaceSource{Kind: persistedWorkspaceSourceClientLocal}, nil
	case *WorkspaceSourceRootlessLocal:
		return &persistedWorkspaceSource{
			Kind:     persistedWorkspaceSourceRootless,
			HostPath: src.HostPath,
		}, nil
	case *WorkspaceSourceDirectory:
		payload := &persistedWorkspaceSource{Kind: persistedWorkspaceSourceDirectory}
		if src.Root.Self() != nil {
			rootID, err := encodePersistedObjectRef(enc, src.Root, "workspace directory source")
			if err != nil {
				return nil, err
			}
			payload.RootResultID = rootID
		}
		return payload, nil
	case *WorkspaceSourceGitRef:
		refID, err := encodePersistedObjectRef(enc, src.Ref, "workspace git ref source")
		if err != nil {
			return nil, err
		}
		payload := &persistedWorkspaceSource{
			Kind:           persistedWorkspaceSourceGitRef,
			GitRefResultID: refID,
		}
		if src.Sparse != nil && src.Sparse.Root.Self() != nil {
			sparseID, err := encodePersistedObjectRef(enc, src.Sparse.Root, "workspace sparse tree")
			if err != nil {
				return nil, err
			}
			payload.SparseResultID = sparseID
		}
		if src.Sparse != nil && src.Sparse.ListsDir.Self() != nil {
			listsID, err := encodePersistedObjectRef(enc, src.Sparse.ListsDir, "workspace sparse tree lists")
			if err != nil {
				return nil, err
			}
			payload.SparseListsResultID = listsID
		}
		return payload, nil
	case *WorkspaceSourceOverlay:
		payload := &persistedWorkspaceSource{Kind: persistedWorkspaceSourceOverlay}
		if src.Base != nil {
			base, err := encodePersistedWorkspaceSource(enc, src.Base)
			if err != nil {
				return nil, err
			}
			payload.Base = base
		}
		payload.TouchedPaths = src.TouchedPaths
		payload.SeededPaths = src.SeededPaths
		if src.Changes.Self() != nil {
			changesID, err := encodePersistedObjectRef(enc, src.Changes, "workspace overlay changes")
			if err != nil {
				return nil, err
			}
			payload.ChangesID = changesID
		}
		return payload, nil
	default:
		return nil, fmt.Errorf("encode persisted workspace source: unsupported source %T", src)
	}
}

func decodePersistedWorkspaceSource(
	ctx context.Context,
	dec *dagql.PersistDecodeContext,
	persisted *persistedWorkspaceSource,
	rootfs dagql.ObjectResult[*Directory],
	hostPath string,
) (WorkspaceSource, error) {
	if persisted == nil {
		return nil, nil
	}
	switch persisted.Kind {
	case persistedWorkspaceSourceClientLocal:
		return NewWorkspaceSourceClientLocal(hostPath), nil
	case persistedWorkspaceSourceRootless:
		rootlessHostPath := persisted.HostPath
		if rootlessHostPath == "" {
			rootlessHostPath = hostPath
		}
		return NewWorkspaceSourceRootlessLocal(rootlessHostPath), nil
	case persistedWorkspaceSourceDirectory:
		root := rootfs
		if persisted.RootResultID != 0 {
			var err error
			root, err = loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.RootResultID, "workspace directory source")
			if err != nil {
				return nil, err
			}
		}
		return NewWorkspaceSourceDirectory(root), nil
	case persistedWorkspaceSourceGitRef:
		if persisted.GitRefResultID == 0 {
			return nil, fmt.Errorf("decode persisted workspace source: gitRef missing result ID")
		}
		ref, err := loadPersistedObjectResultByResultID[*GitRef](ctx, dec, persisted.GitRefResultID, "workspace git ref source")
		if err != nil {
			return nil, err
		}
		source := &WorkspaceSourceGitRef{Ref: ref.Result}
		if persisted.SparseResultID != 0 {
			root, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.SparseResultID, "workspace sparse tree")
			if err != nil {
				return nil, err
			}
			source.Sparse = &GitSparseTree{Root: root}
			if persisted.SparseListsResultID != 0 {
				lists, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.SparseListsResultID, "workspace sparse tree lists")
				if err != nil {
					return nil, err
				}
				source.Sparse.ListsDir = lists
				source.Sparse.DemandLists(ctx, dec.Server())
			}
		}
		return source, nil
	case persistedWorkspaceSourceOverlay:
		base, err := decodePersistedWorkspaceSource(ctx, dec, persisted.Base, rootfs, hostPath)
		if err != nil {
			return nil, err
		}
		var changes dagql.ObjectResult[*Changeset]
		if persisted.ChangesID != 0 {
			changes, err = loadPersistedObjectResultByResultID[*Changeset](ctx, dec, persisted.ChangesID, "workspace overlay changes")
			if err != nil {
				return nil, err
			}
		}
		return NewWorkspaceSourceOverlay(base, persisted.TouchedPaths, persisted.SeededPaths, changes), nil
	default:
		return nil, fmt.Errorf("decode persisted workspace source: unsupported source kind %q", persisted.Kind)
	}
}

func (ws *Workspace) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	_ = ctx
	if ws == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted workspace: nil workspace")
	}

	payload := persistedWorkspacePayload{
		CompatWorkspace: ws.compatWorkspace,
		Address:         ws.Address,
		Cwd:             ws.Cwd,
		ConfigFile:      ws.ConfigFile,
		LockFile:        ws.LockFile,
		ClientID:        ws.ClientID,
		HostPath:        ws.hostPath,
		SelectedEnv:     ws.selectedEnv,
		ModuleClients:   ws.moduleClients,
		ClientModules:   ws.clientModules,

		UserConfigKey: ws.userConfigKey,
	}
	userConfigOverlay, err := workspacepkg.EncodeUserWorkspaceOverlay(ws.userConfigOverlay)
	if err != nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted workspace: %w", err)
	}
	payload.UserConfigOverlay = userConfigOverlay
	if ws.rootfs.Self() != nil {
		rootfsID, err := encodePersistedObjectRef(enc, ws.rootfs, "workspace rootfs")
		if err != nil {
			return dagql.PersistedObjectEncoding{}, err
		}
		payload.RootfsResultID = rootfsID
	}
	if ws.mounts.Self() != nil {
		mountsID, err := encodePersistedObjectRef(enc, ws.mounts, "workspace mounts")
		if err != nil {
			return dagql.PersistedObjectEncoding{}, err
		}
		payload.MountsResultID = mountsID
		payload.MountPoints = ws.mountPoints
	}
	payload.ProjectRoot = ws.projectRoot
	if ws.outside.Self() != nil {
		outsideID, err := encodePersistedObjectRef(enc, ws.outside, "workspace outside files")
		if err != nil {
			return dagql.PersistedObjectEncoding{}, err
		}
		payload.OutsideResultID = outsideID
	}
	if ws.Source() != nil {
		source, err := encodePersistedWorkspaceSource(enc, ws.Source())
		if err != nil {
			return dagql.PersistedObjectEncoding{}, err
		}
		payload.Source = source
	}

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("marshal persisted workspace payload: %w", err)
	}
	return encodePersistedObjectRawJSON(payloadBytes), nil
}

func (*Workspace) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	var persisted persistedWorkspacePayload
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted workspace payload: %w", err)
	}

	var rootfs dagql.ObjectResult[*Directory]
	if persisted.RootfsResultID != 0 {
		var err error
		rootfs, err = loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.RootfsResultID, "workspace rootfs")
		if err != nil {
			return nil, err
		}
	}

	var mounts dagql.ObjectResult[*Directory]
	if persisted.MountsResultID != 0 {
		var err error
		mounts, err = loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.MountsResultID, "workspace mounts")
		if err != nil {
			return nil, err
		}
	}

	var outside dagql.ObjectResult[*Workspace]
	if persisted.OutsideResultID != 0 {
		var err error
		outside, err = loadPersistedObjectResultByResultID[*Workspace](ctx, dec, persisted.OutsideResultID, "workspace outside files")
		if err != nil {
			return nil, err
		}
	}

	cwd := persisted.Cwd
	if cwd == "" {
		cwd = persisted.LegacyPath
	}
	configFile := persisted.ConfigFile
	if configFile == "" {
		configFile = persisted.LegacyConfigPath
	}
	lockFile := persisted.LockFile
	if lockFile == "" && configFile != "" {
		lockFile = filepath.Join(filepath.Dir(configFile), workspacepkg.LockFileName)
	}
	lockFile = workspacepkg.CanonicalLockFilePath(lockFile)

	ws := &Workspace{
		rootfs:          rootfs,
		mounts:          mounts,
		mountPoints:     persisted.MountPoints,
		outside:         outside,
		projectRoot:     persisted.ProjectRoot,
		compatWorkspace: persisted.CompatWorkspace,
		Address:         persisted.Address,
		Cwd:             cwd,
		ConfigFile:      configFile,
		LockFile:        lockFile,
		ClientID:        persisted.ClientID,
		hostPath:        persisted.HostPath,
		selectedEnv:     persisted.SelectedEnv,
		moduleClients:   persisted.ModuleClients,
		clientModules:   persisted.ClientModules,

		userConfigKey: persisted.UserConfigKey,
	}
	userConfigOverlay, err := workspacepkg.DecodeUserWorkspaceOverlay(persisted.UserConfigOverlay)
	if err != nil {
		return nil, fmt.Errorf("decode persisted workspace: %w", err)
	}
	ws.userConfigOverlay = userConfigOverlay
	if persisted.Source != nil {
		src, err := decodePersistedWorkspaceSource(ctx, dec, persisted.Source, rootfs, persisted.HostPath)
		if err != nil {
			return nil, err
		}
		ws.source = src
	}
	return ws, nil
}

func (ws *Workspace) AttachDependencyResults(
	ctx context.Context,
	_ dagql.AnyResult,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.AnyResult, error) {
	_ = ctx
	if ws == nil {
		return nil, nil
	}

	var deps []dagql.AnyResult
	if ws.rootfs.Self() != nil {
		attached, err := attach(ws.rootfs)
		if err != nil {
			return nil, fmt.Errorf("attach workspace rootfs: %w", err)
		}
		typed, ok := attached.(dagql.ObjectResult[*Directory])
		if !ok {
			return nil, fmt.Errorf("attach workspace rootfs: unexpected result %T", attached)
		}
		ws.rootfs = typed
		deps = append(deps, typed)
	}

	if ws.source != nil {
		sourceDeps, err := attachWorkspaceSource(attach, ws.source)
		if err != nil {
			return nil, err
		}
		deps = append(deps, sourceDeps...)
	}

	if ws.mounts.Self() != nil {
		attached, err := attach(ws.mounts)
		if err != nil {
			return nil, fmt.Errorf("attach workspace mounts: %w", err)
		}
		typed, ok := attached.(dagql.ObjectResult[*Directory])
		if !ok {
			return nil, fmt.Errorf("attach workspace mounts: unexpected result %T", attached)
		}
		ws.mounts = typed
		deps = append(deps, typed)
	}

	if ws.outside.Self() != nil {
		attached, err := attach(ws.outside)
		if err != nil {
			return nil, fmt.Errorf("attach workspace outside files: %w", err)
		}
		typed, ok := attached.(dagql.ObjectResult[*Workspace])
		if !ok {
			return nil, fmt.Errorf("attach workspace outside files: unexpected result %T", attached)
		}
		ws.outside = typed
		deps = append(deps, typed)
	}

	return deps, nil
}

func attachWorkspaceSource(
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
	src WorkspaceSource,
) ([]dagql.AnyResult, error) {
	switch src := src.(type) {
	case nil, *WorkspaceSourceClientLocal, *WorkspaceSourceRootlessLocal:
		return nil, nil
	case *WorkspaceSourceDirectory:
		if src.Root.Self() == nil {
			return nil, nil
		}
		attached, err := attach(src.Root)
		if err != nil {
			return nil, fmt.Errorf("attach workspace directory source: %w", err)
		}
		root, ok := attached.(dagql.ObjectResult[*Directory])
		if !ok {
			return nil, fmt.Errorf("attach workspace directory source: unexpected result %T", attached)
		}
		src.Root = root
		return []dagql.AnyResult{root}, nil
	case *WorkspaceSourceGitRef:
		if src.Ref.Self() == nil {
			return nil, nil
		}
		attached, err := attach(src.Ref)
		if err != nil {
			return nil, fmt.Errorf("attach workspace git ref source: %w", err)
		}
		var deps []dagql.AnyResult
		switch ref := attached.(type) {
		case dagql.Result[*GitRef]:
			src.Ref = ref
			deps = append(deps, ref)
		case dagql.ObjectResult[*GitRef]:
			src.Ref = ref.Result
			deps = append(deps, ref)
		default:
			return nil, fmt.Errorf("attach workspace git ref source: unexpected result %T", attached)
		}
		if src.Sparse != nil && src.Sparse.Root.Self() != nil {
			attachedRoot, err := attach(src.Sparse.Root)
			if err != nil {
				return nil, fmt.Errorf("attach workspace sparse tree: %w", err)
			}
			root, ok := attachedRoot.(dagql.ObjectResult[*Directory])
			if !ok {
				return nil, fmt.Errorf("attach workspace sparse tree: unexpected result %T", attachedRoot)
			}
			src.Sparse.Root = root
			deps = append(deps, root)
		}
		if src.Sparse != nil && src.Sparse.ListsDir.Self() != nil {
			attachedLists, err := attach(src.Sparse.ListsDir)
			if err != nil {
				return nil, fmt.Errorf("attach workspace sparse tree lists: %w", err)
			}
			lists, ok := attachedLists.(dagql.ObjectResult[*Directory])
			if !ok {
				return nil, fmt.Errorf("attach workspace sparse tree lists: unexpected result %T", attachedLists)
			}
			src.Sparse.ListsDir = lists
			deps = append(deps, lists)
		}
		return deps, nil
	case *WorkspaceSourceOverlay:
		var deps []dagql.AnyResult
		baseDeps, err := attachWorkspaceSource(attach, src.Base)
		if err != nil {
			return nil, err
		}
		deps = append(deps, baseDeps...)
		if src.Changes.Self() != nil {
			attached, err := attach(src.Changes)
			if err != nil {
				return nil, fmt.Errorf("attach workspace overlay changes: %w", err)
			}
			changes, ok := attached.(dagql.ObjectResult[*Changeset])
			if !ok {
				return nil, fmt.Errorf("attach workspace overlay changes: unexpected result %T", attached)
			}
			src.Changes = changes
			deps = append(deps, changes)
		}
		return deps, nil
	default:
		return nil, fmt.Errorf("attach workspace source: unsupported source %T", src)
	}
}

func (ws *Workspace) Clone() *Workspace {
	cp := *ws
	cp.mountPoints = slices.Clone(ws.mountPoints)
	cp.clientModules = slices.Clone(ws.clientModules)
	return &cp
}

// WorkspaceRelationKind classifies how two workspaces relate, so a caller
// swapping one for the other can decide what "what changed" should mean: a
// file diff only describes anything when the two share a base.
type WorkspaceRelationKind int

const (
	// WorkspaceRelationUnrelated: nothing ties the two workspaces together
	// (different repositories, or a synthetic directory on either side).
	WorkspaceRelationUnrelated WorkspaceRelationKind = iota
	// WorkspaceRelationSameOrigin: different bases that come from the same
	// git remote — a branch switch, a checkout of an older commit, a local
	// clone replaced by a remote ref of the same repository.
	WorkspaceRelationSameOrigin
	// WorkspaceRelationSameBase: the same underlying source, differing at
	// most in overlay edits (and cwd or mounts).
	WorkspaceRelationSameBase
)

func (k WorkspaceRelationKind) String() string {
	switch k {
	case WorkspaceRelationSameBase:
		return "same-base"
	case WorkspaceRelationSameOrigin:
		return "same-origin"
	default:
		return "unrelated"
	}
}

// WorkspaceRelation classifies next relative to prev. Overlays are stripped
// to their base on both sides: a workspace plus its own edits is SameBase
// with itself. Bases compare by what identifies them — host path (and client)
// for local checkouts, root content for directories, repository and commit
// for git refs. Anything short of that falls through to origin matching, and
// an unknown origin (see WorkspaceOrigin) matches nothing.
func WorkspaceRelation(ctx context.Context, prev, next *Workspace) WorkspaceRelationKind {
	if prev == nil || next == nil {
		return WorkspaceRelationUnrelated
	}
	if sameWorkspaceBase(ctx, prev, next) {
		return WorkspaceRelationSameBase
	}
	if origin := WorkspaceOrigin(prev); origin != "" && origin == WorkspaceOrigin(next) {
		return WorkspaceRelationSameOrigin
	}
	return WorkspaceRelationUnrelated
}

func sameWorkspaceBase(ctx context.Context, prev, next *Workspace) bool {
	switch a := prev.BaseSource().(type) {
	case *WorkspaceSourceClientLocal:
		b, ok := next.BaseSource().(*WorkspaceSourceClientLocal)
		return ok && sameLocalWorkspaceBase(prev, next, a.HostPath, b.HostPath)
	case *WorkspaceSourceRootlessLocal:
		b, ok := next.BaseSource().(*WorkspaceSourceRootlessLocal)
		return ok && sameLocalWorkspaceBase(prev, next, a.HostPath, b.HostPath)
	case *WorkspaceSourceDirectory:
		b, ok := next.BaseSource().(*WorkspaceSourceDirectory)
		return ok && sameDirectoryResult(ctx, a.Root, b.Root)
	case *WorkspaceSourceGitRef:
		b, ok := next.BaseSource().(*WorkspaceSourceGitRef)
		return ok && sameGitRefBase(a.Ref.Self(), b.Ref.Self())
	default:
		return false
	}
}

// sameLocalWorkspaceBase compares two host-backed bases. The client matters as
// much as the path: the same path on two clients is two different trees.
func sameLocalWorkspaceBase(prev, next *Workspace, prevPath, nextPath string) bool {
	if prevPath == "" {
		prevPath = prev.HostPath()
	}
	if nextPath == "" {
		nextPath = next.HostPath()
	}
	return prevPath != "" && prevPath == nextPath && prev.ClientID == next.ClientID
}

// sameDirectoryResult reports whether two directory results denote the same
// tree: by content when the cache can tell, else by result handle, else (for
// detached results) by value identity.
func sameDirectoryResult(ctx context.Context, a, b dagql.ObjectResult[*Directory]) bool {
	if a.Self() == nil || b.Self() == nil {
		return false
	}
	if aDig, err := dagql.HeldDigest(ctx, a); err == nil {
		if bDig, err := dagql.HeldDigest(ctx, b); err == nil {
			return aDig == bDig
		}
	}
	if aID, err := a.ID(); err == nil {
		if bID, err := b.ID(); err == nil {
			return stableIDDigest(aID) == stableIDDigest(bID)
		}
	}
	return a.Self() == b.Self()
}

// sameGitRefBase reports whether two git refs denote the same commit of the
// same repository. Repository URLs compare in normalized form so spellings of
// one remote match; a remote that does not normalize (a local path) compares
// verbatim rather than colliding with every other such remote.
func sameGitRefBase(a, b *GitRef) bool {
	if a == nil || b == nil || a.Ref == nil || b.Ref == nil {
		return false
	}
	if a.Ref.SHA == "" || a.Ref.SHA != b.Ref.SHA {
		return false
	}
	aURL, bURL := gitRefRepoURL(a), gitRefRepoURL(b)
	if aNorm, bNorm := workspacepkg.NormalizeGitRemote(aURL), workspacepkg.NormalizeGitRemote(bURL); aNorm != "" || bNorm != "" {
		return aNorm == bNorm
	}
	return aURL == bURL
}

func gitRefRepoURL(ref *GitRef) string {
	if ref == nil || ref.Repo.Self() == nil || !ref.Repo.Self().URL.Valid {
		return ""
	}
	return ref.Repo.Self().URL.Value.String()
}

// WorkspaceOrigin returns the normalized git remote a workspace comes from
// (the same key user-level config is matched on), or "" when unknown: a
// synthetic directory, a checkout without a usable origin, or a client that
// resolved no user-config key. Unknown origins are never treated as equal.
func WorkspaceOrigin(ws *Workspace) string {
	if ws == nil {
		return ""
	}
	if ref, ok := ws.SourceGitRef(); ok {
		return workspacepkg.NormalizeGitRemote(gitRefRepoURL(ref.Self()))
	}
	return ws.UserConfigKey()
}

// WorkspaceIdentity describes where a workspace comes from in terms a reader
// can act on, for notices about a workspace being swapped out.
type WorkspaceIdentity struct {
	// Address is the workspace's canonical address: file:// for local
	// checkouts, a git address for remote ones, or an opaque digest-based
	// identity for synthetic workspaces.
	Address string
	// Origin is the normalized git remote (see WorkspaceOrigin), or "".
	Origin string
	// Repo is the raw repository URL when the workspace is a git ref, kept
	// for remotes that have no normalized form (local paths).
	Repo string
	// SHA is the commit the workspace was built from, when known.
	SHA string
	// Ref is the short branch or tag name the commit was resolved from, when
	// it was not requested by bare SHA.
	Ref string
}

// DescribeWorkspace returns the identity of a workspace from what the
// workspace value itself carries; it makes no calls. Local checkouts get no
// SHA here — see WorkspaceIdentity.WithGitRef for filling one in from
// Workspace.git.head.
func DescribeWorkspace(ws *Workspace) WorkspaceIdentity {
	if ws == nil {
		return WorkspaceIdentity{}
	}
	id := WorkspaceIdentity{
		Address: ws.Address,
		Origin:  WorkspaceOrigin(ws),
	}
	if ref, ok := ws.SourceGitRef(); ok {
		id = id.WithGitRef(ref.Self())
	}
	return id
}

// WithGitRef fills in the repository, commit and ref name from a git ref,
// e.g. the checkout's HEAD for a local workspace.
func (id WorkspaceIdentity) WithGitRef(ref *GitRef) WorkspaceIdentity {
	if ref == nil {
		return id
	}
	if url := gitRefRepoURL(ref); url != "" {
		id.Repo = url
		if id.Origin == "" {
			id.Origin = workspacepkg.NormalizeGitRemote(url)
		}
	}
	if ref.Ref != nil {
		id.SHA = ref.Ref.SHA
		id.Ref = ""
		if ref.Ref.Name != "" && !gitutil.IsCommitSHA(ref.Ref.Name) {
			id.Ref = ref.Ref.ShortName()
		}
	}
	return id
}

// Location names the repository or place the workspace comes from, without
// its revision: the origin when known, else the raw repository URL, else the
// address.
func (id WorkspaceIdentity) Location() string {
	switch {
	case id.Origin != "":
		return id.Origin
	case id.Repo != "":
		return id.Repo
	case id.Address != "":
		return id.Address
	default:
		return "(unknown)"
	}
}

// Revision renders the commit and ref name, e.g. "@abc123 (main)", or "" when
// no commit is known.
func (id WorkspaceIdentity) Revision() string {
	if id.SHA == "" {
		return ""
	}
	if id.Ref != "" {
		return fmt.Sprintf("@%s (%s)", id.SHA, id.Ref)
	}
	return "@" + id.SHA
}

// String renders the full identity: the location, the revision when known,
// and the address when it adds information (a local path alongside its
// origin).
func (id WorkspaceIdentity) String() string {
	out := id.Location()
	if rev := id.Revision(); rev != "" {
		out += " " + rev
	}
	if id.Address != "" && id.Address != id.Location() {
		out += " [" + id.Address + "]"
	}
	return out
}

// WorkspaceGit represents the git state associated with a workspace.
type WorkspaceGit struct {
	Workspace dagql.ObjectResult[*Workspace]
}

var _ dagql.HasDependencyResults = (*WorkspaceGit)(nil)

func (*WorkspaceGit) Type() *ast.Type {
	return &ast.Type{
		NamedType: "WorkspaceGit",
		NonNull:   true,
	}
}

func (*WorkspaceGit) TypeDescription() string {
	return "Local git state for a workspace."
}

func (wg *WorkspaceGit) AttachDependencyResults(
	ctx context.Context,
	_ dagql.AnyResult,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.AnyResult, error) {
	if wg == nil || wg.Workspace.Self() == nil {
		return nil, nil
	}
	attached, err := attach(wg.Workspace)
	if err != nil {
		return nil, fmt.Errorf("attach workspace git workspace: %w", err)
	}
	typed, ok := attached.(dagql.ObjectResult[*Workspace])
	if !ok {
		return nil, fmt.Errorf("attach workspace git workspace: unexpected result %T", attached)
	}
	wg.Workspace = typed
	return []dagql.AnyResult{typed}, nil
}

var (
	_ dagql.PersistedObject        = (*WorkspaceGit)(nil)
	_ dagql.PersistedObjectDecoder = (*WorkspaceGit)(nil)
)

// persistedWorkspaceGitPayload is the on-disk encoding of a WorkspaceGit. Its
// only state is a reference to the Workspace it wraps, which is itself
// persistable, so persistence reduces to encoding that one ref.
type persistedWorkspaceGitPayload struct {
	WorkspaceResultID uint64 `json:"workspaceResultID,omitempty"`
}

func (wg *WorkspaceGit) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	_ = ctx
	if wg == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted workspace git: nil workspace git")
	}
	var payload persistedWorkspaceGitPayload
	if wg.Workspace.Self() != nil {
		wsID, err := encodePersistedObjectRef(enc, wg.Workspace, "workspace git workspace")
		if err != nil {
			return dagql.PersistedObjectEncoding{}, err
		}
		payload.WorkspaceResultID = wsID
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("marshal persisted workspace git payload: %w", err)
	}
	return encodePersistedObjectRawJSON(payloadBytes), nil
}

func (*WorkspaceGit) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	var persisted persistedWorkspaceGitPayload
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted workspace git payload: %w", err)
	}
	wg := &WorkspaceGit{}
	if persisted.WorkspaceResultID != 0 {
		ws, err := loadPersistedObjectResultByResultID[*Workspace](ctx, dec, persisted.WorkspaceResultID, "workspace git workspace")
		if err != nil {
			return nil, err
		}
		wg.Workspace = ws
	}
	return wg, nil
}
