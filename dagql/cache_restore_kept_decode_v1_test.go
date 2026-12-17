//go:build unix && (!go1.27 || !goexperiment.jsonv2)

package dagql

import (
	"encoding/json"

	"github.com/klauspost/compress/zstd"
)

// restoreKeptDecodeBundle is protocol.decodeBundle
// (engine/remotecache/protocol/setfile_json_v1.go), which this package's tests
// can't import: it imports this package.
func restoreKeptDecodeBundle(dec *zstd.Decoder, part []byte, bundle *ValueBundle) error {
	raw, err := dec.DecodeAll(part, nil)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, bundle)
}
