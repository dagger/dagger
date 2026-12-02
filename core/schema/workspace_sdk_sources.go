package schema

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"

	"golang.org/x/sync/errgroup"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/sdkmodule"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
)

// sdkSourcesCall is one scopeSources call: the planned scopes of one SDK that
// have the same effective settings.
type sdkSourcesCall struct {
	ref          string
	settings     map[string]any
	moduleScopes []string
	clientScopes []string
}

// sdkGenerationSources is what regenerating the SDK sdkName's part of ws reads
// or writes, as one directory with those files at their paths from the root of
// the workspace: what the SDKs of the planned scopes answer to scopeSources, the
// sources of the local client targets and of their local dependencies, and the
// workspace's config and lock files. It reports false when that can't be said:
// an SDK module of the plan is local, has no scopeSources function or answers
// nothing, the workspace uses a legacy config, or its config includes one from
// Git.
//
// The directory is identified by what it holds: two workspaces that give the
// same one are the same to this SDK's generation, whatever else differs.
func (s *workspaceSchema) sdkGenerationSources(
	ctx context.Context,
	ws dagql.ObjectResult[*core.Workspace],
	sdkName string,
) (inst dagql.ObjectResult[*core.Directory], known bool, _ error) {
	if ws.Self().CompatWorkspace() != nil {
		return inst, false, nil
	}
	// Plan and load as sdkGenerate does.
	ctx, err := withWorkspaceClientContext(ctx, ws.Self())
	if err != nil {
		return inst, false, err
	}
	ctx = core.WorkspaceToContext(ctx, ws)
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, false, err
	}
	staged, err := s.loadWorkspaceConfigForOverlay(ctx, ws.Self(), workspaceConfigMustExist, false)
	if err != nil {
		return inst, false, err
	}

	lockFile := filepath.Join(staged.ConfigDir, workspace.LockFileName)
	configFiles := []string{staged.ConfigFile, lockFile, workspace.LegacyLockFilePathForCanonical(lockFile)}
	for _, include := range staged.Config.Include {
		if core.IncludeSourceIsGit(include.Source) {
			return inst, false, nil
		}
		path, err := core.LocalIncludePath(staged.ConfigDir, include.Source)
		if err != nil {
			return inst, false, err
		}
		configFiles = append(configFiles, path)
	}

	plan, err := planSDKModuleScopes(cleanWorkspaceRelPath(ws.Self().Cwd), staged.Config, staged.ConfigDir, map[string]bool{sdkName: true})
	if err != nil {
		return inst, false, err
	}
	calls, localClients, err := planSDKSourcesCalls(ctx, ws.Self(), staged, plan)
	if err != nil {
		return inst, false, err
	}
	// A local SDK module's own code is part of what generating reads.
	if slices.ContainsFunc(calls, func(call *sdkSourcesCall) bool { return workspace.IsLocalRef(call.ref, "") }) {
		return inst, false, nil
	}

	var rooted dagql.ObjectResult[*core.Workspace]
	if err := dag.Select(ctx, ws, &rooted, dagql.Selector{
		Field: "withWorkdir",
		Args:  []dagql.NamedInput{{Name: "path", Value: dagql.String(".")}},
	}); err != nil {
		return inst, false, fmt.Errorf("root the workspace: %w", err)
	}

	// Every SDK is asked for the function before any of them is called: one
	// without it leaves nothing for the others to add.
	providers := make([]*sdkmodule.Provider, len(calls))
	loading, loadCtx := errgroup.WithContext(ctx)
	for i, call := range calls {
		loading.Go(func() (err error) {
			providers[i], err = s.loadWorkspaceSDKModule(loadCtx, ws.Self(), staged.ConfigDir, call.ref, call.settings)
			return err
		})
	}
	if err := loading.Wait(); err != nil {
		return inst, false, err
	}
	if slices.ContainsFunc(providers, func(p *sdkmodule.Provider) bool { return !p.ImplementsScopeSources() }) {
		return inst, false, nil
	}

	answers := make([]dagql.ObjectResult[*core.Directory], len(calls))
	asking, askCtx := errgroup.WithContext(ctx)
	for i, call := range calls {
		asking.Go(func() (err error) {
			answers[i], err = providers[i].ScopeSources(askCtx, rooted, call.moduleScopes, call.clientScopes)
			return err
		})
	}
	if err := asking.Wait(); err != nil {
		return inst, false, err
	}
	if slices.ContainsFunc(answers, func(dir dagql.ObjectResult[*core.Directory]) bool { return dir.Self() == nil }) {
		return inst, false, nil
	}

	moduleSources, err := localModuleContexts(ctx, dag, rooted, localClients)
	if err != nil {
		return inst, false, err
	}
	var config dagql.ObjectResult[*core.Directory]
	if err := dag.Select(ctx, rooted, &config, dagql.Selector{
		Field: "directory",
		Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.String("/")},
			{Name: "include", Value: dagql.ArrayInput[dagql.String](dagql.NewStringArray(configFiles...))},
		},
	}); err != nil {
		return inst, false, fmt.Errorf("read the workspace config files: %w", err)
	}

	// Later parts win: an SDK's answer can't stand in for a file of the
	// workspace.
	merge := []dagql.Selector{{Field: "directory"}}
	for _, part := range slices.Concat(answers, moduleSources, []dagql.ObjectResult[*core.Directory]{config}) {
		id, err := part.ID()
		if err != nil {
			return inst, false, err
		}
		merge = append(merge, dagql.Selector{
			Field: "withDirectory",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.String("/")},
				{Name: "source", Value: dagql.NewID[*core.Directory](id)},
			},
		})
	}
	if err := dag.Select(ctx, dag.Root(), &inst, merge...); err != nil {
		return inst, false, fmt.Errorf("merge the sources: %w", err)
	}
	inst, _, err = contentHashed(ctx, inst)
	if err != nil {
		return inst, false, err
	}
	return inst, true, nil
}

// planSDKSourcesCalls groups the planned scopes into the scopeSources calls they
// need, and lists their local client targets, at their paths from the root of
// the workspace.
func planSDKSourcesCalls(
	ctx context.Context,
	ws *core.Workspace,
	staged *stagedWorkspaceConfig,
	plan *sdkModuleGeneratorPlan,
) (calls []*sdkSourcesCall, localClients []string, _ error) {
	byKey := map[string]*sdkSourcesCall{}
	for _, node := range plan.ordered {
		selected, err := selectSDKModule(staged.Config, node.sdkName)
		if err != nil {
			return nil, nil, err
		}
		settings, err := effectiveSDKModuleSettings(ctx, ws, staged.Config, node.sdkName, node.configScope)
		if err != nil {
			return nil, nil, err
		}
		encoded, err := json.Marshal(settings)
		if err != nil {
			return nil, nil, fmt.Errorf("encode SDK %q settings: %w", node.sdkName, err)
		}
		key := node.sdkName + "\x00" + string(encoded)
		call := byKey[key]
		if call == nil {
			call = &sdkSourcesCall{ref: selected.ref, settings: settings}
			byKey[key] = call
			calls = append(calls, call)
		}
		if node.scope.IsModule {
			call.moduleScopes = append(call.moduleScopes, node.path)
		} else {
			call.clientScopes = append(call.clientScopes, node.path)
		}
		for _, target := range node.scope.Clients {
			ref, err := resolveSDKManagedClientModule(staged.ConfigDir, target)
			if err != nil {
				return nil, nil, err
			}
			kind, err := clientModuleRefKind(ref)
			if err != nil {
				return nil, nil, err
			}
			if kind == core.ModuleSourceKindLocal {
				localClients = append(localClients, ref)
			}
		}
	}
	return calls, localClients, nil
}

// localModuleContexts is the source files of the local modules at paths in ws,
// which is at its root, and of their local dependencies. A remote module is
// pinned by the files of those that name it.
func localModuleContexts(
	ctx context.Context,
	dag *dagql.Server,
	ws dagql.ObjectResult[*core.Workspace],
	paths []string,
) (contexts []dagql.ObjectResult[*core.Directory], _ error) {
	taken := map[string]bool{}
	for len(paths) > 0 {
		path := cleanWorkspaceRelPath(paths[0])
		paths = paths[1:]
		if taken[path] {
			continue
		}
		taken[path] = true
		var src dagql.ObjectResult[*core.ModuleSource]
		if err := dag.Select(ctx, ws, &src, dagql.Selector{
			Field: "moduleSource",
			Args:  []dagql.NamedInput{{Name: "path", Value: dagql.String(filepath.ToSlash(filepath.Join("/", path)))}},
		}); err != nil {
			return nil, fmt.Errorf("load module %q: %w", path, err)
		}
		contexts = append(contexts, src.Self().ContextDirectory)
		for _, dep := range src.Self().Dependencies {
			if dep.Self().Kind != core.ModuleSourceKindGit {
				paths = append(paths, dep.Self().SourceRootSubpath)
			}
		}
	}
	return contexts, nil
}
