package schema

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"

	"github.com/dagger/dagger/core"
	"github.com/stretchr/testify/require"
)

func TestArtifactDirectiveFilterDoesNotRequireWorkspace(t *testing.T) {
	// Raw metadata filters must work without workspace settings or valid
	// command result types. Command filters enforce those rules separately.
	check := &core.Artifact{Path: []string{"check"}, TypeName: "Container", Directives: []string{"check"}}
	other := &core.Artifact{Path: []string{"other"}, TypeName: "Check"}
	all := &core.Artifacts{Entries: []*core.Artifact{check, other}}
	schema := &artifactsSchema{}
	included, err := schema.filterDirectives(t.Context(), all, artifactDirectiveFilterArgs{Directives: []string{"check"}})
	require.NoError(t, err)
	require.Equal(t, []*core.Artifact{check}, included.Entries)
	excluded, err := schema.filterDirectives(t.Context(), all, artifactDirectiveFilterArgs{Directives: []string{"check"}, Exclude: true})
	require.NoError(t, err)
	require.Equal(t, []*core.Artifact{other}, excluded.Entries)
}

func TestArtifactAbsoluteURIOnEmptySelection(t *testing.T) {
	schema := &artifactsSchema{}
	empty := (&core.Artifacts{Entries: []*core.Artifact{{TypeName: "Container"}}}).FilterTypes([]string{"Check"}, false)
	for name, filter := range map[string]func(context.Context, *core.Artifacts, struct{ URI string }) (*core.Artifacts, error){
		"filterUri":  schema.filterURI,
		"withoutUri": schema.withoutURI,
	} {
		t.Run(name, func(t *testing.T) {
			selected, err := filter(t.Context(), empty, struct{ URI string }{"dag://github.com/acme/project@main:verify"})
			require.NoError(t, err)
			require.Empty(t, selected.Entries)
			_, err = filter(t.Context(), empty, struct{ URI string }{"dag://github.com/acme/project@:verify"})
			require.ErrorContains(t, err, "empty workspace or version")
		})
	}
}

func TestArtifactTypedConversion(t *testing.T) {
	for _, tc := range []struct {
		name       string
		entries    []*core.Artifact
		wantErr    string
		wantValues int
	}{
		{name: "unmarked changeset", entries: []*core.Artifact{{TypeName: "Changeset", Path: []string{"edit"}}}, wantValues: 1},
		{name: "empty"},
		{name: "reject mixed selection before evaluation", entries: []*core.Artifact{
			{TypeName: "Changeset", Path: []string{"edit"}},
			{TypeName: "Service", Path: []string{"serve"}},
		}, wantErr: "is a Service, not changeset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, srv, _, _ := resolverOutputFixture(t)
			srv.InstallObject(dagql.NewClass[*core.Artifacts](srv))
			srv.InstallObject(dagql.NewClass[*core.Artifact](srv))
			srv.InstallObject(dagql.NewClass[*core.Changeset](srv))
			schema := &artifactsSchema{}
			dagql.Fields[*core.Artifacts]{
				dagql.Func("items", schema.items),
				dagql.NodeFunc("asChangesets", schema.asChangesets),
			}.Install(srv)
			evaluations := 0
			dagql.Fields[*core.Artifact]{dagql.Func("value", func(context.Context, *core.Artifact, struct{}) (*core.Changeset, error) {
				evaluations++
				return &core.Changeset{}, nil
			})}.Install(srv)
			dagql.Fields[*core.Query]{dagql.Func("selection", func(context.Context, *core.Query, struct{}) (*core.Artifacts, error) {
				return &core.Artifacts{Entries: tc.entries}, nil
			})}.Install(srv)
			var result dagql.ObjectResultArray[*core.Changeset]
			err := srv.Select(ctx, srv.Root(), &result, dagql.Selector{Field: "selection"}, dagql.Selector{Field: "asChangesets"})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
				require.Len(t, result, tc.wantValues)
			}
			require.Equal(t, tc.wantValues, evaluations)
		})
	}
}

func TestMacArtifactConversions(t *testing.T) {
	ctx, srv, _, _ := resolverOutputFixture(t)
	srv.View = call.View(macAPIViewVersion)
	(macSchema{}).Install(srv)
	(&artifactsSchema{}).Install(srv)
	dagql.Fields[*core.Query]{
		dagql.Func("directory", func(context.Context, *core.Query, struct{}) (*core.Directory, error) {
			return &core.Directory{}, nil
		}),
		dagql.NodeFunc("macArtifacts", func(ctx context.Context, parent dagql.ObjectResult[*core.Query], args struct{ Mixed bool }) (*core.Artifacts, error) {
			var machine dagql.ObjectResult[*core.Mac]
			if err := srv.Select(ctx, parent, &machine, dagql.Selector{Field: "mac", View: srv.View}); err != nil {
				return nil, err
			}
			var tenant dagql.ObjectResult[*core.MacTenant]
			if err := srv.Select(ctx, machine, &tenant, dagql.Selector{Field: "tenant", Args: []dagql.NamedInput{{Name: "exclusive", Value: dagql.Boolean(true)}}}); err != nil {
				return nil, err
			}
			entries := []*core.Artifact{
				{TypeName: "Mac", Path: []string{"machine"}, Node: &core.ModTreeNode{RootValue: machine}},
				{TypeName: "MacTenant", Path: []string{"tenant"}, Node: &core.ModTreeNode{RootValue: tenant}},
			}
			if args.Mixed {
				// An invalid first value verifies that type validation precedes evaluation.
				entries[0].Node = nil
			}
			return &core.Artifacts{Entries: entries}, nil
		}),
	}.Install(srv)

	selection := dagql.Selector{Field: "macArtifacts", Args: []dagql.NamedInput{{Name: "mixed", Value: dagql.Boolean(false)}}}
	var selected dagql.ObjectResult[*core.Artifacts]
	require.NoError(t, srv.Select(ctx, srv.Root(), &selected, selection))
	var machines dagql.ObjectResultArray[*core.Mac]
	require.NoError(t, srv.Select(ctx, srv.Root(), &machines, selection,
		dagql.Selector{Field: "filterUri", View: srv.View, Args: []dagql.NamedInput{{Name: "uri", Value: dagql.String("dag+mac://machine")}}},
		dagql.Selector{Field: "asMacs", View: srv.View},
	))
	require.Len(t, machines, 1)

	var tenants dagql.ObjectResultArray[*core.MacTenant]
	require.NoError(t, srv.Select(ctx, srv.Root(), &tenants, selection,
		dagql.Selector{Field: "filterUri", View: srv.View, Args: []dagql.NamedInput{{Name: "uri", Value: dagql.String("dag+mac-tenant://tenant")}}},
		dagql.Selector{Field: "asMacTenants", View: srv.View},
	))
	require.Len(t, tenants, 1)
	require.True(t, tenants[0].Self().Exclusive)
	require.NotEmpty(t, tenants[0].Self().Affinity)
	original, err := selected.Self().Entries[1].BoundRoot().ID()
	require.NoError(t, err)
	converted, err := tenants[0].ID()
	require.NoError(t, err)
	require.Equal(t, original.EngineResultID(), converted.EngineResultID())

	mixed := dagql.Selector{Field: "macArtifacts", Args: []dagql.NamedInput{{Name: "mixed", Value: dagql.Boolean(true)}}}
	err = srv.Select(ctx, srv.Root(), &machines, mixed, dagql.Selector{Field: "asMacs", View: srv.View})
	require.ErrorContains(t, err, "is a MacTenant, not mac")
}

// TestArtifactScopeMixesWorkspaceAndBoundArtifacts covers selections that mix
// workspace artifacts with bound ones (an LLM's scope): the latter have no
// workspace and are rooted at a live value.
func TestArtifactScopeMixesWorkspaceAndBoundArtifacts(t *testing.T) {
	ctx, srv, cache, _ := resolverOutputFixture(t)
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*core.Workspace]{}))
	ws := resolverAttach(t, ctx, srv, cache, "ws", &core.Workspace{Address: "file:///ws", Cwd: "/"})
	otherWs := resolverAttach(t, ctx, srv, cache, "otherWs", &core.Workspace{Address: "file:///other", Cwd: "/"})
	liveA := resolverAttach(t, ctx, srv, cache, "liveA", &core.Directory{})
	liveB := resolverAttach(t, ctx, srv, cache, "liveB", &core.Directory{})
	boundAt := func(root dagql.AnyObjectResult) *core.Artifact {
		rootNode := &core.ModTreeNode{Name: "roster", RootValue: root, Parent: &core.ModTreeNode{}}
		return &core.Artifact{
			ModuleName: "roster", Path: []string{"roster", "members"}, TypeName: "Directory", DimensionKeys: []*core.ArtifactDimensionKey{},
			Node: &core.ModTreeNode{Name: "members", Parent: rootNode},
		}
	}
	inWorkspace := func(ws dagql.ObjectResult[*core.Workspace]) *core.Artifact {
		return &core.Artifact{ModuleName: "app", Path: []string{"app", "build"}, TypeName: "Container", DimensionKeys: []*core.ArtifactDimensionKey{}, Workspace: ws}
	}
	schema := &artifactsSchema{}

	t.Run("uri", func(t *testing.T) {
		// One workspace plus bound artifacts still has a relative address.
		mixed := &core.Artifacts{Entries: []*core.Artifact{boundAt(liveA), inWorkspace(ws)}}
		uri, err := schema.uri(ctx, mixed, struct{}{})
		require.NoError(t, err)
		require.Equal(t, "dag://", uri)
		narrowed, err := schema.filterURI(ctx, mixed, struct{ URI string }{"dag://roster/**"})
		require.NoError(t, err)
		require.Len(t, narrowed.Entries, 1)
		uri, err = schema.uri(ctx, narrowed, struct{}{})
		require.NoError(t, err)
		require.Equal(t, "dag://roster/**", uri)
		// Two workspaces still do not.
		_, err = schema.uri(ctx, &core.Artifacts{Entries: []*core.Artifact{boundAt(liveA), inWorkspace(ws), inWorkspace(otherWs)}}, struct{}{})
		require.ErrorContains(t, err, "multiple workspaces")
	})

	t.Run("absolute addresses skip bound artifacts", func(t *testing.T) {
		bound := &core.Artifacts{Entries: []*core.Artifact{boundAt(liveA)}}
		selected, err := schema.filterURI(ctx, bound, struct{ URI string }{"dag://github.com/acme/project@main:roster/members"})
		require.NoError(t, err)
		require.Empty(t, selected.Entries)
		kept, err := schema.withoutURI(ctx, bound, struct{ URI string }{"dag://github.com/acme/project@main:roster/members"})
		require.NoError(t, err)
		require.Len(t, kept.Entries, 1)
	})

	t.Run("withoutArtifacts distinguishes bound roots", func(t *testing.T) {
		selected := &core.Artifacts{Entries: []*core.Artifact{boundAt(liveA), boundAt(liveB), inWorkspace(ws)}}
		without, err := selected.WithoutArtifacts(&core.Artifacts{Entries: []*core.Artifact{boundAt(liveB)}})
		require.NoError(t, err)
		require.Len(t, without.Entries, 2)
		require.Equal(t, liveA.Self(), without.Entries[0].BoundRoot().Unwrap())
		require.Equal(t, ws.Self(), without.Entries[1].Workspace.Self())
	})
}

// checkOrderFixture serves `selection`, an Artifacts of entries, whose
// items are its entries as listed, with asChecks and an Artifact.value that
// makes a Check addressed by the
// artifact's path, or fails with value's error for that path.
func checkOrderFixture(t *testing.T, entries []*core.Artifact, value func(path string) error) (context.Context, *dagql.Server) {
	t.Helper()
	ctx, srv, _, _ := resolverOutputFixture(t)
	srv.InstallObject(dagql.NewClass[*core.Artifacts](srv))
	srv.InstallObject(dagql.NewClass[*core.Artifact](srv))
	srv.InstallObject(dagql.NewClass[*core.Check](srv))
	schema := &artifactsSchema{}
	dagql.Fields[*core.Artifacts]{
		dagql.Func("items", func(_ context.Context, parent *core.Artifacts, _ struct{}) (core.ArtifactItems, error) {
			return core.ArtifactItems{Array: parent.Entries}, nil
		}),
		dagql.NodeFunc("asChecks", schema.asChecks).DoNotCache("test"),
	}.Install(srv)
	dagql.Fields[*core.Artifact]{dagql.Func("value", func(_ context.Context, a *core.Artifact, _ struct{}) (*core.Check, error) {
		path := strings.Join(a.Path, "/")
		if err := value(path); err != nil {
			return nil, err
		}
		return &core.Check{Address: path}, nil
	})}.Install(srv)
	dagql.Fields[*core.Query]{dagql.Func("selection", func(context.Context, *core.Query, struct{}) (*core.Artifacts, error) {
		return &core.Artifacts{Entries: entries}, nil
	})}.Install(srv)
	return ctx, srv
}

// checkOrderEntries is two modules' checks: three of a collection in module
// a, then module b's one check, then a check of a module that failed to load,
// which has no module tree.
func checkOrderEntries() []*core.Artifact {
	item := func(module, key string) *core.Artifact {
		root := &core.ModTreeNode{Name: module}
		tests := &core.ModTreeNode{Name: "tests", Parent: root}
		node := &core.ModTreeNode{Name: "get", Parent: tests, CollectionKey: &key,
			CollectionDimension: &core.ArtifactDimension{Identifier: "Tests", CollectionType: "Tests", ItemType: "Test"}}
		return &core.Artifact{ModuleName: module, TypeName: "Check", Path: []string{module, "tests", key}, Node: node}
	}
	return []*core.Artifact{
		item("a", "1"), item("a", "2"), item("a", "3"), item("b", "1"),
		{ModuleName: "broken", TypeName: "Check", Path: []string{"broken"}, LoadFailure: &core.ModuleLoadFailure{Message: "broken"}},
	}
}

func TestAsChecksStartOrder(t *testing.T) {
	// Every value is evaluated before any returns: they run at once.
	entries := checkOrderEntries()
	var mu sync.Mutex
	running := 0
	all := make(chan struct{})
	ctx, srv := checkOrderFixture(t, entries, func(string) error {
		mu.Lock()
		running++
		if running == len(entries) {
			close(all)
		}
		mu.Unlock()
		select {
		case <-all:
			return nil
		case <-time.After(10 * time.Second):
			return errors.New("values were not evaluated at once")
		}
	})
	var res dagql.AnyResult
	require.NoError(t, srv.Select(ctx, srv.Root(), &res, dagql.Selector{Field: "selection"}, dagql.Selector{Field: "asChecks"}))
	checks, ok := res.Unwrap().(dagql.ScheduledObjectResultArray[*core.Check])
	require.True(t, ok, "asChecks returns %T", res.Unwrap())
	// Results keep list order.
	var addresses []string
	for _, check := range checks.ObjectResultArray {
		addresses = append(addresses, check.Self().Address)
	}
	require.Equal(t, []string{"a/tests/1", "a/tests/2", "a/tests/3", "b/tests/1", "broken"}, addresses)
	// They start in tree order.
	require.Equal(t, []int{0, 3, 4, 1, 2}, checks.ResolveStartOrder())
}

func TestAsChecksFirstErrorInListOrder(t *testing.T) {
	// A later check fails first; the error is still the first in list order,
	// as evaluating one after another would report.
	ctx, srv := checkOrderFixture(t, checkOrderEntries(), func(path string) error {
		switch path {
		case "a/tests/2":
			time.Sleep(100 * time.Millisecond)
			return errors.New("first in list order")
		case "b/tests/1":
			return errors.New("first to fail")
		}
		return nil
	})
	var res dagql.AnyResult
	err := srv.Select(ctx, srv.Root(), &res, dagql.Selector{Field: "selection"}, dagql.Selector{Field: "asChecks"})
	require.ErrorContains(t, err, "first in list order")
	require.NotContains(t, err.Error(), "first to fail")
}

func TestAsChecksOrderIndexesItems(t *testing.T) {
	ctx, srv := checkOrderFixture(t, checkOrderEntries(), func(string) error { return nil })
	selection := dagql.Selector{Field: "selection"}
	var result dagql.AnyResult
	require.NoError(t, srv.Select(ctx, srv.Root(), &result, selection, dagql.Selector{Field: "asChecks"}))
	checks, ok := result.Unwrap().(dagql.ScheduledObjectResultArray[*core.Check])
	require.True(t, ok, "asChecks returns %T", result.Unwrap())
	var items dagql.ObjectResultArray[*core.Artifact]
	require.NoError(t, srv.Select(ctx, srv.Root(), &items, selection, dagql.Selector{Field: "items"}))
	var paths []string
	for _, i := range checks.ResolveStartOrder() {
		paths = append(paths, strings.Join(items[i].Self().Path, "/"))
	}
	require.Equal(t, []string{"a/tests/1", "b/tests/1", "broken", "a/tests/2", "a/tests/3"}, paths)
}

// A listing reads these of every artifact. They only read it, so the engine
// caches nothing for them, and its telemetry still shows each call once.
func TestArtifactGettersAreNotCached(t *testing.T) {
	ctx, srv, cache, _ := resolverOutputFixture(t)
	srv.InstallObject(dagql.NewClass[*core.Workspace](srv))
	(&artifactsSchema{}).Install(srv)
	workspace := resolverAttach(t, ctx, srv, cache, "testWorkspace", &core.Workspace{})
	artifact := resolverAttach(t, ctx, srv, cache, "testArtifact", &core.Artifact{
		Path: []string{"lint"}, TypeName: "Check", Directives: []string{"check"}, Workspace: workspace,
	})
	deduplicated := map[string]bool{}
	srv.Around(func(ctx context.Context, req *dagql.CallRequest) (context.Context, func(dagql.AnyResult, bool, *error)) {
		deduplicated[req.Field] = req.DoNotCache && req.DeduplicateTelemetry
		return ctx, dagql.NoopDone
	})

	before := cache.EntryStats()
	for _, sel := range []dagql.Selector{
		{Field: "uri"},
		{Field: "path"},
		{Field: "directives"},
		{Field: "loadError"},
		{Field: "typeName"},
		{Field: "workspace"},
	} {
		first, err := artifact.Select(ctx, srv, sel)
		require.NoError(t, err, sel.Field)
		again, err := artifact.Select(ctx, srv, sel)
		require.NoError(t, err, sel.Field)
		require.False(t, again.HitCache(), sel.Field)
		require.True(t, deduplicated[sel.Field], sel.Field)
		if sel.Field != "workspace" {
			require.Equal(t, first.Unwrap(), again.Unwrap(), sel.Field)
			continue
		}
		// An object is the artifact's own workspace, not a copy of it.
		for _, got := range []dagql.AnyResult{first, again} {
			id, err := got.ID()
			require.NoError(t, err)
			want, err := workspace.ID()
			require.NoError(t, err)
			require.Equal(t, want.EngineResultID(), id.EngineResultID())
		}
	}
	require.Equal(t, before, cache.EntryStats(), "nothing was added to the cache")
}
