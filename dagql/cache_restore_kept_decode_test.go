//go:build unix && go1.27 && goexperiment.jsonv2

package dagql

import (
	"bytes"
	"encoding/json"
	jsonv2 "encoding/json/v2"

	"github.com/klauspost/compress/zstd"
)

// restoreKeptDecodeBundle is protocol.decodeBundle
// (engine/remotecache/protocol/setfile_json.go), which this package's tests
// can't import: it imports this package. It has json.Unmarshal's options but
// not the legacy way of reporting errors, which validates the whole JSON before
// it unmarshals any.
func restoreKeptDecodeBundle(dec *zstd.Decoder, part []byte, bundle *ValueBundle) error {
	if err := dec.Reset(bytes.NewReader(part)); err != nil {
		return err
	}
	defer func() { _ = dec.Reset(nil) }()
	return jsonv2.UnmarshalRead(dec, bundle, json.DefaultOptionsV1(), json.ReportErrorsWithLegacySemantics(false))
}
