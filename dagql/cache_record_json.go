package dagql

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"runtime"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// The remote cache's store keeps the JSON of each record's envelope and call
// frame compressed (StoredRecord), and a bundle that it sends carries them as the
// store holds them (TransferredValue.SetStored), so that nothing decodes a record
// between the engine that sent it and the one that merges it. An engine's span
// carries what a call read in the same form (encodeCallReads).

// recordJSONLevel is the zstd level: the default one, at which a record's JSON of
// 2.3 to 9.9 KB measured 0.9 to 1.5 KB, 36 to 40 µs to compress, once, and 5 to
// 9 µs to decompress. Compressing runs of records together compresses better, but
// a reader would then decompress the run.
const recordJSONLevel = zstd.SpeedDefault

// recordJSONBlockBytes is the most JSON zstd compresses in one block, which
// needs no history: a compression of more holds history of twice the encoder's
// window, 8 MiB at recordJSONLevel, in the encoder's state that ran it, for as
// long as the encoder lives, where one of a single block holds only the state's
// tables, under 2 MB.
const recordJSONBlockBytes = 128 << 10

// recordJSONCodecs are the encoders and the decoder of records' JSON, made once
// and shared: EncodeAll and DecodeAll may be called concurrently. The encoder
// compresses one input at a time, since each concurrent compression of more than
// one block holds history of its own (recordJSONBlockBytes). The block encoder
// compresses as many inputs of one block at a time as there are cores. Both
// compress at one level, so a record compresses to the same bytes on either.
type recordJSONCodecs struct {
	encoder, blockEncoder *zstd.Encoder
	decoder               *zstd.Decoder
}

var recordJSONCodec = sync.OnceValues(func() (codecs recordJSONCodecs, err error) {
	if codecs.encoder, err = zstd.NewWriter(nil, zstd.WithEncoderLevel(recordJSONLevel), zstd.WithEncoderConcurrency(1)); err != nil {
		return recordJSONCodecs{}, err
	}
	if codecs.blockEncoder, err = zstd.NewWriter(nil, zstd.WithEncoderLevel(recordJSONLevel), zstd.WithEncoderConcurrency(runtime.GOMAXPROCS(0))); err != nil {
		return recordJSONCodecs{}, err
	}
	if codecs.decoder, err = zstd.NewReader(nil); err != nil {
		return recordJSONCodecs{}, err
	}
	return codecs, nil
})

// compressRecordJSON returns raw compressed, in memory of its own size, and its
// length.
func compressRecordJSON(raw []byte) ([]byte, uint32, error) {
	if uint64(len(raw)) > math.MaxUint32 {
		return nil, 0, fmt.Errorf("a record with %d bytes of JSON: a store has less than 4 GiB", len(raw))
	}
	codecs, err := recordJSONCodec()
	if err != nil {
		return nil, 0, err
	}
	enc := codecs.encoder
	if len(raw) <= recordJSONBlockBytes {
		enc = codecs.blockEncoder
	}
	return bytes.Clone(enc.EncodeAll(raw, nil)), uint32(len(raw)), nil
}

// decompressRecordJSON appends to dst the JSON of compressed, a record's what.
func decompressRecordJSON(dst, compressed []byte, what string) ([]byte, error) {
	codecs, err := recordJSONCodec()
	if err != nil {
		return nil, err
	}
	raw, err := codecs.decoder.DecodeAll(compressed, dst)
	if err != nil {
		return nil, fmt.Errorf("decompress stored %s: %w", what, err)
	}
	return raw, nil
}

// decodeStoredFrame returns the call frame whose JSON, jsonBytes long, held is
// compressed: a copy of its own.
func decodeStoredFrame(held []byte, jsonBytes int64) (*ResultCall, error) {
	raw, err := decompressRecordJSON(make([]byte, 0, jsonBytes), held, "call frame")
	if err != nil {
		return nil, err
	}
	frame := &ResultCall{}
	if err := json.Unmarshal(raw, frame); err != nil {
		return nil, fmt.Errorf("decode stored call frame: %w", err)
	}
	return frame, nil
}

// decodeStoredEnvelope returns the envelope whose JSON, jsonBytes long, held is
// compressed.
func decodeStoredEnvelope(held []byte, jsonBytes int64) (PersistedResultEnvelope, error) {
	raw, err := decompressRecordJSON(make([]byte, 0, jsonBytes), held, "envelope")
	if err != nil {
		return PersistedResultEnvelope{}, err
	}
	var env PersistedResultEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return PersistedResultEnvelope{}, fmt.Errorf("decode stored envelope: %w", err)
	}
	return env, nil
}

// nullCallBytes and emptyEnvelopeBytes are the lengths of a missing call's JSON
// and of an empty envelope's, in place of which a value's size counts the lengths
// of those that it carries compressed (TransferredValue.EncodedSize).
const nullCallBytes = int64(len("null"))

var emptyEnvelopeBytes = func() int64 {
	raw, err := json.Marshal(PersistedResultEnvelope{})
	if err != nil {
		panic(err)
	}
	return int64(len(raw))
}()

// sizeCounter is an io.Writer that counts what is written to it.
type sizeCounter int64

func (n *sizeCounter) Write(p []byte) (int, error) {
	*n += sizeCounter(len(p))
	return len(p), nil
}
