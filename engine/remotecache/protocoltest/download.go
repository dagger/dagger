// Package protocoltest stands in for the remote cache service in the tests of
// what an engine merges.
package protocoltest

import (
	"slices"

	"github.com/dagger/dagger/engine/remotecache/protocol"
)

// Number is the number that Download gives an entry whose number the engine
// that sent it has as number.
func Number(number uint64) uint64 { return 1_000_000_000 + number }

// Download returns the bundle that the service sends for one that an engine
// sent it, if it knows no more of the rows than that bundle says: each row has
// a number of the service's, and its record is as the engine wrote it, with the
// numbers that it has for the rows it depends on.
func Download[R any](sent protocol.Bundle[R]) protocol.Bundle[R] {
	numbers := make(map[protocol.Ordinal]uint64, len(sent.Rows))
	for _, row := range sent.Rows {
		numbers[row.Ordinal] = row.Number
	}
	sent.Rows = slices.Clone(sent.Rows)
	for i := range sent.Rows {
		row := &sent.Rows[i]
		row.Number, row.About = Number(row.Number), nil
		if row.Held != nil {
			continue
		}
		row.DepNumbers = make([]uint64, len(row.Deps))
		for j, dep := range row.Deps {
			row.DepNumbers[j] = numbers[dep]
		}
	}
	return sent
}
