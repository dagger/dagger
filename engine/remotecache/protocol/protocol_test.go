package protocol_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/remotecache/pack"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/snapshots"
)

// The endpoint names the protocol's version.
func TestEnginePathNamesVersion(t *testing.T) {
	t.Parallel()
	require.Equal(t, fmt.Sprintf("/v%d/engine", protocol.Version), protocol.EnginePath)
}

func testLayer() snapshots.ExportLayer {
	created := time.Unix(1790000000, 0).UTC()
	return snapshots.ExportLayer{
		Descriptor: ocispecs.Descriptor{
			MediaType: ocispecs.MediaTypeImageLayerGzip,
			Digest:    digest.FromString("layer"),
			Size:      42,
		},
		Description: "layer",
		CreatedAt:   &created,
	}
}

func testAddress() dagql.PersistedPartAddress {
	return dagql.PersistedPartAddress{OutputPath: dagql.PersistedRefPath{}.Field("rootfs"), Part: "fs"}
}

func testOffer() protocol.PartOffer {
	layer := testLayer()
	return protocol.PartOffer{
		Address: testAddress(),
		Value: protocol.PartValue{
			Kind:     "directory",
			Services: []uint64{7},
			Record:   json.RawMessage(`{"path":"/","services":[{"service":1,"hostname":"db"}]}`),
		},
		Chain: dagql.OfferedChain{
			Layers:     []snapshots.ExportLayer{layer},
			Addresses:  map[digest.Digest]dagql.BlobAddress{layer.Descriptor.Digest: {URL: "https://blobs/get", ExpiresAtUnix: 1790003600}},
			RenewalKey: "12/fs",
		},
		Owner: dagql.PersistedOfferOwner{DependencyIDs: []uint64{7}},
	}
}

func testBundle() dagql.ValueBundle {
	return dagql.ValueBundle{
		Roots: []dagql.TransferredRoot{{Ordinal: 1, ExpiresAtUnix: 1790086400}},
		Rows: []dagql.TransferredValue{{
			Ordinal:      1,
			Number:       12,
			Replacements: 1,
			Deps:         []protocol.Ordinal{3},
		}},
	}
}

// Every message survives the envelope and JSON unchanged, so the engine and
// the service read what the other side wrote.
func TestMessagesRoundTrip(t *testing.T) {
	bundle := testBundle()
	layer := testLayer()
	for _, tc := range []struct {
		typ  protocol.Type
		body any
		into func() any
	}{
		{protocol.TypeHello, protocol.Hello{CacheID: "cache-1", Generation: 4, EngineVersion: "v0.20.0", EngineName: "dagger-engine"}, func() any { return &protocol.Hello{} }},
		{protocol.TypeHello, protocol.Hello{CacheID: "cache-1", Generation: 5, EngineVersion: "v0.20.0", EngineName: "dagger-engine", Period: 3, Settled: true}, func() any { return &protocol.Hello{} }},
		{protocol.TypeOpen, protocol.Open{Period: 4}, func() any { return &protocol.Open{} }},
		{protocol.TypeOpened, protocol.Opened{}, func() any { return &protocol.Opened{} }},
		{protocol.TypeSettle, protocol.Settle{Period: 4, Sessions: []protocol.SettleSession{{ID: "sess-1", Marker: true}, {ID: "sess-2"}}}, func() any { return &protocol.Settle{} }},
		{protocol.TypeSettled, protocol.Settled{}, func() any { return &protocol.Settled{} }},
		{protocol.TypeClaims, protocol.Claims{Sessions: []protocol.SessionClaim{{ID: "sess-1", Claim: "claim-1"}}}, func() any { return &protocol.Claims{} }},
		{protocol.TypeClaimed, protocol.Claimed{}, func() any { return &protocol.Claimed{} }},
		{protocol.TypeHello, protocol.Hello{CacheID: "cache-1", Generation: 6, EngineVersion: "v0.20.0", EngineName: "dagger-engine", Restored: []digest.Digest{digest.FromString("head"), digest.FromString("whole")}}, func() any { return &protocol.Hello{} }},
		{protocol.TypeRestore, protocol.Restore{Sets: []protocol.RestoreSet{{Check: "test-base", Head: &protocol.SetFile{Digest: protocol.SetFileChain(digest.FromString("head")), Size: 712, Segments: []protocol.SetFileSegment{{Digest: digest.FromString("head"), Size: 712, Address: dagql.BlobAddress{URL: "https://blobs/head"}}}, Table: protocol.AddressTable{Blobs: map[digest.Digest]dagql.BlobAddress{layer.Descriptor.Digest: {URL: "https://blobs/get", ExpiresAtUnix: 1790007200}}, Packs: map[digest.Digest]dagql.BlobAddress{digest.FromString("pack"): {URL: "https://blobs/pack"}}}}}}}, func() any { return &protocol.Restore{} }},
		{protocol.TypeRestore, protocol.Restore{Sets: []protocol.RestoreSet{{Check: "test-base", Whole: &protocol.SetFile{Digest: protocol.SetFileChain(digest.FromString("whole"), digest.FromString("again")), Size: 23_300_000, Segments: []protocol.SetFileSegment{{Digest: digest.FromString("whole"), Size: 23_000_000, Address: dagql.BlobAddress{URL: "https://blobs/whole"}}, {Digest: digest.FromString("again"), Size: 300_000, Address: dagql.BlobAddress{URL: "https://blobs/again"}}}, Table: protocol.AddressTable{}}}}}, func() any { return &protocol.Restore{} }},
		{protocol.TypeRestored, protocol.Restored{Generation: 2, EngineTime: 1790000000123456789, Files: []protocol.RestoredFile{
			{Digest: digest.FromString("head"), Complete: true, Parts: 2, Records: 12212, Rows: protocol.RowCounts{Kept: 4745, Created: 7467}, FirstCommit: 1790000000023456789, Entries: protocol.EntryNumbers{40, 41, 0, 12}, PartsTable: []dagql.PersistedPartAddress{{Part: "metadata"}}, CompleteParts: []byte{1, 1, 0}},
			{Digest: digest.FromString("whole"), Parts: 0, Error: "unsupported value bundle version 9"},
			{Digest: digest.FromString("again"), Complete: true, Already: true},
		}}, func() any { return &protocol.Restored{} }},
		{protocol.TypeError, protocol.Error{Message: protocol.StaleSettle}, func() any { return &protocol.Error{} }},
		{protocol.TypeWelcome, protocol.Welcome{}, func() any { return &protocol.Welcome{} }},
		{protocol.TypeProbe, protocol.Probe{}, func() any { return &protocol.Probe{} }},
		{protocol.TypeProbed, protocol.Probed{}, func() any { return &protocol.Probed{} }},
		{protocol.TypeExport, protocol.Export{Roots: []uint64{12, 13}, Outputs: []protocol.ExportOutput{{Number: 12, Address: testAddress()}}}, func() any { return &protocol.Export{} }},
		{protocol.TypeExported, protocol.Exported[dagql.PersistedRecord]{ExportID: "x-1", Bundle: &bundle, Skipped: []protocol.SkippedRoot{{Number: 13, Reason: protocol.SkipBusy}}}, func() any { return &protocol.Exported[dagql.PersistedRecord]{} }},
		{protocol.TypeExported, protocol.Exported[dagql.PersistedRecord]{Skipped: []protocol.SkippedRoot{{Number: 12, Reason: protocol.SkipGone}}}, func() any { return &protocol.Exported[dagql.PersistedRecord]{} }},
		{protocol.TypeExported, protocol.Exported[dagql.PersistedRecord]{Skipped: []protocol.SkippedRoot{{Number: 14, Reason: protocol.SkipRefused, Message: "row 3: refused"}}}, func() any { return &protocol.Exported[dagql.PersistedRecord]{} }},
		{protocol.TypeUpload, protocol.Upload{ExportID: "x-1", URLs: map[digest.Digest]string{layer.Descriptor.Digest: "https://blobs/put"}}, func() any { return &protocol.Upload{} }},
		{protocol.TypeUpload, protocol.Upload{ExportID: "x-1", URLs: map[digest.Digest]string{}, Packs: []protocol.UploadPack{{Pack: digest.FromString("pack"), URL: "https://blobs/put-pack", Members: []pack.Member{{Digest: layer.Descriptor.Digest, Size: 42}}}}}, func() any { return &protocol.Upload{} }},
		{protocol.TypeUpload, protocol.Upload{ExportID: "x-2", URLs: map[digest.Digest]string{}, Merged: true}, func() any { return &protocol.Upload{} }},
		{protocol.TypeUploaded, protocol.Uploaded{Done: []digest.Digest{layer.Descriptor.Digest}, Failed: []protocol.UploadFailure{{Digest: digest.FromString("other"), Message: "503"}}}, func() any { return &protocol.Uploaded{} }},
		{protocol.TypeMerge, protocol.Merge[dagql.PersistedRecord]{Bundle: bundle}, func() any { return &protocol.Merge[dagql.PersistedRecord]{} }},
		{protocol.TypeMerge, protocol.Merge[dagql.PersistedRecord]{Bundle: bundle, Lookup: 31}, func() any { return &protocol.Merge[dagql.PersistedRecord]{} }},
		{protocol.TypeMerged, protocol.Merged{
			Generation: 4,
			EngineTime: 1790000000123456789,
			Values:     []protocol.MergedValue{{Ordinal: 1, Number: 40, Replacements: 1, ExpiresAtUnix: 1790086400, Deps: []uint64{3}, Complete: []dagql.PersistedPartAddress{testAddress()}, Offered: []dagql.PersistedPartAddress{}}},
			Retained:   []protocol.RetainedRoot{{Ordinal: 1, ExpiresAtUnix: 1790086400}},
			Skipped:    []protocol.SkippedValue{{Ordinal: 2, Reason: protocol.SkipExpired}},
		}, func() any { return &protocol.Merged{} }},
		{protocol.TypeOffer, protocol.Offer{Items: []protocol.OfferItem{{Number: 40, Offers: []protocol.CloudPart{{Offer: testOffer(), CloudNumber: 12, CloudExpiresAtUnix: 1790086400, CloudStored: true}}}}}, func() any { return &protocol.Offer{} }},
		{protocol.TypeOffered, protocol.Offered{Items: []protocol.OfferedItem{
			{Number: 40, Replacements: 2, Deps: []uint64{3, 5}, Parts: []protocol.OfferedPart{{Address: testAddress(), Outcome: protocol.OfferAccepted}, {Address: testAddress(), Outcome: protocol.OfferInvalid, Message: "owner lacks service 7"}}},
			{Number: 41, Gone: true},
		}}, func() any { return &protocol.Offered{} }},
		{protocol.TypeRenew, protocol.Renew{RenewalKey: "12/fs", Layers: []snapshots.ExportLayer{layer}, NeededBlob: layer.Descriptor.Digest}, func() any { return &protocol.Renew{} }},
		{protocol.TypeRenew, protocol.Renew{RenewalKey: "12/fs", Layers: []snapshots.ExportLayer{layer}, NeededBlob: layer.Descriptor.Digest, Packs: map[digest.Digest]digest.Digest{layer.Descriptor.Digest: digest.FromString("pack")}}, func() any { return &protocol.Renew{} }},
		{protocol.TypeRenewed, protocol.Renewed{Addresses: map[digest.Digest]dagql.BlobAddress{layer.Descriptor.Digest: {URL: "https://blobs/get2", ExpiresAtUnix: 1790007200}}}, func() any { return &protocol.Renewed{} }},
		{protocol.TypeRenewed, protocol.Renewed{Unavailable: true}, func() any { return &protocol.Renewed{} }},
		{protocol.TypeLookup, protocol.Lookup{
			Misses: []protocol.LookupMiss{{Key: digest.FromString("key"), Extra: []digest.Digest{digest.FromString("extra")}, Field: "withExec", Self: digest.FromString("self"), Inputs: []protocol.LookupInput{{Digests: []digest.Digest{digest.FromString("input"), digest.FromString("content")}, Unbound: true}}}, {Key: digest.FromString("other")}},
		}, func() any { return &protocol.Lookup{} }},
		{protocol.TypeLookedUp, protocol.LookedUp{Misses: []protocol.LookedUpMiss{
			{Status: protocol.LookupUnknown},
			{Status: protocol.LookupNotStored},
			{Status: protocol.LookupDeferred},
		}}, func() any { return &protocol.LookedUp{} }},
		{protocol.TypeError, protocol.Error{Message: protocol.TooLargeMessage}, func() any { return &protocol.Error{} }},
	} {
		t.Run(string(tc.typ), func(t *testing.T) {
			env, err := protocol.NewEnvelope(9, 17, tc.typ, tc.body)
			require.NoError(t, err)
			raw, err := json.Marshal(env)
			require.NoError(t, err)
			var got protocol.Envelope
			require.NoError(t, json.Unmarshal(raw, &got))
			require.Equal(t, uint64(9), got.ID)
			require.Equal(t, uint64(17), got.Re)
			require.Equal(t, tc.typ, got.Type)
			body := tc.into()
			require.NoError(t, got.Decode(body))
			require.Equal(t, tc.body, derefBody(body))
		})
	}
}

// derefBody returns the value a decode target points at.
func derefBody(v any) any {
	switch b := v.(type) {
	case *protocol.Hello:
		return *b
	case *protocol.Welcome:
		return *b
	case *protocol.Export:
		return *b
	case *protocol.Exported[dagql.PersistedRecord]:
		return *b
	case *protocol.Upload:
		return *b
	case *protocol.Uploaded:
		return *b
	case *protocol.Merge[dagql.PersistedRecord]:
		return *b
	case *protocol.Merged:
		return *b
	case *protocol.Offer:
		return *b
	case *protocol.Offered:
		return *b
	case *protocol.Renew:
		return *b
	case *protocol.Renewed:
		return *b
	case *protocol.Lookup:
		return *b
	case *protocol.LookedUp:
		return *b
	case *protocol.Open:
		return *b
	case *protocol.Opened:
		return *b
	case *protocol.Settle:
		return *b
	case *protocol.Settled:
		return *b
	case *protocol.Claims:
		return *b
	case *protocol.Claimed:
		return *b
	case *protocol.Restore:
		return *b
	case *protocol.Restored:
		return *b
	case *protocol.Probe:
		return *b
	case *protocol.Probed:
		return *b
	case *protocol.Error:
		return *b
	}
	panic("unknown body type")
}

// The framing of design section 7.1: a request, and a reply naming it.
func TestEnvelopeFraming(t *testing.T) {
	request, err := protocol.NewEnvelope(17, 0, protocol.TypeExport, protocol.Export{Roots: []uint64{12}})
	require.NoError(t, err)
	raw, err := json.Marshal(request)
	require.NoError(t, err)
	require.JSONEq(t, `{"id": 17, "type": "export", "body": {"roots": [12]}}`, string(raw))

	reply, err := protocol.NewEnvelope(9, 17, protocol.TypeError, protocol.Error{Message: protocol.TooLargeMessage})
	require.NoError(t, err)
	raw, err = json.Marshal(reply)
	require.NoError(t, err)
	require.JSONEq(t, `{"id": 9, "re": 17, "type": "error", "body": {"message": "too large"}}`, string(raw))
}

// An offer names the Cloud counterpart per offered part, not per item.
func TestOfferShape(t *testing.T) {
	raw, err := json.Marshal(protocol.Offer{Items: []protocol.OfferItem{{Number: 40, Offers: []protocol.CloudPart{{Offer: testOffer(), CloudNumber: 12, CloudExpiresAtUnix: 1790086400, CloudStored: true}}}}})
	require.NoError(t, err)
	var shape struct {
		Items []struct {
			Number uint64 `json:"number"`
			Offers []struct {
				Offer              json.RawMessage `json:"offer"`
				CloudNumber        uint64          `json:"cloudNumber"`
				CloudExpiresAtUnix int64           `json:"cloudExpiresAtUnix"`
				CloudStored        bool            `json:"cloudStored"`
			} `json:"offers"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal(raw, &shape))
	require.Len(t, shape.Items, 1)
	require.Equal(t, uint64(40), shape.Items[0].Number)
	require.Len(t, shape.Items[0].Offers, 1)
	part := shape.Items[0].Offers[0]
	require.Equal(t, uint64(12), part.CloudNumber)
	require.Equal(t, int64(1790086400), part.CloudExpiresAtUnix)
	require.True(t, part.CloudStored)
	require.NotEmpty(t, part.Offer)
}

// Every request has a reply type, and nothing else does.
func TestReplyType(t *testing.T) {
	for request, reply := range map[protocol.Type]protocol.Type{
		protocol.TypeHello:   protocol.TypeWelcome,
		protocol.TypeExport:  protocol.TypeExported,
		protocol.TypeUpload:  protocol.TypeUploaded,
		protocol.TypeMerge:   protocol.TypeMerged,
		protocol.TypeOffer:   protocol.TypeOffered,
		protocol.TypeRenew:   protocol.TypeRenewed,
		protocol.TypeLookup:  protocol.TypeLookedUp,
		protocol.TypeOpen:    protocol.TypeOpened,
		protocol.TypeSettle:  protocol.TypeSettled,
		protocol.TypeClaims:  protocol.TypeClaimed,
		protocol.TypeRestore: protocol.TypeRestored,
		protocol.TypeProbe:   protocol.TypeProbed,
	} {
		got, ok := protocol.ReplyType(request)
		require.True(t, ok, request)
		require.Equal(t, reply, got)
	}
	for _, notRequest := range []protocol.Type{protocol.TypeWelcome, protocol.TypeExported, protocol.TypeUploaded, protocol.TypeMerged, protocol.TypeOffered, protocol.TypeRenewed, protocol.TypeLookedUp, protocol.TypeOpened, protocol.TypeSettled, protocol.TypeClaimed, protocol.TypeRestored, protocol.TypeProbed, protocol.TypeError} {
		_, ok := protocol.ReplyType(notRequest)
		require.False(t, ok, notRequest)
	}
}

// A lookup and its answer have the wire names the service reads. A merge
// always carries its lookup, 0 for a merge of the service's own placement,
// and a merge's reply always carries its stale rows.
func TestLookupShape(t *testing.T) {
	raw, err := json.Marshal(protocol.Lookup{Misses: []protocol.LookupMiss{{Key: "xxh3:1", Extra: []digest.Digest{"xxh3:2"}, Field: "withExec", Self: "xxh3:3", Inputs: []protocol.LookupInput{{Digests: []digest.Digest{"xxh3:4", "xxh3:5"}, Unbound: true}}}}})
	require.NoError(t, err)
	require.JSONEq(t, `{"misses": [{"key": "xxh3:1", "extra": ["xxh3:2"], "field": "withExec", "self": "xxh3:3", "inputs": [{"digests": ["xxh3:4", "xxh3:5"], "unbound": true}]}]}`, string(raw))

	raw, err = json.Marshal(protocol.LookedUp{Misses: []protocol.LookedUpMiss{{Status: protocol.LookupDeferred}, {Status: protocol.LookupUnknown}}})
	require.NoError(t, err)
	require.JSONEq(t, `{"misses": [{"status": "deferred"}, {"status": "unknown"}]}`, string(raw))

	for status, want := range map[protocol.LookupStatus]string{
		protocol.LookupUnknown:   "unknown",
		protocol.LookupNotStored: "notStored",
		protocol.LookupDeferred:  "deferred",
	} {
		require.Equal(t, want, string(status))
	}

	raw, err = json.Marshal(protocol.Merge[dagql.PersistedRecord]{})
	require.NoError(t, err)
	require.Contains(t, string(raw), `"lookup":0`)
	raw, err = json.Marshal(protocol.Merged{})
	require.NoError(t, err)
	require.Contains(t, string(raw), `"stale":`)
}

// A merge lists a layer its outputs share, and the layer's address, once,
// and its outputs get their chains back, with the packs they name, as the
// engine's merge resolves them;
// an export still carries each output's chain whole.
func TestMergeListsSharedLayersOnce(t *testing.T) {
	layer := testLayer()
	addresses := map[digest.Digest]dagql.BlobAddress{layer.Descriptor.Digest: {URL: "https://blobs.example/layer"}}
	bundle := dagql.ValueBundle{Roots: []dagql.TransferredRoot{{Ordinal: 1}}}
	for i := range 2 {
		bundle.Rows = append(bundle.Rows, dagql.TransferredValue{Ordinal: dagql.TransferOrdinal(i + 1), Number: uint64(i + 1)})
		bundle.Outputs = append(bundle.Outputs, dagql.TransferredOutput{
			Ordinal: dagql.TransferOrdinal(i + 1),
			Address: testAddress(),
			State:   "completed",
			Chain:   &dagql.OfferedChain{Layers: []snapshots.ExportLayer{layer}, Addresses: addresses, Packs: map[digest.Digest]digest.Digest{layer.Descriptor.Digest: digest.FromString("pack")}},
		})
	}
	count := func(body any) int {
		env, err := protocol.NewEnvelope(1, 0, protocol.TypeMerge, body)
		require.NoError(t, err)
		return strings.Count(string(env.Body), "https://blobs.example/layer")
	}
	require.Equal(t, 1, count(protocol.Merge[dagql.PersistedRecord]{Bundle: bundle}))
	require.Equal(t, 2, count(protocol.Exported[dagql.PersistedRecord]{Bundle: &bundle}))

	env, err := protocol.NewEnvelope(1, 0, protocol.TypeMerge, protocol.Merge[dagql.PersistedRecord]{Bundle: bundle, Lookup: 3})
	require.NoError(t, err)
	var got protocol.Merge[dagql.PersistedRecord]
	require.NoError(t, env.Decode(&got))
	require.NoError(t, protocol.ResolveChainPrefixes(&got.Bundle), "the engine's merge resolves the layers")
	require.Equal(t, protocol.Merge[dagql.PersistedRecord]{Bundle: bundle, Lookup: 3}, got)
}
