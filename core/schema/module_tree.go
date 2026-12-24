package schema

import (
	"context"
	"fmt"
	"path"
	"path/filepath"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/engineutil"
)

// moduleTreePath resolves a local address against a module's own tree: an
// absolute address from the tree's root, a relative one from the module's
// directory. The result is relative to the tree's root, and never leaves it.
func moduleTreePath(moduleDir, address string) (string, error) {
	var target string
	if path.IsAbs(address) {
		target = path.Clean(address)[1:]
	} else {
		target = path.Join(moduleDir, address)
	}
	if target == "" {
		target = "."
	}
	if !filepath.IsLocal(target) && target != "." {
		return "", fmt.Errorf("%q leaves the module's own tree", address)
	}
	return target, nil
}

// callerTreeIsACommit is whether the tree callerTreeModuleSource reads for a
// caller is that of a commit, which the module of a plan made again at another
// commit finds again at its own: a workspace identified by its content, or a
// module served from a revision of a Git tree. A tree on a host is not.
func callerTreeIsACommit(caller dagql.ObjectResult[*core.Module]) bool {
	if caller.Self() == nil || !caller.Self().Source.Valid {
		return false
	}
	src := caller.Self().Source.Value.Self()
	if src == nil {
		return false
	}
	if ws := src.Workspace.Self(); ws != nil {
		return ws.HasContentIdentity()
	}
	return src.CarriesRevision()
}

// callerTreeModuleSource loads the module at a local address inside the tree
// the calling module was loaded from: the workspace it was loaded through, or
// else its git repository at the pinned commit, the directory it was built
// from, or its context directory on the host.
func callerTreeModuleSource(
	ctx context.Context,
	dag *dagql.Server,
	caller dagql.ObjectResult[*core.Module],
	address string,
) (inst dagql.ObjectResult[*core.ModuleSource], _ error) {
	if !caller.Self().Source.Valid || caller.Self().Source.Value.Self() == nil {
		return inst, fmt.Errorf("module %q has no source to resolve %q in", caller.Self().Name(), address)
	}
	src := caller.Self().Source.Value.Self()
	target, err := moduleTreePath(src.SourceRootSubpath, address)
	if err != nil {
		return inst, err
	}
	if src.Kind == core.ModuleSourceKindLocal {
		if err := checkHostTreePath(ctx, src, target); err != nil {
			return inst, err
		}
	}
	if src.Workspace.Self() != nil {
		// Resolved through the workspace, as a local dependency is: the
		// module's source then holds its own files, and an edit elsewhere in
		// the tree leaves it the same module.
		err := dag.Select(ctx, src.Workspace, &inst, dagql.Selector{
			Field: "moduleSource",
			Args:  []dagql.NamedInput{{Name: "path", Value: dagql.String(path.Join("/", target))}},
		})
		return inst, err
	}
	switch src.Kind {
	case core.ModuleSourceKindGit:
		return directoryTreeModuleSource(ctx, dag, src.Git.UnfilteredContextDir, target, &src.Git.CloneRef, treeGit{})
	case core.ModuleSourceKindDir:
		return directoryTreeModuleSource(ctx, dag, src.DirSrc.OriginalContextDir, target, src.DirSrc.OriginRoot, treeGit{hostPath: src.DirSrc.OriginHostPath, repo: src.DirSrc.OriginGit})
	case core.ModuleSourceKindLocal:
		return hostTreeModuleSource(ctx, dag, src, target)
	default:
		return inst, fmt.Errorf("module %q has no tree to resolve %q in", caller.Self().Name(), address)
	}
}

// directoryTreeModuleSource loads the module at target in tree. The source
// keeps originRoot, the identity of the caller's tree, so its cache volumes
// are namespaced like the same module loaded directly. A nil originRoot is a
// tree without one. git is where the source resolves contextual git from.
func directoryTreeModuleSource(
	ctx context.Context,
	dag *dagql.Server,
	tree dagql.ObjectResult[*core.Directory],
	target string,
	originRoot *string,
	git treeGit,
) (inst dagql.ObjectResult[*core.ModuleSource], _ error) {
	if tree.Self() == nil {
		return inst, fmt.Errorf("the calling module's tree is not loaded")
	}
	args := []dagql.NamedInput{{Name: "sourceRootPath", Value: dagql.String(target)}}
	if originRoot != nil {
		args = append(args, dagql.NamedInput{Name: "originRoot", Value: dagql.Opt(dagql.String(*originRoot))})
	}
	if git.hostPath != "" {
		args = append(args, dagql.NamedInput{Name: "originHostPath", Value: dagql.String(git.hostPath)})
	}
	if git.repo.Self() != nil {
		repoID, err := git.repo.ID()
		if err != nil {
			return inst, err
		}
		args = append(args, dagql.NamedInput{Name: "originGit", Value: dagql.Opt(dagql.NewID[*core.GitRepository](repoID))})
	}
	err := dag.Select(ctx, tree, &inst, dagql.Selector{
		Field: "asModuleSource",
		Args:  args,
	})
	return inst, err
}

// hostTree is the context directory of a local module source on its host, and
// the context that reaches that host.
func hostTree(ctx context.Context, src *core.ModuleSource) (context.Context, *engineutil.Client, string, error) {
	root, err := src.LocalContextDirectoryPath()
	if err != nil {
		return nil, nil, "", err
	}
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return nil, nil, "", err
	}
	// The module's files are on the host of the client that loaded it, not of
	// the process calling serveModule.
	hostMetadata, err := core.LocalSourceHostClientMetadata(ctx, query, src)
	if err != nil {
		return nil, nil, "", err
	}
	hostCtx := engine.ContextWithClientMetadata(ctx, hostMetadata)
	bk, err := query.Engine(hostCtx)
	if err != nil {
		return nil, nil, "", err
	}
	return hostCtx, bk, root, nil
}

// checkHostTreePath refuses a target that a symlink takes out of the tree of a
// local module source.
func checkHostTreePath(ctx context.Context, src *core.ModuleSource, target string) error {
	hostCtx, bk, root, err := hostTree(ctx, src)
	if err != nil {
		return err
	}
	realRoot, err := bk.RealCallerHostPath(hostCtx, root)
	if err != nil {
		return err
	}
	realTarget, err := bk.RealCallerHostPath(hostCtx, filepath.Join(root, target))
	if err != nil {
		return err
	}
	if rel, err := filepath.Rel(realRoot, realTarget); err != nil || (!filepath.IsLocal(rel) && rel != ".") {
		return fmt.Errorf("%q leaves the module's own tree through a symlink", target)
	}
	return nil
}

func hostTreeModuleSource(
	ctx context.Context,
	dag *dagql.Server,
	src *core.ModuleSource,
	target string,
) (inst dagql.ObjectResult[*core.ModuleSource], _ error) {
	hostCtx, _, root, err := hostTree(ctx, src)
	if err != nil {
		return inst, err
	}
	// Loaded as a directory, like a git tree: a local module source reads its
	// files through the calling process, whose container does not hold them.
	var tree dagql.ObjectResult[*core.Directory]
	if err := dag.Select(hostCtx, dag.Root(), &tree,
		dagql.Selector{Field: "host"},
		dagql.Selector{
			Field: "directory",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.String(root)},
				{Name: "exclude", Value: dagql.ArrayInput[dagql.String]{".git"}},
			},
		},
	); err != nil {
		return inst, err
	}
	// A local context has no identity of its own: its modules are identified
	// by their subpath, as a local module source is.
	localRoot := ""
	return directoryTreeModuleSource(ctx, dag, tree, target, &localRoot, treeGit{hostPath: root})
}

// treeGit is where a module loaded from a module's tree resolves contextual
// git, when the tree carries no .git: the checkout at hostPath on the host,
// for a tree read from the host, or repo, the contextual git of the git
// module the tree is from.
type treeGit struct {
	hostPath string
	repo     dagql.ObjectResult[*core.GitRepository]
}
