package schema

import (
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/stretchr/testify/require"
)

func TestArtifactAbsentDimensionResolver(t *testing.T) {
	s := &artifactsSchema{}
	all := &core.Artifacts{Entries: []*core.Artifact{{ModuleName: "app", Path: []string{"app", "build"}, TypeName: "Container"}}}
	selected, err := s.filterDimensions(t.Context(), all, struct {
		Dimensions []string
		Exclude    bool `default:"false"`
	}{Dimensions: []string{"module"}, Exclude: true})
	require.NoError(t, err)
	selected, err = selected.SchemaSelection()
	require.NoError(t, err)
	require.Empty(t, selected.Entries)
}
