package core

import (
	"testing"

	"github.com/dagger/querybuilder"
	"github.com/stretchr/testify/require"
)

func TestMacWithExecOptionalOutputs(t *testing.T) {
	root := &Query{query: querybuilder.Query()}
	args := []string{"/usr/bin/true"}

	omitted, err := root.Mac().WithExec(args).query.Select("stdout").Build(t.Context())
	require.NoError(t, err)
	require.NotContains(t, omitted, "outputs:")

	empty, err := root.Mac().WithExec(args, MacContainerWithExecOpts{Outputs: []string{}}).
		query.Select("stdout").Build(t.Context())
	require.NoError(t, err)
	require.Contains(t, empty, "outputs:[]")
}
