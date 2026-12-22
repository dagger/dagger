// Package compressutil decompresses image layers.
package compressutil

import (
	"bufio"
	"errors"
	"io"
	"runtime"
	"sync"

	"github.com/containerd/containerd/v2/pkg/archive/compression"
	"github.com/klauspost/compress/zstd"
)

// DecodeSlots is how many layers an engine decodes at once: two for each
// core it sees when it starts, so that each core has a layer to apply and a
// large layer, which holds its slot for long, leaves others for the rest. The
// streams open at once are no more than two for each slot: a layer being
// applied has its own stream open, and a content blob it copies is read
// through a second.
var DecodeSlots = 2 * runtime.NumCPU()

// decodersKept is how many idle decoders are kept between streams: as many
// as the streams open at once.
var decodersKept = 2 * DecodeSlots

// decoderMade is told of each new decoder, for tests.
var decoderMade = func(*zstd.Decoder) {}

// zstdDecoders keeps the idle zstd decoders between streams, at most
// decodersKept, by weak pointers: the collector frees those that sit idle. A
// new decoder allocates its history buffer from the stream's window, about
// 8 MB for the usual 8 MB window however small the stream is, and its block
// decoders' buffers besides; a decoder reset onto the next stream keeps them.
// Each stream being decoded has a decoder of its own, so streams decode at
// once as they would with new decoders. A sync.Pool would keep every decoder
// a burst of streams used until the second collection after it was put, and
// each core would make its own.
var zstdDecoders = NewKept[zstd.Decoder](decodersKept)

// DecompressStream is containerd's compression.DecompressStream: it detects
// whether r is uncompressed, gzip or zstd and returns its decompressed bytes,
// and the same for every stream. A zstd stream is decoded by a decoder
// reused from an earlier stream, which Close returns for the next one.
// Unlike containerd's, the decoder sizes its buffers to what the streams it
// decodes need: containerd's options allocate each of its block decoders'
// sequence buffer at the most a block can hold, 2.3 MB, for every stream, and
// a kept decoder holds all of them.
func DecompressStream(r io.Reader) (compression.DecompressReadCloser, error) {
	buf := streamBuffers.Get().(*bufio.Reader)
	buf.Reset(r)
	bs, err := buf.Peek(10)
	if err != nil && !errors.Is(err, io.EOF) {
		// An empty stream is uncompressed, as containerd treats it.
		return nil, err
	}
	if compression.DetectCompression(bs) != compression.Zstd {
		// containerd's reader may go on reading buf after it is closed, so
		// this one is not given back.
		return compression.DecompressStream(buf)
	}
	dec := zstdDecoders.Get()
	if dec == nil {
		dec, err = zstd.NewReader(nil)
		if err != nil {
			return nil, err
		}
		decoderMade(dec)
	}
	if err := dec.Reset(buf); err != nil {
		dec.Close()
		return nil, err
	}
	return &zstdReader{dec: dec, buf: buf}, nil
}

// streamBuffers keeps the buffers that zstd streams are read through.
var streamBuffers = sync.Pool{New: func() any {
	return bufio.NewReaderSize(nil, 32*1024)
}}

// zstdReader reads a zstd stream through a reused decoder.
type zstdReader struct {
	dec *zstd.Decoder
	// buf is the stream as the decoder reads it, which the decoder keeps
	// referring to after its reset.
	buf *bufio.Reader
}

func (z *zstdReader) Read(p []byte) (int, error) {
	if z.dec == nil {
		return 0, zstd.ErrDecoderClosed
	}
	return z.dec.Read(p)
}

// Close stops the stream's decoding and returns its decoder for the next
// stream. The decoder no longer reads the stream once Close returns: its
// reset waits for the decoding of the stream to stop, as closing it would.
// The decoder still refers to the buffered stream, without reading it until
// another reset, so the buffer lets go of the caller's reader before the
// decoder is kept, and is given back for another stream.
func (z *zstdReader) Close() error {
	if z.dec == nil {
		return nil
	}
	if err := z.dec.Reset(nil); err != nil {
		z.dec.Close()
	} else {
		z.buf.Reset(nil)
		streamBuffers.Put(z.buf)
		zstdDecoders.Put(z.dec)
	}
	z.dec, z.buf = nil, nil
	return nil
}

func (z *zstdReader) GetCompression() compression.Compression {
	return compression.Zstd
}
