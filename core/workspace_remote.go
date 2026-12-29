package core

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/dagger/dagger/core/gitref"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/dagger/dagger/util/gitutil"
)

// WorkspaceRemoteRef is a git ref that denotes a workspace: a clone ref, an
// optional version, the subdirectory the workspace root sits in, and which
// selector syntax named it.
type WorkspaceRemoteRef struct {
	CloneRef        string
	Version         string
	WorkspaceSubdir string
	Selector        gitref.SelectorType
}

// ParseWorkspaceRemoteRef parses a remote workspace ref, in either the
// explicit `#` selector form or the Go-like `@` form, following a dagger-get
// redirect when the host publishes one.
//
// Both the `-W <ref>` selection path and an [[include]] whose source is a git
// ref come through here, so a vanity ref means the same thing in a dagger.toml
// as it does on the command line.
func ParseWorkspaceRemoteRef(ctx context.Context, remoteRef string) (WorkspaceRemoteRef, error) {
	return parseWorkspaceRemoteRefWithResolver(ctx, remoteRef, ResolveDaggerGetRedirect)
}

// parseWorkspaceRemoteRefWithResolver is ParseWorkspaceRemoteRef with the
// redirect lookup injected, so tests can parse without reaching the network.
func parseWorkspaceRemoteRefWithResolver(
	ctx context.Context,
	remoteRef string,
	resolve func(context.Context, string) (string, error),
) (WorkspaceRemoteRef, error) {
	// A # selector is the explicit Git URL form: protocol://repo#ref:subpath.
	if strings.Contains(remoteRef, "#") {
		parsedRef, err := ParseGitRefString(ctx, remoteRef)
		if err != nil {
			return WorkspaceRemoteRef{}, err
		}
		workspaceSubdir, err := normalizeWorkspaceRemoteSubdir(parsedRef.RepoRootSubdir)
		if err != nil {
			return WorkspaceRemoteRef{}, fmt.Errorf("invalid git subdir in workspace ref %q: %w", remoteRef, err)
		}
		cloneRef := parsedRef.SourceCloneRef
		resolvedRef, err := resolve(ctx, cloneRef)
		if err != nil {
			return WorkspaceRemoteRef{}, err
		}
		if resolvedRef != cloneRef {
			// A redirect may point into a subdirectory of the repository it
			// names, so the fragment's own subdir hangs off that one.
			redirected, err := ParseGitRefString(ctx, resolvedRef)
			if err != nil {
				return WorkspaceRemoteRef{}, err
			}
			cloneRef = redirected.SourceCloneRef
			resolvedSubdir := redirected.RepoRootSubdir
			if resolvedSubdir == "/" {
				resolvedSubdir = "."
			}
			workspaceSubdir, err = normalizeWorkspaceRemoteSubdir(filepath.Join(resolvedSubdir, workspaceSubdir))
			if err != nil {
				return WorkspaceRemoteRef{}, err
			}
		}
		return WorkspaceRemoteRef{
			CloneRef:        cloneRef,
			Version:         parsedRef.ModVersion,
			WorkspaceSubdir: workspaceSubdir,
			Selector:        parsedRef.Selector,
		}, nil
	}

	// The @ selector uses Go-like import path semantics, with any path after the
	// repository root identifying the workspace subdirectory.
	remoteRef, err := resolve(ctx, remoteRef)
	if err != nil {
		return WorkspaceRemoteRef{}, err
	}
	parsedRef, err := ParseGitRefString(ctx, remoteRef)
	if err != nil {
		return WorkspaceRemoteRef{}, err
	}
	workspaceSubdir := "."
	if parsedRef.RepoRootSubdir != "/" && parsedRef.RepoRootSubdir != "." {
		workspaceSubdir = parsedRef.RepoRootSubdir
	}
	return WorkspaceRemoteRef{
		CloneRef:        parsedRef.SourceCloneRef,
		Version:         parsedRef.ModVersion,
		WorkspaceSubdir: workspaceSubdir,
		Selector:        parsedRef.Selector,
	}, nil
}

// normalizeWorkspaceRemoteSubdir cleans a workspace subdirectory and refuses
// one that escapes the repository.
func normalizeWorkspaceRemoteSubdir(subdir string) (string, error) {
	if subdir == "" {
		return ".", nil
	}
	subdir = filepath.Clean(subdir)
	subdir = strings.TrimPrefix(subdir, string(filepath.Separator))
	if subdir == "" || subdir == "." {
		return ".", nil
	}
	if !filepath.IsLocal(subdir) {
		return "", fmt.Errorf("path points outside repository: %q", subdir)
	}
	return subdir, nil
}

// workspaceGitRefSelector picks how a remote workspace ref resolves. HEAD
// without a selector and literal ref resolution, unless an @ selector carries a
// SemVer query this API version supports. A literal ref named by a full commit
// SHA is pinned to that commit (workspaceGitPin).
func workspaceGitRefSelector(remote WorkspaceRemoteRef, supportsVersionQueries bool) dagql.Selector {
	refSelector := dagql.Selector{Field: "head"}
	if remote.Version == "" {
		return refSelector
	}
	refSelector = dagql.Selector{
		Field: "ref",
		Args:  []dagql.NamedInput{{Name: "name", Value: dagql.String(remote.Version)}},
	}
	if remote.Selector != gitref.ModuleVersionSelector ||
		!supportsVersionQueries ||
		!IsReleaseVersionQuery(remote.Version) {
		if pin := workspaceGitPin(remote); pin != "" {
			refSelector.Args = append(refSelector.Args, dagql.NamedInput{Name: "commit", Value: dagql.String(pin)})
		}
		return refSelector
	}
	refSelector = dagql.Selector{
		Field: "latest",
		Args: []dagql.NamedInput{{
			Name:  "version",
			Value: dagql.String(remote.Version),
		}},
	}
	if remote.WorkspaceSubdir != "." {
		refSelector.Args = append(refSelector.Args, dagql.NamedInput{
			Name:  "tagPrefix",
			Value: dagql.String(remote.WorkspaceSubdir),
		})
	}
	return refSelector
}

// workspaceGitPin is the commit a remote workspace ref's git calls are pinned
// to: its version, when that is a full commit SHA, as a Git module at a commit
// pins its own (ParsedGitRefString.GitRef). The workspace and the modules in
// it at that commit then resolve through the same calls, and so share one
// checkout, and the pinned resolution checks the session's access to the
// repository, which a SHA alone doesn't.
func workspaceGitPin(remote WorkspaceRemoteRef) string {
	if gitutil.IsCommitSHA(remote.Version) {
		return remote.Version
	}
	return ""
}

// CloneWorkspaceGitTree resolves a remote workspace ref and returns its tree.
// Going through the ordinary git(url).head / .ref(name) / .latest(version)
// selectors is what records the resolved commit in the workspace lockfile.
func CloneWorkspaceGitTree(
	ctx context.Context,
	dag *dagql.Server,
	remote WorkspaceRemoteRef,
) (dagql.ObjectResult[*Directory], dagql.ObjectResult[*GitRef], error) {
	supportsVersionQueries := AfterVersion(workspace.VersionQueriesVersion).Contains(dag.View)

	repoSelector := dagql.Selector{
		Field: "git",
		Args: []dagql.NamedInput{
			{Name: "url", Value: dagql.String(remote.CloneRef)},
		},
	}
	if pin := workspaceGitPin(remote); pin != "" {
		repoSelector.Args = append(repoSelector.Args, dagql.NamedInput{Name: "commit", Value: dagql.String(pin)})
	}
	var gitRef dagql.ObjectResult[*GitRef]
	err := dag.Select(ctx, dag.Root(), &gitRef,
		repoSelector,
		workspaceGitRefSelector(remote, supportsVersionQueries),
	)
	if err != nil {
		return dagql.ObjectResult[*Directory]{}, gitRef, fmt.Errorf("resolving repo ref: %w", err)
	}

	var tree dagql.ObjectResult[*Directory]
	err = dag.Select(ctx, gitRef, &tree,
		dagql.Selector{
			Field: "tree",
			Args: []dagql.NamedInput{
				{Name: "discardGitDir", Value: dagql.NewBoolean(true)},
			},
		},
	)
	if err != nil {
		return tree, gitRef, fmt.Errorf("cloning repo: %w", err)
	}
	return tree, gitRef, nil
}

// LoadGitWorkspaceSparseTree loads the files of a workspace's commit that
// loading it reads, and the lists of its tree. It's nil for a repository that
// isn't remote, which has its objects at hand.
func LoadGitWorkspaceSparseTree(
	ctx context.Context,
	dag *dagql.Server,
	gitRef dagql.ObjectResult[*GitRef],
	cwd string,
) (*GitSparseTree, error) {
	if _, ok := gitRef.Self().Backend.(*RemoteGitRef); !ok {
		return nil, nil
	}
	// The lists first: the tree is made from them, and a workspace needs only
	// them to be identified by what it reads.
	var lists, root dagql.ObjectResult[*Directory]
	args := []dagql.NamedInput{{Name: "cwd", Value: dagql.String(cwd)}}
	if err := dag.Select(ctx, gitRef, &lists, dagql.Selector{Field: "__sparseWorkspaceLists", Args: args}); err != nil {
		return nil, err
	}
	if err := dag.Select(ctx, gitRef, &root, dagql.Selector{Field: "__sparseWorkspaceTree", Args: args}); err != nil {
		return nil, err
	}
	sparse := &GitSparseTree{Root: root, ListsDir: lists}
	sparse.DemandLists(ctx, dag)
	return sparse, nil
}

// LoadGitSparseFiles loads a sparse tree holding exactly files, identified by
// their object IDs, from repo, a workspace's repository without the head its
// workspace pins it to.
func LoadGitSparseFiles(
	ctx context.Context,
	dag *dagql.Server,
	repo dagql.ObjectResult[*GitRepository],
	files *GitSparseReadFiles,
) (dagql.ObjectResult[*Directory], error) {
	var root dagql.ObjectResult[*Directory]
	args := []dagql.NamedInput{{Name: "files", Value: dagql.ArrayInput[dagql.String](dagql.NewStringArray(files.Files...))}}
	if len(files.Dirs) > 0 {
		args = append(args, dagql.NamedInput{Name: "dirs", Value: dagql.ArrayInput[dagql.String](dagql.NewStringArray(files.Dirs...))})
	}
	err := dag.Select(ctx, repo, &root, dagql.Selector{Field: "__sparseFiles", Args: args})
	return root, err
}

// loadGitSparseFilesWritten is LoadGitSparseFiles with the files written before
// it returns, so that fetching and writing them is the load's time and failing to
// is the load's failure. A read whose files another engine's record offers is
// left to be downloaded by its first use. One another engine wrote and offers no
// files of is left too: its first use fetches them, and none does if the
// record's answers are enough.
func loadGitSparseFilesWritten(
	ctx context.Context,
	dag *dagql.Server,
	repo dagql.ObjectResult[*GitRepository],
	files []string,
) (dagql.ObjectResult[*Directory], error) {
	root, err := LoadGitSparseFiles(ctx, dag, repo, &GitSparseReadFiles{Files: files})
	if err != nil {
		return root, err
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return root, err
	}
	if !cache.HasPartOffer(root, "snapshot") {
		err = cache.Sync(dagql.ContextWithServer(ctx, dag), root)
	}
	return root, err
}

// GitFilesLoaderOf loads the files a workspace's plan reads from repo, its
// workspace's repository without the head it pins it to, as reads by object ID
// (LoadGitSparseFiles). A read is identified by its objects and not by a
// commit, so the commits that don't change a file read it once, and an engine
// that holds the record reads it without the mirror.
func GitFilesLoaderOf(dag *dagql.Server, repo dagql.ObjectResult[*GitRepository]) GitFilesLoader {
	return func(ctx context.Context, files []string) (GitFileReader, error) {
		root, err := loadGitSparseFilesWritten(ctx, dag, repo, files)
		if err != nil {
			return nil, err
		}
		return func(ctx context.Context, p string) ([]byte, error) {
			return DirectoryReadFile(ctx, root, p)
		}, nil
	}
}

// GitSparseFilesMountOf loads the files a workspace's sparse tree holds from
// repo, its workspace's repository without the head it pins it to, as a read by
// object ID (LoadGitSparseFiles). The read is identified by its objects and not
// by a commit, so a commit that changes none of the files has the same read as
// the commit before it, and an engine that holds the record has the files
// without the mirror.
func GitSparseFilesMountOf(dag *dagql.Server, repo dagql.ObjectResult[*GitRepository]) GitSparseFilesMount {
	return func(ctx context.Context, files []string, use func(dir string) error) error {
		root, err := ProfStepValue(ctx, "git.sparse.tree.load", "", func(ctx context.Context, op *wcprof.Op) (dagql.ObjectResult[*Directory], error) {
			SetProfIdentf(op, "files=%d", len(files))
			return loadGitSparseFilesWritten(ctx, dag, repo, files)
		})
		if err != nil {
			return err
		}
		// The mount op ends when use starts, so it holds what it takes to have
		// the files at hand (evaluating the read's snapshot, which installs it
		// when the read is held only as another engine's record) and not what use
		// then does with them.
		mountCtx, mountOp := wcprof.BeginOp(ctx, wcprof.OpKindIO, "git.sparse.tree.mount", wcprof.OpOpts{WorkType: wcprof.WorkTypeEngine})
		entered := false
		// A read held only as another engine's record decodes its snapshot
		// from the server in the context.
		err = root.Self().Mount(dagql.ContextWithServer(mountCtx, dag), root, func(dir string) error {
			entered = true
			mountOp.End(wcprof.OutcomeOK)
			return use(dir)
		})
		if !entered {
			mountOp.End(ProfStepOutcome(err))
		}
		return err
	}
}
