package dagql

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The Cloud cache learns a call from the span that reports it: the request
// (dag.digest), its term and the result's content digest are taught onto the
// entry the span's output names (dag.output). A call that declined reuse of its
// result reports it on its span (telemetryattrs.CacheReuseDeclinedAttr), and
// the reader leaves the request, its term and the content digest out of the
// holding it attaches. The entry then stays as it was, held under its own
// recipe, and no lookup of the request or its term finds it. A holding that
// names them teaches them to the entry, which is what the mark prevents.
func TestRemoteHoldingOfACallThatDeclinedReuseTeachesNothing(t *testing.T) {
	for _, tc := range []struct {
		name     string
		declined bool
	}{
		{"a call that kept its result reusable", false},
		{"a call that declined reuse", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cloud := storedPartTestCache(t, WithBlobStore())
			key := HolderKey{"cache-a", 1}
			_, err := cloud.AttachRemoteHolding(ctx, key, holdingOf("held-k"))
			require.NoError(t, err)
			held := cloud.EquivalentEntries(testDigest("held-k").String())
			require.Len(t, held, 1, "the entry is held under its own recipe")

			// The holding the call's span describes, as its reader builds it.
			call := holdingOf("held-k")
			call.Request = testDigest("prompt-request")
			call.Term = &RemoteTerm{Self: testDigest("prompt-request-self")}
			call.ContentDigest = testDigest("held-content")
			if tc.declined {
				call.Request = ""
				call.Term = nil
				call.ContentDigest = ""
			}
			_, err = cloud.AttachRemoteHolding(ctx, key, call)
			require.NoError(t, err)

			requestEntries := cloud.EquivalentEntries(testDigest("prompt-request").String())
			termEntries := cloud.TermEntries(testDigest("prompt-request-self"), nil)
			require.Equal(t, held, cloud.EquivalentEntries(testDigest("held-k").String()), "the entry keeps its recipe")
			info, ok := cloud.RemoteEntryInfo(key)
			require.True(t, ok, "the entry stays held")
			require.NotEmpty(t, info.Recipes)
			if tc.declined {
				require.Empty(t, requestEntries, "the request finds nothing")
				require.Empty(t, termEntries, "the request's term finds nothing")
				require.Empty(t, cloud.EquivalentEntries(testDigest("held-content").String()), "the content digest finds nothing")
				return
			}
			require.Equal(t, held, requestEntries, "a holding that names the request teaches it to the entry")
			require.Equal(t, held, termEntries, "and its term")
		})
	}
}
