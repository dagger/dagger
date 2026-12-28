package protocol

import (
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// A release can be named anything, so the ID of a cache can have slashes in it.
const slashedCache = CacheID("0b7c4c52-1a7a-4d0e-9d38-6f5cbb7f2f1a@v1.0.0/my/7/release@2+r20")

func TestRunNameString(t *testing.T) {
	for _, run := range []RunName{
		{Cache: "0b7c4c52-1a7a-4d0e-9d38-6f5cbb7f2f1a@v1.0.0+r20", Number: 7, Replacements: 2},
		{Cache: slashedCache, Number: 7},
	} {
		parsed, err := ParseRunName(run.String())
		require.NoError(t, err)
		require.Equal(t, run, parsed)
	}
	for _, bad := range []string{"", "a", "a/1", "/1/2", "a/b/2", "a/1/b", "a/1/", "a//2", "a/-1/2"} {
		_, err := ParseRunName(bad)
		require.Error(t, err, "%q", bad)
	}
}

func TestAdoptionString(t *testing.T) {
	value, was := digest.FromString("value"), digest.FromString("was")
	run := &RunName{Cache: slashedCache, Number: 9, Replacements: 1}
	for _, adoption := range []Adoption{
		{Number: 1, Replacements: 2, Value: value},
		{Number: 1, Value: value, Was: was},
		{Number: 1, Value: value, Was: was, Run: run},
		{Number: 1, Value: value, Run: run},
	} {
		for _, unbound := range []bool{false, true} {
			adoption.Unbound = unbound
			parsed, err := ParseAdoption(adoption.String())
			require.NoError(t, err)
			require.Equal(t, adoption, parsed)
		}
	}
	for _, bad := range []string{"", "1", "1/2", "1/2/", "1/2/unbound", "1/2/v/", "a/2/v", "1/b/v", "1/2/v/w/", "1/2/v/w/cache", "1/2/v/w/cache/3", "1/2/v//cache/3/x"} {
		_, err := ParseAdoption(bad)
		require.Error(t, err, "%q", bad)
	}
}

func TestRecordPartsRan(t *testing.T) {
	path := PersistedRefPath{}.Field("mounts").Index(1)
	metadata, own, mount := PersistedPartAddress{Part: "metadata"}, PersistedPartAddress{Part: "rootfs"}, PersistedPartAddress{OutputPath: path, Part: "rootfs"}
	parts := RecordParts{Complete: []PersistedPartAddress{metadata, mount}, Copied: []PersistedPartAddress{mount}}
	require.False(t, parts.Ran())
	parts.Complete = append(parts.Complete, own)
	require.True(t, parts.Ran())
}

// A cache keeps its runs when its engine is upgraded.
func TestRunNameValueIsOfNoPool(t *testing.T) {
	run := RunName{Cache: "0b7c4c52@v1.0.0+r20", Number: 7, Replacements: 2}
	for _, same := range []CacheID{"0b7c4c52", "0b7c4c52@v1.1.0+r21", "0b7c4c52@v1.0.0/x@y+r20"} {
		require.Equal(t, run.Value(), RunName{Cache: same, Number: 7, Replacements: 2}.Value())
	}
	for _, other := range []RunName{
		{Cache: "0b7c4c53@v1.0.0+r20", Number: 7, Replacements: 2},
		{Cache: run.Cache, Number: 72},
		{Cache: run.Cache, Number: 7, Replacements: 3},
		{Cache: run.Cache, Number: 7},
	} {
		require.NotEqual(t, run.Value(), other.Value(), "%s", other)
	}
}
