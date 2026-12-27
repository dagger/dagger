package dagql

import (
	"encoding/json"
	"runtime"
	"testing"
	"unsafe"

	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

// A cache's held parts share their platform, and its layers their media type
// and description, with every part and layer that has them alike: the cache
// holds one copy of each, however many parts and layers name it. Each part
// still reads back as it was given.
func TestHeldPartsShareTheirPlatformsAndLayerNames(t *testing.T) {
	t.Parallel()
	table := &storedLayers{}
	platforms := map[*ocispecs.Platform]bool{}
	descriptions, mediaTypes := map[string]map[*byte]bool{}, map[string]map[*byte]bool{}
	note := func(seen map[string]map[*byte]bool, s string) {
		if seen[s] == nil {
			seen[s] = map[*byte]bool{}
		}
		seen[s][unsafe.StringData(s)] = true
	}
	var parts []layeredOffer
	for seed := range uint64(4) {
		// Each part is decoded apart, as an offer's bundle is.
		given := storeTestPart(seed)
		given.Value.Platform = &ocispecs.Platform{OS: "linux", Architecture: "arm64"}
		raw, err := json.Marshal(given)
		require.NoError(t, err)
		var decoded PersistedPartOffer
		require.NoError(t, json.Unmarshal(raw, &decoded))
		part := table.hold(decoded)
		require.Equal(t, given, part.record())
		parts = append(parts, part)
		platforms[part.held.Value.Platform] = true
		for _, layer := range part.layers {
			note(descriptions, layer.layer.Description)
			note(mediaTypes, layer.layer.Descriptor.MediaType)
		}
	}
	require.Len(t, platforms, 1, "parts of one platform hold %d copies of it", len(platforms))
	require.Len(t, descriptions, storeTestPartLayers)
	for description, copies := range descriptions {
		require.Len(t, copies, 1, "layers described %q hold %d copies of their description", description, len(copies))
	}
	for mediaType, copies := range mediaTypes {
		require.Len(t, copies, 1, "layers of media type %q hold %d copies of it", mediaType, len(copies))
	}
	runtime.KeepAlive(parts)
}

// Platforms that differ only in how their features split, or in listing one
// empty feature or none, are held apart, each part's its own.
func TestHeldPartsKeepPlatformsWhoseFeaturesDiffer(t *testing.T) {
	t.Parallel()
	table := &storedLayers{}
	var parts []layeredOffer
	featured := []*ocispecs.Platform{
		{OS: "windows", Architecture: "amd64", OSFeatures: []string{"a\x00b"}},
		{OS: "windows", Architecture: "amd64", OSFeatures: []string{"a", "b"}},
		{OS: "windows", Architecture: "amd64", OSFeatures: []string{""}},
		{OS: "windows", Architecture: "amd64", OSFeatures: []string{}},
		{OS: "windows", Architecture: "amd64"},
	}
	for _, platform := range featured {
		part := storeTestPart(1)
		part.Value.Platform = clonePlatform(platform)
		parts = append(parts, table.hold(part))
	}
	for i, platform := range featured {
		require.Equal(t, platform, parts[i].record().Value.Platform, "part %d's platform", i)
	}
}
