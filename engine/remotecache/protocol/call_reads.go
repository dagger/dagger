package protocol

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// An engine's span of a call reports what the call read (a Read) as
// dagger.io/cache.call.reads: its JSON, compressed with zstd and base64
// encoded.

type callReadsCodecs struct {
	encoder *zstd.Encoder
	decoder *zstd.Decoder
}

// callReadsCodec is made once and shared: EncodeAll and DecodeAll may be called
// concurrently.
var callReadsCodec = sync.OnceValues(func() (codecs callReadsCodecs, err error) {
	if codecs.encoder, err = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1)); err != nil {
		return callReadsCodecs{}, err
	}
	if codecs.decoder, err = zstd.NewReader(nil); err != nil {
		return callReadsCodecs{}, err
	}
	return codecs, nil
})

// EncodeCallReads returns a read as a span carries it, and the bytes it takes
// compressed.
func EncodeCallReads(read Read) (payload string, packedBytes int, err error) {
	raw, err := json.Marshal(read)
	if err != nil {
		return "", 0, fmt.Errorf("write it: %w", err)
	}
	codecs, err := callReadsCodec()
	if err != nil {
		return "", 0, fmt.Errorf("compress it: %w", err)
	}
	packed := codecs.encoder.EncodeAll(raw, nil)
	return base64.StdEncoding.EncodeToString(packed), len(packed), nil
}

// DecodeCallReads is EncodeCallReads's inverse, as far as the record goes: the
// record is not checked (CheckReadClasses).
func DecodeCallReads(payload string) (Read, error) {
	packed, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return Read{}, fmt.Errorf("call reads: %w", err)
	}
	codecs, err := callReadsCodec()
	if err != nil {
		return Read{}, err
	}
	raw, err := codecs.decoder.DecodeAll(packed, nil)
	if err != nil {
		return Read{}, fmt.Errorf("call reads: %w", err)
	}
	var read Read
	if err := json.Unmarshal(raw, &read); err != nil {
		return Read{}, fmt.Errorf("call reads: %w", err)
	}
	return read, nil
}
