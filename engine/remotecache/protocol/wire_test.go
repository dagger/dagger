package protocol_test

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	telemetry "github.com/dagger/otel-go"
	"github.com/klauspost/compress/zstd"
	"github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"gotest.tools/v3/golden"

	"github.com/dagger/dagger/engine/remotecache/pack"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/telemetryattrs"
)

// The wire samples in testdata are what engines and the service send each
// other: each message, a set file, what a call's span says of the call, and
// each engine event. A change of their encoding fails here, and the samples'
// diff shows what it changes.
//
// A record is its engine's own encoding, which the protocol carries whole, as
// it does the rest of a part's value. The samples' records are any JSON, so
// that a change of a record is not a change of the protocol.

// wireChanged is what a sample that no longer matches says.
const wireChanged = `The wire form changed, or a sample did. Engines and the remote cache service of different releases send each other what these samples hold.
Raise protocol.Version when the other side would behave wrongly without knowing of the change; losing a cache hit is not behaving wrongly. Always raise dagql.ValueBundleVersion in the same commit.
Before publishing an engine that speaks a new version: deploy a service that serves it, route the new EnginePath to that service, and have the release listed as supported.
To write the samples again, run "go test ./engine/remotecache/protocol -run TestWire -update", and read their diff.`

// wireSample is one message of the protocol as its sender builds it.
type wireSample struct {
	typ  protocol.Type
	body any
}

// Each message with every field set, the JSON that the frame on the wire
// holds, and that what reads those bytes writes them again.
func TestWireMessages(t *testing.T) {
	t.Parallel()
	// The samples share one compressor, with one worker: a compressor
	// allocates its tables for each worker it has.
	other, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedBetterCompression), zstd.WithWindowSize(1<<20), zstd.WithEncoderConcurrency(1))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, other.Close()) })
	for _, sample := range wireMessages() {
		t.Run(string(sample.typ), func(t *testing.T) {
			t.Parallel()
			msg, err := protocol.EncodeMessage(3, 2, sample.typ, sample.body, protocol.MaxMessageBytes)
			require.NoError(t, err)
			file := "message-" + string(sample.typ) + ".json"
			golden.Assert(t, indented(t, messageJSON(t, msg)), file, wireChanged)

			var compact bytes.Buffer
			require.NoError(t, json.Compact(&compact, golden.Get(t, file)))
			requireReadsAndWritesAgain(t, compact.Bytes(), sample.body)

			// The sample compressed by another compressor reads too.
			read, err := protocol.DecodeMessage(compressedMessage(other, compact.Bytes()), true, protocol.MaxMessageBytes)
			require.NoError(t, err, wireChanged)
			require.Equal(t, compact.String(), string(read), "a compressed message read\n%s", wireChanged)
		})
	}
}

// messageJSON reads a message without the protocol's decoder: a text message
// is the JSON, and a binary one is the JSON's length as a uvarint, then the
// JSON as one zstd frame.
func messageJSON(t *testing.T, msg protocol.Message) []byte {
	t.Helper()
	if !msg.Compressed {
		return msg.Data
	}
	size, n := binary.Uvarint(msg.Data)
	require.Positive(t, n, wireChanged)
	dec, err := zstd.NewReader(nil)
	require.NoError(t, err)
	defer dec.Close()
	data, err := dec.DecodeAll(msg.Data[n:], nil)
	require.NoError(t, err, wireChanged)
	require.Len(t, data, int(size), wireChanged)
	return data
}

// compressedMessage is data as a binary message that enc compresses, which is
// to say otherwise than the protocol compresses it.
func compressedMessage(enc *zstd.Encoder, data []byte) []byte {
	return enc.EncodeAll(data, binary.AppendUvarint(nil, uint64(len(data))))
}

// Each message with nothing set, and each with one empty element in every
// list, the fields that are left out when empty and those that are not.
func TestWireEmptyMessages(t *testing.T) {
	t.Parallel()
	var samples []wireSample
	for _, sample := range wireMessages() {
		samples = append(samples, wireSample{sample.typ, reflect.New(reflect.TypeOf(sample.body)).Interface()})
	}
	samples = append(samples, wireEmptyElements()...)
	var lines strings.Builder
	for _, sample := range samples {
		data, err := protocol.EncodeEnvelope(1, 0, sample.typ, sample.body)
		require.NoError(t, err)
		lines.Write(data)
		lines.WriteByte('\n')
		requireReadsAndWritesAgain(t, data, sample.body)
	}
	golden.Assert(t, lines.String(), "message-empty.jsonl", wireChanged)
}

// requireReadsAndWritesAgain decodes a message into the body type of sample,
// and requires that encoding what was decoded gives the same bytes.
func requireReadsAndWritesAgain(t *testing.T, data []byte, sample any) {
	t.Helper()
	var env protocol.Envelope
	require.NoError(t, json.Unmarshal(data, &env))
	typ := reflect.TypeOf(sample)
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	body := reflect.New(typ).Interface()
	require.NoError(t, env.Decode(body))
	again, err := protocol.EncodeEnvelope(env.ID, env.Re, env.Type, body)
	require.NoError(t, err)
	require.Equal(t, string(data), string(again), "%s read and written again\n%s", env.Type, wireChanged)
}

// Every message type has a sample.
func TestWireSamplesEveryMessage(t *testing.T) {
	t.Parallel()
	sampled := map[protocol.Type]bool{}
	for _, sample := range wireMessages() {
		sampled[sample.typ] = true
	}
	paths, err := filepath.Glob("*.go")
	require.NoError(t, err)
	declared := 0
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		require.NoError(t, err)
		ast.Inspect(file, func(node ast.Node) bool {
			spec, ok := node.(*ast.ValueSpec)
			if !ok {
				return true
			}
			if typ, ok := spec.Type.(*ast.Ident); !ok || typ.Name != "Type" {
				return true
			}
			for _, value := range spec.Values {
				name, err := strconv.Unquote(value.(*ast.BasicLit).Value)
				require.NoError(t, err)
				declared++
				require.True(t, sampled[protocol.Type(name)], "no sample of message type %q\n%s", name, wireChanged)
			}
			return true
		})
	}
	require.Equal(t, len(sampled), declared, wireChanged)
}

// Every exported field of every type on the wire is set by some sample, so
// that the samples show its encoding.
func TestWireSamplesSetEveryField(t *testing.T) {
	t.Parallel()
	var samples []any
	for _, sample := range wireMessages() {
		samples = append(samples, sample.body)
	}
	samples = append(samples, wireSetFileHeader(), wireRead("set-file"), wireExtras())
	for _, event := range wireEngineEvents() {
		samples = append(samples, event)
	}

	types := map[reflect.Type]bool{}
	var walkType func(reflect.Type)
	walkType = func(typ reflect.Type) {
		switch typ.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array:
			walkType(typ.Elem())
		case reflect.Map:
			walkType(typ.Key())
			walkType(typ.Elem())
		case reflect.Struct:
			if types[typ] {
				return
			}
			types[typ] = true
			for i := range typ.NumField() {
				if field := typ.Field(i); field.IsExported() {
					walkType(field.Type)
				}
			}
		}
	}
	set := map[string]bool{}
	var walkValue func(reflect.Value)
	walkValue = func(value reflect.Value) {
		switch value.Kind() {
		case reflect.Pointer:
			if !value.IsNil() {
				walkValue(value.Elem())
			}
		case reflect.Slice, reflect.Array:
			for i := range value.Len() {
				walkValue(value.Index(i))
			}
		case reflect.Map:
			for _, key := range value.MapKeys() {
				walkValue(key)
				walkValue(value.MapIndex(key))
			}
		case reflect.Struct:
			for i := range value.NumField() {
				field := value.Type().Field(i)
				if !field.IsExported() {
					continue
				}
				got := value.Field(i)
				empty := got.IsZero()
				if got.Kind() == reflect.Slice || got.Kind() == reflect.Map {
					empty = got.Len() == 0
				}
				if !empty {
					set[value.Type().String()+"."+field.Name] = true
				}
				walkValue(got)
			}
		}
	}
	for _, sample := range samples {
		walkType(reflect.TypeOf(sample))
		walkValue(reflect.ValueOf(sample))
	}

	var missing []string
	for typ := range types {
		for i := range typ.NumField() {
			field := typ.Field(i)
			if name := typ.String() + "." + field.Name; field.IsExported() && !set[name] {
				missing = append(missing, name)
			}
		}
	}
	slices.Sort(missing)
	require.Empty(t, missing, "no sample sets these fields\n%s", wireChanged)
}

// A set file is its header's line, then its parts back to back. The header's
// line is compared with its sample, and so is the JSON of each part, which
// travels compressed: the samples hold the JSON, so that a new compressor
// leaves them as they are.
func TestWireSetFile(t *testing.T) {
	t.Parallel()
	header := wireSetFileHeader()
	parts := [][]byte{
		bytes.Repeat([]byte{'a'}, int(header.Parts[0].Bytes)),
		bytes.Repeat([]byte{'b'}, int(header.Parts[1].Bytes)),
	}
	var file bytes.Buffer
	require.NoError(t, protocol.WriteSetFile(&file, header, parts))
	line, rest, ok := bytes.Cut(file.Bytes(), []byte("\n"))
	require.True(t, ok, wireChanged)
	require.Equal(t, string(bytes.Join(parts, nil)), string(rest), "the parts after the header\n%s", wireChanged)
	golden.Assert(t, indented(t, line), "set-file-header.json", wireChanged)

	// A file laid out so, with the sample's header, reads.
	var compactHeader bytes.Buffer
	require.NoError(t, json.Compact(&compactHeader, golden.Get(t, "set-file-header.json")))
	compactHeader.WriteByte('\n')
	readHeader, readParts, err := protocol.ReadSetFile(append(compactHeader.Bytes(), rest...))
	require.NoError(t, err, wireChanged)
	require.Equal(t, header, readHeader, wireChanged)
	require.Equal(t, parts, readParts, wireChanged)

	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
	require.NoError(t, err)
	dec, err := zstd.NewReader(nil)
	require.NoError(t, err)
	defer dec.Close()
	other, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
	require.NoError(t, err)
	defer other.Close()

	var buf bytes.Buffer
	for name, bundle := range map[string]protocol.Bundle[json.RawMessage]{"full": wireCloudBundle(), "empty": wireEmptyBundle()} {
		part, said, err := protocol.EncodeSetFilePart(enc, &buf, bundle)
		require.NoError(t, err)
		require.EqualValues(t, len(part), said.Bytes)
		require.Len(t, bundle.Rows, said.Records)
		raw, err := dec.DecodeAll(part, nil)
		require.NoError(t, err)
		sample := "set-file-part-" + name + ".json"
		golden.Assert(t, indented(t, raw), sample, wireChanged)

		// The sample's JSON, as another compressor writes it, reads and
		// writes again.
		var compact bytes.Buffer
		require.NoError(t, json.Compact(&compact, golden.Get(t, sample)))
		decoded, err := protocol.DecodeSetFilePart[json.RawMessage](dec, other.EncodeAll(compact.Bytes(), nil))
		require.NoError(t, err)
		again, _, err := protocol.EncodeSetFilePart(enc, &buf, decoded)
		require.NoError(t, err)
		rawAgain, err := dec.DecodeAll(again, nil)
		require.NoError(t, err)
		require.Equal(t, compact.String(), string(rawAgain), "%s part read and written again\n%s", name, wireChanged)
	}

	golden.Assert(t, string(protocol.SetFileChain(dgst("segment-1"), dgst("segment-2")))+"\n", "set-file-chain.txt", wireChanged)
}

// A call reports what it read in its span's attribute: the record's JSON,
// compressed and base64 encoded.
func TestWireCallReads(t *testing.T) {
	t.Parallel()
	reads := []protocol.Read{wireRead("call"), wireRead("again")}
	raw, err := json.Marshal(reads)
	require.NoError(t, err)
	golden.Assert(t, indented(t, raw), "call-reads.json", wireChanged)
	if golden.FlagUpdate() {
		// The attribute is written again only if it no longer reads as the
		// records do, so that a new compressor leaves it as it is.
		writeCallReadsAttribute(t, reads)
	}

	attribute := strings.TrimSpace(string(golden.Get(t, "call-reads.txt")))
	unpacked, err := unpackCallReads(attribute)
	require.NoError(t, err, wireChanged)
	require.Equal(t, indented(t, raw), indented(t, unpacked), "the attribute's records\n%s", wireChanged)

	decoded, err := protocol.DecodeCallReads(attribute)
	require.NoError(t, err)
	got, err := json.Marshal(decoded)
	require.NoError(t, err)
	require.Equal(t, indented(t, raw), indented(t, got), "the attribute read\n%s", wireChanged)
	payload, packedBytes, err := protocol.EncodeCallReads(reads)
	require.NoError(t, err)
	again, err := base64.StdEncoding.DecodeString(payload)
	require.NoError(t, err)
	require.Len(t, again, packedBytes)
	unpacked, err = unpackCallReads(payload)
	require.NoError(t, err, wireChanged)
	require.Equal(t, indented(t, raw), indented(t, unpacked), "the records written\n%s", wireChanged)
}

// The first engines that reported what a call read sent its one record by itself.
func TestWireCallReadsOfOneRecord(t *testing.T) {
	t.Parallel()
	attribute := strings.TrimSpace(string(golden.Get(t, "call-reads-one.txt")))
	sent, err := unpackCallReads(attribute)
	require.NoError(t, err)
	decoded, err := protocol.DecodeCallReads(attribute)
	require.NoError(t, err)
	require.Len(t, decoded, 1)
	got, err := json.Marshal(decoded[0])
	require.NoError(t, err)
	require.JSONEq(t, string(sent), string(got))
}

// unpackCallReads returns the JSON a call-reads attribute holds, read without
// the protocol's decoder: a zstd frame, base64 encoded.
func unpackCallReads(attribute string) ([]byte, error) {
	packed, err := base64.StdEncoding.DecodeString(attribute)
	if err != nil {
		return nil, err
	}
	dec, err := zstd.NewReader(nil)
	if err != nil {
		return nil, err
	}
	defer dec.Close()
	return dec.DecodeAll(packed, nil)
}

// writeCallReadsAttribute writes the attribute sample of the reads, unless the one there
// holds their JSON.
func writeCallReadsAttribute(t *testing.T, reads []protocol.Read) {
	t.Helper()
	const file = "testdata/call-reads.txt"
	raw, err := json.Marshal(reads)
	require.NoError(t, err)
	if old, err := os.ReadFile(file); err == nil {
		unpacked, err := unpackCallReads(strings.TrimSpace(string(old)))
		var compact bytes.Buffer
		if err == nil && json.Compact(&compact, unpacked) == nil && compact.String() == string(raw) {
			return
		}
	}
	payload, _, err := protocol.EncodeCallReads(reads)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, []byte(payload+"\n"), 0o644))
}

// A call that returned the entry of another reports its own extra digests in
// its span's attribute, which is empty, not absent, for a call that has none.
func TestWireCallExtras(t *testing.T) {
	t.Parallel()
	var lines strings.Builder
	for _, extras := range [][]protocol.ExtraDigest{nil, wireExtras()} {
		attribute, err := protocol.EncodeCallExtras(extras)
		require.NoError(t, err)
		lines.WriteString(attribute + "\n")
	}
	golden.Assert(t, lines.String(), "call-extras.jsonl", wireChanged)

	for _, line := range strings.Fields(string(golden.Get(t, "call-extras.jsonl"))) {
		extras, err := protocol.DecodeCallExtras(line)
		require.NoError(t, err)
		again, err := protocol.EncodeCallExtras(extras)
		require.NoError(t, err)
		require.Equal(t, line, again, "the attribute read and written again\n%s", wireChanged)
	}
}

// A span names a run, and an entry that took one, as text. A run's name is also
// what its V is derived from, by the engine that made the run, by engines of
// later releases and by the service, so the samples have each run's V.
func TestWireRunNames(t *testing.T) {
	t.Parallel()
	var lines strings.Builder
	for _, run := range []protocol.RunName{*wireRun(), {Cache: wireSlashedCache, Number: 7}} {
		lines.WriteString(run.String() + " " + run.Value().String() + "\n")
	}
	golden.Assert(t, lines.String(), "run-names.txt", wireChanged)

	for _, line := range strings.Split(strings.TrimSuffix(string(golden.Get(t, "run-names.txt")), "\n"), "\n") {
		name, value, ok := strings.Cut(line, " ")
		require.True(t, ok, wireChanged)
		run, err := protocol.ParseRunName(name)
		require.NoError(t, err, wireChanged)
		require.Equal(t, name, run.String(), "the name read and written again\n%s", wireChanged)
		require.Equal(t, value, run.Value().String(), "the V of %s\n%s", name, wireChanged)
	}
}

// Each form of an adoption's text: with and without each of what it was, the
// run it took, and that it is unbound.
func TestWireAdoptions(t *testing.T) {
	t.Parallel()
	var lines strings.Builder
	for _, was := range []digest.Digest{"", dgst("made-value")} {
		for _, run := range []*protocol.RunName{nil, {Cache: wireSlashedCache, Number: 7}} {
			for _, unbound := range []bool{false, true} {
				adoption := protocol.Adoption{Number: 201, Replacements: 1, Value: dgst("taken-value"), Was: was, Run: run, Unbound: unbound}
				lines.WriteString(adoption.String() + "\n")
			}
		}
	}
	golden.Assert(t, lines.String(), "adoptions.txt", wireChanged)

	for _, line := range strings.Fields(string(golden.Get(t, "adoptions.txt"))) {
		adoption, err := protocol.ParseAdoption(line)
		require.NoError(t, err, wireChanged)
		require.Equal(t, line, adoption.String(), "the adoption read and written again\n%s", wireChanged)
	}
}

// The body of each engine event is the JSON of its type, as the engine writes
// it, and the event's kind names its sample.
func TestWireEngineEvents(t *testing.T) {
	t.Parallel()
	for kind, event := range wireEngineEvents() {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			body, err := json.Marshal(event)
			require.NoError(t, err)
			file := "event-" + kind + ".json"
			golden.Assert(t, indented(t, body), file, wireChanged)

			var compact bytes.Buffer
			require.NoError(t, json.Compact(&compact, golden.Get(t, file)))
			requireEventReadsAndWritesAgain(t, compact.Bytes(), event)
		})
	}
}

// Each engine event with nothing set, and each with one empty element in every
// list, the fields that are left out when empty and those that are not.
func TestWireEmptyEngineEvents(t *testing.T) {
	t.Parallel()
	var lines strings.Builder
	for _, event := range wireEmptyEngineEvents() {
		body, err := json.Marshal(event)
		require.NoError(t, err)
		lines.Write(body)
		lines.WriteByte('\n')
		requireEventReadsAndWritesAgain(t, body, event)
	}
	golden.Assert(t, lines.String(), "event-empty.jsonl", wireChanged)
}

// requireEventReadsAndWritesAgain decodes an event's body into the type of
// sample, and requires that encoding what was decoded gives the same bytes.
func requireEventReadsAndWritesAgain(t *testing.T, body []byte, sample any) {
	t.Helper()
	read := reflect.New(reflect.TypeOf(sample))
	require.NoError(t, json.Unmarshal(body, read.Interface()), wireChanged)
	again, err := json.Marshal(read.Elem().Interface())
	require.NoError(t, err)
	require.Equal(t, string(body), string(again), "%T read and written again\n%s", sample, wireChanged)
}

// Every kind of engine event has a sample.
func TestWireSamplesEveryEngineEvent(t *testing.T) {
	t.Parallel()
	file, err := parser.ParseFile(token.NewFileSet(), "../../telemetryattrs/attrs.go", nil, 0)
	require.NoError(t, err)
	declared := 0
	ast.Inspect(file, func(node ast.Node) bool {
		spec, ok := node.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range spec.Names {
			// The other names that begin so are the events' scope and the
			// attribute that holds an event's kind.
			if !strings.HasPrefix(name.Name, "EngineEvent") || name.Name == "EngineEventScope" || name.Name == "EngineEventAttr" {
				continue
			}
			kind, err := strconv.Unquote(spec.Values[i].(*ast.BasicLit).Value)
			require.NoError(t, err)
			declared++
			require.Contains(t, wireEngineEvents(), kind, "no sample of the engine event %s\n%s", name.Name, wireChanged)
		}
		return true
	})
	require.Equal(t, len(wireEngineEvents()), declared, wireChanged)
}

// The names that the service finds a call's and an engine's reports by, and
// the values of a call's outcome and of what a miss did about a lookup.
func TestWireTelemetryNames(t *testing.T) {
	t.Parallel()
	names := []string{
		telemetryattrs.CallExtrasAttr,
		telemetryattrs.CallReadsAttr,
		telemetryattrs.EngineEventScope,
		telemetryattrs.EngineEventAttr,
		telemetryattrs.EngineCacheAttr,

		// The engine and session a span is of, and the span that ends the
		// session.
		telemetryattrs.EngineRemoteCacheAttr,
		telemetryattrs.EngineSessionAttr,
		telemetryattrs.WcprofSessionCompleteAttr,

		// Which call a span reports.
		telemetry.DagDigestAttr,
		telemetry.DagOutputAttr,
		telemetry.DagCallAttr,

		// What a call is and what it returned.
		telemetryattrs.CacheRecipeAttr,
		telemetryattrs.CacheOutcomeAttr,
		telemetryattrs.CacheResultIDAttr,
		telemetryattrs.CacheSelfDigestAttr,
		telemetryattrs.CacheStructuralInputsAttr,
		telemetryattrs.CacheOutputContentDigestAttr,
		telemetryattrs.CacheTypeAttr,
		telemetryattrs.CacheCallerAttr,
		telemetryattrs.CacheFollowsFromInputsAttr,
		telemetryattrs.CacheReuseDeclinedAttr,
		telemetryattrs.CacheCallKeyAttr,
		telemetryattrs.CacheHitFoundOnlyAttr,

		// Which run the entry's value is of.
		telemetryattrs.CacheValueAttr,
		telemetryattrs.CacheValueWasAttr,
		telemetryattrs.CacheValueRunAttr,
		telemetryattrs.CacheUnboundAttr,
		telemetryattrs.CacheUnboundCallAttr,
		telemetryattrs.CacheMixedAttr,
		telemetryattrs.CacheRunAdoptersAttr,

		// The entry and its parts.
		telemetryattrs.CacheDepsAttr,
		telemetryattrs.CachePartsAttr,
		telemetryattrs.CachePartSizesAttr,
		telemetryattrs.CacheReplacementsAttr,
		telemetryattrs.CacheExpiresAttr,
		telemetryattrs.CacheRetainedAttr,
		telemetryattrs.CacheRetentionExpiresAttr,
		telemetryattrs.CachePersistedAttr,
		telemetryattrs.CacheStoredPartAttr,
		telemetryattrs.CacheOfferPartAttr,
		telemetryattrs.CacheSharedIntervalAttr,

		// What the remote cache did for it.
		telemetryattrs.CacheHitRemoteAttr,
		telemetryattrs.CacheHitMergedFileAttr,
		telemetryattrs.CacheAdoptedRemoteAttr,
		telemetryattrs.CacheMissRemoteLookupAttr,
		telemetryattrs.CacheSessionSpansAttr,

		// The outcomes.
		telemetryattrs.CacheOutcomeHit,
		telemetryattrs.CacheOutcomeExecuted,
		telemetryattrs.CacheOutcomeJoined,
		telemetryattrs.CacheOutcomeUncached,

		// What a miss did about a lookup.
		telemetryattrs.CacheMissRemoteLookupQueued,
		telemetryattrs.CacheMissRemoteLookupAsked,
		telemetryattrs.CacheMissRemoteLookupDropped,
	}
	golden.Assert(t, strings.Join(names, "\n")+"\n", "telemetry-names.txt", wireChanged)
}

func indented(t *testing.T, data []byte) string {
	t.Helper()
	var out bytes.Buffer
	require.NoError(t, json.Indent(&out, bytes.TrimSuffix(data, []byte("\n")), "", "  "))
	out.WriteByte('\n')
	return out.String()
}

func dgst(name string) digest.Digest { return digest.FromString(name) }

var wireTime = time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)

// A cache's ID, as Hello.CacheID has it, and one whose release has slashes in
// its name.
const (
	wireCache        = protocol.CacheID("0b7c4c52-1a7a-4d0e-9d38-6f5cbb7f2f1a@v1.0.0+r20")
	wireSlashedCache = protocol.CacheID("0b7c4c52-1a7a-4d0e-9d38-6f5cbb7f2f1a@v1.0.0/my/release+r20")
)

func wireRun() *protocol.RunName {
	return &protocol.RunName{Cache: wireCache, Number: 101, Replacements: 2}
}

// wireAdoptions are an entry that took a run, and one that follows from it and
// still stands on a step that hasn't run.
func wireAdoptions() []protocol.Adoption {
	return []protocol.Adoption{
		{Number: 201, Replacements: 1, Value: dgst("taken-value"), Was: dgst("made-value"), Run: wireRun()},
		{Number: 202, Value: dgst("renamed-value"), Was: dgst("asked-value"), Unbound: true},
	}
}

func wireAddress() protocol.PersistedPartAddress {
	return protocol.PersistedPartAddress{
		OutputPath: protocol.PersistedRefPath{{Field: "mounts"}, {Index: 2, IsIndex: true}},
		Part:       "rootfs",
	}
}

func wireLayer(name string) protocol.ExportLayer {
	created := wireTime
	return protocol.ExportLayer{
		Descriptor: ocispecs.Descriptor{
			MediaType:    ocispecs.MediaTypeImageLayerZstd,
			Digest:       dgst(name),
			Size:         1234,
			URLs:         []string{"https://layers.test/" + name},
			Annotations:  map[string]string{"containerd.io/uncompressed": dgst(name + "-diff").String()},
			Data:         []byte(name),
			Platform:     wirePlatform(),
			ArtifactType: "application/vnd.test",
		},
		Description: "layer " + name,
		CreatedAt:   &created,
		Computed:    true,
	}
}

func wirePlatform() *ocispecs.Platform {
	return &ocispecs.Platform{Architecture: "arm", OS: "linux", OSVersion: "10", OSFeatures: []string{"feature"}, Variant: "v7"}
}

func wireBlobAddress(name string) protocol.BlobAddress {
	return protocol.BlobAddress{URL: "https://blobs.test/" + name, ExpiresAtUnix: 1800000000}
}

func wirePartValue() protocol.PartValue {
	return protocol.PartValue{
		Kind:     "a kind of value",
		Services: []uint64{103},
		Record:   json.RawMessage(`{"any":["json",{"service":1}],"html":"<a&b>"}`),
	}
}

// wireChain is a chain of the named layers, the first stored in a pack.
func wireChain(names ...string) protocol.OfferedChain {
	chain := protocol.OfferedChain{
		Addresses:  map[digest.Digest]protocol.BlobAddress{},
		RenewalKey: "renew-" + names[0],
		Packs:      map[digest.Digest]digest.Digest{dgst(names[0]): dgst("pack")},
	}
	for _, name := range names {
		chain.Layers = append(chain.Layers, wireLayer(name))
		chain.Addresses[dgst(name)] = wireBlobAddress(name)
	}
	return chain
}

func wirePartOffer() protocol.PartOffer {
	return protocol.PartOffer{
		Address: wireAddress(),
		Value:   wirePartValue(),
		Chain:   wireChain("base", "top"),
		Owner:   protocol.PersistedOfferOwner{DependencyIDs: []uint64{103}},
	}
}

func wireRead(name string) protocol.Read {
	return protocol.Read{
		Base:    dgst(name + "-base"),
		Plan:    dgst(name + "-plan"),
		Steps:   json.RawMessage(`[{"field":"file","args":["<a&b>"]}]`),
		Return:  json.RawMessage(`{"step":0}`),
		NonRev:  [][]string{{dgst("input").String(), "content:" + dgst("content").String()}},
		Answers: [][]string{{dgst("answer").String()}},

		ExpiresAtUnix: 1800000003,
	}
}

// wireRecord is any JSON: the protocol carries a record whole.
func wireRecord(id uint64) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"any":{"json":[%d,2.5,null,true]},"html":"<a&b>"}`, id))
}

// wireValues are a row in full, a held row in each of its two forms, and a
// leaf.
func wireValues() []protocol.Row[json.RawMessage] {
	return []protocol.Row[json.RawMessage]{
		{
			Ordinal:       1,
			Number:        101,
			Replacements:  2,
			Stamp:         33,
			Record:        wireRecord(101),
			Deps:          []protocol.Ordinal{2, 3},
			ExpiresAtUnix: 1800000001,
			Run:           wireRun(),
			RunOfImage:    true,
			About: &protocol.About{
				Recipe: dgst("made-recipe"),
				Key:    dgst("made-key"),
				Self:   dgst("made-self"),
				Inputs: []protocol.Input{{Digest: dgst("held"), Result: true}, {Digest: dgst("argument")}},
				Extras: []protocol.ExtraDigest{
					{Digest: dgst("manifest"), Label: protocol.ExtraDigestLabelManifest},
					{Digest: dgst("source"), Label: protocol.ExtraDigestLabelContent},
					{Digest: dgst("source"), Label: protocol.ExtraDigestLabelLookupOnly},
				},
				Field:    "withFile",
				Type:     "Directory",
				Imported: true,
			},
			Parts: &protocol.RecordParts{
				Complete: []protocol.PersistedPartAddress{{Part: "rootfs"}, wireAddress()},
				Declared: []protocol.DeclaredPart{{Address: wireAddress(), State: "pending", Kind: "directory"}},
				Copied:   []protocol.PersistedPartAddress{wireAddress()},

				OperationPending: true,
			},
			Reads:         []protocol.Read{wireRead("made")},
			ReturnedReads: []protocol.Read{wireRead("returned")},
		},
		{Ordinal: 2, Number: 102, Held: &protocol.HeldRow{V: dgst("held"), Unbound: true}},
		{Ordinal: 3, Number: 103, Record: wireRecord(103), About: &protocol.About{Recipe: dgst("leaf-recipe"), FollowsFromInputs: true, HoldsNoValue: true}},
		{Ordinal: 4, Number: 104, Held: &protocol.HeldRow{Number: 204, Replacements: 1}},
	}
}

func wireCalls() []protocol.Call {
	return []protocol.Call{{
		Value:  1,
		Inputs: []int{1},
		Self:   dgst("self"),
		Key:    dgst("key"),
		Extras: []protocol.ExtraDigest{{Digest: dgst("content"), Label: protocol.ExtraDigestLabelContent}},
	}}
}

// wireEngineBundle is a bundle as an engine exports it: each output carries
// its chain or names another output's.
func wireEngineBundle() protocol.Bundle[json.RawMessage] {
	chain, value := wireChain("base", "top"), wirePartValue()
	return protocol.Bundle[json.RawMessage]{
		Roots: []protocol.Root{{Ordinal: 1, ExpiresAtUnix: 1800000002}},
		Rows:  wireValues(),
		Outputs: []protocol.Output{
			{Ordinal: 1, Address: wireAddress(), State: "complete", Value: &value, Chain: &chain, Owner: &protocol.PersistedOfferOwner{DependencyIDs: []uint64{3}}},
			{Ordinal: 3, Address: protocol.PersistedPartAddress{Part: "rootfs"}, State: "complete", Prefix: &protocol.ChainPrefix{Ordinal: 1, Address: wireAddress(), Layers: 1}},
		},
	}
}

// wireCloudBundle is a bundle as the service builds one: it lists some layers
// and addresses itself, has calls and its store's identity, and has chains
// that encoding lists with them.
func wireCloudBundle() protocol.Bundle[json.RawMessage] {
	bundle := wireEngineBundle()
	bundle.Rows[0].About = nil
	bundle.Rows[0].DepNumbers = []uint64{102, 103}
	bundle.Rows[0].Contents = []digest.Digest{dgst("content-1"), dgst("content-2")}
	// Only an engine says that a held row's entry is unbound, and what it reads
	// of a value's call.
	bundle.Rows[1].Held = &protocol.HeldRow{V: dgst("held")}
	bundle.Rows[2].About = nil
	bundle.Rows[0].Completed = true
	bundle.Layers = []protocol.BundleLayer{{Layer: wireLayer("listed"), Pack: dgst("listed-pack")}}
	bundle.Addresses = map[digest.Digest]protocol.BlobAddress{dgst("listed"): wireBlobAddress("listed")}
	// An output of another row on the same base, stored alone and with an
	// address of its own, and one that names its layers by place already.
	alone := wireChain("base", "other")
	alone.Packs = nil
	alone.Addresses[dgst("base")] = wireBlobAddress("base-again")
	bundle.Outputs = append(bundle.Outputs,
		protocol.Output{Ordinal: 3, Address: wireAddress(), State: "complete", Chain: &alone},
		protocol.Output{Ordinal: 1, Address: protocol.PersistedPartAddress{Part: "meta"}, State: "complete", Chain: &protocol.OfferedChain{RenewalKey: "renew-listed"}, Layers: []int{0}},
	)
	bundle.Calls = wireCalls()
	bundle.InputDigests = [][]string{{dgst("input").String(), dgst("input-content").String()}}
	bundle.Store = "cloud-store@3"
	return bundle
}

func wireEmptyBundle() protocol.Bundle[json.RawMessage] { return protocol.Bundle[json.RawMessage]{} }

func wireSetFileHeader() protocol.SetFileHeader {
	return protocol.SetFileHeader{
		Pool: "v1.0.0+r20",
		Parts: []protocol.SetFilePart{
			{Bytes: 100, Records: 3, Unretained: []protocol.Ordinal{2}, Fetch: []protocol.SetFileFetch{{Ordinal: 1, Part: "rootfs"}}},
			{Bytes: 7},
		},
		Workspace: "github.com/dagger/dagger",
		Module:    "engine-tests",
		Check:     "test-base",
		Line:      "main",
		Kind:      "head",
		Built:     wireTime,
	}
}

func wireVolume() protocol.VolumeCopy {
	address := wireBlobAddress("object")
	return protocol.VolumeCopy{
		Volume:  protocol.VolumeName{Namespace: "ns", Key: "go-mod", Sharing: "shared", Owner: "1000", Source: "source", Mergeable: true, Platform: "linux/amd64"},
		Objects: []protocol.VolumeObject{{Digest: dgst("object"), Size: 9, Address: &address}},
		From:    "run-1",
	}
}

func wireSetFile(name string) *protocol.SetFile {
	return &protocol.SetFile{
		Digest:   dgst(name),
		Size:     100,
		Segments: []protocol.SetFileSegment{{Digest: dgst(name + "-segment"), Size: 100, Address: wireBlobAddress(name), Role: protocol.SetFileFirst}},
		Table: protocol.AddressTable{
			Blobs: map[digest.Digest]protocol.BlobAddress{dgst("base"): wireBlobAddress("base")},
			Packs: map[digest.Digest]protocol.BlobAddress{dgst("pack"): wireBlobAddress("pack")},
			Gone:  protocol.GoneObjects{Blobs: []digest.Digest{dgst("gone")}, Packs: []digest.Digest{dgst("gone-pack")}},
		},
	}
}

// wireMessages has one message of each type with every field set.
func wireMessages() []wireSample {
	digests := []digest.Digest{dgst("one"), dgst("two")}
	exported := wireEngineBundle()
	return []wireSample{
		{protocol.TypeHello, protocol.Hello{CacheID: string(wireCache), Generation: 4, EngineVersion: "v1.0.0", EngineName: "engine-1", VolumeFormat: 1, Period: 2, Settled: true, Restored: digests, Image: protocol.EntryNumbers{5, 6, 2}}},
		{protocol.TypeWelcome, protocol.Welcome{}},
		{protocol.TypeProbe, protocol.Probe{}},
		{protocol.TypeProbed, protocol.Probed{}},
		{protocol.TypeOpen, protocol.Open{Period: 2}},
		{protocol.TypeOpened, protocol.Opened{}},
		{protocol.TypeSettle, protocol.Settle{Period: 2, Sessions: []protocol.SettleSession{{ID: "session", Marker: true}}, IdleSince: wireTime, Bound: time.Minute}},
		{protocol.TypeSettled, protocol.Settled{}},
		{protocol.TypeClaims, protocol.Claims{Sessions: []protocol.SessionClaim{{ID: "session", Claim: "claim", Started: wireTime}}}},
		{protocol.TypeClaimed, protocol.Claimed{}},
		{protocol.TypeReady, protocol.Ready{Roots: []uint64{101, 103}}},
		{protocol.TypeReadied, protocol.Readied{}},
		{protocol.TypeExport, protocol.Export{Roots: []uint64{101}, Outputs: []protocol.ExportOutput{{Number: 101, Address: wireAddress()}}}},
		{protocol.TypeExported, protocol.Exported[json.RawMessage]{ExportID: "export-1", Bundle: &exported, Skipped: []protocol.SkippedRoot{{Number: 104, Reason: protocol.SkipBusy, Message: "evaluating"}}}},
		{protocol.TypeUpload, protocol.Upload{
			ExportID: "export-1",
			URLs:     map[digest.Digest]string{dgst("base"): "https://put.test/base"},
			Packs:    []protocol.UploadPack{{Pack: dgst("pack"), URL: "https://put.test/pack", Members: []pack.Member{{Digest: dgst("base"), Size: 3}}}},
			Merged:   true,
			Stale:    []uint64{102},
		}},
		{protocol.TypeUploaded, protocol.Uploaded{Done: digests, Failed: []protocol.UploadFailure{{Digest: dgst("base"), Message: "refused"}}}},
		{protocol.TypeMerge, protocol.Merge[json.RawMessage]{Bundle: wireCloudBundle(), Lookup: 7}},
		{protocol.TypeMerged, protocol.Merged{
			Generation: 4,
			EngineTime: 1800000000000000000,
			Values: []protocol.MergedValue{
				{
					Ordinal: 1, Number: 201, Replacements: 1, ExpiresAtUnix: 1800000001, Deps: []uint64{202},
					Complete: []protocol.PersistedPartAddress{wireAddress()}, Offered: []protocol.PersistedPartAddress{{Part: "meta"}}, Stored: true,
					EntryName: protocol.EntryName{Value: dgst("taken-value"), Was: dgst("made-value"), Run: wireRun()},
				},
				{Ordinal: 3, Number: 203, EntryName: protocol.EntryName{Unbound: true, Mixed: true}},
			},
			Retained: []protocol.RetainedRoot{{Ordinal: 1, ExpiresAtUnix: 1800000001}},
			Skipped:  []protocol.SkippedValue{{Ordinal: 2, Reason: protocol.SkipExpired}},
			Stale:    []protocol.Ordinal{3},
			Adopted:  wireAdoptions(),
		}},
		{protocol.TypeOffer, protocol.Offer{Items: []protocol.OfferItem{{Number: 201, Offers: []protocol.CloudPart{{Offer: wirePartOffer(), CloudNumber: 101, CloudExpiresAtUnix: 1800000000, CloudStored: true}}}}}},
		{protocol.TypeOffered, protocol.Offered{Items: []protocol.OfferedItem{
			{Number: 201, Replacements: 1, Deps: []uint64{202}, Parts: []protocol.OfferedPart{{Address: wireAddress(), Outcome: protocol.OfferInvalid, Message: "no such part"}}},
			{Number: 203, Gone: true},
		}}},
		{protocol.TypeRenew, protocol.Renew{RenewalKey: "renew-base", Layers: []protocol.ExportLayer{wireLayer("base")}, NeededBlob: dgst("base"), Packs: map[digest.Digest]digest.Digest{dgst("base"): dgst("pack")}}},
		{protocol.TypeRenewed, protocol.Renewed{Addresses: map[digest.Digest]protocol.BlobAddress{dgst("base"): wireBlobAddress("base")}, Unavailable: true}},
		{protocol.TypeLookup, protocol.Lookup{Misses: []protocol.LookupMiss{{
			Key: dgst("key"), Extra: digests, Field: "withFile", Self: dgst("self"),
			Inputs: []protocol.LookupInput{{Digests: digests}, {Digests: []digest.Digest{dgst("open")}, Unbound: true}},
		}}}},
		{protocol.TypeLookedUp, protocol.LookedUp{Misses: []protocol.LookedUpMiss{{Status: protocol.LookupDeferred}}}},
		{protocol.TypeRestore, protocol.Restore{Sets: []protocol.RestoreSet{{Check: "test-base", Head: wireSetFile("head"), Whole: wireSetFile("whole")}}}},
		{protocol.TypeRestored, protocol.Restored{
			Generation: 4,
			EngineTime: 1800000000000000000,
			Files: []protocol.RestoredFile{{
				Digest: dgst("head"), Complete: true, Already: true, Parts: 2, Records: 3,
				Rows:        protocol.RowCounts{Held: 1, Kept: 2, Created: 3, Replaced: 4, Retired: 5},
				FirstCommit: 1800000000000000001, FirstPart: 1800000000000000002, Error: "stopped",
				Entries: protocol.EntryNumbers{201, 202, 0}, PartsTable: []protocol.PersistedPartAddress{wireAddress()}, CompleteParts: []byte{0, 1, 0},
				Adopted: wireAdoptions(),
				Others: []protocol.OtherValue{
					{Number: 202, Replacements: 1, EntryName: protocol.EntryName{Value: dgst("other-value"), Was: dgst("other-made-value"), Run: wireRun()}},
					{Number: 201, EntryName: protocol.EntryName{Unbound: true, Mixed: true}},
				},
			}},
		}},
		{protocol.TypeError, protocol.Error{Message: protocol.StaleSettle}},
		{protocol.TypeFillVolumes, protocol.FillVolumes{Copies: []protocol.VolumeCopy{wireVolume()}}},
		{protocol.TypeFillingVolumes, protocol.FillingVolumes{}},
		{protocol.TypeSaveVolume, protocol.SaveVolume{Copy: wireVolume(), Claims: []string{"claim"}}},
		{protocol.TypeVolumeUploads, protocol.VolumeUploads{URLs: map[digest.Digest]string{dgst("object"): "https://put.test/object"}, Declined: "no room"}},
		{protocol.TypeSavedVolume, protocol.SavedVolume{Save: 9, Failed: "refused"}},
		{protocol.TypeVolumeSaved, protocol.VolumeSaved{}},
	}
}

// wireEmptyElements are messages whose lists hold one element with nothing
// set.
func wireEmptyElements() []wireSample {
	bundle := wireEmptyBundle()
	bundle.Roots = []protocol.Root{{}}
	bundle.Rows = []protocol.Row[json.RawMessage]{
		{},
		{Parts: &protocol.RecordParts{Complete: []protocol.PersistedPartAddress{{}}, Declared: []protocol.DeclaredPart{{}}, Copied: []protocol.PersistedPartAddress{{}}}, Reads: []protocol.Read{{}}},
		{Held: &protocol.HeldRow{}, Run: &protocol.RunName{}, About: &protocol.About{Inputs: []protocol.Input{{}}, Extras: []protocol.ExtraDigest{{}}}},
	}
	bundle.Outputs = []protocol.Output{
		{},
		{Value: &protocol.PartValue{Services: []uint64{0}}, Chain: &protocol.OfferedChain{Layers: []protocol.ExportLayer{{}}}},
		{Prefix: &protocol.ChainPrefix{}, Owner: &protocol.PersistedOfferOwner{}},
	}
	bundle.Calls = []protocol.Call{{Extras: []protocol.ExtraDigest{{}}}}
	return []wireSample{
		{protocol.TypeMerge, protocol.Merge[json.RawMessage]{Bundle: bundle}},
		{protocol.TypeExport, protocol.Export{Outputs: []protocol.ExportOutput{{Address: protocol.PersistedPartAddress{OutputPath: protocol.PersistedRefPath{{}}}}}}},
		{protocol.TypeUpload, protocol.Upload{Packs: []protocol.UploadPack{{Members: []pack.Member{{}}}}}},
		{protocol.TypeUploaded, protocol.Uploaded{Failed: []protocol.UploadFailure{{}}}},
		{protocol.TypeMerged, protocol.Merged{
			Values:   []protocol.MergedValue{{}, {EntryName: protocol.EntryName{Run: &protocol.RunName{}}}},
			Retained: []protocol.RetainedRoot{{}}, Skipped: []protocol.SkippedValue{{}},
			Adopted: []protocol.Adoption{{}, {Run: &protocol.RunName{}}},
		}},
		{protocol.TypeOffer, protocol.Offer{Items: []protocol.OfferItem{{Offers: []protocol.CloudPart{{}}}}}},
		{protocol.TypeOffered, protocol.Offered{Items: []protocol.OfferedItem{{Parts: []protocol.OfferedPart{{}}}}}},
		{protocol.TypeRestore, protocol.Restore{Sets: []protocol.RestoreSet{{Head: &protocol.SetFile{Segments: []protocol.SetFileSegment{{}}}}}}},
		{protocol.TypeRestored, protocol.Restored{Files: []protocol.RestoredFile{{PartsTable: []protocol.PersistedPartAddress{{}}, Adopted: []protocol.Adoption{{}}, Others: []protocol.OtherValue{{}}}}}},
		{protocol.TypeLookup, protocol.Lookup{Misses: []protocol.LookupMiss{{Inputs: []protocol.LookupInput{{}}}}}},
		{protocol.TypeFillVolumes, protocol.FillVolumes{Copies: []protocol.VolumeCopy{{Objects: []protocol.VolumeObject{{}}}}}},
	}
}

func wireExtras() []protocol.ExtraDigest {
	return []protocol.ExtraDigest{
		{Digest: dgst("content"), Label: protocol.ExtraDigestLabelContent},
		{Digest: dgst("replaced"), Label: protocol.ExtraDigestLabelReplacedContent},
		{Digest: dgst("manifest"), Label: protocol.ExtraDigestLabelManifest},
		{Digest: dgst("unlabeled")},
		// A digest of what a call was given has both of these labels.
		{Digest: dgst("source"), Label: protocol.ExtraDigestLabelContent},
		{Digest: dgst("source"), Label: protocol.ExtraDigestLabelLookupOnly},
		{Digest: dgst("value"), Label: protocol.ExtraDigestLabelValue},
		{Digest: dgst("platform"), Label: protocol.ExtraDigestLabelPlatform},
	}
}

// wireEngineEvents has the body of each kind of engine event, every field
// set.
func wireEngineEvents() map[string]any {
	size, runqWait := int64(4096), int64(11)
	waits := map[string]telemetryattrs.EngineLockWaits{"lookup": {Waits: 1, Total: 2, Longest: 3}}
	paths := map[string]telemetryattrs.EngineFirstUsePath{"eager": {Prepared: 1, Total: 2, Longest: 3}}
	return map[string]any{
		telemetryattrs.EngineEventStart: telemetryattrs.EngineStartEvent{
			EngineVersion: "v1.0.0", EngineName: "engine-1", Restored: true, RestoredEntries: 2, WipedCache: "old-cache",
		},
		telemetryattrs.EngineEventPrune: telemetryattrs.EnginePruneEvent{
			Drops: []telemetryattrs.EngineRetentionDrop{{ResultID: 101, DroppedAtUnixNano: 1800000000000000000}},
		},
		telemetryattrs.EngineEventParts: telemetryattrs.EnginePartsEvent{
			Parts: []telemetryattrs.EnginePart{{ResultID: 101, Part: "rootfs", Deps: []uint64{102}, Replacements: 1, RawSize: &size}},
		},
		telemetryattrs.EngineEventRead: telemetryattrs.EngineReadEvent{
			Reads: []telemetryattrs.EngineRead{{ResultID: 101, Part: "rootfs", Session: "session", At: 1800000000000000000}},
		},
		telemetryattrs.EngineEventStop: telemetryattrs.EngineStopEvent{
			Clean: true, SavedEntries: 2, PeakResident: 3,
			Restores: []telemetryattrs.EngineRestore{{
				Check: "test-base", Kind: "head", Digest: dgst("head").String(), Bytes: 1, Arrived: 2,
				FetchStarted: 3, Fetched: 4,
				Parts: []telemetryattrs.EngineRestorePart{{
					Records: 1, Committed: 2, Late: 3, WorstLate: 4, LeastLate: 5, LockWait: 6, CommitHold: 7,
					Decode: 8, Precheck: 9, Prepare: 10, Commit: 11, PriorityWait: 12, PrepareLockWait: 13,
					PrepareLockWaits: map[string]int64{"lock": 14}, DecodeWait: 15,
				}},
				Complete: true, Already: true, Error: "stopped", PeakBefore: 5, PeakAfter: 6,
				Decode: 7, Precheck: 8, Prepare: 9, Commit: 10, FirstPart: 11, Ended: 12,
				Window: &telemetryattrs.EngineRestoreWindow{
					Wall: 1, CPU: 2, GCCPU: 3, GCAssist: 4, GCCycles: 5, SchedWaits: 6, SchedWait: 7,
					RunqWait: &runqWait, LookupLockWaits: waits, FirstUses: paths,
				},
			}},
			PartsWithoutSource:   map[string]uint64{"call_run": 1},
			RecordRerunsNoOffers: 2,
			PackReads:            map[string]uint64{"resumed": 3},
			UncountedMisses:      4,
			FirstUse: telemetryattrs.EngineFirstUse{
				Prepared: 1, Refused: 2, Total: 3, Longest: 4, LongestRecipe: dgst("recipe").String(),
				LongestBytes: 5, LongestPrepare: 6, LongestLockWait: 7, Paths: paths,
				SavePrepared: 8, SaveRefused: 9, SaveTotal: 10, SaveWall: 11,
				Routes: map[string]telemetryattrs.EngineFirstUseRoute{
					"merge": {Merges: 1, Sent: 2, Merged: 3, FirstUses: 4, Total: 5, Used: 6},
				},
			},
			LookupLockWaits: telemetryattrs.EngineLookupLockWaits{Landing: waits, Other: waits},
			StopCuts:        telemetryattrs.EngineStopCuts{Exports: 1, VolumeCopies: 2},
			VolumeFills: telemetryattrs.EngineVolumeFills{
				Offered: 1, Started: 2, Unmounted: 3, UnmountedBytes: 4, DownloadedBytes: 5,
			},
		},
	}
}

// wireEmptyEngineEvents are each kind of engine event with nothing set, then
// with one empty element in every list.
func wireEmptyEngineEvents() []any {
	waits := map[string]telemetryattrs.EngineLockWaits{"": {}}
	paths := map[string]telemetryattrs.EngineFirstUsePath{"": {}}
	return []any{
		telemetryattrs.EngineStartEvent{},
		telemetryattrs.EnginePruneEvent{},
		telemetryattrs.EnginePartsEvent{},
		telemetryattrs.EngineReadEvent{},
		telemetryattrs.EngineStopEvent{},
		telemetryattrs.EnginePruneEvent{Drops: []telemetryattrs.EngineRetentionDrop{{}}},
		telemetryattrs.EnginePartsEvent{Parts: []telemetryattrs.EnginePart{{}}},
		telemetryattrs.EngineReadEvent{Reads: []telemetryattrs.EngineRead{{}}},
		telemetryattrs.EngineStopEvent{
			Restores: []telemetryattrs.EngineRestore{{
				Parts:  []telemetryattrs.EngineRestorePart{{}},
				Window: &telemetryattrs.EngineRestoreWindow{LookupLockWaits: waits, FirstUses: paths},
			}},
			FirstUse: telemetryattrs.EngineFirstUse{
				Paths:  paths,
				Routes: map[string]telemetryattrs.EngineFirstUseRoute{"": {}},
			},
			LookupLockWaits: telemetryattrs.EngineLookupLockWaits{Landing: waits, Other: waits},
		},
	}
}
