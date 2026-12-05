package core

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/dagger/dagql"
	"github.com/stretchr/testify/require"
)

func addressPlanCollectionArtifact(module, test string, fields ...string) *Artifact {
	root := &ModTreeNode{Name: "go", Parent: &ModTreeNode{}}
	modules := &ModTreeNode{Name: "modules", Parent: root}
	item := &ModTreeNode{Name: "get", Parent: modules, CollectionKey: &module,
		CollectionDimension: &ArtifactDimension{Identifier: "GoModules", CollectionType: "GoModules", ItemType: "GoModule"}}
	tests := &ModTreeNode{Name: "tests", Parent: item}
	node := &ModTreeNode{Name: "get", Parent: tests, CollectionKey: &test,
		CollectionDimension: &ArtifactDimension{Identifier: "GoTests", CollectionType: "GoTests", ItemType: "GoTest"}}
	for _, field := range fields {
		node = &ModTreeNode{Name: field, Parent: node}
	}
	return &Artifact{
		ModuleName: "go", TypeName: "Check", Node: node,
		Path: append([]string{"go", "modules", "tests"}, fields...),
		DimensionKeys: []*ArtifactDimensionKey{
			{Dimension: "GoModules", Key: module},
			{Dimension: "GoTests", Key: test},
		},
		DimensionNames: map[string]string{"GoModules": "go-module", "GoTests": "go-test"},
	}
}

func TestArtifactAddressMinimumCollectionURI(t *testing.T) {
	for _, test := range []struct {
		name string
		rows []*Artifact
		want string
	}{
		{
			name: "unique child drops parent",
			rows: []*Artifact{addressPlanCollectionArtifact("api", "unit", "check"), addressPlanCollectionArtifact("cli", "lint", "check")},
			want: "dag+check://?go-test=unit",
		},
		{
			name: "duplicate child keeps parent",
			rows: []*Artifact{
				addressPlanCollectionArtifact("api", "unit", "check"),
				addressPlanCollectionArtifact("cli", "unit", "check"),
				addressPlanCollectionArtifact("api", "lint", "check"),
			},
			want: "dag+check://?go-module=api&go-test=unit",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			catalog := &Artifacts{Entries: test.rows, CompleteSchema: true}
			catalog.PrepareAddressPlans()
			target := catalog.Entries[0]
			require.True(t, target.HasAddressPlan(true))
			uri, err := target.URI(ArtifactURIOpts{TypeAssertion: true, DimensionKeys: true, Canonical: true})
			require.NoError(t, err)
			require.Equal(t, test.want, uri)
			require.Equal(t, "check", target.StaticDimensionKey("name"))
		})
	}
}

func TestArtifactAddressCanonicalNameURI(t *testing.T) {
	target := addressPlanCollectionArtifact("api", "unit", "healthCheck", "run")
	catalog := &Artifacts{CompleteSchema: true, Entries: []*Artifact{
		target,
		addressPlanCollectionArtifact("api", "unit", "healthCheck", "stale"),
		addressPlanCollectionArtifact("cli", "lint", "healthCheck", "run"),
	}}
	catalog.PrepareAddressPlans()
	require.Equal(t, []dagaddress.Pair{
		{Dimension: "GoTests", Key: "unit", HasKey: true},
		{Dimension: "name", Key: "healthCheck.run", HasKey: true},
	}, target.addressPlan(true).Selectors)
	uri, err := target.URI(ArtifactURIOpts{TypeAssertion: true, DimensionKeys: true, Canonical: true})
	require.NoError(t, err)
	require.Equal(t, "dag+check://?go-test=unit&name=healthCheck.run", uri)
}

func TestArtifactAddressPlansPersistence(t *testing.T) {
	target := &Artifact{ModuleName: "go", TypeName: "Check", Path: []string{"go", "unit"}}
	catalog := &Artifacts{CompleteSchema: true, Entries: []*Artifact{
		target,
		{ModuleName: "go", TypeName: "Check", Path: []string{"go", "lint"}},
		{ModuleName: "docs", TypeName: "File", Path: []string{"docs", "unit"}},
	}}
	catalog.PrepareAddressPlans()
	require.Equal(t, []dagaddress.Pair{{Dimension: "name", Key: "unit", HasKey: true}}, target.addressPlan(true).Selectors)
	require.Equal(t, []dagaddress.Pair{{Dimension: "module", Key: "go", HasKey: true}, {Dimension: "name", Key: "unit", HasKey: true}}, target.addressPlan(false).Selectors)

	persisted := target.Clone()
	persisted.LoadFailure = &ModuleLoadFailure{}
	encoded, err := persisted.EncodePersistedObject(t.Context(), nil)
	require.NoError(t, err)
	decoded, err := (&Artifact{}).DecodePersistedObject(t.Context(), dagql.NewPersistDecodeContext(nil, 0, nil), encoded.JSON)
	require.NoError(t, err)
	restored := decoded.(*Artifact)
	require.Equal(t, target.addressPlans, restored.addressPlans)
	for _, test := range []struct {
		typed bool
		want  string
	}{
		{typed: true, want: "dag+check://?name=unit"},
		{want: "dag://?module=go&name=unit"},
	} {
		uri, err := restored.URI(ArtifactURIOpts{TypeAssertion: test.typed, DimensionKeys: true, Canonical: true})
		require.NoError(t, err)
		require.Equal(t, test.want, uri)
	}
}

func TestArtifactAddressPlansRejectFilteredCatalog(t *testing.T) {
	for _, test := range []struct {
		name     string
		selector ArtifactSelector
		complete bool
	}{
		{name: "incomplete"},
		{name: "path", selector: ArtifactSelector{Paths: []string{"go/unit"}}, complete: true},
		{name: "empty path selection", selector: ArtifactSelector{Paths: []string{}}, complete: true},
		{name: "dimension key", selector: ArtifactSelector{Dimensions: []ArtifactDimensionFilter{{Dimension: "name", Keys: []string{"unit"}}}}, complete: true},
		{name: "dimension alternatives", selector: ArtifactSelector{DimensionAlternatives: [][]string{{"name"}}}, complete: true},
		{name: "excluded URI", selector: ArtifactSelector{ExcludedURIs: []string{"dag://?name=lint"}}, complete: true},
		{name: "collection path", selector: ArtifactSelector{CollectionPaths: []string{"go/modules"}}, complete: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			target := &Artifact{ModuleName: "go", TypeName: "Check", Path: []string{"go", "unit"}}
			catalog := &Artifacts{Entries: []*Artifact{target}, Selector: test.selector, CompleteSchema: test.complete}
			catalog.PrepareAddressPlans()
			require.False(t, target.HasAddressPlan(true))
			require.False(t, target.HasAddressPlan(false))
		})
	}
}

func TestArtifactAddressPlansSurviveSelection(t *testing.T) {
	target := &Artifact{ModuleName: "go", TypeName: "Check", Path: []string{"go", "unit"}}
	catalog := &Artifacts{CompleteSchema: true, Entries: []*Artifact{
		target, {ModuleName: "go", TypeName: "Check", Path: []string{"go", "lint"}},
	}}
	filtered := catalog.FilterPath(target.Path)
	require.Len(t, filtered.Entries, 1)
	filtered.PrepareAddressPlans()
	require.False(t, filtered.Entries[0].HasAddressPlan(true), "one filtered row cannot prove a type-only address")

	catalog.PrepareAddressPlans()
	filtered = catalog.FilterPath(target.Path)
	filtered.PrepareAddressPlans()
	require.Equal(t, target.addressPlans, filtered.Entries[0].addressPlans)
	uri, err := filtered.Entries[0].URI(ArtifactURIOpts{TypeAssertion: true, DimensionKeys: true, Canonical: true})
	require.NoError(t, err)
	require.Equal(t, "dag+check://?name=unit", uri)
}

func TestArtifactAddressTypeFilteredCatalog(t *testing.T) {
	catalog := &Artifacts{CompleteSchema: true, Entries: []*Artifact{
		{ModuleName: "go", TypeName: "Check", Path: []string{"go", "unit"}},
		{ModuleName: "go", TypeName: "File", Path: []string{"go", "unit"}},
	}}
	filtered := catalog.FilterTypes([]string{"Check"}, false)
	require.Len(t, filtered.Entries, 1)
	filtered.PrepareAddressPlans()
	target := filtered.Entries[0]
	require.True(t, target.HasAddressPlan(true))
	require.Empty(t, target.addressPlan(true).Selectors)
	require.False(t, target.HasAddressPlan(false), "other types remain possible without a type constraint")
	uri, err := target.URI(ArtifactURIOpts{TypeAssertion: true, DimensionKeys: true, Canonical: true})
	require.NoError(t, err)
	require.Equal(t, "dag+check://", uri)
}

func TestArtifactAddressUntypedDuplicateCoordinates(t *testing.T) {
	catalog := &Artifacts{CompleteSchema: true, Entries: []*Artifact{
		{ModuleName: "go", TypeName: "Check", Path: []string{"go", "unit"}},
		{ModuleName: "go", TypeName: "File", Path: []string{"go", "unit"}},
		{ModuleName: "go", TypeName: "Check", Path: []string{"go", "lint"}},
	}}
	catalog.PrepareAddressPlans()
	for _, target := range catalog.Entries[:2] {
		require.True(t, target.HasAddressPlan(true))
		require.False(t, target.HasAddressPlan(false), "untyped duplicate coordinates are ambiguous")
	}
	unique := catalog.Entries[2]
	require.True(t, unique.HasAddressPlan(false), "ambiguous rows do not invalidate a distinct row")
	uri, err := unique.URI(ArtifactURIOpts{DimensionKeys: true, Canonical: true})
	require.NoError(t, err)
	require.Equal(t, "dag://?name=lint", uri)
}

func TestArtifactAddressAbsentPlanPersistence(t *testing.T) {
	target := &Artifact{
		ModuleName: "grid", TypeName: "Check", Path: []string{"grid", "load"},
		DimensionKeys: []*ArtifactDimensionKey{},
		addressPlans:  &artifactAddressPlans{Typed: &artifactAddressPlan{Selectors: []dagaddress.Pair{{Dimension: "Cell", Absent: true}, {Dimension: "module", Key: "grid", HasKey: true}}}},
		LoadFailure:   &ModuleLoadFailure{Name: "grid", Message: "module unavailable"},
	}
	coordinates := target.CanonicalCoordinates()
	encoded, err := target.EncodePersistedObject(t.Context(), nil)
	require.NoError(t, err)
	decoded, err := (&Artifact{}).DecodePersistedObject(t.Context(), dagql.NewPersistDecodeContext(nil, 0, nil), encoded.JSON)
	require.NoError(t, err)
	restored := decoded.(*Artifact)
	require.Equal(t, target.addressPlans, restored.addressPlans)
	require.Equal(t, coordinates, restored.CanonicalCoordinates())
	require.Equal(t, target.DimensionKeys, restored.DimensionKeys)
	uri, err := restored.URI(ArtifactURIOpts{Canonical: true, TypeAssertion: true, DimensionKeys: true})
	require.NoError(t, err)
	require.Equal(t, "dag+check://?!Cell&module=grid", uri)
}

func TestArtifactAddressTypeSchemeCollision(t *testing.T) {
	catalog := &Artifacts{CompleteSchema: true, Entries: []*Artifact{
		{ModuleName: "app", TypeName: "HTTPServer", Path: []string{"app", "first"}},
		{ModuleName: "app", TypeName: "HttpServer", Path: []string{"app", "second"}},
	}}
	require.Equal(t, ArtifactTypeName("HTTPServer"), ArtifactTypeName("HttpServer"))
	catalog.PrepareAddressPlans()
	for i, entry := range catalog.Entries {
		uri, err := entry.URI(ArtifactURIOpts{Canonical: true, DimensionKeys: true, TypeAssertion: true})
		require.NoError(t, err)
		want := []string{"dag+http-server://?name=first", "dag+http-server://?name=second"}
		require.Equal(t, want[i], uri)
		address, err := dagaddress.Parse(uri)
		require.NoError(t, err)
		selection, err := catalog.FilterURI(address)
		require.NoError(t, err)
		selection, err = selection.SchemaSelection()
		require.NoError(t, err)
		require.Len(t, selection.Entries, 1)
		require.Equal(t, entry.TypeName, selection.Entries[0].TypeName)
	}
}

// addressPlanCollectionTemplate is the entry a planner's selection holds for
// addressPlanCollectionArtifact's items: the same chain, with no collection
// key chosen.
func addressPlanCollectionTemplate(fields ...string) *Artifact {
	template := addressPlanCollectionArtifact("", "", fields...)
	for node := template.Node; node != nil; node = node.Parent {
		node.CollectionKey = nil
	}
	template.DimensionKeys = nil
	return template
}

func addressPlannerItems() []*Artifact {
	return []*Artifact{
		addressPlanCollectionArtifact("api", "unit", "check"),
		addressPlanCollectionArtifact("cli", "lint", "check"),
	}
}

var addressPlannerTemplate = artifactTemplate{path: []string{"go", "modules", "tests", "check"}, dimensions: []string{"GoModules", "GoTests"}}

// A planner plans from the listing of its templates.
func TestArtifactAddressPlannerPlansFromListings(t *testing.T) {
	bound := &Artifacts{CompleteSchema: true, Entries: []*Artifact{addressPlanCollectionTemplate("check")}}
	planner := newArtifactAddressPlanner(bound, true, func(context.Context, artifactTemplate) ([]*Artifact, error) {
		return addressPlannerItems(), nil
	})
	plan, err := planner.Plan(t.Context(), addressPlanCollectionArtifact("api", "unit", "check"))
	require.NoError(t, err)
	require.Equal(t, []dagaddress.Pair{{Dimension: "GoTests", Key: "unit", HasKey: true}}, plan.addressPlan(true).Selectors)
}

// Callers that ask for a template at once each list it, a call the cache
// shares, and convert it once between them: they all get the same rows.
func TestArtifactAddressPlannerConvertsEachTemplateOnce(t *testing.T) {
	const callers = 64
	var listings sync.WaitGroup
	listings.Add(callers)
	planner := &ArtifactAddressPlanner{typed: true, list: func(context.Context, artifactTemplate) ([]*Artifact, error) {
		// Every caller has found no rows by the time any of them converts.
		listings.Done()
		listings.Wait()
		return addressPlannerItems(), nil
	}}
	discover := planner.discoverer(addressPlannerTemplate)
	rows := make([][]artifact.AddressRow, callers)
	errs := make([]error, callers)
	var done sync.WaitGroup
	for i := range callers {
		done.Go(func() { rows[i], errs[i] = discover(t.Context()) })
	}
	done.Wait()
	for i := range callers {
		require.NoError(t, errs[i])
		require.Len(t, rows[i], 2)
		require.Same(t, &rows[0][0], &rows[i][0], "caller %d converted the listing itself", i)
	}
}

// A caller's error is its own: the next caller lists again.
func TestArtifactAddressPlannerDoesNotRememberAnError(t *testing.T) {
	var listings atomic.Int64
	planner := &ArtifactAddressPlanner{typed: true, list: func(context.Context, artifactTemplate) ([]*Artifact, error) {
		if listings.Add(1) == 1 {
			return nil, errors.New("listing failed")
		}
		return addressPlannerItems(), nil
	}}
	discover := planner.discoverer(addressPlannerTemplate)
	_, err := discover(t.Context())
	require.ErrorContains(t, err, "listing failed")
	rows, err := discover(t.Context())
	require.NoError(t, err)
	require.Len(t, rows, 2)
	// Once its rows are kept, a template is not listed again.
	_, err = discover(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 2, listings.Load())
}
