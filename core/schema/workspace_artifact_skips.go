package schema

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
)

// workspaceArtifactSkip removes the artifacts in scope whose path matches a
// module's skip patterns.
type workspaceArtifactSkip struct {
	module   string
	patterns []string
	scope    func(*core.Artifacts) *core.Artifacts
}

type workspaceSkipSetting string

const (
	workspaceSkipCheck    workspaceSkipSetting = "check.skip"
	workspaceSkipGenerate workspaceSkipSetting = "generate.skip"
	workspaceSkipUp       workspaceSkipSetting = "up.skip"
)

type staleSkipPattern struct {
	Module  string
	Setting workspaceSkipSetting
	Pattern string
}

func ofArtifactTypes(types ...string) func(*core.Artifacts) *core.Artifacts {
	return func(a *core.Artifacts) *core.Artifacts { return a.FilterTypes(types, false) }
}

func underGeneratorArtifacts(a *core.Artifacts) *core.Artifacts {
	return a.FilterParentTypes([]string{"Generator"}, false)
}

func matchWorkspaceSkipPattern(scoped *core.Artifacts, module, pattern string) (*core.Artifacts, error) {
	normalized := strings.ReplaceAll(pattern, ":", "/")
	patterns := []string{normalized + "/**", module + "/" + normalized + "/**"}
	addr, err := dagaddress.Parse("dag://" + module + "/**")
	if err != nil {
		return nil, err
	}
	matched, err := scoped.FilterURI(addr)
	if err != nil {
		return nil, err
	}
	matched, err = matched.FilterPattern("{" + strings.Join(patterns, ",") + "}")
	if err != nil {
		return nil, err
	}
	return matched.SchemaSelection()
}

func skipPatternMatched(scoped *core.Artifacts, module, pattern string) (bool, error) {
	matched, err := matchWorkspaceSkipPattern(scoped, module, pattern)
	if err != nil {
		return false, err
	}
	for _, entry := range matched.Entries {
		if entry.LoadFailure == nil {
			return true, nil
		}
	}
	return false, nil
}

// workspaceSkippedPaths lists the artifact paths the workspace settings skip:
// check.skip skips Checks, up.skip skips Services, and generate.skip skips
// Generators and their staleness checks. A contextual module also skips what
// generate.skip skips in its raw toolchain. Settings skip schema paths, not
// collection keys, and never a module's load failure.
func workspaceSkippedPaths(ctx context.Context, selection *core.Artifacts, mods []dagql.ObjectResult[*core.Module], cfg *workspace.Config) (map[string]bool, error) {
	policies, err := workspaceGeneratorPolicies(ctx, mods, cfg)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for name := range cfg.Modules {
		names[name] = true
	}
	for name := range policies {
		names[name] = true
	}
	var skips []workspaceArtifactSkip
	for _, name := range slices.Sorted(maps.Keys(names)) {
		entry := cfg.Modules[name]
		generate := entry.Generate.Skip
		if policy, ok := policies[name]; ok {
			generate = policy.Skip
		}
		for _, skip := range []workspaceArtifactSkip{
			{name, entry.Check.Skip, ofArtifactTypes("Check")},
			{name, entry.Up.Skip, ofArtifactTypes("Service")},
			{name, generate, ofArtifactTypes("Generator")},
			{name, generate, underGeneratorArtifacts},
		} {
			if len(skip.patterns) > 0 {
				skips = append(skips, skip)
			}
		}
	}
	skipped := map[string]bool{}
	for _, skip := range skips {
		scoped := skip.scope(selection)
		for _, pattern := range skip.patterns {
			matched, err := matchWorkspaceSkipPattern(scoped, skip.module, pattern)
			if err != nil {
				return nil, err
			}
			for _, entry := range matched.Entries {
				if entry.LoadFailure == nil {
					skipped[strings.Join(entry.Path, "/")] = true
				}
			}
		}
	}
	return skipped, nil
}

// workspaceStaleSkipPatterns reports configured skip patterns that match no
// artifact in their applicable scope(s). Modules that failed to load are
// excluded so load failures do not produce misleading stale-pattern warnings.
func workspaceStaleSkipPatterns(ctx context.Context, selection *core.Artifacts, mods []dagql.ObjectResult[*core.Module], failures []core.ModuleLoadFailure, cfg *workspace.Config) ([]staleSkipPattern, error) {
	failed := make(map[string]bool, len(failures))
	for _, failure := range failures {
		failed[failure.Name] = true
	}
	inheritors, err := workspaceGeneratorInheritors(ctx, mods)
	if err != nil {
		return nil, err
	}

	checks := ofArtifactTypes("Check")(selection)
	services := ofArtifactTypes("Service")(selection)
	generators := ofArtifactTypes("Generator")(selection)
	generatorChildren := underGeneratorArtifacts(selection)

	var stale []staleSkipPattern
	for _, name := range slices.Sorted(maps.Keys(cfg.Modules)) {
		if failed[name] {
			continue
		}
		entry := cfg.Modules[name]
		for _, pattern := range entry.Check.Skip {
			ok, err := skipPatternMatched(checks, name, pattern)
			if err != nil {
				return nil, err
			}
			if !ok {
				stale = append(stale, staleSkipPattern{Module: name, Setting: workspaceSkipCheck, Pattern: pattern})
			}
		}
		genModules := append([]string{name}, inheritors[name]...)
		for _, pattern := range entry.Generate.Skip {
			matched := false
			for _, modName := range genModules {
				if ok, err := skipPatternMatched(generators, modName, pattern); err != nil {
					return nil, err
				} else if ok {
					matched = true
					break
				}
				if ok, err := skipPatternMatched(generatorChildren, modName, pattern); err != nil {
					return nil, err
				} else if ok {
					matched = true
					break
				}
			}
			if !matched {
				stale = append(stale, staleSkipPattern{Module: name, Setting: workspaceSkipGenerate, Pattern: pattern})
			}
		}
		for _, pattern := range entry.Up.Skip {
			ok, err := skipPatternMatched(services, name, pattern)
			if err != nil {
				return nil, err
			}
			if !ok {
				stale = append(stale, staleSkipPattern{Module: name, Setting: workspaceSkipUp, Pattern: pattern})
			}
		}
	}
	return stale, nil
}

func hasAnySkipPatterns(cfg *workspace.Config) bool {
	if cfg == nil {
		return false
	}
	for _, entry := range cfg.Modules {
		if len(entry.Check.Skip) > 0 || len(entry.Generate.Skip) > 0 || len(entry.Up.Skip) > 0 {
			return true
		}
	}
	return false
}

// workspaceGeneratorInheritors maps each non-contextual module name to the
// sorted names of contextual modules that inherit its generate.skip patterns.
func workspaceGeneratorInheritors(ctx context.Context, mods []dagql.ObjectResult[*core.Module]) (map[string][]string, error) {
	infos, err := workspaceGeneratorModuleInfos(ctx, mods)
	if err != nil {
		return nil, err
	}
	contextualBySource := map[string][]string{}
	for _, info := range infos {
		if info.Context != "" && info.Context != info.Source {
			contextualBySource[info.Source] = append(contextualBySource[info.Source], info.Name)
		}
	}
	inheritors := map[string][]string{}
	for _, info := range infos {
		if info.Context != "" && info.Context != info.Source {
			continue
		}
		if targets := contextualBySource[info.Source]; len(targets) > 0 {
			sorted := slices.Clone(targets)
			slices.Sort(sorted)
			inheritors[info.Name] = sorted
		}
	}
	return inheritors, nil
}

func workspaceGeneratorModuleInfos(ctx context.Context, mods []dagql.ObjectResult[*core.Module]) ([]workspace.GeneratorModule, error) {
	var modules []workspace.GeneratorModule
	for _, res := range mods {
		mod := res.Self()
		if mod == nil || !mod.Source.Valid || mod.Source.Value.Self() == nil {
			continue
		}
		source, err := mod.Source.Value.Self().SourceImplementationDigest(ctx)
		if err != nil {
			return nil, err
		}
		info := workspace.GeneratorModule{Name: mod.Name(), Source: source.String()}
		if mod.ContextSource.Valid && mod.ContextSource.Value.Self() != nil {
			contextSource, err := mod.ContextSource.Value.Self().SourceImplementationDigest(ctx)
			if err != nil {
				return nil, err
			}
			info.Context = contextSource.String()
		}
		modules = append(modules, info)
	}
	return modules, nil
}

// workspaceGeneratorPolicies reads the module identities that decide which
// generate.skip patterns a contextual module inherits.
func workspaceGeneratorPolicies(ctx context.Context, mods []dagql.ObjectResult[*core.Module], cfg *workspace.Config) (map[string]workspace.GeneratorPolicy, error) {
	modules, err := workspaceGeneratorModuleInfos(ctx, mods)
	if err != nil {
		return nil, err
	}
	return workspace.GeneratorPolicies(modules, cfg), nil
}
