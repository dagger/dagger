package protocol

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/snapshots"
)

// setFileTestBundle is a bundle of records values with one output whose
// chain has two layers, which a part lists once.
func setFileTestBundle(records int) dagql.ValueBundle {
	bundle := dagql.ValueBundle{Version: 9}
	for i := range records {
		bundle.Values = append(bundle.Values, dagql.TransferredValue{Ordinal: dagql.TransferOrdinal(i + 1), SenderNumber: uint64(100 + i)})
	}
	layer := func(s string) snapshots.ExportLayer {
		var l snapshots.ExportLayer
		l.Descriptor.Digest = digest.FromString(s)
		l.Descriptor.Size = int64(len(s))
		return l
	}
	bundle.Outputs = []dagql.TransferredOutput{{
		Ordinal: 1,
		Address: dagql.PersistedPartAddress{Part: "snapshot"},
		Chain:   &dagql.OfferedChain{Layers: []snapshots.ExportLayer{layer("base"), layer("top")}, RenewalKey: "101/part"},
	}}
	return bundle
}

// A set file written of two parts reads back as its header and the same
// parts, each of which decodes to its bundle, with its layers back on its
// chain and its renewal key kept.
func TestSetFileRoundTrip(t *testing.T) {
	t.Parallel()
	enc, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	dec, err := zstd.NewReader(nil)
	require.NoError(t, err)
	defer dec.Close()

	bundles := []dagql.ValueBundle{setFileTestBundle(2), setFileTestBundle(3)}
	header := SetFileHeader{Version: 9, Check: "test-base", Line: "pr-1", Kind: "head", Built: time.Unix(1700000000, 0).UTC()}
	var parts [][]byte
	var buf bytes.Buffer
	for _, bundle := range bundles {
		part, entry, err := EncodeSetFilePart(enc, &buf, bundle)
		require.NoError(t, err)
		require.Equal(t, len(bundle.Values), entry.Records)
		entry.Unretained = []dagql.TransferOrdinal{bundle.Values[0].Ordinal}
		parts = append(parts, part)
		header.Parts = append(header.Parts, entry)
	}
	var file bytes.Buffer
	require.NoError(t, WriteSetFile(&file, header, parts))

	gotHeader, gotParts, err := ReadSetFile(file.Bytes())
	require.NoError(t, err)
	require.Equal(t, header, gotHeader)
	require.Equal(t, parts, gotParts)
	for i, part := range gotParts {
		bundle, err := DecodeSetFilePart(dec, part)
		require.NoError(t, err)
		require.Len(t, bundle.Values, len(bundles[i].Values))
		require.Len(t, bundle.Layers, 2, "the chain's layers are listed once")
		require.NoError(t, dagql.ResolveChainPrefixes(&bundle))
		require.Equal(t, bundles[i].Outputs[0].Chain.Layers, bundle.Outputs[0].Chain.Layers)
		require.Equal(t, "101/part", bundle.Outputs[0].Chain.RenewalKey)
	}
}

// A file whose parts don't fill it exactly, or that has no header line, is
// refused before any part is decoded.
func TestSetFileRefusesAFileOfAnotherLength(t *testing.T) {
	t.Parallel()
	enc, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	part, entry, err := EncodeSetFilePart(enc, &bytes.Buffer{}, setFileTestBundle(1))
	require.NoError(t, err)
	var file bytes.Buffer
	require.NoError(t, WriteSetFile(&file, SetFileHeader{Version: 9, Parts: []SetFilePart{entry}}, [][]byte{part}))

	_, _, err = ReadSetFile(file.Bytes()[:file.Len()-1])
	require.ErrorContains(t, err, "bytes, with")
	_, _, err = ReadSetFile(append(bytes.Clone(file.Bytes()), 0))
	require.ErrorContains(t, err, "after its last part")
	_, _, err = ReadSetFile([]byte(`{"version":9}`))
	require.ErrorContains(t, err, "no header line")
}

// A part decodes as json.Unmarshal decodes the JSON of its frame, with a
// decoder of one goroutine, as the restorer makes, or of several: to the same
// bundle, and it is refused where Unmarshal refuses it, when what follows the
// JSON is not blank, when the JSON ends early, when there is none, and when
// the part is not a frame. A decoder that refused a part decodes the next.
func TestDecodeSetFilePartDecodesAsUnmarshalDoes(t *testing.T) {
	t.Parallel()
	enc, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, enc.Close()) })
	reader, err := zstd.NewReader(nil)
	require.NoError(t, err)
	t.Cleanup(reader.Close)
	part, _, err := EncodeSetFilePart(enc, &bytes.Buffer{}, setFileTestBundle(4))
	require.NoError(t, err)
	raw, err := reader.DecodeAll(part, nil)
	require.NoError(t, err)
	var want dagql.ValueBundle
	require.NoError(t, json.Unmarshal(raw, &want))
	frame := func(body string) []byte { return enc.EncodeAll([]byte(body), nil) }

	for name, opts := range map[string][]zstd.DOption{"one goroutine": {zstd.WithDecoderConcurrency(1)}, "several": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dec, err := zstd.NewReader(nil, opts...)
			require.NoError(t, err)
			t.Cleanup(dec.Close)
			for _, bad := range []struct {
				name string
				part []byte
				// frame is whether the part is a frame, of JSON Unmarshal refuses.
				frame bool
			}{
				{"data after the value", frame(string(raw) + " x"), true},
				{"a second value", frame(string(raw) + string(raw)), true},
				{"the JSON ends early", frame(string(raw[:len(raw)/2])), true},
				{"no JSON", frame(""), true},
				{"not a frame", []byte("not a zstd frame"), false},
			} {
				_, err := DecodeSetFilePart(dec, bad.part)
				require.ErrorContains(t, err, "set file part", bad.name)

				decoded, err := reader.DecodeAll(bad.part, nil)
				if bad.frame {
					require.NoError(t, err, "%s: the frame decompresses", bad.name)
					var bundle dagql.ValueBundle
					require.Error(t, json.Unmarshal(decoded, &bundle), "%s: Unmarshal refuses its JSON too", bad.name)
				} else {
					require.Error(t, err, "%s: it doesn't decompress", bad.name)
				}

				got, err := DecodeSetFilePart(dec, part)
				require.NoError(t, err, "after %s", bad.name)
				require.Equal(t, want, got)
			}
			// Trailing blanks are not data.
			got, err := DecodeSetFilePart(dec, frame(string(raw)+" \n"))
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
}
