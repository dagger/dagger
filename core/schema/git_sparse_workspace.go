package schema

import (
	"context"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/modules"
	dangv2 "github.com/dagger/dagger/core/sdk/dang/v2"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/dagger/dagger/util/layercopy"
)

type sparseWorkspaceTreeArgs struct {
	Cwd string
}

// pinnedSparseWorkspaceRef reports, for a field of the sparse workspace tree,
// the ref it is selected on, or the selection that makes it so. It is pinned
// like a tree without .git: the commit alone decides these files, so a later
// selection by SHA must not reuse a mutable branch's recipe. A remote ref with
// no name was already looked up by a full SHA through a pinned recipe, as tree
// keeps it, so its sparse tree is its own.
func pinnedSparseWorkspaceRef(ctx context.Context, srv *dagql.Server, parent dagql.ObjectResult[*core.GitRef], field string, args sparseWorkspaceTreeArgs, inst *dagql.ObjectResult[*core.Directory]) (done bool, _ error) {
	ref := parent.Self()
	_, remote := ref.Repo.Self().Backend.(*core.RemoteGitRepository)
	if ref.Ref.Name == ref.Ref.SHA || (ref.Ref.Name == "" && remote) {
		return false, nil
	}
	err := srv.Select(ctx, ref.Repo, inst,
		dagql.Selector{Field: "ref", Args: []dagql.NamedInput{{Name: "name", Value: dagql.NewString(ref.Ref.SHA)}}},
		dagql.Selector{Field: field, Args: []dagql.NamedInput{{Name: "cwd", Value: dagql.NewString(args.Cwd)}}},
	)
	return true, err
}

// sparseWorkspaceLists is the manifest and objects lists of a commit's tree:
// what loading a workspace at it reads, and all a read needs to be identified by
// the files it selects. The files themselves are __sparseWorkspaceTree's.
func (s *gitSchema) sparseWorkspaceLists(ctx context.Context, parent dagql.ObjectResult[*core.GitRef], args sparseWorkspaceTreeArgs) (inst dagql.ObjectResult[*core.Directory], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	if done, err := pinnedSparseWorkspaceRef(ctx, srv, parent, "__sparseWorkspaceLists", args, &inst); done {
		return inst, err
	}
	backend, ok := parent.Self().Backend.(*core.RemoteGitRef)
	if !ok {
		return inst, fmt.Errorf("sparse workspace lists: %T is not a remote ref", parent.Self().Backend)
	}
	// The same key as the tree's, apart from its first word, which is the
	// lists': the two builds are not one.
	refDigest, err := parent.ContentPreferredDigest(ctx)
	if err != nil {
		return inst, err
	}
	// The plan reads the config files by their object IDs, as every other read
	// of the workspace does, so its reads are cached calls of their own: the
	// commits that keep a config file's object keep the read.
	repo, err := gitRepositoryWithoutHead(ctx, srv, parent.Self().Repo)
	if err != nil {
		return inst, fmt.Errorf("sparse workspace lists: %w", err)
	}
	dir, err := backend.SparseWorkspaceLists(ctx, srv, hashutil.HashStrings("lists", refDigest.String(), args.Cwd).String(), core.GitFilesLoaderOf(srv, repo), func(ctx context.Context, files *core.GitTreeFiles) ([]string, error) {
		return planGitWorkspaceFiles(ctx, files, args.Cwd)
	})
	if err != nil {
		return inst, err
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
}

// sparseWorkspaceTree is the files of a commit that the lists
// (__sparseWorkspaceLists) mark as held, with only those fetched.
func (s *gitSchema) sparseWorkspaceTree(ctx context.Context, parent dagql.ObjectResult[*core.GitRef], args sparseWorkspaceTreeArgs) (inst dagql.ObjectResult[*core.Directory], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	if done, err := pinnedSparseWorkspaceRef(ctx, srv, parent, "__sparseWorkspaceTree", args, &inst); done {
		return inst, err
	}
	backend, ok := parent.Self().Backend.(*core.RemoteGitRef)
	if !ok {
		return inst, fmt.Errorf("sparse workspace tree: %T is not a remote ref", parent.Self().Backend)
	}
	// What the tree holds follows from the ref and the directory. The ref's
	// content digest is the same in every session that holds the same
	// credentials for the same commit, which its recipe is not: a secret's call
	// carries a nonce of its own in each session.
	refDigest, err := parent.ContentPreferredDigest(ctx)
	if err != nil {
		return inst, err
	}
	var lists dagql.ObjectResult[*core.Directory]
	if err := srv.Select(ctx, parent, &lists, dagql.Selector{
		Field: "__sparseWorkspaceLists",
		Args:  []dagql.NamedInput{{Name: "cwd", Value: dagql.NewString(args.Cwd)}},
	}); err != nil {
		return inst, err
	}
	// The files are read by their object IDs, as the plan's and every other
	// read of the workspace's are, so the commits that change none of them
	// share the read, and an engine that holds its record needs no fetch.
	repo, err := gitRepositoryWithoutHead(ctx, srv, parent.Self().Repo)
	if err != nil {
		return inst, fmt.Errorf("sparse workspace tree: %w", err)
	}
	dir, err := backend.SparseTree(ctx, hashutil.HashStrings(refDigest.String(), args.Cwd).String(), lists, core.GitSparseFilesMountOf(srv, repo))
	if err != nil {
		return inst, err
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
}

// planGitWorkspaceFiles picks the files of a commit that loading its workspace
// reads: the config files, and the context of each module the workspace's config
// declares and each local module they depend on. It costs two requests, one for
// the config files and every dang.toml and one for the rest, and one more for a
// config that includes another.
//
// The plan only decides how much of a run avoids the full checkout. Every read
// checks by itself whether the sparse tree holds what it selects, so a file
// this misses makes that read slower, not wrong; and a config this can't parse
// is left for module loading to report.
func planGitWorkspaceFiles(ctx context.Context, files *core.GitTreeFiles, cwd string) ([]string, error) {
	configNames := []string{
		workspace.ConfigFileName,
		workspace.LockFileName,
		workspace.LegacyLockFileName,
	}
	configNames = append(configNames, modules.ConfigFilenames()...)
	configs := files.Named(configNames...)
	// Every dang.toml comes with the config files. The walk below reads one for
	// each native module and each Dang entrypoint, and each blob not yet held
	// would be a request of its own.
	if err := files.Fetch(ctx, append(slices.Clone(configs), files.Named(dangv2.ConfigFilename)...)); err != nil {
		return nil, err
	}
	planned := map[string]struct{}{}
	for _, p := range configs {
		planned[p] = struct{}{}
	}

	pathExists := func(_ context.Context, p string) (string, bool, error) {
		p = path.Clean(filepath.ToSlash(p))
		return path.Dir(p), files.Has(p) || files.Tree.IsDir(p), nil
	}
	ws, err := workspace.DetectInRoot(ctx, pathExists, cwd, ".")
	if err != nil {
		return nil, err
	}
	if ws == nil || ws.ConfigFile == "" {
		return slices.Sorted(maps.Keys(planned)), nil
	}

	visited := map[string]struct{}{}
	var visitModule func(dir string)
	visitModule = func(dir string) {
		dir = path.Clean(dir)
		if _, seen := visited[dir]; seen || !filepath.IsLocal(dir) {
			return
		}
		visited[dir] = struct{}{}
		src, err := gitWorkspaceModuleConfig(ctx, files, dir)
		if src == nil {
			if err != nil {
				slog.Debug("sparse workspace tree: skipping module config", "dir", dir, "error", err)
			}
			return
		}
		selected, err := files.Tree.SelectedFiles("", layercopy.Filter{Include: moduleSourceContextIncludes(src)})
		if err != nil {
			slog.Debug("sparse workspace tree: skipping module context", "dir", dir, "error", err)
		}
		for _, p := range selected {
			planned[p] = struct{}{}
		}
		for _, dep := range gitWorkspaceModuleLocalDeps(src) {
			visitModule(path.Join(dir, dep))
		}
	}
	visitConfig := func(file string) *workspace.Config {
		// An included config can have any name, so it may not be fetched yet.
		if err := files.Fetch(ctx, []string{file}); err != nil {
			slog.Debug("sparse workspace tree: skipping workspace config", "file", file, "error", err)
			return nil
		}
		data, err := files.Read(ctx, file)
		if err != nil {
			return nil
		}
		planned[file] = struct{}{}
		dir := path.Dir(file)
		cfg, err := workspace.ParseConfigAt(ctx, data, dir)
		if err != nil {
			slog.Debug("sparse workspace tree: skipping workspace config", "file", file, "error", err)
			return nil
		}
		visitSource := func(source string) {
			if source != "" && workspace.IsLocalRef(source, "") {
				visitModule(workspace.ResolveModuleEntrySource(dir, source))
			}
		}
		for _, name := range slices.Sorted(maps.Keys(cfg.Modules)) {
			visitSource(cfg.Modules[name].Source)
		}
		for _, name := range slices.Sorted(maps.Keys(cfg.SDKs)) {
			visitSource(cfg.SDKs[name].Module)
		}
		for _, envName := range slices.Sorted(maps.Keys(cfg.Env)) {
			env := cfg.Env[envName]
			for _, name := range slices.Sorted(maps.Keys(env.Modules)) {
				visitSource(env.Modules[name].Source)
			}
		}
		return cfg
	}
	if cfg := visitConfig(ws.ConfigFile); cfg != nil {
		for _, include := range cfg.Include {
			if workspace.IsLocalRef(include.Source, "") {
				visitConfig(workspace.ResolveModuleEntrySource(path.Dir(ws.ConfigFile), include.Source))
			}
		}
	}
	return slices.Sorted(maps.Keys(planned)), nil
}

// gitWorkspaceModuleLocalDeps returns the sources a module's config names that
// are paths beside it: its dependencies, toolchains, blueprint and SDK.
func gitWorkspaceModuleLocalDeps(src *core.ModuleSource) []string {
	deps := append(slices.Clone(src.ConfigDependencies), src.ConfigToolchains...)
	if src.ConfigBlueprint != nil {
		deps = append(deps, src.ConfigBlueprint)
	}
	var local []string
	for _, dep := range deps {
		if dep != nil && workspace.IsLocalRef(dep.Source, dep.Pin) {
			local = append(local, dep.Source)
		}
	}
	if src.SDK != nil && workspace.IsLocalRef(src.SDK.Source, "") {
		local = append(local, src.SDK.Source)
	}
	return local
}

// gitWorkspaceModuleConfig reads the module config in dir into a source, with
// the same parsing that loads the module, so its includes are the same. It's
// nil when dir has no config, or none that parses.
func gitWorkspaceModuleConfig(ctx context.Context, files *core.GitTreeFiles, dir string) (*core.ModuleSource, error) {
	for _, filename := range modules.ConfigFilenames() {
		file := path.Join(dir, filename)
		if !files.Has(file) {
			continue
		}
		data, err := files.Read(ctx, file)
		if err != nil {
			return nil, err
		}
		src := &core.ModuleSource{SourceRootSubpath: dir, ConfigFilename: filename}
		if err := (&moduleSourceSchema{}).initFromModConfig(data, src); err != nil {
			return nil, err
		}
		if src.NativeManifest {
			dangConfigPath := path.Join(dir, dangv2.ConfigFilename)
			if err := files.Fetch(ctx, []string{dangConfigPath}); err != nil {
				return nil, err
			}
			dangConfig, err := files.Read(ctx, dangConfigPath)
			if err != nil {
				return nil, err
			}
			src.ConfigDependencies, _, err = dangv2.NativeModuleDependencies(dangConfigPath, dangConfig)
			if err != nil {
				return nil, err
			}
		}
		entrypointDeps, err := entrypointDangDependenciesFrom(src.Entrypoint,
			func(p string) (bool, error) { return files.Has(path.Join(dir, p)), nil },
			func(p string) ([]byte, error) {
				p = path.Join(dir, p)
				if err := files.Fetch(ctx, []string{p}); err != nil {
					return nil, err
				}
				return files.Read(ctx, p)
			})
		if err != nil {
			return nil, err
		}
		src.ConfigDependencies = append(src.ConfigDependencies, entrypointDeps...)
		return src, nil
	}
	return nil, nil
}

// sparseTreeFields are the questions about a sparse workspace tree that
// sessions ask under no cached call: whether looking a path up in it answers
// as the full checkout does, which workspace detection and the config readers
// ask in every session (core.GitSparseTree). Each is a call on the tree's lists,
// so a hit answers it from the call's record without the lists or the tree's
// files. It's a function of the lists alone, whose recipe holds its commit and
// workspace directory. On a directory that isn't a sparse workspace tree's
// lists, it fails.
func (s *gitSchema) sparseTreeFields() dagql.Fields[*core.Directory] {
	return dagql.Fields[*core.Directory]{
		dagql.NodeFunc("__gitSparseCovers", s.gitSparseCovers).
			View(AfterVersion("v1.0.0-beta.26")).
			IsPersistable().
			Doc(`(Internal-only) Whether looking the path up in the sparse workspace tree these lists belong to answers as the full checkout does.`).
			Args(dagql.Arg("path").Doc("The path, from the repository's root.")),
	}
}

type gitSparseCoversArgs struct {
	Path string
}

func (s *gitSchema) gitSparseCovers(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args gitSparseCoversArgs) (dagql.Boolean, error) {
	covered, err := core.GitSparseTreeCovers(ctx, parent, args.Path)
	return dagql.NewBoolean(covered), err
}

type sparseFilesArgs struct {
	Files []string
	Dirs  []string `default:"[]"`
}

// sparseFiles is identified by the repository and the files' object IDs, not
// by a commit, so a read of files no commit changed is the same call on every
// commit.
func (s *gitSchema) sparseFiles(ctx context.Context, parent dagql.ObjectResult[*core.GitRepository], args sparseFilesArgs) (inst dagql.ObjectResult[*core.Directory], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	backend, ok := parent.Self().Backend.(*core.RemoteGitRepository)
	if !ok {
		return inst, fmt.Errorf("sparse files: %T is not a remote repository", parent.Self().Backend)
	}
	// Readers of one repository recipe share its credentials, so they may
	// share fetches.
	poolKey, err := parent.RecipeDigest(ctx)
	if err != nil {
		return inst, err
	}
	dir, err := backend.SparseFiles(ctx, srv, poolKey.String(), args.Files, args.Dirs)
	if err != nil {
		return inst, err
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
}
