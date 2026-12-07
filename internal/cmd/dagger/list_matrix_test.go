package daggercmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/dagger/dagger/core/dagaddress"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func matrixItem(t *testing.T, typ, uri string) listedArtifact {
	t.Helper()
	addr, err := dagaddress.Parse(uri)
	require.NoError(t, err)
	return listedArtifact{URI: uri, Matrix: addr, ResultType: typ}
}

func TestMatrixTables(t *testing.T) {
	items := []listedArtifact{
		matrixItem(t, "Check", "dag://#Cases.test&suite=go&case=b"),
		matrixItem(t, "Check", "dag://#Cases.test&suite=go&case=a"),
		matrixItem(t, "Check", "dag://#Docs.lint&module=public-docs"),
		matrixItem(t, "Check", "dag://#Docs.lint&module=internal-docs"),
		matrixItem(t, "Container", "dag://#Dev.goBase"),
	}
	var out bytes.Buffer
	groups := listMatrices(items, true)
	require.NoError(t, writeMatrixTables(&out, groups, true, false))
	require.Equal(t, "Check\n  Cases (2 items)\n    SUITE  CASE\n    go     2 values\n\n  Docs (2 items)\n    MODULE\n    2 values\n\nContainer\n  Dev (1 item)\n", out.String())
	out.Reset()
	require.NoError(t, writeMatrixTables(&out, groups, false, true))
	require.Equal(t, "Cases (2 items)\n  SUITE  CASE\n  go     a\n  go     b\n\nDocs (2 items)\n  MODULE\n  internal-docs\n  public-docs\n\nDev (1 item)\n", out.String())

	items = append(items, matrixItem(t, "Check", "dag://#Cases.lint"), matrixItem(t, "Check", "dag://#Cases.test&case=a"))
	out.Reset()
	require.NoError(t, writeMatrixTables(&out, listMatrices(items, true), true, false))
	require.Contains(t, out.String(), "  Cases.lint (1 item)\n\n  Cases.test (3 items)\n")
	require.Contains(t, out.String(), "    CASE      SUITE\n    2 values  1 value\n")
}

func TestMatrixLinks(t *testing.T) {
	rows := []listedArtifact{
		matrixItem(t, "Check", "dag://#Cases.test&suite=go&case=a"),
		matrixItem(t, "Check", "dag://#Cases.test&suite=go&case=b"),
	}
	for _, test := range []struct {
		args []string
		all  bool
		want string
	}{
		{nil, false, "dag://#Cases.test"},
		{[]string{"dag://#Cases.test&suite=go"}, false, "dag://#Cases.test&suite=go"},
		{nil, true, "dag://#Cases.test&suite=go&case=a dag://#Cases.test&suite=go&case=b"},
		{[]string{"dag://#Cases.test&name=test"}, false, "dag://#Cases.test"},
		{[]string{"dag://#Cases.test&module=project"}, false, "dag://#Cases.test&suite=go&case=a dag://#Cases.test&suite=go&case=b"},
		{[]string{"go/tests"}, false, "dag://#Cases.test&suite=go&case=a dag://#Cases.test&suite=go&case=b"},
	} {
		cmd := &cobra.Command{Use: "check"}
		require.NoError(t, cmd.ParseFlags(test.args))
		group := listMatrices(rows, false)
		require.NoError(t, selectMatrixLinks(cmd, group, nil))
		items := matrixLinks(group, test.all)
		var links []string
		for _, item := range items {
			links = append(links, item.URI)
		}
		require.Equal(t, test.want, strings.Join(links, " "))
	}
}
