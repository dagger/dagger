package core

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/continuity/fs"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/engineutil"
	gitsession "github.com/dagger/dagger/engine/session/git"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	bkclient "github.com/dagger/dagger/internal/buildkit/client"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/opencontainers/go-digest"
)

// ErrNoGitContext reports that a checkout has no git repository at all: no
// .git entry at its root. Unlike a .git that exists but is unusable (which is
// a broken environment and fails the call), absence is a legitimate state --
// `dagger init` before `git init`, an exported source tree -- so contextual
// GitRepository/GitRef args degrade to null on it.
var ErrNoGitContext = errors.New("module context has no git checkout")

// The engine's view of a host checkout's repository is canonical, not copied:
// the client's own git packs the repository (CheckoutState + PackCheckout,
// engine/session/git) and the engine reconstructs a standalone .git from the
// pack. The engine never reads a host checkout's raw .git layout -- worktree
// and submodule pointer files, commondirs, separate git dirs, alternates and
// partial clones are all the client git's business -- and the result is
// byte-identical for a given ref state regardless of how the host checkout
// is laid out.

// MaterializeHostGitCheckout returns tree with a canonical .git directory for
// the client checkout at hostPath, replacing whatever .git the synced tree
// carries. ctx must carry the owning client's metadata (it routes both the
// session RPCs and the Host.__gitDir selection).
//
// The reconstruction is keyed by the checkout's ref state and the client's
// host (see Host.__gitDir), so it is shared by every session that reads that
// state. cacheKey selects which state: empty means the checkout's live state,
// read fresh per call, the right choice for a module context, resolved fresh
// per load. A caller that wants a session's view of the checkout to stay put
// -- so a checkout that advances mid-session is not silently re-read -- passes
// a stable token instead (an unsynced workspace uses a fixed session-local
// token): the first call under that token pins the live state it reads.
//
// A checkout that is not a git repository reports ErrNoGitContext with the
// tree unchanged. A client that cannot pack checkouts (predates the RPCs, or
// has no git binary) degrades to the tree as synced: a plain .git directory
// keeps working as before, anything else fails downstream with git's own
// diagnostics.
func MaterializeHostGitCheckout(
	ctx context.Context,
	dag *dagql.Server,
	tree dagql.ObjectResult[*Directory],
	hostPath string,
	cacheKey string,
) (dagql.ObjectResult[*Directory], error) {
	gitDir, err := PinnedHostGitDir(ctx, dag, hostPath, cacheKey)
	if errors.Is(err, engineutil.ErrGitPackUnsupported) {
		return tree, nil
	}
	if err != nil {
		return tree, err
	}
	return withCanonicalGitDir(ctx, dag, tree, gitDir)
}

// PinnedHostGitDir returns the canonical .git directory that
// MaterializeHostGitCheckout puts in a tree, by itself. cacheKey selects the
// checkout's ref state as it does there. A checkout that is not a git repository
// reports ErrNoGitContext, and a client that cannot pack checkouts
// engineutil.ErrGitPackUnsupported.
func PinnedHostGitDir(
	ctx context.Context,
	dag *dagql.Server,
	hostPath string,
	cacheKey string,
) (gitDir dagql.ObjectResult[*Directory], err error) {
	if cacheKey == "" {
		gitDir, _, err = SelectHostGitDir(ctx, dag, hostPath)
	} else {
		// The session's slot pins the state it first read; the
		// reconstruction itself is shared by every session that reads that
		// state of this client's checkout.
		var pinned dagql.String
		err = dag.Select(ctx, dag.Root(), &pinned,
			dagql.Selector{Field: "host"},
			dagql.Selector{
				Field: "__gitCheckoutPin",
				Args: []dagql.NamedInput{
					{Name: "path", Value: dagql.String(hostPath)},
					{Name: "token", Value: dagql.String(cacheKey)},
				},
			},
		)
		if err == nil {
			gitDir, err = SelectHostGitDirAt(ctx, dag, hostPath, pinned.String())
		}
	}
	switch {
	case errors.Is(err, gitutil.ErrGitNoRepo):
		return gitDir, ErrNoGitContext
	case err != nil:
		return gitDir, fmt.Errorf("materialize git dir for %q: %w", hostPath, err)
	}
	return gitDir, nil
}

// PinnedHostGitCheckout returns the state of the client checkout at hostPath, as
// its client describes it: the refs that PinnedHostGitDir would hold, without the
// client packing what they lead to. token selects the state as cacheKey does
// there, and is not empty. The two pin their states apart. A client that cannot
// describe checkouts reports engineutil.ErrGitCheckoutMetadataUnsupported.
func PinnedHostGitCheckout(ctx context.Context, dag *dagql.Server, hostPath, token string) (*gitsession.CheckoutMetadata, error) {
	var pinned dagql.String
	err := dag.Select(ctx, dag.Root(), &pinned,
		dagql.Selector{Field: "host"},
		dagql.Selector{
			Field: "__gitCheckoutPin",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.String(hostPath)},
				{Name: "token", Value: dagql.String(token)},
				{Name: "metadata", Value: dagql.Boolean(true)},
			},
		},
	)
	var state *gitsession.CheckoutMetadata
	if err == nil {
		state, err = SelectHostGitCheckoutAt(ctx, dag, hostPath, pinned.String())
	}
	switch {
	case errors.Is(err, gitutil.ErrGitNoRepo):
		return nil, ErrNoGitContext
	case err != nil:
		return nil, fmt.Errorf("describe git checkout %q: %w", hostPath, err)
	}
	return state, nil
}

// MaterializeHostGitTrees is MaterializeHostGitCheckout for a scoped read: the
// .git directory it composes holds the trees of the checkout's HEAD and of
// commits, and none of their history (see Host.__gitTrees). A partial clone
// then fetches only the blobs of those trees, not those of its whole history.
// The client's own refs are not part of it: its only ref is the branch HEAD is
// on.
//
// cacheKey selects the state as in MaterializeHostGitCheckout. A client that
// cannot pack trees reports engineutil.ErrGitPackUnsupported, for the caller
// to read the whole checkout as before. A checkout that is not a git
// repository reports ErrNoGitContext with the tree unchanged.
func MaterializeHostGitTrees(
	ctx context.Context,
	dag *dagql.Server,
	tree dagql.ObjectResult[*Directory],
	hostPath string,
	cacheKey string,
	commits []string,
) (dagql.ObjectResult[*Directory], error) {
	var (
		gitDir dagql.ObjectResult[*Directory]
		err    error
	)
	if cacheKey == "" {
		gitDir, _, err = SelectHostGitTrees(ctx, dag, hostPath, commits)
	} else {
		var pinned dagql.String
		err = dag.Select(ctx, dag.Root(), &pinned,
			dagql.Selector{Field: "host"},
			dagql.Selector{
				Field: "__gitCheckoutPin",
				Args: []dagql.NamedInput{
					{Name: "path", Value: dagql.String(hostPath)},
					{Name: "token", Value: dagql.String(cacheKey)},
					{Name: "commits", Value: dagql.Opt(dagql.ArrayInput[dagql.String](dagql.NewStringArray(commits...)))},
				},
			},
		)
		if err == nil {
			gitDir, err = selectHostGitTreesAt(ctx, dag, hostPath, pinned.String(), commits)
		}
	}
	switch {
	case errors.Is(err, gitutil.ErrGitNoRepo):
		return tree, ErrNoGitContext
	case err != nil:
		return tree, fmt.Errorf("materialize scoped git dir for %q: %w", hostPath, err)
	}
	return withCanonicalGitDir(ctx, dag, tree, gitDir)
}

// withCanonicalGitDir returns tree with gitDir as its .git, replacing whatever
// .git the tree carries.
func withCanonicalGitDir(ctx context.Context, dag *dagql.Server, tree, gitDir dagql.ObjectResult[*Directory]) (dagql.ObjectResult[*Directory], error) {
	gitDirID, err := gitDir.ID()
	if err != nil {
		return tree, fmt.Errorf("git dir ID: %w", err)
	}

	// Replace whatever .git the synced tree carries (a plain checkout's raw
	// .git directory, or nothing) with the canonical one.
	sels := []dagql.Selector{}
	switch st, err := tree.Self().Stat(ctx, tree, dag, ".git", true); {
	case err == nil && st.FileType == FileTypeRegular:
		sels = append(sels, dagql.Selector{
			Field: "withoutFile",
			Args:  []dagql.NamedInput{{Name: "path", Value: dagql.String(".git")}},
		})
	case err == nil:
		sels = append(sels, dagql.Selector{
			Field: "withoutDirectory",
			Args:  []dagql.NamedInput{{Name: "path", Value: dagql.String(".git")}},
		})
	case errors.Is(err, iofs.ErrNotExist):
		// Nothing to replace.
	default:
		return tree, err
	}
	sels = append(sels, dagql.Selector{
		Field: "withDirectory",
		Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.String(".git")},
			{Name: "source", Value: dagql.NewID[*Directory](gitDirID)},
		},
	})

	var composed dagql.ObjectResult[*Directory]
	if err := dag.Select(ctx, tree, &composed, sels...); err != nil {
		return tree, fmt.Errorf("compose canonical .git: %w", err)
	}
	return composed, nil
}

// SelectHostGitDir selects the canonical .git directory for the live state of
// the client checkout at hostPath, and returns that state's digest. A checkout
// whose refs move while it is packed is read again.
func SelectHostGitDir(ctx context.Context, dag *dagql.Server, hostPath string) (dagql.ObjectResult[*Directory], string, error) {
	return selectLiveHostGit(ctx, hostPath, func(state string) (dagql.ObjectResult[*Directory], error) {
		return SelectHostGitDirAt(ctx, dag, hostPath, state)
	})
}

// SelectHostGitTrees is SelectHostGitDir for the scoped .git directory of the
// trees of HEAD and of commits (see MaterializeHostGitTrees).
func SelectHostGitTrees(ctx context.Context, dag *dagql.Server, hostPath string, commits []string) (dagql.ObjectResult[*Directory], string, error) {
	return selectLiveHostGit(ctx, hostPath, func(state string) (dagql.ObjectResult[*Directory], error) {
		return selectHostGitTreesAt(ctx, dag, hostPath, state, commits)
	})
}

// SelectHostGitCheckout is SelectHostGitDir for what the client says of its
// checkout (see PinnedHostGitCheckout), which it doesn't pack.
func SelectHostGitCheckout(ctx context.Context, dag *dagql.Server, hostPath string) (*gitsession.CheckoutMetadata, string, error) {
	return selectLiveHostGit(ctx, hostPath, func(state string) (*gitsession.CheckoutMetadata, error) {
		return SelectHostGitCheckoutAt(ctx, dag, hostPath, state)
	})
}

// selectLiveHostGit reads the state of the client checkout at hostPath and
// selects something of the checkout at that state, again when the checkout moved
// before the client answered for it.
func selectLiveHostGit[T any](ctx context.Context, hostPath string, selectAt func(state string) (T, error)) (selected T, state string, _ error) {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return selected, "", err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return selected, "", fmt.Errorf("buildkit: %w", err)
	}
	const maxStateAttempts = 3
	for attempt := 0; ; attempt++ {
		state, err = bk.GitCheckoutState(ctx, hostPath)
		if err != nil {
			return selected, "", fmt.Errorf("git checkout state for %q: %w", hostPath, err)
		}
		selected, err = selectAt(state)
		if err == nil {
			return selected, state, nil
		}
		if !errors.Is(err, engineutil.ErrGitCheckoutStateChanged) || attempt == maxStateAttempts-1 {
			return selected, "", err
		}
	}
}

// SelectHostGitDirAt selects the canonical .git directory of the client checkout
// at hostPath in the state that stateDigest is the digest of (see Host.__gitDir).
// A checkout that has left that state reports
// engineutil.ErrGitCheckoutStateChanged, unless the engine still has the
// directory.
func SelectHostGitDirAt(ctx context.Context, dag *dagql.Server, hostPath, stateDigest string) (dagql.ObjectResult[*Directory], error) {
	var gitDir dagql.ObjectResult[*Directory]
	err := dag.Select(ctx, dag.Root(), &gitDir,
		dagql.Selector{Field: "host"},
		dagql.Selector{
			Field: "__gitDir",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.String(hostPath)},
				{Name: "stateDigest", Value: dagql.String(stateDigest)},
			},
		},
	)
	return gitDir, err
}

// SelectHostGitCheckoutAt is what the client says of its checkout at hostPath in
// the state that stateDigest is the digest of (see Host.__gitCheckoutMetadata).
func SelectHostGitCheckoutAt(ctx context.Context, dag *dagql.Server, hostPath, stateDigest string) (*gitsession.CheckoutMetadata, error) {
	var data dagql.String
	if err := dag.Select(ctx, dag.Root(), &data,
		dagql.Selector{Field: "host"},
		dagql.Selector{
			Field: "__gitCheckoutMetadata",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.String(hostPath)},
				{Name: "stateDigest", Value: dagql.String(stateDigest)},
			},
		},
	); err != nil {
		return nil, err
	}
	return decodeHostGitCheckout(data)
}

// EncodeHostGitCheckout is state as the string that Host.__gitCheckoutMetadata
// returns. Git allows bytes in a ref name that aren't UTF-8, which JSON would
// replace: the string is the message's own encoding.
func EncodeHostGitCheckout(state *gitsession.CheckoutMetadata) (dagql.String, error) {
	data, err := state.Marshal()
	if err != nil {
		return "", fmt.Errorf("encode git checkout state: %w", err)
	}
	return dagql.String(base64.StdEncoding.EncodeToString(data)), nil
}

func decodeHostGitCheckout(encoded dagql.String) (*gitsession.CheckoutMetadata, error) {
	data, err := base64.StdEncoding.DecodeString(encoded.String())
	if err != nil {
		return nil, fmt.Errorf("decode git checkout state: %w", err)
	}
	state := &gitsession.CheckoutMetadata{}
	if err := state.Unmarshal(data); err != nil {
		return nil, fmt.Errorf("decode git checkout state: %w", err)
	}
	return state, nil
}

func selectHostGitTreesAt(ctx context.Context, dag *dagql.Server, hostPath, stateDigest string, commits []string) (dagql.ObjectResult[*Directory], error) {
	var gitDir dagql.ObjectResult[*Directory]
	err := dag.Select(ctx, dag.Root(), &gitDir,
		dagql.Selector{Field: "host"},
		dagql.Selector{
			Field: "__gitTrees",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.String(hostPath)},
				{Name: "stateDigest", Value: dagql.String(stateDigest)},
				{Name: "commits", Value: dagql.ArrayInput[dagql.String](dagql.NewStringArray(commits...))},
			},
		},
	)
	return gitDir, err
}

// hostGitCheckouts remembers, per engine, the ref state of the last
// reconstruction made for each client checkout, so the next state of that
// checkout can be built from it. It is a hint, not an owner: the
// reconstruction lives in the dagql cache and may have been pruned since,
// which costs one refused pack request.
var hostGitCheckouts sync.Map // hostGitCheckoutKey -> state digest

type hostGitCheckoutKey struct {
	manager bkcache.SnapshotManager
	owner   string
	path    string
}

// HostGitCheckoutOwner names whose checkout a client's host path is: the
// client's host when the client has a stable identity, so that every
// invocation from one host shares reconstructions of its checkouts, and
// otherwise the client alone. Clients started inside the engine get a fresh
// stable identity, so they never share the host's.
func HostGitCheckoutOwner(md *engine.ClientMetadata) string {
	if md.ClientStableID != "" {
		return "host:" + md.ClientStableID
	}
	return "client:" + md.ClientID
}

func hostGitCheckoutKeyFor(ctx context.Context, hostPath string) (hostGitCheckoutKey, error) {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return hostGitCheckoutKey{}, err
	}
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return hostGitCheckoutKey{}, err
	}
	return hostGitCheckoutKey{manager: query.SnapshotManager(), owner: HostGitCheckoutOwner(md), path: hostPath}, nil
}

// HostGitCheckoutBase returns the reconstruction of the checkout at hostPath
// last made on this engine, if it is for another state than stateDigest and
// still cached, with the objects its refs and HEAD point at. A checkout pack
// relative to those builds on it (see MaterializeGitCheckoutPack). The
// returned directory must stay held while its snapshot is used.
//
// A reconstruction of a shallow clone is not built on: once the checkout is
// deepened, what those objects reach in it is more history than the
// reconstruction holds, and the pack would leave that history out.
func HostGitCheckoutBase(ctx context.Context, dag *dagql.Server, hostPath, stateDigest string) (base dagql.ObjectResult[*Directory], snapshot bkcache.ImmutableRef, haves []string, _ error) {
	key, err := hostGitCheckoutKeyFor(ctx, hostPath)
	if err != nil {
		return base, nil, nil, err
	}
	last, ok := hostGitCheckouts.Load(key)
	if !ok || last.(string) == stateDigest {
		return base, nil, nil, nil
	}
	base, err = SelectHostGitDirAt(ctx, dag, hostPath, last.(string))
	if err != nil {
		if ctx.Err() != nil {
			return base, nil, nil, ctx.Err()
		}
		// No longer cached, and the checkout has left that state, so the
		// client refused to pack it again: build from scratch.
		hostGitCheckouts.CompareAndDelete(key, last)
		return dagql.ObjectResult[*Directory]{}, nil, nil, nil
	}
	snapshot, err = base.Self().Snapshot.GetOrEval(ctx, base.Result)
	if err != nil {
		return base, nil, nil, fmt.Errorf("get git checkout base snapshot: %w", err)
	}
	shallow := false
	err = MountRef(ctx, snapshot, func(root string, m *mount.Mount) error {
		if err := checkNativeSnapshotDepth(m); err != nil {
			return err
		}
		switch _, err := os.Lstat(filepath.Join(root, ".git", "shallow")); {
		case err == nil:
			shallow = true
			return nil
		case !errors.Is(err, os.ErrNotExist):
			return err
		}
		refs, err := runGitEnv(ctx, root, "for-each-ref", "--format=%(objectname)")
		if err != nil {
			return err
		}
		haves = strings.Fields(refs)
		if head, err := runGitEnv(ctx, root, "rev-parse", "-q", "--verify", "HEAD"); err == nil {
			haves = append(haves, strings.TrimSpace(head))
		}
		return nil
	})
	if nativeCommitFallback(err) {
		// Each state of a checkout adds a layer; past the limit, start over.
		return dagql.ObjectResult[*Directory]{}, nil, nil, nil
	}
	if err != nil {
		return base, nil, nil, fmt.Errorf("read git checkout base refs: %w", err)
	}
	if shallow {
		return dagql.ObjectResult[*Directory]{}, nil, nil, nil
	}
	slices.Sort(haves)
	return base, snapshot, slices.Compact(haves), nil
}

// RecordHostGitCheckout notes that the checkout at hostPath was last
// reconstructed at stateDigest. See HostGitCheckoutBase.
func RecordHostGitCheckout(ctx context.Context, hostPath, stateDigest string) error {
	key, err := hostGitCheckoutKeyFor(ctx, hostPath)
	if err != nil {
		return err
	}
	hostGitCheckouts.Store(key, stateDigest)
	return nil
}

// MaterializeGitCheckoutPack reconstructs a canonical git directory from a
// client checkout pack: init, fetch the bundle's refs, set HEAD (symbolic or
// detached), rebuild the index from HEAD, pack refs, and strip everything
// mutable or host-specific (reflogs, hooks, FETCH_HEAD). The returned
// Directory is the git directory itself -- HEAD, objects and refs at its
// root -- ready to be mounted at some tree's .git.
//
// originURL, when nonempty, is recorded as the reconstruction's origin remote
// so remote-aware tooling reading the result (gh, git fetch) can still resolve
// which repository the checkout came from; the raw host config is otherwise
// never copied.
//
// A pack with no HeadSHA (a repository with no commits yet) reconstructs an
// empty repository on the same unborn branch.
//
// A pack relative to the ref targets of an earlier reconstruction is applied
// to a copy-on-write child of base, that reconstruction's snapshot, so only
// what the checkout gained since is fetched.
func MaterializeGitCheckoutPack(ctx context.Context, pack *engineutil.GitCheckoutPack, originURL string, base bkcache.ImmutableRef) (*Directory, error) {
	reconstruct := reconstructGitDir
	if pack.RelativeToHaves {
		if base == nil {
			return nil, fmt.Errorf("checkout pack is relative to a reconstruction that was not given")
		}
		reconstruct = reconstructGitDirIncremental
	} else {
		base = nil
	}
	return materializeGitDir(ctx, base, "git checkout pack repository", func(root string) error {
		return reconstruct(ctx, root, pack, originURL)
	})
}

// MaterializeGitTreesPack reconstructs the scoped git directory of the trees
// of HEAD and of commits from a client trees pack (engineutil.PackGitTrees):
// the packed commits, shallow, with HEAD on the checkout's branch or detached
// and no other ref. The returned Directory is the git directory itself, as in
// MaterializeGitCheckoutPack, never built on an earlier reconstruction.
//
// commits are those the pack was asked for, which with HEAD are the commits it
// holds. The history of the checkout that the pack leaves out is recorded in
// the directory as a digest (see checkoutHistoryDigest).
func MaterializeGitTreesPack(ctx context.Context, pack *engineutil.GitCheckoutPack, commits []string) (*Directory, error) {
	return materializeGitDir(ctx, nil, "git trees pack repository", func(root string) error {
		return reconstructGitTreesDir(ctx, root, pack, commits)
	})
}

// materializeGitDir runs reconstruct on a new snapshot, a copy-on-write child
// of base when there is one, and returns the .git directory it leaves there.
func materializeGitDir(ctx context.Context, base bkcache.ImmutableRef, description string, reconstruct func(root string) error) (_ *Directory, rerr error) {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	cache := query.SnapshotManager()
	bkref, err := cache.New(ctx, base,
		bkcache.WithRecordType(bkclient.UsageRecordTypeRegular),
		bkcache.WithDescription(description))
	if err != nil {
		return nil, err
	}
	defer func() {
		if rerr != nil && bkref != nil {
			bkref.Release(context.WithoutCancel(ctx))
		}
	}()

	err = MountRef(ctx, bkref, func(root string, _ *mount.Mount) error {
		return reconstruct(root)
	})
	if err != nil {
		return nil, fmt.Errorf("reconstruct git dir: %w", err)
	}

	snap, err := bkref.Commit(ctx)
	if err != nil {
		return nil, err
	}
	bkref = nil
	dir := &Directory{
		Platform: query.Platform(),
		Dir:      new(LazyAccessor[string, *Directory]),
		Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
	}
	dir.SetPath("/.git")
	dir.SetSnapshot(snap)
	return dir, nil
}

// MaterializeGitUncommittedPack applies a client-produced binary patch of
// uncommitted changes (tracked modifications plus untracked files) to a
// canonical HEAD checkout and recreates lightweight markers for omitted
// untracked nested repositories. The result keeps HEAD's canonical .git and a
// dirty working tree suitable for LocalGitRepository.uncommitted. With nothing
// uncommitted it is tree itself.
func MaterializeGitUncommittedPack(ctx context.Context, tree dagql.ObjectResult[*Directory], pack *engineutil.GitUncommittedPack) (inst dagql.ObjectResult[*Directory], rerr error) {
	if pack.PatchPath == "" && len(pack.NestedRepositories) == 0 {
		return tree, nil
	}
	srv := dagql.CurrentDagqlServer(ctx)
	query, err := CurrentQuery(ctx)
	if err != nil {
		return inst, err
	}
	parent, err := tree.Self().Snapshot.GetOrEval(ctx, tree.Result)
	if err != nil {
		return inst, fmt.Errorf("get canonical checkout snapshot: %w", err)
	}
	treePath, err := tree.Self().Dir.GetOrEval(ctx, tree.Result)
	if err != nil {
		return inst, fmt.Errorf("get canonical checkout path: %w", err)
	}

	bkref, err := query.SnapshotManager().New(ctx, parent,
		bkcache.WithRecordType(bkclient.UsageRecordTypeRegular),
		bkcache.WithDescription("git uncommitted changes"))
	if err != nil {
		return inst, err
	}
	defer func() {
		if rerr != nil && bkref != nil {
			bkref.Release(context.WithoutCancel(ctx))
		}
	}()

	err = MountRef(ctx, bkref, func(root string, _ *mount.Mount) error {
		checkoutDir, err := fs.RootPath(root, treePath)
		if err != nil {
			return err
		}
		head, err := runGitEnv(ctx, checkoutDir, "rev-parse", "HEAD")
		if err != nil {
			return fmt.Errorf("read canonical checkout HEAD: %w", err)
		}
		if strings.TrimSpace(head) != pack.HeadSHA {
			return fmt.Errorf("canonical checkout HEAD %s does not match uncommitted patch %s", strings.TrimSpace(head), pack.HeadSHA)
		}

		if pack.PatchPath != "" {
			applyCtx := withGitView(ctx, gitutil.View{ReadOnly: []string{pack.PatchPath}})
			if _, err := runGitEnv(applyCtx, checkoutDir, "apply", "--binary", "--whitespace=nowarn", pack.PatchPath); err != nil {
				return fmt.Errorf("apply uncommitted patch: %w", err)
			}
		}

		for _, nested := range pack.NestedRepositories {
			clean := filepath.Clean(filepath.FromSlash(nested))
			if clean == "." || clean == "" || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
				return fmt.Errorf("invalid nested repository path %q", nested)
			}
			nestedRoot, err := fs.RootPath(checkoutDir, clean)
			if err != nil {
				return fmt.Errorf("resolve nested repository path %q: %w", nested, err)
			}
			if err := os.MkdirAll(nestedRoot, 0o755); err != nil {
				return fmt.Errorf("create nested repository boundary %q: %w", nested, err)
			}
			if _, err := runGitEnv(ctx, nestedRoot, "init", "-q"); err != nil {
				return fmt.Errorf("create nested repository boundary %q: %w", nested, err)
			}
		}
		return nil
	})
	if err != nil {
		return inst, err
	}

	snap, err := bkref.Commit(ctx)
	if err != nil {
		return inst, err
	}
	bkref = nil
	dir := &Directory{
		Platform: query.Platform(),
		Services: slices.Clone(tree.Self().Services),
		Dir:      new(LazyAccessor[string, *Directory]),
		Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
	}
	dir.SetPath(treePath)
	dir.SetSnapshot(snap)
	inst, err = dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
	if err == nil {
		inst, err = inst.WithDigestOver(ctx, func(digests dagql.InputDigests) (digest.Digest, error) {
			return gitUncommittedDigest(ctx, digests, tree, pack)
		})
	}
	if err != nil {
		_ = dir.OnRelease(context.WithoutCancel(ctx))
		return inst, err
	}
	return inst, nil
}

// gitUncommittedDigest identifies a checkout with uncommitted changes by what
// it is made of, HEAD's checkout and what pack applies to it, without hashing
// its files. Each session reads the changes again; reading the same ones, it
// then reads the same checkout as the sessions before it, and finds what they
// computed from it.
func gitUncommittedDigest(ctx context.Context, digests dagql.InputDigests, tree dagql.ObjectResult[*Directory], pack *engineutil.GitUncommittedPack) (_ digest.Digest, rerr error) {
	treeDigest, err := digests.Of(ctx, tree)
	if err != nil {
		return "", fmt.Errorf("canonical checkout digest: %w", err)
	}
	var patchDigest digest.Digest
	if pack.PatchPath != "" {
		patch, err := os.Open(pack.PatchPath)
		if err != nil {
			return "", fmt.Errorf("open uncommitted patch: %w", err)
		}
		defer func() { rerr = errors.Join(rerr, patch.Close()) }()
		patchDigest, err = digest.FromReader(patch)
		if err != nil {
			return "", fmt.Errorf("hash uncommitted patch: %w", err)
		}
	}
	inputs := []string{"gitUncommitted", treeDigest.String(), pack.HeadSHA, patchDigest.String()}
	return hashutil.HashStrings(append(inputs, pack.NestedRepositories...)...), nil
}

func reconstructGitDir(ctx context.Context, root string, pack *engineutil.GitCheckoutPack, originURL string) error {
	if err := initCanonicalGitDir(ctx, root, pack); err != nil {
		return err
	}

	if pack.HeadSHA != "" {
		if pack.BundlePath == "" {
			return fmt.Errorf("checkout pack for %s is missing its bundle file", pack.HeadSHA)
		}

		// The bundle carries every branch and tag; fetching validates object
		// connectivity along the way, so a torn or truncated pack fails here
		// rather than surfacing later as a subtly broken repository.
		// --update-head-ok (from the shared helper) lets the fetch advance the
		// branch HEAD symbolically points at (set just above): this is a
		// scratch reconstruction with no meaningful work tree, so git's
		// "refusing to fetch into checked-out branch" guard does not apply.
		// HEAD is also advertised by PackCheckout and can be the only ref in
		// a detached checkout, such as a materialized Workspace.git.directory.
		// Fetch it explicitly so its objects exist before restoring HEAD below.
		// The history of a shallow clone is cut where its shallow file says,
		// written first so that the fetch checks it only down to there.
		if len(pack.Shallow) > 0 {
			shallow := strings.Join(pack.Shallow, "\n") + "\n"
			if err := os.WriteFile(filepath.Join(root, ".git", "shallow"), []byte(shallow), 0o644); err != nil {
				return fmt.Errorf("write shallow boundary: %w", err)
			}
		}
		if err := fetchGitBundleRefspecs(ctx, root, pack.BundlePath, []string{"+refs/*:refs/*", "HEAD"}); err != nil {
			return fmt.Errorf("fetch checkout pack: %w", err)
		}
		if err := finishCanonicalGitHead(ctx, root, pack); err != nil {
			return err
		}
	}
	return finishCanonicalGitDir(ctx, root, pack, originURL)
}

// ValidateGitTreesCommits reports whether commits name the trees of a scoped
// read canonically: full lowercase object names, sorted, without repeats. The
// list is part of the key of the reconstruction, so one set of commits is one
// key.
func ValidateGitTreesCommits(commits []string) error {
	for i, commit := range commits {
		if (len(commit) != 40 && len(commit) != 64) || strings.Trim(commit, "0123456789abcdef") != "" {
			return fmt.Errorf("%q is not a full commit name", commit)
		}
		if i > 0 && commits[i-1] >= commit {
			return fmt.Errorf("commits must be sorted, without repeats: %q after %q", commit, commits[i-1])
		}
	}
	return nil
}

// gitTreesCommits is the sorted commits of a trees pack: HEAD and the commits
// the request named, each once.
func gitTreesCommits(head string, named []string) []string {
	commits := append([]string{head}, named...)
	slices.Sort(commits)
	return slices.Compact(commits)
}

// reconstructGitTreesDir builds the scoped repository of a trees pack: its
// history is cut at HEAD and the named commits, written first so that nothing
// below checks for their parents, and the pack is indexed as it is. Those
// commits, with their trees and blobs, must all be there: a torn pack fails
// here, not as a missing object when a tree is read.
//
// The cut of the repository is its own, and not the cut of the checkout: the
// pack of a checkout that is not shallow is cut too. What the checkout's own
// cut and tags are is in the pack's metadata, and the repository keeps it as a
// digest for the identity of what is read from it (see checkoutHistoryDigest).
func reconstructGitTreesDir(ctx context.Context, root string, pack *engineutil.GitCheckoutPack, named []string) error {
	if pack.HeadSHA == "" || pack.BundlePath == "" {
		return fmt.Errorf("trees pack for %q is missing its commits or pack file", pack.HeadSHA)
	}
	commits := gitTreesCommits(pack.HeadSHA, named)
	if err := initCanonicalGitDir(ctx, root, pack); err != nil {
		return err
	}
	shallow := strings.Join(commits, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(root, ".git", "shallow"), []byte(shallow), 0o644); err != nil {
		return fmt.Errorf("write shallow boundary: %w", err)
	}
	f, err := os.Open(pack.BundlePath)
	if err != nil {
		return err
	}
	// Without --strict, index-pack does not fsck the objects: the trees are
	// pinned by their commits' names, as the remote path's are.
	_, indexErr := runWorkspaceCommitGitInput(ctx, root, nil, f, "index-pack", "--stdin")
	if err := errors.Join(indexErr, f.Close()); err != nil {
		return fmt.Errorf("index trees pack: %w", err)
	}
	// Every object of the commits and their trees must have come with the pack.
	closure := append([]string{"rev-list", "--objects", "--no-object-names", "--no-walk", "--missing=error"}, commits...)
	if err := runWorkspaceCommitGitStream(ctx, root, nil, nil, io.Discard, closure...); err != nil {
		return fmt.Errorf("trees pack is incomplete: %w", err)
	}
	if err := finishCanonicalGitHead(ctx, root, pack); err != nil {
		return err
	}
	if err := writeGitCheckoutHistory(ctx, root, checkoutHistoryDigest(pack.Shallow, pack.Refs)); err != nil {
		return err
	}
	return finishCanonicalGitDir(ctx, root, pack, "")
}

// reconstructGitDirIncremental brings a copy of an earlier reconstruction of
// the same checkout to pack's state. The pack holds only the objects the
// earlier reconstruction lacks, and pack.Refs every branch and tag; refs are
// set to exactly those, and the configuration is written afresh.
func reconstructGitDirIncremental(ctx context.Context, root string, pack *engineutil.GitCheckoutPack, originURL string) error {
	if pack.HeadSHA == "" {
		return fmt.Errorf("relative checkout pack has no HEAD")
	}
	// The earlier state's remotes and selection live in the config.
	if err := os.Remove(filepath.Join(root, ".git", "config")); err != nil {
		return fmt.Errorf("reset reconstructed git config: %w", err)
	}
	if err := initCanonicalGitDir(ctx, root, pack); err != nil {
		return err
	}
	if pack.BundlePath != "" {
		// Unbundling checks that the bundle's prerequisites are present and
		// indexes its objects, without touching any ref.
		bundleCtx := withGitView(ctx, gitutil.View{ReadOnly: []string{pack.BundlePath}})
		if _, err := runGitEnv(bundleCtx, root, "bundle", "unbundle", pack.BundlePath); err != nil {
			return fmt.Errorf("unbundle checkout pack: %w", err)
		}
	}

	want := make(map[string]string, len(pack.Refs))
	for _, ref := range pack.Refs {
		want[ref.Name] = ref.Sha
	}
	have, err := runGitEnv(ctx, root, "for-each-ref", "--format=%(refname)")
	if err != nil {
		return err
	}
	// Deletions go first, in their own transaction: one transaction cannot
	// delete a ref and create another that its name contains or extends
	// (topic, topic/sub).
	var deletes, updates strings.Builder
	for _, name := range strings.Fields(have) {
		if _, ok := want[name]; !ok {
			deletes.WriteString("delete " + name + "\n")
		}
	}
	for _, ref := range pack.Refs {
		updates.WriteString("update " + ref.Name + " " + ref.Sha + "\n")
	}
	git := gitutil.NewEngineGitCLI(gitutil.WithDir(root))
	if deletes.Len() > 0 {
		if _, err := git.RunWithStdin(ctx, strings.NewReader(deletes.String()), "update-ref", "--stdin"); err != nil {
			return fmt.Errorf("delete checkout refs: %w", err)
		}
	}
	// update-ref refuses a ref to an object the repository does not have.
	if _, err := git.RunWithStdin(ctx, strings.NewReader(updates.String()), "update-ref", "--stdin"); err != nil {
		return fmt.Errorf("set checkout refs: %w", err)
	}
	if err := finishCanonicalGitHead(ctx, root, pack); err != nil {
		return err
	}
	return finishCanonicalGitDir(ctx, root, pack, originURL)
}

func initCanonicalGitDir(ctx context.Context, root string, pack *engineutil.GitCheckoutPack) error {
	initArgs := []string{"init", "-q", "--initial-branch=main"}
	if pack.ObjectFormat != "" && pack.ObjectFormat != "sha1" {
		initArgs = append(initArgs, "--object-format="+pack.ObjectFormat)
	}
	if _, err := runGitEnv(ctx, root, initArgs...); err != nil {
		return err
	}

	// Point HEAD where the checkout's HEAD points. For an unborn branch this
	// is all there is to reconstruct.
	if pack.HeadRef != "" {
		if _, err := runGitEnv(ctx, root, "symbolic-ref", "HEAD", pack.HeadRef); err != nil {
			return err
		}
	}
	return nil
}

// finishCanonicalGitHead points HEAD at the packed commit, once its objects
// and the checkout's refs are in place, and rebuilds the derived state.
func finishCanonicalGitHead(ctx context.Context, root string, pack *engineutil.GitCheckoutPack) error {
	switch {
	case pack.HeadRef != "":
		// The symbolic HEAD normally lands with the fetched branches; a
		// HEAD outside refs/heads (which --branches does not pack) is
		// created at the packed HEAD commit.
		if _, err := runGitEnv(ctx, root, "rev-parse", "-q", "--verify", pack.HeadRef); err != nil {
			if _, err := runGitEnv(ctx, root, "update-ref", pack.HeadRef, pack.HeadSHA); err != nil {
				return err
			}
		}
	default:
		// Detached HEAD.
		if _, err := runGitEnv(ctx, root, "update-ref", "--no-deref", "HEAD", pack.HeadSHA); err != nil {
			return err
		}
	}

	// The index is derived state; rebuild it from HEAD with stat data
	// zeroed so identical ref states reconstruct identical bytes.
	if _, err := runGitEnv(ctx, root, "read-tree", "HEAD"); err != nil {
		return err
	}
	if _, err := runGitEnv(ctx, root, "pack-refs", "--all"); err != nil {
		return err
	}
	return nil
}

func finishCanonicalGitDir(ctx context.Context, root string, pack *engineutil.GitCheckoutPack, originURL string) error {
	// Preserve named routing and captured selection for consumers mounting
	// Workspace.git.directory. Older clients supply only an origin URL.
	if pack.HasRemoteMetadata {
		remotes := checkoutGitRemotes(pack.Remotes)
		for _, remote := range remotes {
			if err := writeGitCheckoutRemote(ctx, gitutil.NewEngineGitCLI(gitutil.WithDir(root)), remote); err != nil {
				return err
			}
		}
		if err := writeGitRemoteSelection(ctx, gitutil.NewEngineGitCLI(gitutil.WithDir(root)), remotes, pack.UpstreamRemote); err != nil {
			return err
		}
	} else if originURL != "" {
		if _, err := runGitEnv(ctx, root, "remote", "add", "origin", originURL); err != nil {
			return fmt.Errorf("set origin remote: %w", err)
		}
	}

	// Strip state that is mutable, host-specific, or scratch: none of it is
	// part of "the repository at this ref state", and keeping it would make
	// otherwise identical reconstructions diverge. Bundle imports normalize
	// their canonical repositories with the same helper.
	return normalizeCanonicalGitDir(filepath.Join(root, ".git"))
}

// DropRootGitPointerFile returns dir without a `.git` regular file at its
// root, leaving a `.git` directory (or its absence) untouched.
//
// Checkouts created by `git worktree` and `git submodule` have a .git pointer
// file whose gitdir target lives on the client host; inside the engine that
// pointer is dangling by construction, and its only effect is to break git's
// repository discovery for anything that runs near the synced tree. Module
// contexts and workspaces represent a checkout's work tree -- git-ness is
// provided canonically via MaterializeHostGitCheckout -- so the raw pointer
// is dropped at load time to prevent discovery failures in the engine.
func DropRootGitPointerFile(
	ctx context.Context,
	dag *dagql.Server,
	dir dagql.ObjectResult[*Directory],
) (dagql.ObjectResult[*Directory], error) {
	st, err := dir.Self().Stat(ctx, dir, dag, ".git", true)
	if err != nil {
		if errors.Is(err, iofs.ErrNotExist) {
			return dir, nil
		}
		return dir, err
	}
	if st.FileType != FileTypeRegular {
		return dir, nil
	}
	var cleaned dagql.ObjectResult[*Directory]
	if err := dag.Select(ctx, dir, &cleaned, dagql.Selector{
		Field: "withoutFile",
		Args:  []dagql.NamedInput{{Name: "path", Value: dagql.String(".git")}},
	}); err != nil {
		return dir, fmt.Errorf("drop .git pointer file: %w", err)
	}
	return cleaned, nil
}
