package core

import (
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/stretchr/testify/require"
)

// A function call that tracks what its work borrows tells the cache of each
// result as it records it, not only when the call ends: the callers of other
// sessions that joined the call and lack what its result then requires are
// released while the call runs. A call that doesn't track borrowing tells
// nothing.
func TestFunctionCallTellsWhatItBorrowsAsItRecordsIt(t *testing.T) {
	result := func(name string) dagql.AnyResult {
		res, err := dagql.NewResultForCall(dagql.NewString(name), moduleObjectTestSyntheticCall(name, dagql.NewString(name)))
		require.NoError(t, err)
		return res
	}
	borrowed, worked, other := result("borrowed"), result("worked"), result("other")

	var told []dagql.AnyResult
	tracking := newFunctionCall(FunctionCall{})
	tracking.trackBorrowing(func(res dagql.AnyResult) { told = append(told, res) })
	tracking.BorrowSessionResourcesOf(borrowed)
	require.Equal(t, []dagql.AnyResult{borrowed}, told, "the result is told as it is recorded")
	tracking.NoteWorkResult(worked)
	require.Equal(t, []dagql.AnyResult{borrowed, worked}, told)
	require.Equal(t, []dagql.AnyResult{borrowed, worked}, tracking.borrowedResults(), "the call still gives its results at its end")

	untracked := newFunctionCall(FunctionCall{})
	untracked.BorrowSessionResourcesOf(other)
	untracked.NoteWorkResult(other)
	require.Equal(t, []dagql.AnyResult{borrowed, worked}, told, "a call that doesn't track borrowing tells nothing")
	require.Empty(t, untracked.borrowedResults())
}
