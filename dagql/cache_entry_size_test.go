package dagql

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
)

// A cache holds an entry for every result it knows, so an entry's size is paid
// hundreds of thousands of times over. An entry of at most 480 bytes takes
// 480, and one of a word more takes 512.
func TestAnEntryFitsGosSizeClassOf480Bytes(t *testing.T) {
	t.Parallel()
	require.LessOrEqual(t, unsafe.Sizeof(sharedResult{}), uintptr(480))
}

// An entry has no byte to spare for a bool of its own, so its two flags that
// are set after it is published share one word with its read marks. Each is
// set and cleared without the others.
func TestEntryFlagsDoNotDisturbEachOther(t *testing.T) {
	t.Parallel()
	res := &sharedResult{}
	require.False(t, res.observedBelow())
	require.False(t, res.recipeRunLogged())

	res.setObservedBelow(true)
	require.True(t, res.observedBelow())
	require.False(t, res.recipeRunLogged(), "setting one flag sets no other")

	require.True(t, res.markRecipeRunLogged())
	require.False(t, res.markRecipeRunLogged(), "only the first mark reports it set the flag")

	res.setObservedBelow(false)
	require.False(t, res.observedBelow())
	require.True(t, res.recipeRunLogged(), "clearing one flag clears no other")

	res.atomicBits.Or(readMarkAmbientRevision | readMarkUncheckable | readMarkWorkspaceLock)
	res.setObservedBelow(true)
	require.True(t, res.recipeRunLogged())
	require.Equal(t, readMarkAmbientRevision|readMarkUncheckable|readMarkWorkspaceLock, res.atomicBits.Load()&entryReadMarksMask, "the flags are no read mark")
	res.setObservedBelow(false)
	require.Equal(t, readMarkAmbientRevision|readMarkUncheckable|readMarkWorkspaceLock, res.atomicBits.Load()&entryReadMarksMask, "clearing a flag clears no read mark")
}
