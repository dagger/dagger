package compression

import (
	"bytes"
	"io"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

// writeInPieces writes data to w in pieces of piece bytes, the last shorter.
func writeInPieces(t *testing.T, w io.Writer, data []byte, piece int) {
	t.Helper()
	for rest := data; len(rest) > 0; {
		n := min(len(rest), piece)
		_, err := w.Write(rest[:n])
		require.NoError(t, err)
		rest = rest[n:]
	}
}

// A layer that fits in zstdSizedLimit is held back in a buffer that grows with
// it, not in one of zstdFrameSize taken as its first byte comes, which held 8
// MB of a layer of 200 KB. A buffer of zstdFrameSize is taken once the layer
// outgrows the limit, to be filled as a frame, and every one taken goes back.
//
// It doesn't run in parallel with the other tests, because it sets the hook
// that counts the frame buffers taken.
func TestZstdHeldLayerGrowsWithTheLayer(t *testing.T) {
	var taken, out atomic.Int64
	buffers := zstdBufferOut
	t.Cleanup(func() { zstdBufferOut = buffers })
	zstdBufferOut = func(delta int) {
		out.Add(int64(delta))
		if delta > 0 {
			taken.Add(1)
		}
	}
	pools := newZstdEncoderPools(zstd.SpeedDefault)
	for _, size := range []int{200 << 10, 1 << 20, 5 << 20, zstdSizedLimit} {
		taken.Store(0)
		out.Store(0)
		w := &zstdLayerWriter{encoders: pools, dest: io.Discard}
		// The buffer is made again each time the layer fills it, with room for
		// twice as much: at most 8 buffers, from 64 KiB to 8 MiB.
		var moves int
		var at *byte
		for rest := layerBytes(size); len(rest) > 0; {
			n := min(len(rest), 32<<10)
			_, err := w.Write(rest[:n])
			require.NoError(t, err)
			rest = rest[n:]
			if now := unsafe.SliceData(w.held); now != at {
				moves++
				at = now
			}
		}
		require.LessOrEqual(t, cap(w.held), 2*size, "the buffer of a held layer of %d bytes", size)
		require.LessOrEqual(t, moves, 8, "the buffer of a held layer of %d bytes was made again as it grew", size)
		require.NoError(t, w.Close())
		require.Zero(t, taken.Load(), "a layer of %d bytes takes no frame buffer", size)
		require.Zero(t, out.Load())
	}
	for _, size := range []int{zstdSizedLimit + 1, 3 * zstdFrameSize / 2} {
		taken.Store(0)
		out.Store(0)
		w := &zstdLayerWriter{encoders: pools, dest: io.Discard}
		writeInPieces(t, w, layerBytes(size), 32<<10)
		require.NoError(t, w.Close())
		require.EqualValues(t, 2, taken.Load(), "a layer of %d bytes takes a frame buffer for each of its two frames", size)
		require.Zero(t, out.Load(), "and gives each back")
	}
}

// A layer's blob is the same whatever pieces it is written in, and the same
// as when it was held back in a buffer of zstdFrameSize. A layer is held back
// until it outgrows zstdSizedLimit, and what it holds then goes into the
// first frame, in whichever write outgrows it: a small one after thousands, a
// write of 5 MB on 5 MB held, or the one write of the whole layer.
func TestZstdLayerBlobDoesntDependOnItsPieces(t *testing.T) {
	t.Parallel()
	for _, size := range []int{200 << 10, zstdSizedLimit, zstdSizedLimit + 1, 20 << 20} {
		data := layerBytes(size)
		for _, piece := range []int{4097, 5 << 20, len(data)} {
			var blob bytes.Buffer
			compress, _ := New(Zstd).Type.Compress(t.Context(), New(Zstd))
			w, err := compress(&blob, "")
			require.NoError(t, err)
			writeInPieces(t, w, data, piece)
			require.NoError(t, w.Close())
			require.Equal(t, zstdLayerGolden[size], digestOf(blob.Bytes()), "a layer of %d bytes written in pieces of %d", size, piece)
		}
	}
}
