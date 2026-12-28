package dagql

import (
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql/call"
)

// An engine's merge takes no digest made of what a result holds, and joining it
// with others, from a record, or a call, of a result over an input its sender
// had unbound, nor one that the service has learned of the result since. A digest that only finds its result is kept.
func TestMergeDropsContentDigestsOverUnboundInputs(t *testing.T) {
	t.Parallel()
	extras := []call.ExtraDigest{
		{Digest: "content", Label: call.ExtraDigestLabelContent},
		{Digest: "replaced", Label: call.ExtraDigestLabelReplacedContent},
		{Digest: "scoped", Label: call.ExtraDigestLabelContent},
		{Digest: "scoped", Label: call.ExtraDigestLabelLookupOnly},
		{Digest: "manifest", Label: call.ExtraDigestLabelManifest},
	}
	record := func(follows bool) PersistedRecord {
		return PersistedRecord{Call: &ResultCall{FollowsFromInputs: follows, ExtraDigests: append([]call.ExtraDigest(nil), extras...)}}
	}
	over := func(ordinal TransferOrdinal, follows bool, deps ...TransferOrdinal) TransferredValue {
		return TransferredValue{Ordinal: ordinal, Record: record(follows), Deps: deps, Contents: []digest.Digest{"content", "learned", "scoped"}}
	}
	ran := over(2, false)
	ran.Run = &RunName{Cache: "d", Number: 2}
	bundle := ValueBundle{
		Rows: []TransferredValue{
			over(1, false), // unrun
			ran,
			over(3, true, 1),
			{Ordinal: 4, Held: &HeldRow{Unbound: true}},
			{Ordinal: 5, Held: &HeldRow{}},
			over(6, true, 1),  // over the unrun step
			over(7, true, 3),  // over a step that follows it
			over(8, false, 4), // over a held row that is unbound
			over(9, true, 2, 5),
		},
		Calls: []TransferredCall{
			{Value: 7, Extras: append([]call.ExtraDigest(nil), extras...)},
			{Value: 9, Extras: append([]call.ExtraDigest(nil), extras...)},
		},
	}
	dropDigestsOverUnbound(bundle)

	kept := extras[2:]
	for _, value := range bundle.Rows {
		switch value.Ordinal {
		case 4, 5:
		case 3, 6, 7, 8:
			require.Equal(t, kept, value.Record.Call.ExtraDigests, "row %d", value.Ordinal)
			require.Equal(t, []digest.Digest{"scoped"}, value.Contents, "row %d", value.Ordinal)
		default:
			require.Equal(t, extras, value.Record.Call.ExtraDigests, "row %d", value.Ordinal)
			require.Len(t, value.Contents, 3, "row %d", value.Ordinal)
		}
	}
	require.Equal(t, kept, bundle.Calls[0].Extras)
	require.Equal(t, extras, bundle.Calls[1].Extras)
}
