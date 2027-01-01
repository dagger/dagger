package schema

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"github.com/dagger/dagger/engine/client/pathutil"
	"github.com/dagger/dagger/internal/buildkit/util/contentutil"
	telemetry "github.com/dagger/otel-go"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"go.opentelemetry.io/otel/attribute"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/dagger/dagger/engine/filesync"
	gitsession "github.com/dagger/dagger/engine/session/git"
	"github.com/dagger/dagger/engine/slog"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/dagger/dagger/util/hashutil"
)

type hostSchema struct{}

// inertCallerInput gives a client without a host of its own (an in-engine
// SDK client, such as the one evaluating an agent's DangEval snippet; see
// engine.ClientMetadata.InertAttachables) a cache key of its own, and every
// other client the same empty one.
//
// Host.service is shared per session and caller module, and
// core.CachePerCallerModule is "mainClient" for the CLI and a module-less
// snippet alike: without this, the snippet's Host.service would be the
// CLI's cached result, whose tunnel goes through the CLI's host, and the
// snippet would reach the CLI's network unasked, never running the resolver
// that asks the owner (see Server.AuthorizeHostNetwork).
var inertCallerInput = dagql.ImplicitInput{
	Name: "cacheInertCaller",
	Resolver: func(ctx context.Context, _ map[string]dagql.Input) (dagql.Input, error) {
		clientMD, err := engine.ClientMetadataFromContext(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get client metadata: %w", err)
		}
		if !clientMD.InertAttachables {
			return dagql.NewString(""), nil
		}
		return dagql.NewString(clientMD.ClientID), nil
	},
}

var _ SchemaResolvers = &hostSchema{}

func (s *hostSchema) Install(srv *dagql.Server) {
	dagql.Fields[*core.Query]{
		dagql.Func("host", func(ctx context.Context, parent *core.Query, args struct{}) (*core.Host, error) {
			return parent.NewHost(), nil
		}).FollowsFromInputs().Doc(`Queries the host environment.`),

		dagql.NodeFunc("__bundledDirectory", s.bundledDirectory).
			Doc("The directory with this content digest that the engine image's entries hold, such as a built-in SDK's files. Fails when the image ships none: no other result answers, since a content digest is not a secret."),

		dagql.NodeFunc("_engineImageBundle", s.engineImageBundle).
			View(AfterVersion("v1.0.0-beta.26")).
			Doc("The entries of results, exported for an engine image to ship: a directory's or file's snapshot, a container's image config and filesystem, and a Git module source's checkout. Returns the bundle an engine built from the image merges at start, and its blobs. Called by the engine image's build.").
			Args(
				dagql.Arg("results").Doc("The results to export."),
				dagql.Arg("sourceDateEpoch").Doc(
					`Clamp the times of every entry of the blobs to this time, so that the same files make the same blobs whenever they were written.`,
					`Formatted in seconds following Unix epoch, as Container.publish's sourceDateEpoch.`),
			),
	}.Install(srv)

	dagql.Fields[*core.Host]{
		dagql.NodeFunc("directory", s.directory).
			NotReplayable("Reads a directory from the originating client").
			WithInput(dagql.RequestedCacheInput("noCache")).World(dagql.WorldUnverifiable).
			ReadsOwnWork(core.ReadsOwnContainer).
			Doc(`Accesses a directory on the host.`).
			Args(
				dagql.Arg("path").Doc(`Location of the directory to access (e.g., ".").`),
				dagql.Arg("exclude").Doc(`Exclude artifacts that match the given pattern (e.g., ["node_modules/", ".git*"]).`),
				dagql.Arg("include").Doc(`Include only artifacts that match the given pattern (e.g., ["app/", "package.*"]).`),
				dagql.Arg("noCache").Doc(`If true, the directory will always be reloaded from the host.`),
				dagql.Arg("gitignore").Doc(`Apply .gitignore filter rules inside the directory`),
			),

		dagql.NodeFunc("file", s.file).
			NotReplayable("Reads a file from the originating client").
			WithInput(dagql.RequestedCacheInput("noCache")).World(dagql.WorldUnverifiable).
			ReadsOwnWork(core.ReadsOwnContainer).
			Doc(`Accesses a file on the host.`).
			Args(
				dagql.Arg("path").Doc(`Location of the file to retrieve (e.g., "README.md").`),
				dagql.Arg("noCache").Doc(`If true, the file will always be reloaded from the host.`),
			),

		dagql.NodeFunc("findUp", s.findUp).
			WithInput(dagql.RequestedCacheInput("noCache")).World(dagql.WorldUnverifiable).
			ReadsOwnWork(core.ReadsOwnContainer).
			Doc(`Search for a file or directory by walking up the tree from system workdir. Return its relative path. If no match, return null`).
			Args(
				dagql.Arg("name").Doc(`name of the file or directory to search for`),
			),

		dagql.NodeFunc("unixSocket", s.socket).
			NotReplayable("Uses a socket on the originating client").
			WithInput(dagql.PerClientInput).World(dagql.WorldNeutral).
			Doc(`Accesses a Unix socket on the host.`).
			Args(
				dagql.Arg("path").Doc(`Location of the Unix socket (e.g., "/var/run/docker.sock").`),
			),

		dagql.NodeFunc("_sshAuthSocket", s.sshAuthSocket).
			WithInput(dagql.PerCallInput).World(dagql.WorldNeutral).
			Doc(`Accesses the SSH auth socket on the host and returns a socket scoped to SSH identities.`).
			Args(
				dagql.Arg("source").Doc(`Optional source socket to scope. If not set, uses the caller's SSH_AUTH_SOCK.`),
				dagql.Arg("remote").Doc(`The remote the socket authenticates to, if known. A caller without an SSH agent of its own, on an agent's behalf, asks its owner to lend theirs, prepared for this remote when the owner has no SSH_AUTH_SOCK.`),
			),

		dagql.Func("tunnel", s.tunnelEndpoints).FollowsFromInputs().
			View(AfterVersion(engine.ServiceEndpointsVersion)).
			WithInput(dagql.PerClientInput).World(dagql.WorldNeutral).
			Doc(`Make the TCP endpoints of a service available on the host, at their TCP ports.`,
				`The tunnel listens on 127.0.0.1 by default. Port 0 selects a free host port.`,
				`It fails for an endpoint at the forward level IP. It skips UDP endpoints.`).
			Args(
				dagql.Arg("service").Doc(`The service.`),
				dagql.Arg("allInterfaces").Doc(`Listen on all host interfaces (0.0.0.0). Other machines can then connect to the TCP endpoints.`),
			),

		dagql.Func("tunnel", s.tunnel).FollowsFromInputs().
			View(BeforeVersion(engine.ServiceEndpointsVersion)).
			WithInput(dagql.PerClientInput).World(dagql.WorldNeutral).
			Doc(`Creates a tunnel that forwards traffic from the host to a service.`).
			Args(
				dagql.Arg("service").Doc(`Service to send traffic from the tunnel.`),
				dagql.Arg("native").Doc(
					`Map each service port to the same port on the host, as if the service were running natively.`,
					`Note: enabling may result in port conflicts.`),
				dagql.Arg("ports").Doc(
					`Configure explicit port forwarding rules for the tunnel.`,
					`If a port's frontend is unspecified or 0, a random port will be chosen
					by the host.`,
					`If no ports are given, all of the service's ports are forwarded. If
					native is true, each port maps to the same port on the host. If native
					is false, each port maps to a random port chosen by the host.`,
					`If ports are given and native is true, the ports are additive.`),
			),

		dagql.NodeFunc("service", s.service).
			WithInput(dagql.PerSessionInput).World(dagql.WorldNeutral). // host services shouldn't cross sessions
			WithInput(core.CachePerCallerModule).                       // services should be shared from different function calls in a module
			WithInput(inertCallerInput).                                // but never with a client that has no host of its own
			Doc(`Creates a service that forwards traffic to a specified address via the host.`).
			Args(
				dagql.Arg("ports").Doc(
					`Ports to expose via the service, forwarding through the host network.`,
					`If a port's frontend is unspecified or 0, it defaults to the same as
				the backend port.`,
					`An empty set of ports is not valid; an error will be returned.`),
				dagql.Arg("host").Doc(`Upstream host to forward traffic to.`),
			),

		dagql.NodeFunc("containerImage", s.containerImage).
			WithInput(dagql.PerClientInput).World(dagql.WorldUnverifiable).
			Doc(`Accesses a container image on the host.`).
			Args(
				dagql.Arg("name").Doc(`Name of the image to access.`),
			),

		dagql.NodeFunc("__gitDir", s.gitDir).
			NotReplayable("Reconstructs a Git checkout from the originating client").
			WithInput(hostGitCheckoutInput).
			IsPersistable().
			Doc(`(Internal-only) A canonical .git directory for the client checkout at path, reconstructed from the client's own git pack.`,
				`The engine never interprets a host checkout's raw git layout (worktree/submodule pointer files, commondirs, separate git dirs): the client's own git packs the repository and the engine rebuilds a standalone .git from the pack.`,
				`The reconstruction is shared by every client of the same host, and kept across sessions, until the checkout's refs move. A new state is built from the last one, from only the objects the checkout gained.`).
			Args(
				dagql.Arg("path").Doc(`Absolute host path of the client checkout to reconstruct a .git directory for.`),
				dagql.Arg("stateDigest").Doc(`Digest of the checkout's ref state. The pack must match it.`),
			),
		dagql.NodeFunc("__describedGitDir", s.describedGitDir).
			NotReplayable("Reconstructs a Git checkout from the originating client").
			WithInput(hostGitCheckoutInput).
			IsPersistable().
			Doc(`(Internal-only) The __gitDir directory of a client checkout in a state that its client described (see __gitCheckoutMetadata), once the checkout has left that state too.`,
				`The client then packs the checkout as it was, by its own description, for as long as its repository holds what the state named. Nothing that the checkout gained since is part of the directory.`).
			Args(
				dagql.Arg("path").Doc(`Absolute host path of the client checkout to reconstruct a .git directory for.`),
				dagql.Arg("stateDigest").Doc(`Digest of the checkout's ref state.`),
			),
		dagql.NodeFunc("__gitTrees", s.gitTrees).
			NotReplayable("Reconstructs the trees of a Git checkout from the originating client").
			WithInput(hostGitCheckoutInput).
			IsPersistable().
			Doc(`(Internal-only) A scoped .git directory for the client checkout at path: the trees of its HEAD and of the named commits, and none of their history.`,
				`The client's own git packs only those trees. A partial clone fetches just their blobs from its promisor remote, in one request, where the whole checkout would fetch the blobs of its entire history.`,
				`The directory is shallow at every commit it holds, and its only ref is the branch HEAD is on. It is kept per list of commits, and never serves as the base of a later __gitDir reconstruction.`).
			Args(
				dagql.Arg("path").Doc(`Absolute host path of the client checkout.`),
				dagql.Arg("stateDigest").Doc(`Digest of the checkout's ref state. The pack must match it.`),
				dagql.Arg("commits").Doc(`Full names of the commits, besides HEAD, whose trees are packed: sorted, without repeats.`),
			),
		dagql.NodeFunc("__gitCheckoutMetadata", s.gitCheckoutMetadata).
			NotReplayable("Reads a Git checkout's state from the originating client").
			WithInput(hostGitCheckoutInput).
			IsPersistable().
			Doc(`(Internal-only) What the client says of its checkout at path: its HEAD and HEAD commit, refs, remotes and shallow boundary, as an encoded CheckoutMetadata message.`,
				`The client reads it without packing the checkout. A read that needs the objects its refs lead to gets them from __gitDir, by the same digest.`,
				`It is shared and kept as __gitDir is: a checkout is described once for each state it is in.`).
			Args(
				dagql.Arg("path").Doc(`Absolute host path of the client checkout.`),
				dagql.Arg("stateDigest").Doc(`Digest of the checkout's ref state. The checkout must still be in it.`),
			),
		dagql.NodeFunc("__glob", s.glob).
			WithInput(dagql.PerClientInput).World(dagql.WorldExternal).
			Doc(`(Internal-only) The paths under path on the client's host that match pattern.`,
				`Cached per client, like directory: callers reading a workspace on a client's host select it as that client, so every module call shares one walk per pattern.`).
			Args(
				dagql.Arg("path").Doc(`Absolute host path to match under.`),
				dagql.Arg("pattern").Doc(`Pattern to match, relative to path.`),
			),
		dagql.NodeFunc("__gitCheckoutPin", s.gitCheckoutPin).
			NotReplayable("Reads a Git checkout's state from the originating client").
			WithInput(dagql.PerClientInput).World(dagql.WorldExternal).
			Doc(`(Internal-only) The ref state of the client checkout at path, read once per token: a session's stable view of a checkout that may move.`,
				`Reading it also reads that state from the client: its .git directory (see __gitDir), with commits its scoped .git directory (see __gitTrees), or with metadata only what the client says of it (see __gitCheckoutMetadata).`).
			Args(
				dagql.Arg("path").Doc(`Absolute host path of the client checkout.`),
				dagql.Arg("token").Doc(`Selects the pin. A new token reads the checkout's live state again.`),
				dagql.Arg("commits").Doc(`Reconstruct the scoped .git directory of the trees of HEAD and of these commits, not the whole checkout's. A pin is kept per list of commits.`),
				dagql.Arg("metadata").Doc(`Read what the client says of the checkout, and reconstruct nothing. Its pin is kept apart from those of reconstructions.`),
			),
	}.Install(srv)
}

type bundledDirectoryArgs struct {
	Digest string `doc:"The directory's content digest."`
}

func (s *hostSchema) bundledDirectory(ctx context.Context, parent dagql.ObjectResult[*core.Query], args bundledDirectoryArgs) (inst dagql.ObjectResult[*core.Directory], err error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get current dagql server: %w", err)
	}
	dgst, err := digest.Parse(args.Digest)
	if err != nil {
		return inst, fmt.Errorf("bundled directory digest: %w", err)
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return inst, err
	}
	number, err := cache.ImageEntryByContent(dgst, (&core.Directory{}).Type().Name())
	if err != nil {
		return inst, fmt.Errorf("bundled directory: %w", err)
	}
	return dagql.NewID[*core.Directory](call.NewEngineResultID(number, call.NewType((&core.Directory{}).Type()))).Load(ctx, srv)
}

type hostDirectoryArgs struct {
	Path string

	core.CopyFilter
	HostDirCacheConfig

	GitIgnoreRoot      string   `internal:"true" default:""`
	GitIgnoreOverrides string   `internal:"true" default:""`
	FollowPaths        []string `internal:"true" default:"[]"`
	Gitignore          bool     `default:"false"`
}

//nolint:gocyclo // intrinsically long state machine; refactoring would hurt clarity
func (s *hostSchema) directory(ctx context.Context, host dagql.ObjectResult[*core.Host], args hostDirectoryArgs) (inst dagql.ObjectResult[*core.Directory], err error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get current dagql server: %w", err)
	}

	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get current query: %w", err)
	}

	bk, err := query.Engine(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get engine client: %w", err)
	}

	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get client metadata: %w", err)
	}

	copyPath := path.Clean(args.Path)
	initialAbsCopyPath, err := bk.AbsPath(ctx, copyPath)
	if err != nil {
		return inst, fmt.Errorf("failed to get host absolute path for %s: %w", copyPath, err)
	}

	// Relpath is the actual path the user wants to copy, relative to the absRootCopyPath.
	// If `args.GitIgnore` is set, absRootCopyPath changes to the .git directory location
	// so we can load .gitignore patterns from there.
	// Then we copy everything from relPathFromRoot which is the actual path the caller
	// wants to copy.
	absRootCopyPath := initialAbsCopyPath
	relPathFromRoot := "."

	if args.Gitignore {
		// If `args.GitIgnoreRoot` is set, we use it as the root to load .gitignores
		// patterns from.
		// Otherwise, we search for a .git directory to be the new root.
		if args.GitIgnoreRoot != "" {
			gitRootPath := args.GitIgnoreRoot
			absRootCopyPath, err = bk.AbsPath(ctx, gitRootPath)
			if err != nil {
				return inst, fmt.Errorf("failed to get absolute path from git ignore root %s: %w", gitRootPath, err)
			}
		} else {
			dotGitPath, found, err := host.Self().FindUp(ctx, core.NewCallerStatFS(bk), initialAbsCopyPath, ".git")
			if err != nil {
				return inst, fmt.Errorf("failed to find up .git: %w", err)
			}
			if found {
				absRootCopyPath = dotGitPath
			}
		}

		// Compute the relative path to know what the caller actually wants to copy.
		relPathFromRoot, err = filepath.Rel(absRootCopyPath, initialAbsCopyPath)
		if err != nil {
			return inst, fmt.Errorf("failed to get relative path from %q: %w", initialAbsCopyPath, err)
		}
	}

	// If relPathFromRoot is different from the rootCopyPath, we include everything
	// inside the relPathFromRoot directory by default.
	includePatterns := make([]string, 0, 1+len(args.Include))
	if relPathFromRoot != "." {
		includePatterns = append(includePatterns, "!*", relPathFromRoot)
	}
	for _, include := range args.Include {
		include, negative := strings.CutPrefix(include, "!")
		if !filepath.IsLocal(include) {
			continue
		}
		include = filepath.Join(relPathFromRoot, include)
		if include == "." {
			// we were told to include the directory itself, but include
			// filters seem to ignore ".", so we replace it with the intention
			// of "*"
			include = "*"
		}
		if negative {
			include = "!" + include
		}
		includePatterns = append(includePatterns, include)
	}

	excludePatterns := make([]string, 0, len(args.Exclude))
	for _, exclude := range args.Exclude {
		exclude, negative := strings.CutPrefix(exclude, "!")
		if !filepath.IsLocal(exclude) {
			continue
		}
		exclude = filepath.Join(relPathFromRoot, exclude)
		if exclude == "." {
			// we were told to exclude the directory itself, but exclude
			// filters seem to ignore ".", so we replace it with the intention
			// of "*"
			exclude = "*"
		}
		if negative {
			exclude = "!" + exclude
		}
		excludePatterns = append(excludePatterns, exclude)
	}

	// Exclude the lockfile to avoid cache busts from automatic writes. Where the client's
	// workspace is on the host says which file that is, and no commit decides it.
	ws, err := query.CurrentWorkspace(dagql.WithoutReadState(ctx))
	if err != nil && !errors.Is(err, core.ErrNoCurrentWorkspace) {
		return inst, fmt.Errorf("failed to get current workspace: %w", err)
	}
	if lockExclude, ok := workspaceLockExcludePattern(ws, clientMetadata.ClientID, absRootCopyPath, initialAbsCopyPath); ok {
		explicitlyIncluded := false
		for _, include := range includePatterns {
			explicitlyIncluded = explicitlyIncluded || include == lockExclude
		}
		if !explicitlyIncluded {
			excludePatterns = append(excludePatterns, lockExclude)
		}
	}

	followPaths := make([]string, 0, len(args.FollowPaths))
	for _, followPath := range args.FollowPaths {
		if !filepath.IsLocal(followPath) {
			continue
		}
		followPaths = append(followPaths, filepath.Join(relPathFromRoot, followPath))
	}

	snapshotOpts := filesync.SnapshotOpts{
		IncludePatterns: includePatterns,
		ExcludePatterns: excludePatterns,
		FollowPaths:     followPaths,
		GitIgnore:       args.Gitignore,
		RelativePath:    relPathFromRoot,
	}
	if args.GitIgnoreOverrides != "" {
		if err := json.Unmarshal([]byte(args.GitIgnoreOverrides), &snapshotOpts.GitIgnoreOverrides); err != nil {
			return inst, fmt.Errorf("decode ignore rule overrides: %w", err)
		}
	}
	if args.NoCache {
		snapshotOpts.CacheBuster = rand.Text()
	}

	callerConn, _, err := query.SpecificClientAttachableConn(ctx, clientMetadata.ClientID, core.SpecificClientAttachableConnOpts{})
	if err != nil {
		return inst, fmt.Errorf("failed to get caller attachable conn: %w", err)
	}
	drive := pathutil.GetDrive(absRootCopyPath)

	var mirror *core.ClientFilesyncMirror
	var releaseEphemeralMirror func(context.Context) error
	if clientMetadata.ClientStableID != "" {
		var persistedMirror dagql.ObjectResult[*core.ClientFilesyncMirror]
		if err := srv.Select(ctx, srv.Root(), &persistedMirror, dagql.Selector{
			Field: "_clientFilesyncMirror",
			Args: []dagql.NamedInput{
				{Name: "stableClientID", Value: dagql.String(clientMetadata.ClientStableID)},
				{Name: "drive", Value: dagql.String(drive)},
			},
		}); err != nil {
			return inst, fmt.Errorf("failed to load client filesync mirror: %w", err)
		}
		if err := core.EnsureBackingSnapshot(ctx, persistedMirror); err != nil {
			return inst, fmt.Errorf("failed to create client filesync mirror: %w", err)
		}
		mirror = persistedMirror.Self()
	} else {
		mirror = core.NewEphemeralClientFilesyncMirror(drive)
		if err := mirror.EnsureCreated(ctx, query); err != nil {
			return inst, fmt.Errorf("failed to create ephemeral client filesync mirror: %w", err)
		}
		releaseEphemeralMirror = mirror.OnRelease
		defer func() {
			if releaseErr := releaseEphemeralMirror(context.WithoutCancel(ctx)); releaseErr != nil {
				err = errors.Join(err, fmt.Errorf("release ephemeral client filesync mirror: %w", releaseErr))
			}
		}()
	}

	snapshotCtx, input := filesyncTransfer(ctx, query, clientMetadata.ClientID, enginetel.StartWorkloadInput)
	ref, contentDgst, err := mirror.Snapshot(snapshotCtx, query, callerConn, absRootCopyPath, snapshotOpts)
	input.End(contentDgst.String(), err)
	if err != nil {
		return inst, fmt.Errorf("failed to get snapshot: %w", err)
	}
	dagql.TraceEGraphDebug(ctx, "host_directory_snapshot", "phase", "runtime", "path", args.Path, "abs_root_copy_path", absRootCopyPath, "relative_path_from_root", relPathFromRoot, "no_cache", args.NoCache, "cache_buster", snapshotOpts.CacheBuster != "", "content_digest", contentDgst, "snapshot_ref_id", ref.SnapshotID(), "include_patterns", includePatterns, "exclude_patterns", excludePatterns, "follow_paths", followPaths, "gitignore", args.Gitignore)

	dir := &core.Directory{
		Platform: query.Platform(),
		Dir:      new(core.LazyAccessor[string, *core.Directory]),
		Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]),
	}
	dir.SetPath("/")
	dir.SetSnapshot(ref)

	inst, err = dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
	if err != nil {
		_ = dir.OnRelease(context.WithoutCancel(ctx))
		return inst, fmt.Errorf("failed to create directory result: %w", err)
	}
	inst, err = inst.WithContentDigest(ctx, contentDgst)
	if err != nil {
		_ = dir.OnRelease(context.WithoutCancel(ctx))
		return inst, err
	}

	return inst, nil
}

func workspaceLockExcludePattern(ws *core.Workspace, clientID, snapshotRoot, snapshotPath string) (string, bool) {
	if ws == nil || ws.HostPath() == "" || ws.ClientID == "" || ws.ClientID != clientID {
		return "", false
	}
	if ws.LockFile == "" {
		return "", false
	}

	workspacePath := filepath.Clean(ws.HostPath())
	relWorkspaceFromSnapshot, err := filepath.Rel(filepath.Clean(snapshotPath), workspacePath)
	if err != nil || !filepath.IsLocal(relWorkspaceFromSnapshot) {
		return "", false
	}

	lockPath, err := workspaceHostPath(ws, ws.LockFile)
	if err != nil {
		return "", false
	}
	relLockFromRoot, err := filepath.Rel(filepath.Clean(snapshotRoot), filepath.Clean(lockPath))
	if err != nil || !filepath.IsLocal(relLockFromRoot) {
		return "", false
	}

	return relLockFromRoot, true
}

type hostSocketArgs struct {
	Path string
}

func (s *hostSchema) socket(ctx context.Context, host dagql.ObjectResult[*core.Host], args hostSocketArgs) (inst dagql.Result[*core.Socket], err error) {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return inst, err
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dagql cache: %w", err)
	}
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get client metadata: %w", err)
	}

	// Ask whose host the socket is forwarded from before minting it: a
	// client without a host of its own is refused, unless an agent drives
	// it and its owner approves (see Server.AuthorizeHostSocket).
	//
	// The handle, and so the digest of every exec it is mounted in, is
	// derived from the path alone, the same for every non-module client of
	// every session on the engine: minted unasked, a guessed path would
	// answer the agent's exec with the user's own cached results of the same
	// recipe (e.g. `docker ps` over docker.sock) without ever connecting.
	source := clientMetadata.ClientID
	owner, err := query.AuthorizeHostSocket(ctx, args.Path)
	if err != nil {
		return inst, err
	}
	if owner != nil {
		source = owner.ClientID
	}

	concreteVal := &core.Socket{
		Kind:           core.SocketKindUnixOpaque,
		URLVal:         (&url.URL{Scheme: "unix", Path: args.Path}).String(),
		SourceClientID: source,
	}

	handleOver := func(digests dagql.InputDigests) (dagql.SessionResourceHandle, error) {
		handle, err := core.HostUnixSocketHandle(ctx, digests, query, args.Path)
		if err != nil {
			return "", fmt.Errorf("failed to derive unix socket handle: %w", err)
		}
		if handle == "" {
			return "", fmt.Errorf("failed to derive unix socket handle")
		}
		if owner != nil {
			// An approval lends the owner's socket now, to this client: not the
			// owner's results cached under its own handle, from this or any
			// other session, which the owner was not asked about. The approved
			// socket gets a handle of its own, unguessable and per client.
			handle = dagql.SessionResourceHandle(hashutil.HashStrings(string(handle), "owner-approved", clientMetadata.ClientID))
		}
		return handle, nil
	}
	handle, err := handleOver(new(dagql.HeldDigests))
	if err != nil {
		return inst, err
	}

	handleVal := &core.Socket{
		Kind:   core.SocketKindUnixOpaque,
		Handle: handle,
	}
	inst, err = dagql.NewResultForCurrentCall(ctx, handleVal)
	if err != nil {
		return inst, fmt.Errorf("failed to create unix socket handle result: %w", err)
	}
	inst, err = inst.WithDigestOver(ctx, func(digests dagql.InputDigests) (digest.Digest, error) {
		handle, err := handleOver(digests)
		return digest.Digest(handle), err
	})
	if err != nil {
		return inst, err
	}
	inst, err = inst.WithSessionResourceHandle(ctx, handle)
	if err != nil {
		return inst, err
	}

	if err := cache.BindSessionResource(ctx, clientMetadata.SessionID, clientMetadata.ClientID, handle, concreteVal); err != nil {
		return inst, err
	}

	return inst, nil
}

type hostSSHAuthSocketArgs struct {
	Source dagql.Optional[core.SocketID] `name:"source"`
	// Remote is what the agent authenticates to, when the caller knows it:
	// an owner without SSH_AUTH_SOCK prepares an agent for it (see
	// ownerSSHAuthSocketPath), and errors name it. The owner's question does
	// not: the grant is not scoped to one remote.
	Remote dagql.Optional[dagql.String] `name:"remote"`
}

// ownerSSHAuthSocketPath is the SSH agent of the trusted client that approved
// lending it (see Server.AuthorizeSSHAgent): its SSH_AUTH_SOCK, or else one
// it prepares (through prepare, with the owner's metadata) for the
// authorization's remote: the caller's, or the SSH origin of the owner's
// checkout, which the server reads from the owner's client, as the caller has
// no checkout of its own.
//
// The remote selects keys; it does not scope the grant, which is one per
// owner for any remote. The owner's CLI prepares an agent per remote so that
// `ssh -G <host>` picks up the host's own IdentityFile and IdentityAgent
// settings (1Password, Secretive, per-host keys); that the forwarded socket
// then only signs with that host's keys is a side effect, not a boundary.
func ownerSSHAuthSocketPath(ctx context.Context, auth *core.SSHAgentAuthorization, prepare func(ctx context.Context, remote string) (string, error)) (string, error) {
	if auth.Owner.SSHAuthSocketPath != "" {
		return auth.Owner.SSHAuthSocketPath, nil
	}
	if auth.Remote == "" {
		return "", errors.New("using your SSH keys: the owning client has no SSH_AUTH_SOCK, and neither the call nor the owner's checkout names an SSH remote to prepare SSH authentication for")
	}
	path, err := prepare(engine.ContextWithClientMetadata(ctx, auth.Owner), auth.Remote)
	if err != nil {
		return "", fmt.Errorf("using your SSH keys for %q: the owning client has no SSH_AUTH_SOCK, and preparing SSH authentication through it failed: %w", auth.Remote, err)
	}
	return path, nil
}

// checkoutSSHAuthSocketPath stands in for SSH_AUTH_SOCK when a client without
// one replays a recipe that scoped its owner's SSH agent, e.g. a workspace
// snapshot taken with an agent prepared from the owner's SSH identities. Live
// calls never get here without a socket; recipes do, such as when resuming a
// trace. As when a session snapshots the checkout, the client's own checkout
// authorizes preparing an agent for its SSH origin. Module code never gets one
// prepared on its behalf.
func checkoutSSHAuthSocketPath(ctx context.Context, query *core.Query, caller *engine.ClientMetadata) (string, error) {
	parent, err := query.NonModuleParentClientMetadata(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get non-module parent client metadata: %w", err)
	}
	if parent.ClientID != caller.ClientID {
		return "", nil
	}
	ws, err := query.CurrentWorkspace(ctx)
	if err != nil || ws == nil || ws.ClientID != caller.ClientID || ws.HostPath() == "" {
		return "", nil //nolint:nilerr // no checkout of the caller's own to authorize an agent
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get engine client: %w", err)
	}
	origin := hostCheckoutOriginURL(ctx, bk, ws.HostPath())
	if remote, err := gitutil.ParseURL(origin); err != nil || remote.Scheme != gitutil.SSHProtocol {
		return "", nil //nolint:nilerr // not an SSH origin, so no agent to prepare
	}
	path, err := bk.PrepareGitSSHAuth(ctx, origin)
	if err != nil {
		return "", fmt.Errorf("SSH_AUTH_SOCK is not set; prepare SSH authentication for %s: %w", origin, err)
	}
	return path, nil
}

func (s *hostSchema) sshAuthSocket(ctx context.Context, host dagql.ObjectResult[*core.Host], args hostSSHAuthSocketArgs) (inst dagql.Result[*core.Socket], err error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return inst, err
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dagql cache: %w", err)
	}

	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get client metadata: %w", err)
	}

	var concreteSelf *core.Socket
	if args.Source.Valid {
		concrete, err := args.Source.Value.Load(ctx, srv)
		if err != nil {
			return inst, fmt.Errorf("failed to load source socket: %w", err)
		}
		concreteSelf, _ = dagql.UnwrapAs[*core.Socket](concrete)
		if concreteSelf == nil {
			return inst, errors.New("source socket is nil")
		}
		concreteSelf, err = core.ResolveSessionSocket(ctx, concreteSelf)
		if err != nil {
			return inst, fmt.Errorf("failed to resolve source socket: %w", err)
		}
		if concreteSelf == nil {
			return inst, errors.New("resolved source socket is nil")
		}
	} else {
		var remote string
		if args.Remote.Valid {
			remote = string(args.Remote.Value)
		}
		// A client without a host of its own has no SSH agent it could
		// forward: on an agent's behalf, its owner is asked to lend its own
		// (see Server.AuthorizeSSHAgent); without an agent, it is refused.
		auth, err := query.AuthorizeSSHAgent(ctx, remote)
		if err != nil {
			return inst, err
		}
		source := clientMetadata.ClientID
		var sshAuthSocketPath string
		if auth != nil {
			sshAuthSocketPath, err = ownerSSHAuthSocketPath(ctx, auth, func(ownerCtx context.Context, remote string) (string, error) {
				bk, err := query.Engine(ownerCtx)
				if err != nil {
					return "", fmt.Errorf("failed to get engine client: %w", err)
				}
				return bk.PrepareGitSSHAuth(ownerCtx, remote)
			})
			if err != nil {
				return inst, err
			}
			source = auth.Owner.ClientID
		} else {
			sshAuthSocketPath = clientMetadata.SSHAuthSocketPath
			if sshAuthSocketPath == "" {
				sshAuthSocketPath, err = checkoutSSHAuthSocketPath(ctx, query, clientMetadata)
				if err != nil {
					return inst, err
				}
			}
			if sshAuthSocketPath == "" {
				return inst, errors.New("SSH_AUTH_SOCK is not set")
			}
		}
		concreteVal := &core.Socket{
			Kind:           core.SocketKindUnixOpaque,
			URLVal:         (&url.URL{Scheme: "unix", Path: sshAuthSocketPath}).String(),
			SourceClientID: source,
		}
		concreteSelf = concreteVal
	}

	fingerprints, err := concreteSelf.AgentFingerprints(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get SSH auth socket fingerprints: %w", err)
	}
	handle := core.ScopedSSHAuthSocketHandle(query.SecretSalt(), fingerprints)
	mainClientMetadata, err := query.MainClientCallerMetadata(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get main client metadata: %w", err)
	}
	if clientMetadata.ClientID != mainClientMetadata.ClientID {
		handle = core.ScopedNestedSSHAuthSocketHandle(query.SecretSalt(), fingerprints, clientMetadata.ClientID)
	}
	if handle == "" {
		return inst, fmt.Errorf("failed to derive SSH auth socket handle")
	}

	handleVal := &core.Socket{
		Kind:   core.SocketKindSSHHandle,
		Handle: handle,
	}
	inst, err = dagql.NewResultForCurrentCall(ctx, handleVal)
	if err != nil {
		return inst, fmt.Errorf("failed to create instance: %w", err)
	}
	inst, err = inst.WithContentDigest(ctx, digest.Digest(handle))
	if err != nil {
		return inst, err
	}
	inst, err = inst.WithSessionResourceHandle(ctx, handle)
	if err != nil {
		return inst, err
	}
	if err := cache.BindSessionResource(ctx, clientMetadata.SessionID, clientMetadata.ClientID, handle, concreteSelf); err != nil {
		return inst, err
	}

	return inst, nil
}

type hostFileArgs struct {
	Path string
	HostDirCacheConfig
}

type HostDirCacheConfig struct {
	NoCache bool `default:"false"`
}

func (s *hostSchema) file(ctx context.Context, host dagql.ObjectResult[*core.Host], args hostFileArgs) (i dagql.Result[*core.File], err error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return i, fmt.Errorf("failed to get current dagql server: %w", err)
	}

	fileDir, fileName := filepath.Split(args.Path)

	if err := srv.Select(ctx, srv.Root(), &i, dagql.Selector{
		Field: "host",
	}, dagql.Selector{
		Field: "directory",
		Args: []dagql.NamedInput{
			{
				Name:  "path",
				Value: dagql.NewString(fileDir),
			},
			{
				Name:  "include",
				Value: dagql.ArrayInput[dagql.String]{dagql.NewString(fileName)},
			},
			{
				Name:  "noCache",
				Value: dagql.NewBoolean(args.NoCache),
			},
		},
	}, dagql.Selector{
		Field: "file",
		Args: []dagql.NamedInput{
			{
				Name:  "path",
				Value: dagql.NewString(fileName),
			},
		},
	}); err != nil {
		return i, err
	}
	return i, nil
}

type hostGlobArgs struct {
	Path    string
	Pattern string
}

func (s *hostSchema) glob(ctx context.Context, _ dagql.ObjectResult[*core.Host], args hostGlobArgs) (dagql.Array[dagql.String], error) {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get engine client: %w", err)
	}
	matches, err := bk.GlobCallerHostPath(ctx, args.Path, args.Pattern)
	if err != nil {
		return nil, err
	}
	return dagql.NewStringArray(matches...), nil
}

type hostFindUpArgs struct {
	Name string
	HostDirCacheConfig
}

func (s *hostSchema) findUp(ctx context.Context, host dagql.ObjectResult[*core.Host], args hostFindUpArgs) (i dagql.Nullable[dagql.String], err error) {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return i, err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return i, fmt.Errorf("failed to get engine client: %w", err)
	}
	cwd, foundPaths, err := bk.FindUpCallerHostPaths(ctx, ".", []string{args.Name})
	foundPath, found := foundPaths[args.Name]
	if errors.Is(err, engineutil.ErrFindUpUnsupported) {
		cwd, err = bk.AbsPath(ctx, ".")
		if err != nil {
			return i, fmt.Errorf("failed to get cwd: %w", err)
		}
		foundPath, found, err = host.Self().FindUp(ctx, core.NewCallerStatFS(bk), cwd, args.Name)
	}
	if err != nil {
		return i, fmt.Errorf("failed to find %s: %w", args.Name, err)
	}
	if !found {
		return dagql.Null[dagql.String](), nil
	}
	foundPath = path.Join(foundPath, args.Name)
	relPath, err := filepath.Rel(cwd, foundPath)
	if err != nil {
		return i, fmt.Errorf("failed to make path relative to cwd: %w", err)
	}
	return dagql.NonNull(dagql.NewString(relPath)), nil
}

type hostTunnelArgs struct {
	AllInterfaces bool `default:"false" internal:"true"`
	Service       core.ServiceID
	Ports         []dagql.InputObject[core.PortForward] `default:"[]"`
	Native        bool                                  `default:"false"`
}

func (s *hostSchema) tunnelEndpoints(ctx context.Context, parent *core.Host, args struct {
	Service       core.ServiceID
	AllInterfaces bool `default:"false"`
}) (*core.HostTunnel, error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get current dagql server: %w", err)
	}
	inst, err := args.Service.Load(ctx, srv)
	if err != nil {
		return nil, err
	}
	return &core.HostTunnel{Service: inst, AllInterfaces: args.AllInterfaces}, nil
}

func (s *hostSchema) tunnel(ctx context.Context, parent *core.Host, args hostTunnelArgs) (*core.Service, error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get current dagql server: %w", err)
	}

	inst, err := args.Service.Load(ctx, srv)
	if err != nil {
		return nil, err
	}

	svc := inst.Self()

	if svc.Container.Self() == nil {
		return nil, errors.New("tunneling to non-Container services is not supported")
	}

	ports := []core.PortForward{}

	if args.Native {
		for _, port := range svc.Container.Self().Ports {
			frontend := port.Port
			ports = append(ports, core.PortForward{
				Frontend: &frontend,
				Backend:  port.Port,
				Protocol: port.Protocol,
			})
		}
	}

	if len(args.Ports) > 0 {
		ports = append(ports, collectInputsSlice(args.Ports)...)
	}

	if len(ports) == 0 {
		for _, port := range svc.Container.Self().Ports {
			ports = append(ports, core.PortForward{
				Frontend: nil, // pick a random port on the host
				Backend:  port.Port,
				Protocol: port.Protocol,
			})
		}
	}

	if len(ports) == 0 {
		return nil, errors.New("no ports to forward")
	}

	return &core.Service{
		TunnelUpstream:      inst,
		TunnelPorts:         ports,
		TunnelAllInterfaces: args.AllInterfaces,
	}, nil
}

type hostContainerArgs struct {
	Name string
}

func resolveHostStoreManifest(
	ctx context.Context,
	store content.Store,
	desc ocispec.Descriptor,
	platform ocispec.Platform,
) (*ocispec.Descriptor, error) {
	matcher := platforms.Only(platforms.Normalize(platform))
	target, matched, err := resolveHostStoreManifestMatch(ctx, store, desc, matcher)
	if err != nil {
		return nil, err
	}
	if target != nil {
		return target, nil
	}
	if matched {
		return nil, fmt.Errorf("requested platform manifest %s is not present locally", platforms.Format(platform))
	}
	return nil, fmt.Errorf("no manifest for platform %s in host store", platforms.Format(platform))
}

func resolveHostStoreManifestMatch(
	ctx context.Context,
	store content.Store,
	desc ocispec.Descriptor,
	matcher platforms.MatchComparer,
) (*ocispec.Descriptor, bool, error) {
	switch desc.MediaType {
	case ocispec.MediaTypeImageManifest, images.MediaTypeDockerSchema2Manifest:
		if _, err := store.Info(ctx, desc.Digest); err != nil {
			if cerrdefs.IsNotFound(err) {
				return nil, true, nil
			}
			return nil, false, fmt.Errorf("stat host manifest %s: %w", desc.Digest, err)
		}
		return &desc, true, nil

	case ocispec.MediaTypeImageIndex, images.MediaTypeDockerSchema2ManifestList:
		indexBlob, err := content.ReadBlob(ctx, store, desc)
		if err != nil {
			return nil, false, fmt.Errorf("read host image index blob: %w", err)
		}

		var idx ocispec.Index
		if err := json.Unmarshal(indexBlob, &idx); err != nil {
			return nil, false, fmt.Errorf("unmarshal host image index: %w", err)
		}

		matched := false
		for _, manifest := range idx.Manifests {
			switch manifest.MediaType {
			case ocispec.MediaTypeImageManifest, images.MediaTypeDockerSchema2Manifest,
				ocispec.MediaTypeImageIndex, images.MediaTypeDockerSchema2ManifestList:
			default:
				continue
			}
			if manifest.Platform != nil && !matcher.Match(*manifest.Platform) {
				continue
			}
			target, childMatched, err := resolveHostStoreManifestMatch(ctx, store, manifest, matcher)
			if err != nil {
				return nil, false, err
			}
			matched = matched || childMatched
			if target != nil {
				return target, true, nil
			}
		}
		return nil, matched, nil

	default:
		return nil, false, fmt.Errorf("unsupported host image media type %s", desc.MediaType)
	}
}

func (s *hostSchema) containerImage(ctx context.Context, parent dagql.ObjectResult[*core.Host], args hostContainerArgs) (inst dagql.Result[*core.Container], err error) {
	refName, err := reference.ParseNormalizedNamed(args.Name)
	if err != nil {
		return inst, fmt.Errorf("failed to parse image address %s: %w", args.Name, err)
	}
	refName = reference.TagNameOnly(refName)

	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return inst, err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get engine client: %w", err)
	}

	imageReader, err := bk.ReadImage(ctx, refName.String())
	if err != nil {
		return inst, err
	}

	if imageReader.ContentStore != nil && imageReader.ImagesStore != nil {
		img, err := imageReader.ImagesStore.Get(ctx, refName.String())
		if err != nil {
			return inst, fmt.Errorf("failed to get image from host store: %w", err)
		}
		target, err := resolveHostStoreManifest(ctx, imageReader.ContentStore, img.Target, query.Platform().Spec())
		if err != nil {
			return inst, fmt.Errorf("failed to resolve host image manifest: %w", err)
		}

		err = contentutil.CopyChain(ctx, query.OCIStore(), imageReader.ContentStore, *target)
		if err != nil {
			return inst, fmt.Errorf("failed to copy image content: %w", err)
		}

		ctr := core.NewContainer(query.Platform())
		ctr, err = ctr.FromOCIStore(ctx, *target, refName.String())
		if err != nil {
			return inst, err
		}

		return dagql.NewResultForCurrentCall(ctx, ctr)
	}

	if src := imageReader.Tarball; src != nil {
		defer src.Close()

		ctr := core.NewContainer(query.Platform())
		ctr, err := ctr.Import(ctx, src, "")
		if err != nil {
			return inst, err
		}

		return dagql.NewResultForCurrentCall(ctx, ctr)
	}

	return inst, errors.New("invalid save config")
}

type hostGitDirArgs struct {
	Path        string
	StateDigest string
}

// hostGitCheckoutInput keys a checkout's reconstruction by whose checkout it
// is (see core.HostGitCheckoutOwner): a stable path names the same checkout
// across invocations from one host, and nothing across hosts.
var hostGitCheckoutInput = dagql.ImplicitInput{
	Name: "hostGitCheckoutOwner",
	Resolver: func(ctx context.Context, _ map[string]dagql.Input) (dagql.Input, error) {
		md, err := engine.ClientMetadataFromContext(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get client metadata: %w", err)
		}
		return dagql.NewString(core.HostGitCheckoutOwner(md)), nil
	},
}

type hostGitCheckoutPinArgs struct {
	Path    string
	Token   string
	Commits dagql.Optional[dagql.ArrayInput[dagql.String]]
	// Metadata excludes Commits.
	Metadata bool `default:"false"`
}

func (s *hostSchema) gitCheckoutPin(ctx context.Context, _ dagql.ObjectResult[*core.Host], args hostGitCheckoutPinArgs) (dagql.String, error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return "", err
	}
	var state string
	switch {
	case args.Metadata:
		_, state, err = core.SelectHostGitCheckout(ctx, srv, args.Path)
	case args.Commits.Valid:
		_, state, err = core.SelectHostGitTrees(ctx, srv, args.Path, hostGitTreesCommits(args.Commits.Value))
	default:
		_, state, err = core.SelectHostGitDir(ctx, srv, args.Path)
	}
	if err != nil {
		return "", err
	}
	return dagql.NewString(state), nil
}

// gitCheckoutMetadata asks the client what its checkout at Path is, in the state
// that StateDigest is the digest of. A client that can't say fails it, and an
// error is not kept: a newer client of the same host is asked again.
func (s *hostSchema) gitCheckoutMetadata(ctx context.Context, _ dagql.ObjectResult[*core.Host], args hostGitDirArgs) (_ dagql.String, rerr error) {
	ctx, span := core.Tracer(ctx).Start(ctx, "read host git checkout metadata", telemetry.Internal())
	defer telemetry.EndWithCause(span, &rerr)
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return "", err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get engine client: %w", err)
	}
	state, err := bk.GitCheckoutMetadata(ctx, args.Path, args.StateDigest)
	if err != nil {
		return "", err
	}
	return core.EncodeHostGitCheckout(state)
}

func hostGitTreesCommits(commits dagql.ArrayInput[dagql.String]) []string {
	names := make([]string, len(commits))
	for i, commit := range commits {
		names[i] = commit.String()
	}
	return names
}

type hostGitTreesArgs struct {
	Path        string
	StateDigest string
	Commits     []string
}

// gitTrees reconstructs the scoped .git directory of the client checkout at
// Path from the client's own pack of the trees of HEAD and of Commits (see
// core.MaterializeGitTreesPack). Unlike gitDir it never builds on an earlier
// reconstruction, and no later gitDir builds on it: what each holds is not
// what the other's state means.
func (s *hostSchema) gitTrees(ctx context.Context, host dagql.ObjectResult[*core.Host], args hostGitTreesArgs) (inst dagql.ObjectResult[*core.Directory], err error) {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return inst, err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get engine client: %w", err)
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get current dagql server: %w", err)
	}
	if err := core.ValidateGitTreesCommits(args.Commits); err != nil {
		return inst, err
	}

	packCtx, packSpan := core.Tracer(ctx).Start(ctx, "pack host git trees", telemetry.Internal())
	pack, err := bk.PackGitTrees(packCtx, args.Path, args.StateDigest, args.Commits)
	packSpan.End()
	if err != nil {
		return inst, fmt.Errorf("failed to pack git trees for %q: %w", args.Path, err)
	}
	defer func() { _ = pack.Close() }()

	reconstructCtx, reconstructSpan := core.Tracer(ctx).Start(ctx, "reconstruct host git trees", telemetry.Internal())
	dir, err := core.MaterializeGitTreesPack(reconstructCtx, pack, args.Commits)
	reconstructSpan.End()
	if err != nil {
		return inst, fmt.Errorf("failed to materialize git trees pack for %q: %w", args.Path, err)
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
}

// gitDir reconstructs a canonical .git directory for the client checkout at
// Path from the client's own git pack (see core.MaterializeGitCheckoutPack).
// The engine is never the interpreter of a host checkout's raw git layout;
// the client's git is the oracle.
func (s *hostSchema) gitDir(ctx context.Context, host dagql.ObjectResult[*core.Host], args hostGitDirArgs) (inst dagql.ObjectResult[*core.Directory], err error) {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return inst, err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get engine client: %w", err)
	}

	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get current dagql server: %w", err)
	}
	// Build on the last reconstruction of this checkout, when there is one:
	// the client then sends only what the checkout gained since. That only
	// spares work, so whatever keeps it from working, from finding the
	// earlier reconstruction to applying the pack on it, falls back to a
	// pack of the whole checkout, as a checkout with no earlier
	// reconstruction gets. A canceled call and a checkout that moved while
	// it was packed fail as they would without it: the caller reads a
	// moved checkout again.
	_, base, haves, err := core.HostGitCheckoutBase(ctx, srv, args.Path, args.StateDigest)
	if err != nil {
		if ctx.Err() != nil {
			return inst, ctx.Err()
		}
		slog.WarnContext(ctx, "packing the whole git checkout: its last reconstruction can't be built on", "path", args.Path, "error", err)
		base, haves = nil, nil
	}
	dir, err := reconstructOnLastOrWhole(ctx, args.Path, base, haves, func(base bkcache.ImmutableRef, haves []string) (*core.Directory, error) {
		return reconstructHostGitDir(ctx, bk, args, base, haves, nil)
	})
	if err != nil {
		return inst, err
	}
	if err := core.RecordHostGitCheckout(ctx, args.Path, args.StateDigest); err != nil {
		return inst, err
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
}

// describedGitDir is gitDir for a state that the client described. The checkout
// may have left it before anything needed its objects: a commit made while a
// long run is going is enough. The client then packs that state from what it said
// of it. The pack is of the whole checkout, because an earlier reconstruction may
// be of a later state, whose commits are no part of this one.
func (s *hostSchema) describedGitDir(ctx context.Context, host dagql.ObjectResult[*core.Host], args hostGitDirArgs) (inst dagql.ObjectResult[*core.Directory], err error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get current dagql server: %w", err)
	}
	inst, err = core.SelectHostGitDirAt(ctx, srv, args.Path, args.StateDigest)
	if !errors.Is(err, engineutil.ErrGitCheckoutStateChanged) {
		return inst, err
	}
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return inst, err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get engine client: %w", err)
	}
	// The session holds the description. Asked again, the client would refuse to
	// describe a state that the checkout has left.
	earlier, err := core.SelectHostGitCheckoutAt(ctx, srv, args.Path, args.StateDigest)
	if err != nil {
		return inst, err
	}
	dir, err := reconstructHostGitDir(ctx, bk, args, nil, nil, earlier)
	if err != nil {
		return inst, err
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
}

// reconstructOnLastOrWhole reconstructs the checkout at path on base, its
// last reconstruction, from a pack relative to haves, and when that fails,
// from a pack of the whole checkout. Without haves it packs the whole
// checkout once. A canceled call and a checkout that moved while it was
// packed aren't retried.
func reconstructOnLastOrWhole(ctx context.Context, path string, base bkcache.ImmutableRef, haves []string, reconstruct func(bkcache.ImmutableRef, []string) (*core.Directory, error)) (*core.Directory, error) {
	dir, err := reconstruct(base, haves)
	if err == nil || haves == nil || ctx.Err() != nil || errors.Is(err, engineutil.ErrGitCheckoutStateChanged) {
		return dir, err
	}
	slog.WarnContext(ctx, "packing the whole git checkout: building on its last reconstruction failed", "path", path, "error", err)
	return reconstruct(nil, nil)
}

// reconstructHostGitDir packs the client checkout at args.Path, relative to
// haves when there are any, and reconstructs its canonical .git directory,
// on base for a relative pack. With earlier, a checkout that has left the state
// of args is packed as it was (see engineutil.Client.PackGitCheckout).
func reconstructHostGitDir(ctx context.Context, bk *engineutil.Client, args hostGitDirArgs, base bkcache.ImmutableRef, haves []string, earlier *gitsession.CheckoutMetadata) (*core.Directory, error) {
	packCtx, packSpan := core.Tracer(ctx).Start(ctx, "pack host git checkout", telemetry.Internal())
	pack, err := bk.PackGitCheckout(packCtx, args.Path, args.StateDigest, haves, earlier)
	if pack != nil {
		packSpan.SetAttributes(attribute.Bool("dagger.git.checkout.pack.relative", pack.RelativeToHaves))
	}
	packSpan.End()
	if err != nil {
		return nil, fmt.Errorf("failed to pack git checkout for %q: %w", args.Path, err)
	}
	defer func() { _ = pack.Close() }()

	reconstructCtx, reconstructSpan := core.Tracer(ctx).Start(ctx, "reconstruct host git checkout", telemetry.Internal())
	dir, err := core.MaterializeGitCheckoutPack(reconstructCtx, pack, hostCheckoutOriginURL(reconstructCtx, bk, args.Path), base)
	reconstructSpan.End()
	if err != nil {
		return nil, fmt.Errorf("failed to materialize git checkout pack for %q: %w", args.Path, err)
	}
	return dir, nil
}

// hostCheckoutOriginURL resolves the origin remote of the client checkout at
// path, read by the client's own git (GetConfig) like the rest of the
// checkout's state. Best-effort: a checkout without an origin remote -- or a
// client that predates sharing it -- reconstructs without remotes, as before.
// Credential-bearing origins are omitted rather than copied into ordinary
// Directory contents. SSH usernames select an account and are safe to retain.
// The origin rides the ref-state-keyed reconstruction, so changing it alone
// is picked up the next time the checkout's refs move.
func hostCheckoutOriginURL(ctx context.Context, bk *engineutil.Client, path string) string {
	entries, err := bk.GetGitConfig(ctx, path)
	if err != nil {
		return ""
	}
	originURL := ""
	for _, entry := range entries {
		if strings.EqualFold(entry.GetKey(), "remote.origin.url") {
			// git config -l lists less specific scopes first; keep the last
			// value, matching `git config --get`.
			originURL = entry.GetValue()
		}
	}
	if strings.Contains(originURL, "://") {
		parsed, err := url.Parse(originURL)
		if err != nil {
			return ""
		}
		if parsed.User != nil {
			_, hasPassword := parsed.User.Password()
			if hasPassword || !strings.EqualFold(parsed.Scheme, "ssh") {
				return ""
			}
		}
		// Query strings and fragments can also carry credentials.
		if parsed.RawQuery != "" || parsed.Fragment != "" {
			return ""
		}
	}
	return originURL
}

type hostServiceArgs struct {
	Host  string `default:"localhost"`
	Ports []dagql.InputObject[core.PortForward]
}

func (s *hostSchema) service(ctx context.Context, parent dagql.ObjectResult[*core.Host], args hostServiceArgs) (inst dagql.ObjectResult[*core.Service], err error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get current dagql server: %w", err)
	}

	if len(args.Ports) == 0 {
		return inst, errors.New("no ports specified")
	}

	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get client metadata: %w", err)
	}

	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return inst, err
	}

	ports := collectInputsSlice(args.Ports)
	socks := make([]*core.Socket, 0, len(ports))
	for _, port := range ports {
		// JoinHostPort brackets an IPv6 host itself: drop any the caller
		// gave ("[::1]"), as the URL used to be spelled with them.
		host := strings.TrimSuffix(strings.TrimPrefix(args.Host, "["), "]")
		hostPort := net.JoinHostPort(host, strconv.Itoa(port.Backend))
		// Ask whose machine the tunnel goes through: a client without a
		// host of its own is refused, unless an agent drives it and its
		// owner approves (see Server.AuthorizeHostNetwork).
		source := clientMetadata.ClientID
		owner, err := query.AuthorizeHostNetwork(ctx, hostPort)
		if err != nil {
			return inst, err
		}
		if owner != nil {
			source = owner.ClientID
		}
		sock := &core.Socket{
			Kind:           core.SocketKindHostIP,
			URLVal:         (&url.URL{Scheme: port.Protocol.Network(), Host: hostPort}).String(),
			PortForwardVal: port,
			SourceClientID: source,
		}
		socks = append(socks, sock)
	}

	svc := &core.Service{
		HostSockets: socks,
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, svc)
}
