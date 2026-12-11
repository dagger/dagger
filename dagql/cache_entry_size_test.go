package dagql

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
)

// A cache holds an entry for every result it knows, and the Cloud's one for
// every result any engine holds, so an entry's size is paid hundreds of
// thousands of times over. Go gives a heap object over 512 bytes that holds
// pointers an 8-byte header in its size class: an entry of at most 568 bytes
// takes 576, and one of a word more takes 640.
func TestAnEntryFitsGosSizeClassOf576Bytes(t *testing.T) {
	t.Parallel()
	require.LessOrEqual(t, unsafe.Sizeof(sharedResult{}), uintptr(576-8))
}

// An entry has no byte to spare for a bool of its own, so its two flags that
// are set after it is published share one word. Each is set and cleared
// without the other.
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
}
