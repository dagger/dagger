package idtui

import (
	"bytes"
	"encoding/gob"
	"errors"
	"io"

	"github.com/klauspost/compress/zstd"
	sdklog "go.opentelemetry.io/otel/sdk/log"

	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/engine/slog"
)

// reportLogs keeps, compressed, the logs a final report may show. Buffers built
// as the trace is read would grow memory with its logs, and which of them the
// report shows isn't known before it's rendered: it shows the logs of a test,
// of a failed step, of a conversation's messages and tool calls, and more.
type reportLogs struct {
	compressed bytes.Buffer
	zw         *zstd.Encoder
	enc        *gob.Encoder
	// read is set once each has read the logs back.
	read bool
}

// add keeps what records would write to a span's buffer.
func (r *reportLogs) add(spanID dagui.SpanID, records []sdklog.Record) {
	if r.read {
		return
	}
	for _, record := range records {
		write, ok := newTestLogWrite(spanID, record)
		if !ok {
			continue
		}
		if err := r.encode(write); err != nil {
			slog.Warn("failed to keep a log for the final report", "error", err)
			return
		}
	}
}

func (r *reportLogs) encode(write testLogWrite) error {
	if r.enc == nil {
		zw, err := zstd.NewWriter(&r.compressed,
			zstd.WithEncoderLevel(zstd.SpeedFastest),
			zstd.WithEncoderConcurrency(1))
		if err != nil {
			return err
		}
		r.zw, r.enc = zw, gob.NewEncoder(zw)
	}
	return r.enc.Encode(write)
}

// each calls fn with the kept writes, in the order they were added. It reads
// them once: nothing is kept after it.
func (r *reportLogs) each(fn func(testLogWrite)) error {
	if r.zw == nil || r.read {
		return nil
	}
	r.read = true
	// the encoder and what it wrote are done with once read
	defer func() { *r = reportLogs{read: true} }()
	if err := r.zw.Close(); err != nil {
		return err
	}
	zr, err := zstd.NewReader(bytes.NewReader(r.compressed.Bytes()), zstd.WithDecoderConcurrency(1))
	if err != nil {
		return err
	}
	defer zr.Close()
	dec := gob.NewDecoder(zr)
	for {
		var write testLogWrite
		if err := dec.Decode(&write); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		fn(write)
	}
}
