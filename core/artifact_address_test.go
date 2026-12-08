package core

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/stretchr/testify/require"
)

func TestArtifactAddressTypeSchemeCollision(t *testing.T) {
	catalog := &Artifacts{CompleteSchema: true, Entries: []*Artifact{
		{ModuleName: "app", TypeName: "HTTPServer", Path: []string{"app", "first"}},
		{ModuleName: "app", TypeName: "HttpServer", Path: []string{"app", "second"}},
	}}
	require.Equal(t, ArtifactTypeName("HTTPServer"), ArtifactTypeName("HttpServer"))
	for _, entry := range catalog.Entries {
		_, err := catalog.FilterTypes([]string{entry.TypeName}, false).URI()
		require.ErrorContains(t, err, "cannot distinguish")
	}
	uri, err := catalog.FilterTypes([]string{"HTTPServer", "HttpServer"}, false).URI()
	require.NoError(t, err)
	addr, err := dagaddress.Parse(uri)
	require.NoError(t, err)
	replayed, err := catalog.FilterURI(addr)
	require.NoError(t, err)
	require.Equal(t, catalog.Entries, replayed.Entries)

	catalog.AllPaths = catalog.PathIndex()
	catalog.AllPaths[0].Matrix = "App.first"
	selected := catalog.FilterTypes([]string{"HTTPServer"}, false)
	selected.Selector.Matrix = "App.first"
	uri, err = selected.URI()
	require.NoError(t, err)
	require.Equal(t, "dag://#App.first", uri)
	selected.CompleteSchema = false
	_, err = selected.URI()
	require.ErrorContains(t, err, "cannot distinguish")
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
