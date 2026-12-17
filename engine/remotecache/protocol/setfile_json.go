//go:build go1.27 && goexperiment.jsonv2

package protocol

import (
	"bytes"
	"encoding/json"
	jsonv2 "encoding/json/v2"

	"github.com/klauspost/compress/zstd"

	"github.com/dagger/dagger/dagql"
)

// decodeBundle decodes the JSON of the zstd frame part into bundle as
// json.Unmarshal does, reading the frame as the JSON decoder asks for it: the
// decompressed JSON is never in memory whole, only what the decoder is
// reading, and each record's payload is the one copy the decoder makes for
// the record. Decompressing the frame first and then unmarshaling it held the
// whole JSON beside the copies of the payloads in it, a part's size in
// garbage for every part restored.
func decodeBundle(dec *zstd.Decoder, part []byte, bundle *dagql.ValueBundle) error {
	// A bytes.Reader, not a bytes.Buffer: given a bytes.Buffer of this size,
	// dec decompresses the whole of it before it reads any.
	if err := dec.Reset(bytes.NewReader(part)); err != nil {
		return err
	}
	// dec lets go of the part.
	defer func() { _ = dec.Reset(nil) }()
	return jsonv2.UnmarshalRead(dec, bundle, json.DefaultOptionsV1())
}
