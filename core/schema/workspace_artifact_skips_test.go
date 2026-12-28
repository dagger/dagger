package schema

import (
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/stretchr/testify/require"
)

func TestWorkspaceStaleSkipPatterns(t *testing.T) {
	ctx, srv, cache, _ := resolverOutputFixture(t)
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*core.TypeDef]{}))
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*core.ObjectTypeDef]{}))
	genObj := resolverAttach(t, ctx, srv, cache, "genObj", &core.ObjectTypeDef{Name: "Generator"})
	genType := resolverAttach(t, ctx, srv, cache, "genType", &core.TypeDef{
		Kind:     core.TypeDefKindObject,
		AsObject: dagql.NonNull(genObj),
	})
	checkObj := resolverAttach(t, ctx, srv, cache, "checkObj", &core.ObjectTypeDef{Name: "Check"})
	checkType := resolverAttach(t, ctx, srv, cache, "checkType", &core.TypeDef{
		Kind:     core.TypeDefKindObject,
		AsObject: dagql.NonNull(checkObj),
	})

	genParent := &core.ModTreeNode{Name: "gen", Type: genType}
	genChild := &core.ModTreeNode{Name: "stale", Type: checkType, Parent: genParent}
	nestedParent := &core.ModTreeNode{Name: "infra"}

	selection := &core.Artifacts{
		Entries: []*core.Artifact{
			{ModuleName: "alpha", Path: []string{"alpha", "test-database"}, TypeName: "Check", Directives: []string{"check"}},
			{ModuleName: "alpha", Path: []string{"alpha", "test-cache"}, TypeName: "Check", Directives: []string{"check"}},
			{ModuleName: "alpha", Path: []string{"alpha", "scan-a"}, TypeName: "Check", Directives: []string{"check"}},
			{ModuleName: "alpha", Path: []string{"alpha", "scan-b"}, TypeName: "Check", Directives: []string{"check"}},
			{ModuleName: "alpha", Path: []string{"alpha", "gen"}, TypeName: "Generator", Directives: []string{"generate"}, Node: genParent},
			{ModuleName: "alpha", Path: []string{"alpha", "gen", "stale"}, TypeName: "Check", Directives: []string{"check"}, Node: genChild},
			{ModuleName: "alpha", Path: []string{"alpha", "infra", "redis"}, TypeName: "Service", Directives: []string{"up"}, Node: &core.ModTreeNode{Name: "redis", Parent: nestedParent}},
			{ModuleName: "alpha", Path: []string{"alpha", "infra", "postgres"}, TypeName: "Service", Directives: []string{"up"}, Node: &core.ModTreeNode{Name: "postgres", Parent: nestedParent}},
			{ModuleName: "beta", Path: []string{"beta", "lint"}, TypeName: "Check", Directives: []string{"check"}},
			{ModuleName: "broken", Path: []string{"broken", "load"}, TypeName: "Check", Directives: []string{"check"}, LoadFailure: &core.ModuleLoadFailure{Name: "broken", Message: "failed to load"}},
		},
	}
	require.NoError(t, selection.SetSchema(ctx, selection.Entries))

	t.Run("exact, wildcard, colon-normalized, and generator descendants match", func(t *testing.T) {
		cfg := &workspace.Config{
			Modules: map[string]workspace.ModuleEntry{
				"alpha": {
					Check:    workspace.ModuleSkip{Skip: []string{"test-database", "scan-*"}},
					Generate: workspace.ModuleSkip{Skip: []string{"gen", "gen:stale"}},
					Up:       workspace.ModuleSkip{Skip: []string{"infra:redis"}},
				},
			},
		}
		stale, err := workspaceStaleSkipPatterns(ctx, selection, nil, nil, cfg)
		require.NoError(t, err)
		require.Empty(t, stale)
	})

	t.Run("mixture of valid and stale patterns", func(t *testing.T) {
		cfg := &workspace.Config{
			Modules: map[string]workspace.ModuleEntry{
				"alpha": {
					Check: workspace.ModuleSkip{Skip: []string{"test-database", "test-cache", "test-redis"}},
				},
			},
		}
		stale, err := workspaceStaleSkipPatterns(ctx, selection, nil, nil, cfg)
		require.NoError(t, err)
		require.Equal(t, []staleSkipPattern{
			{Module: "alpha", Setting: workspaceSkipCheck, Pattern: "test-redis"},
		}, stale)
	})

	t.Run("category isolation and module scoping", func(t *testing.T) {
		cfg := &workspace.Config{
			Modules: map[string]workspace.ModuleEntry{
				"alpha": {
					// infra:redis is a Service, not a Check; lint belongs to beta, not alpha.
					Check: workspace.ModuleSkip{Skip: []string{"infra:redis", "lint"}},
					// test-database is a Check, not a Service.
					Up: workspace.ModuleSkip{Skip: []string{"test-database"}},
				},
			},
		}
		stale, err := workspaceStaleSkipPatterns(ctx, selection, nil, nil, cfg)
		require.NoError(t, err)
		require.Equal(t, []staleSkipPattern{
			{Module: "alpha", Setting: workspaceSkipCheck, Pattern: "infra:redis"},
			{Module: "alpha", Setting: workspaceSkipCheck, Pattern: "lint"},
			{Module: "alpha", Setting: workspaceSkipUp, Pattern: "test-database"},
		}, stale)
	})

	t.Run("generator child only matches once without duplicate warnings", func(t *testing.T) {
		cfg := &workspace.Config{
			Modules: map[string]workspace.ModuleEntry{
				"alpha": {
					Generate: workspace.ModuleSkip{Skip: []string{"gen/stale", "missing-gen"}},
				},
			},
		}
		stale, err := workspaceStaleSkipPatterns(ctx, selection, nil, nil, cfg)
		require.NoError(t, err)
		require.Equal(t, []staleSkipPattern{
			{Module: "alpha", Setting: workspaceSkipGenerate, Pattern: "missing-gen"},
		}, stale)
	})

	t.Run("load failures are neither valid matches nor reported as stale", func(t *testing.T) {
		cfg := &workspace.Config{
			Modules: map[string]workspace.ModuleEntry{
				"broken": {
					Check: workspace.ModuleSkip{Skip: []string{"load", "missing"}},
				},
				"alpha": {
					Check: workspace.ModuleSkip{Skip: []string{"load"}},
				},
			},
		}
		failures := []core.ModuleLoadFailure{{Name: "broken", Message: "failed to load"}}
		stale, err := workspaceStaleSkipPatterns(ctx, selection, nil, failures, cfg)
		require.NoError(t, err)
		require.Equal(t, []staleSkipPattern{
			{Module: "alpha", Setting: workspaceSkipCheck, Pattern: "load"},
		}, stale)
	})

	t.Run("deterministic ordering across multiple modules and categories", func(t *testing.T) {
		cfg := &workspace.Config{
			Modules: map[string]workspace.ModuleEntry{
				"beta": {
					Check: workspace.ModuleSkip{Skip: []string{"removed-check"}},
					Up:    workspace.ModuleSkip{Skip: []string{"removed-service"}},
				},
				"alpha": {
					Up:       workspace.ModuleSkip{Skip: []string{"missing-up"}},
					Generate: workspace.ModuleSkip{Skip: []string{"missing-gen"}},
					Check:    workspace.ModuleSkip{Skip: []string{"missing-check"}},
				},
			},
		}
		stale, err := workspaceStaleSkipPatterns(ctx, selection, nil, nil, cfg)
		require.NoError(t, err)
		require.Equal(t, []staleSkipPattern{
			{Module: "alpha", Setting: workspaceSkipCheck, Pattern: "missing-check"},
			{Module: "alpha", Setting: workspaceSkipGenerate, Pattern: "missing-gen"},
			{Module: "alpha", Setting: workspaceSkipUp, Pattern: "missing-up"},
			{Module: "beta", Setting: workspaceSkipCheck, Pattern: "removed-check"},
			{Module: "beta", Setting: workspaceSkipUp, Pattern: "removed-service"},
		}, stale)
	})
}
