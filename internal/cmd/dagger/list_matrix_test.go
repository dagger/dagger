package daggercmd

import (
	"bytes"
	"errors"
	"testing"

	"github.com/dagger/dagger/core/dagaddress"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

func matrixItem(t *testing.T, typ, uri string) listedArtifact {
	t.Helper()
	addr, err := dagaddress.Parse(uri)
	require.NoError(t, err)
	return listedArtifact{URI: uri, Matrix: addr, TypeName: typ}
}

func TestMatrixTables(t *testing.T) {
	items := []listedArtifact{
		matrixItem(t, "Check", "dag://#Cases.test&suite=%20&case=b"),
		matrixItem(t, "Check", "dag://#Cases.test&suite=x4&case=a"),
		matrixItem(t, "Check", "dag://#Docs.lint&module=public-docs"),
		matrixItem(t, "Check", "dag://#Docs.lint&module=internal-docs"),
		matrixItem(t, "Container", "dag://#Dev.goBase"),
	}
	items[0].Description = "Run the case.\nMore detail."
	items[1].Description = items[0].Description
	var out bytes.Buffer
	groups := listMatrices(items, true)
	require.NoError(t, writeMatrixTables(&out, groups, true, false))
	require.Equal(t, "Check\n  MATRIX      COUNT  DESCRIPTION\n  Cases.test  2      Run the case.\n  Docs.lint   2\n\nContainer\n  MATRIX      COUNT  DESCRIPTION\n  Dev.goBase  1\n", out.String())
	out.Reset()
	items = append(items,
		matrixItem(t, "Check", "dag://#Cases.lint&case=b"),
		matrixItem(t, "Check", "dag://#Cases.test&suite=x4&case=%C3%A9"),
	)
	require.NoError(t, writeMatrixTables(&out, listMatrices(items, false), true, true))
	require.Equal(t, `Cases.lint
Dev.goBase

Cases.test  3
SUITE  CASE
-------------
" "    b
x4     a
       é
-------------
Cases.test  3

Docs.lint   2
MODULE
-------------
internal-docs
public-docs
-------------
Docs.lint   2
`, out.String())

	items = append(items, matrixItem(t, "Check", "dag://#Cases.test&suite=x4"))
	out.Reset()
	require.NoError(t, writeMatrixTables(&out, listMatrices(items, true), true, false))
	require.Contains(t, out.String(), "  Cases.lint  1\n  Cases.test  4")
	out.Reset()
	require.NoError(t, writeMatrixTables(&out, listMatrices(items, false), false, true))
	require.Contains(t, out.String(), "\nx4     é\nx4     a\n")
}

func TestMatrixLinks(t *testing.T) {
	rows := []listedArtifact{
		matrixItem(t, "Check", "dag://#Cases.test&suite=go&case=a"),
		matrixItem(t, "Check", "dag://#Cases.test&suite=go&case=b"),
	}
	rows[0].Description = "Only applies to one row."
	groups := listMatrices(rows, false)
	require.Equal(t, rows, matrixLinks(groups, false))
	groups[0].selection = "dag://#Cases.test&suite=go"
	grouped := matrixLinks(groups, false)
	require.Len(t, grouped, 1)
	require.Equal(t, groups[0].selection, grouped[0].URI)
	require.Empty(t, grouped[0].Description)
	require.Equal(t, rows, matrixLinks(groups, true))
}

func TestMatrixLinksNeedRows(t *testing.T) {
	refusal := &gqlerror.Error{Message: "one DAG address cannot express both a matrix and a path filter"}
	require.True(t, matrixLinksNeedRows(gqlerror.List{refusal}))
	require.False(t, matrixLinksNeedRows(gqlerror.List{refusal, {Message: "engine unavailable"}}))
	require.False(t, matrixLinksNeedRows(errors.New("connection closed")))
}
