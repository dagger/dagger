package daggercmd

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/dagger/core/workspace"
	"github.com/spf13/cobra"
)

func commandArtifactTypes(cmd *cobra.Command) []string {
	switch cmd.Name() {
	case "check":
		return []string{"Check"}
	case "generate":
		return []string{"Generator"}
	case "start", "share":
		return []string{"Service"}
	case "agent":
		return []string{"Expertise"}
	case "shell":
		return []string{"Container", "Directory", "MacContainer"}
	}
	return nil
}

// commandArtifactTargets narrows a selection of a workspace to what the command
// runs. The workspace's own config sets the policy: whether generators' checks
// are included, and which generators a module replaces.
func commandArtifactTargets(ctx context.Context, dag *dagger.Client, ws *core.Workspace, cmd *cobra.Command, all *core.Artifacts) (*core.Artifacts, error) {
	types := commandArtifactTypes(cmd)
	if len(types) == 0 {
		return nil, fmt.Errorf("command %q does not select artifacts", cmd.Name())
	}
	selected := all.FilterTypes(types)
	if cmd.Name() == "generate" {
		// Type filters keep load failures. Generate reports them as warnings
		// and runs the other generators.
		failures, err := artifactLoadFailures(ctx, dag, selected)
		if err != nil {
			return nil, err
		}
		for _, failure := range failures {
			selected = selected.WithoutURI(failure.URI)
		}
	}
	if cmd.Name() != "check" && cmd.Name() != "generate" {
		return selected, nil
	}
	cfg, err := artifactWorkspaceConfig(ctx, ws)
	if err != nil {
		return nil, err
	}
	generated := true
	if cfg.CheckGenerated != nil {
		generated = *cfg.CheckGenerated
	}
	if cmd.Name() == "check" && cmd.Flags().Changed("generated") {
		generated, _ = cmd.Flags().GetBool("generated")
	}
	if cmd.Name() == "check" && !generated {
		selected = selected.FilterParentTypes([]string{"Generator"}, core.ArtifactsFilterParentTypesOpts{Exclude: true})
	}
	if cmd.Name() == "generate" || generated {
		policies, err := commandGeneratorPolicies(ctx, dag, all, cfg)
		if err != nil {
			return nil, err
		}
		for _, module := range slices.Sorted(maps.Keys(policies)) {
			if !policies[module].Replaced {
				continue
			}
			uri := module + "/**"
			if cmd.Name() == "check" {
				moduleArtifacts := ws.Artifacts(core.WorkspaceArtifactsOpts{Include: []string{module}})
				uri, err = moduleArtifacts.FilterURI(uri).FilterTypes([]string{"Check"}).FilterParentTypes([]string{"Generator"}).URI(ctx)
				if err != nil {
					return nil, err
				}
			}
			selected = selected.WithoutURI(uri)
		}
	}
	if cmd.Name() == "check" {
		for _, skip := range checksSkip {
			address, err := parseArtifactSelector(skip)
			if err != nil {
				return nil, err
			}
			if isMatrixPattern(address) {
				matrices, err := matrixNames(ctx, dag, selected)
				if err != nil {
					return nil, err
				}
				for _, matrix := range matrices {
					if matchesMatrix(skip, matrix.Name) {
						selected = selected.WithoutURI((&dagaddress.Address{Matrix: matrix.Name}).String())
					}
				}
				continue
			}
			address.Absolute = false
			if address.Path != "" && !strings.ContainsAny(address.Path, "*?[{") {
				address.Path += "/**"
			}
			selected = selected.WithoutURI(address.String())
		}
	}
	return selected, nil
}

func commandGeneratorPolicies(ctx context.Context, dag *dagger.Client, all *core.Artifacts, cfg *workspace.Config) (map[string]workspace.GeneratorPolicy, error) {
	id, err := all.ID(ctx)
	if err != nil {
		return nil, err
	}
	var response struct {
		Node struct {
			Modules []struct {
				Name          string
				Source        *struct{ Digest string }
				ContextSource *struct{ Digest string }
			}
		}
	}
	err = dag.Do(ctx, &dagger.Request{Query: `query($id: ID!) {
 node(id: $id) { ... on Artifacts { modules {
  name source { digest } contextSource { digest }
 } } }
}`, Variables: map[string]any{"id": id}}, &dagger.Response{Data: &response})
	if err != nil {
		return nil, err
	}
	var modules []workspace.GeneratorModule
	for _, mod := range response.Node.Modules {
		if mod.Source == nil {
			continue
		}
		info := workspace.GeneratorModule{Name: mod.Name, Source: mod.Source.Digest}
		if mod.ContextSource != nil {
			info.Context = mod.ContextSource.Digest
		}
		modules = append(modules, info)
	}
	return workspace.GeneratorPolicies(modules, cfg), nil
}
