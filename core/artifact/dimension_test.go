package artifact

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDimensionNamesAcrossModules(t *testing.T) {
	dims := Union(
		Dimensions{{Identifier: "golang/modules", Name: "go-module", QualifiedName: "golang-modules"}},
		Dimensions{{Identifier: "app/dependencies", Name: "go-module", QualifiedName: "app-dependencies"}},
	)

	require.Len(t, dims, 2)
	require.Equal(t, "app-go-module", dims.DisplayName(dims[0]))
	id, err := dims.Resolve("app-go-module")
	require.NoError(t, err)
	require.Equal(t, "app/dependencies", id)
}
