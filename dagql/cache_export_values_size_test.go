package dagql

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// An export makes the slice of its bundle's values at the number of the
// capture's rows, a value for each, and no more: a slice grown by appending
// holds room for rows it doesn't have, and allocated each size on the way to
// it. Every known row is kept here, so the bundle is as the pass built it:
// root, a, b, deep and core.
func TestExportMakesItsBundlesValuesAtTheSizeOfItsRows(t *testing.T) {
	t.Parallel()
	ctx, c, known, _, rows := linkTestNewRowBelow(t)
	c.testKeepEveryKnownRow = true
	values := linkTestCapture(t, ctx, c, known, rows["deep"], rows["root"])
	require.Zero(t, values.LeftOutHeld)
	require.Len(t, values.Bundle.Values, 5)
	require.Equal(t, len(values.Bundle.Values), cap(values.Bundle.Values))
}
