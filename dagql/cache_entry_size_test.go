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
