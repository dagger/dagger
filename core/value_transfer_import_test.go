package core

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/stretchr/testify/require"
)

func TestValueTransferForeignFormsImport(t *testing.T) {
	for _, tc := range []struct{ family, native string }{
		{"File", `{"form":"snapshot","file":"/data","platform":"linux/amd64"}`},
		{"Directory", `{"form":"snapshot","dir":"/data","platform":"linux/amd64"}`},
		{"Container", `{"metadata":{"consumed":true,"value":{"platform":"linux/amd64","config":{},"defaultTerminalCmd":{}}},"parts":{"fs":{"kind":"directory","role":"fs","path":"/"},"execMeta":{"kind":"absent"}}}`},
		{"HTTPState", `{"form":"native","url":"https://example.test/body","etag":"old","contentDigest":"sha256:old"}`},
		{"CacheVolume", `{"form":"native","key":"build"}`},
		{"ClientFilesyncMirror", `{"form":"native","stableClientID":"host","drive":"/"}`},
		{"RemoteGitMirror", `{"form":"native","remoteURL":"https://example.test/repo"}`},
		{"ModuleSource", `{"kind":"LOCAL_SOURCE","moduleName":"probe","local":{"ContextDirectoryPath":"/producer"}}`},
	} {
		t.Run(tc.family, func(t *testing.T) {
			env := newPersistedFamiliesTestEnv(t, "consumer")
			ctx, cache, _ := env.open(t)
			normalized, err := foreignFamilyCodec(tc.family).NormalizeForeign(dagql.PersistedPayloadVisit{Payload: json.RawMessage(tc.native)})
			require.NoError(t, err)
			for _, inline := range []bool{false, true} {
				makeBundle := func(payload json.RawMessage) dagql.ValueBundle {
					typ := &dagql.ResultCallType{NamedType: tc.family, NonNull: true}
					envelope := dagql.PersistedResultEnvelope{Version: 5, ResultID: 1, Kind: "object_self", TypeName: tc.family, ObjectCodec: "core." + tc.family, ObjectJSON: payload}
					if inline {
						envelope.ResultID = 0
						envelope = dagql.PersistedResultEnvelope{Version: 5, ResultID: 1, Kind: "list", Items: []dagql.PersistedResultEnvelope{envelope}}
						typ = &dagql.ResultCallType{Elem: typ, NonNull: true}
					}
					return dagql.ValueBundle{Roots: []dagql.TransferredRoot{{Ordinal: 1}}, Rows: []dagql.TransferredValue{{Ordinal: 1, Number: 1, Record: dagql.PersistedRecord{ResultID: 1, Envelope: envelope, Call: &dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: "foreignForm", Type: typ}}}}}
				}
				before := len(cache.DebugEGraphSnapshot().Results)
				_, err := cache.MergeValues(ctx, dagql.CloudCacheID, protocoltest.Download(makeBundle(json.RawMessage(tc.native))))
				require.Error(t, err)
				require.Len(t, cache.DebugEGraphSnapshot().Results, before, "invalid foreign form cannot publish")
				valuesReply, err := cache.MergeValues(ctx, dagql.CloudCacheID, protocoltest.Download(makeBundle(normalized.JSON)))
				values := valuesReply.Imported()
				require.NoError(t, err)
				require.Len(t, values, 1)
			}
		})
	}
}

// An engine that merges a payload of any foreign family has each reference that the payload
// makes name its own entry of the same value, whether the merge prepares the payload or
// leaves it for its first use. The payload names the entries of the engine that made it.
func TestValueTransferForeignReferencesImport(t *testing.T) {
	t.Parallel()
	const root = 50
	for _, family := range dagql.PersistedObjectFamilies() {
		codec, ok := family.Transfer.(foreignFamilyCodec)
		if !ok {
			continue
		}
		sample, ok := foreignFamilySamples[string(codec)]
		require.True(t, ok, "family %s has no sample", family.Name)
		visit := dagql.PersistedPayloadVisit{Payload: json.RawMessage(sample.native), Call: &dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: "foreignForm", Type: &dagql.ResultCallType{NamedType: string(codec), NonNull: true}}}
		if sample.field != "" {
			visit.Call.Field = sample.field
		}
		normalized, err := codec.NormalizeForeign(visit)
		require.NoError(t, err, family.Name)
		visit.Payload = normalized.JSON

		// Each entry that the payload names is a string of its own.
		bundle := dagql.ValueBundle{Roots: []dagql.TransferredRoot{{Ordinal: 1}}, Rows: []dagql.TransferredValue{{Ordinal: 1, Number: root, Record: dagql.PersistedRecord{
			ResultID: root,
			Envelope: dagql.PersistedResultEnvelope{Version: 5, ResultID: root, Kind: "object_self", TypeName: string(codec), ObjectCodec: family.Name, ObjectJSON: normalized.JSON},
			Call:     visit.Call,
		}}}}
		child := func(number uint64) string { return fmt.Sprintf("child%d", number) }
		_, err = family.Visitor.VisitPersistedReferences(visit, func(ref *dagql.PersistedRef) error {
			ordinal := dagql.TransferOrdinal(len(bundle.Rows) + 1)
			bundle.Rows = append(bundle.Rows, dagql.TransferredValue{Ordinal: ordinal, Number: ref.ResultID, Record: dagql.PersistedRecord{
				ResultID: ref.ResultID,
				Envelope: dagql.PersistedResultEnvelope{Version: 5, ResultID: ref.ResultID, Kind: "scalar_json", TypeName: "String", ScalarJSON: json.RawMessage(`"text"`)},
				Call:     &dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: child(ref.ResultID), Type: &dagql.ResultCallType{NamedType: "String", NonNull: true}},
			}})
			bundle.Rows[0].Deps = append(bundle.Rows[0].Deps, ordinal)
			return nil
		})
		require.NoError(t, err, family.Name)
		require.Len(t, bundle.Rows, 1+sample.refs, family.Name)

		// forwarded is what a new engine that merges sent then sends a store, and how many
		// payloads the engine prepared at their first use.
		forwarded := func(t *testing.T, sent dagql.ValueBundle) (got dagql.ValueBundle, prepared int64) {
			env := newPersistedFamiliesTestEnv(t, "consumer")
			ctx, cache, _ := env.open(t)
			reply, err := cache.MergeValues(ctx, dagql.CloudCacheID, protocoltest.Download(sent))
			require.NoError(t, err)
			res, release, err := cache.HoldEntry(ctx, reply.Roots[0].Number)
			require.NoError(t, err)
			defer func() { require.NoError(t, release(ctx)) }()
			require.NoError(t, cache.WithExportedValues(ctx, dagql.ValueSelection{Roots: []dagql.AnyResult{res}, ForStore: true}, config.RefConfig{}, func(_ context.Context, values *dagql.ExportedValues) error {
				got = values.Bundle
				return nil
			}))
			require.Len(t, got.Rows, len(sent.Rows))
			return got, cache.FirstUse().Prepared
		}
		for _, deferred := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/deferred=%t", codec, deferred), func(t *testing.T) {
				got, prepared := forwarded(t, bundle)
				require.Zero(t, prepared)
				if deferred {
					// Now the rows say which parts their records have, which lets a merge
					// leave a payload for later.
					got, prepared = forwarded(t, got)
					require.Positive(t, prepared)
				}
				fields := map[uint64]string{}
				payload := visit
				for _, row := range got.Rows {
					fields[row.Number] = row.Record.Call.Field
					if row.Ordinal == got.Roots[0].Ordinal {
						payload.Payload = row.Record.Envelope.ObjectJSON
					}
				}
				var want []string
				_, err = family.Visitor.VisitPersistedReferences(visit, func(ref *dagql.PersistedRef) error {
					want = append(want, child(ref.ResultID))
					return nil
				})
				require.NoError(t, err)
				var names []string
				_, err = family.Visitor.VisitPersistedReferences(payload, func(ref *dagql.PersistedRef) error {
					names = append(names, fields[ref.ResultID])
					return nil
				})
				require.NoError(t, err)
				require.Equal(t, want, names)
			})
		}
	}
}
