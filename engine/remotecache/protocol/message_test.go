package protocol_test

import (
	"encoding/binary"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine/remotecache/protocol"
)

// A message of at most CompressAbove bytes of JSON goes as it is: the JSON
// EncodeEnvelope gives.
func TestSmallMessageGoesAsItIs(t *testing.T) {
	t.Parallel()
	body := protocol.Settled{}
	want, err := protocol.EncodeEnvelope(3, 7, protocol.TypeSettled, body)
	require.NoError(t, err)
	require.LessOrEqual(t, len(want), protocol.CompressAbove)
	msg, err := protocol.EncodeMessage(3, 7, protocol.TypeSettled, body, protocol.MaxMessageBytes)
	require.NoError(t, err)
	require.False(t, msg.Compressed)
	require.Equal(t, string(want), string(msg.Data))
	require.Equal(t, len(want), msg.Size)
	got, err := protocol.DecodeMessage(msg.Data, false, protocol.MaxMessageBytes)
	require.NoError(t, err)
	require.Equal(t, string(want), string(got))
}

// A larger message goes compressed, and decodes to the JSON EncodeEnvelope
// gives, which it declares the length of.
func TestLargeMessageGoesCompressed(t *testing.T) {
	t.Parallel()
	merge := recordsMerge()
	want, err := protocol.EncodeEnvelope(9, 0, protocol.TypeMerge, merge)
	require.NoError(t, err)
	msg, err := protocol.EncodeMessage(9, 0, protocol.TypeMerge, merge, protocol.MaxMessageBytes)
	require.NoError(t, err)
	require.True(t, msg.Compressed)
	require.Equal(t, len(want), msg.Size)
	require.Less(t, len(msg.Data), len(want)/4, "compressed, the %d-byte message", len(want))
	declared, k := binary.Uvarint(msg.Data)
	require.Positive(t, k)
	require.Equal(t, uint64(len(want)), declared)
	got, err := protocol.DecodeMessage(msg.Data, true, protocol.MaxMessageBytes)
	require.NoError(t, err)
	require.Equal(t, string(want), string(got))
}

// A message over the limit stops encoding there and is refused; one exactly
// at it goes.
func TestMessageOverTheLimitIsRefused(t *testing.T) {
	t.Parallel()
	merge := recordsMerge()
	want, err := protocol.EncodeEnvelope(9, 0, protocol.TypeMerge, merge)
	require.NoError(t, err)
	_, err = protocol.EncodeMessage(9, 0, protocol.TypeMerge, merge, len(want)-1)
	require.ErrorIs(t, err, protocol.ErrTooLarge)
	msg, err := protocol.EncodeMessage(9, 0, protocol.TypeMerge, merge, len(want))
	require.NoError(t, err)
	require.Equal(t, len(want), msg.Size)
}

// A reader checks the length a compressed message declares, and doesn't
// trust it: one over the limit is refused before anything is decompressed,
// and a frame that decompresses to another length than it declares is
// refused too.
func TestDecodeMessageChecksTheDeclaredLength(t *testing.T) {
	t.Parallel()
	msg, err := protocol.EncodeMessage(9, 0, protocol.TypeMerge, recordsMerge(), protocol.MaxMessageBytes)
	require.NoError(t, err)
	_, k := binary.Uvarint(msg.Data)
	frame := msg.Data[k:]
	declaring := func(size uint64) []byte {
		data := binary.AppendUvarint(nil, size)
		return append(data, frame...)
	}

	_, err = protocol.DecodeMessage(declaring(uint64(msg.Size)), true, msg.Size-1)
	require.ErrorIs(t, err, protocol.ErrTooLarge, "declared over the limit")
	_, err = protocol.DecodeMessage(append(binary.AppendUvarint(nil, uint64(msg.Size)), "not a frame"...), true, msg.Size-1)
	require.ErrorIs(t, err, protocol.ErrTooLarge, "refused before it is decompressed")
	_, err = protocol.DecodeMessage(declaring(uint64(msg.Size)+1), true, protocol.MaxMessageBytes)
	require.ErrorContains(t, err, "declares", "decompressed to fewer bytes than declared")
	_, err = protocol.DecodeMessage(declaring(uint64(msg.Size)-1), true, protocol.MaxMessageBytes)
	require.Error(t, err, "decompressed to more bytes than declared")
	_, err = protocol.DecodeMessage(nil, true, protocol.MaxMessageBytes)
	require.Error(t, err, "no length")
}

// A message cut short never decodes: a compressed one fails to decompress
// wherever it is cut, and a plain one, cut, isn't JSON.
func TestCutMessageNeverDecodes(t *testing.T) {
	t.Parallel()
	msg, err := protocol.EncodeMessage(9, 0, protocol.TypeMerge, recordsMerge(), protocol.MaxMessageBytes)
	require.NoError(t, err)
	for cut := 1; cut < len(msg.Data); cut += max(1, len(msg.Data)/64) {
		_, err := protocol.DecodeMessage(msg.Data[:cut], true, protocol.MaxMessageBytes)
		require.Error(t, err, "cut at %d of %d bytes", cut, len(msg.Data))
	}
	small, err := protocol.EncodeMessage(3, 0, protocol.TypeProbe, protocol.Probe{}, protocol.MaxMessageBytes)
	require.NoError(t, err)
	require.False(t, small.Compressed)
	for cut := 1; cut < len(small.Data); cut++ {
		data, err := protocol.DecodeMessage(small.Data[:cut], false, protocol.MaxMessageBytes)
		require.NoError(t, err)
		var env protocol.Envelope
		require.Error(t, json.Unmarshal(data, &env), "cut at %d of %d bytes", cut, len(small.Data))
	}
}
