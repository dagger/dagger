//go:build !go1.27 || !goexperiment.jsonv2

package protocol

import (
	"encoding/json"

	"github.com/klauspost/compress/zstd"
)

// decodeBundle decodes the JSON of the zstd frame part into bundle, a *Bundle. Before
// Go 1.27, or without json v2, the frame is decompressed whole and then
// unmarshaled.
func decodeBundle(dec *zstd.Decoder, part []byte, bundle any) error {
	raw, err := dec.DecodeAll(part, nil)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, bundle)
}
