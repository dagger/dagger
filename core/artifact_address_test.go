package core

import (
	"testing"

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
