package snapshots

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// A snapshot's metadata holds its values and nothing beside them but its own
// struct. The index of a value is a field of the value, and the map of the
// content-hash trees that wait for their metadata in memory is made when the first
// one is set, which is none when they are on disk. A map takes 48 bytes for its
// header, and 200 to 530 more for the table it grows to hold its first entries.
func TestMetadataHoldsLittleBesideItsValues(t *testing.T) {
	// Not parallel: it reads the whole process's heap.
	const snapshots = 5000
	sets := []struct{ key, value string }{
		{keySnapshot, "snapshot"}, {keyBlob, "sha256:blob"}, {keyDiffID, "sha256:diff"},
		{keyMediaType, "application/vnd.oci.image.layer.v1.tar+gzip"}, {keyLayerType, "unknown"},
		{keyRecordType, "regular"}, {keyDescription, "pulled from docker.io/library/example"},
		{keyImageRefs, "docker.io/library/example"}, {keyCreatedAt, "2026-12-09T08:00:00.123456789Z"},
		{keyUsageCount, "12"},
	}
	ids := make([]string, snapshots)
	for i := range ids {
		ids[i] = fmt.Sprintf("%025d", i)
	}

	// The values alone, each snapshot's in a map of its own.
	base := liveHeapBytes()
	plain := make([]map[string]*Value, snapshots)
	for i := range plain {
		plain[i] = make(map[string]*Value, len(sets))
		for _, set := range sets {
			v, err := NewValue(set.value)
			require.NoError(t, err)
			plain[i][set.key] = v
		}
	}
	values := int64(liveHeapBytes() - base)

	base = liveHeapBytes()
	s := newMetadataStore()
	for _, id := range ids {
		md := s.getOrCreate(id)
		for _, set := range sets {
			require.NoError(t, md.SetString(set.key, set.value, ""))
		}
	}
	held := int64(liveHeapBytes() - base)
	runtime.KeepAlive(plain)
	runtime.KeepAlive(s)
	runtime.KeepAlive(ids)

	// Each snapshot's own struct, its entry in the store's map, and the values it
	// holds the same way that the plain maps do.
	beside := (held - values) / snapshots
	t.Logf("%d snapshots of %d values: the metadata holds %d bytes a snapshot beside the values", snapshots, len(sets), beside)
	require.Less(t, beside, int64(350), "a snapshot's metadata holds more than its values")
}
