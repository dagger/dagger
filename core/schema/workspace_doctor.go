package schema

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
)

// workspaceDoctor returns diagnostics instead of failing the query, so broken
// modules do not hide diagnostics for the remaining workspace modules.
func (s *workspaceSchema) workspaceDoctor(ctx context.Context, parent dagql.ObjectResult[*core.Workspace], _ struct{}) (core.JSON, error) {
	mods, failures, err := s.workspacePrimaryModules(ctx, parent, nil, core.ModuleLoadBestEffort)
	if err != nil {
		return nil, err
	}
	type diagnostic struct {
		Name    string `json:"name"`
		Check   string `json:"check"`
		Warning string `json:"warning,omitempty"`
		Error   string `json:"error,omitempty"`
	}
	results := []diagnostic{}
	for _, failure := range failures {
		results = append(results, diagnostic{Name: failure.Name, Check: "Module loading", Error: failure.Message})
	}
	for _, mod := range mods {
		name := mod.Self().Name()
		results = append(results, diagnostic{Name: name, Check: "Module loading"})
		settings := diagnostic{Name: name, Check: "Module settings"}
		if err := errors.Join(core.ValidateWorkspaceModuleSettings(ctx, mod)...); err != nil {
			settings.Error = err.Error()
		}
		results = append(results, settings)
	}
	ctx, err = s.withWorkspaceClientContext(ctx, parent.Self())
	if err != nil {
		return nil, err
	}
	cfg, err := workspaceEffectiveConfig(ctx, parent.Self())
	if err != nil {
		return nil, err
	}
	if hasAnySkipPatterns(cfg) {
		mains, err := workspaceMainNames(ctx, parent.Self())
		if err != nil {
			return nil, err
		}
		withPendingProviderMains(cfg, mains)
		selection, err := s.buildArtifactsSelection(ctx, parent, nil, &artifactDiscoveryInputs{
			cfg:      cfg,
			mods:     mods,
			failures: failures,
			mains:    mains,
		})
		if err != nil {
			return nil, err
		}
		stale, err := workspaceStaleSkipPatterns(ctx, selection, mods, failures, cfg)
		if err != nil {
			return nil, err
		}
		for _, item := range stale {
			results = append(results, diagnostic{
				Name:    item.Module,
				Check:   "Skip pattern",
				Warning: fmt.Sprintf("%s %q matched no artifacts", item.Setting, item.Pattern),
			})
		}
	}
	sort.SliceStable(results, func(i, j int) bool { return results[i].Name < results[j].Name })
	return json.Marshal(results)
}
