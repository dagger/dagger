package protocol

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// An engine's span of a call reports what the call read (a list of Reads) as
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

// EncodeCallReads returns the reads of a call as its span carries them, and the bytes they
// take compressed.
func EncodeCallReads(reads []Read) (payload string, packedBytes int, err error) {
	raw, err := json.Marshal(reads)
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

// DecodeCallReads is EncodeCallReads's inverse, as far as the records go: they
// are not checked (CheckReadClasses). The first engines that reported what a call
// read sent one record, and not a list.
func DecodeCallReads(payload string) ([]Read, error) {
	packed, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return nil, fmt.Errorf("call reads: %w", err)
	}
	codecs, err := callReadsCodec()
	if err != nil {
		return nil, err
	}
	raw, err := codecs.decoder.DecodeAll(packed, nil)
	if err != nil {
		return nil, fmt.Errorf("call reads: %w", err)
	}
	if bytes.HasPrefix(raw, []byte("{")) {
		raw = slices.Concat([]byte("["), raw, []byte("]"))
	}
	var reads []Read
	if err := json.Unmarshal(raw, &reads); err != nil {
		return nil, fmt.Errorf("call reads: %w", err)
	}
	return reads, nil
}
