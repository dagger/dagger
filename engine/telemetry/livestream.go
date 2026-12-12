package telemetry

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const (
	// LiveContentType identifies the framed binary OTLP subscription protocol.
	LiveContentType = "application/vnd.dagger.otlp.stream"
	// LegacyLiveContentType identifies the original SSE OTLP subscription protocol.
	LegacyLiveContentType = "text/event-stream"
	// LiveCursorHeader resumes a binary subscription after the last consumed row ID.
	LiveCursorHeader = "X-Dagger-Telemetry-Cursor"
	// LegacyLiveCursorHeader resumes an SSE subscription after the last event ID.
	LegacyLiveCursorHeader = "X-Last-Event-ID"
	// LiveFeaturesHeader lists, on every live subscription response, the
	// optional live telemetry features the engine serves (LiveFeature*),
	// comma-separated. Older engines send none.
	LiveFeaturesHeader = "X-Dagger-Telemetry-Features"
	// LiveFeatureLogQuery: POST /v1/logs/query reads display text for a
	// set of spans, one-shot or following.
	LiveFeatureLogQuery = "log-query"
	// LiveFeatureLogPresence: GET /v1/logs?display=presence pushes every
	// record but display text, which it replaces with presence records.
	// An engine listing it applies the mode whenever asked, so a client
	// that asked and sees it listed knows the push carries no display text.
	LiveFeatureLogPresence = "log-presence"
	// LiveFeatureLogSearch: POST /v1/logs/search searches display text.
	LiveFeatureLogSearch = "log-search"
	// LiveFeatureFlush: POST LiveFlushPath is a barrier for the client's
	// subscriptions. It flushes the session's telemetry into the client's
	// store and answers with the store's high-water marks (LiveFlushResult):
	// once the subscriptions have delivered through them, the client has
	// everything stored for it up to the request.
	LiveFeatureFlush = "flush"
	// LiveFlushPath is the endpoint of LiveFeatureFlush.
	LiveFlushPath = "/v1/telemetry/flush"
	// LiveFeatureSpanQuery: POST LiveSpanQueryPath reads the newest
	// snapshots of a set of spans and, optionally, of the spans beneath
	// them and their ancestors (clientdb.SpanQuery), one-shot, each stamped
	// with its child count and whether it has display text. A frontend
	// that folds the spans it doesn't render reads them back with it.
	LiveFeatureSpanQuery = "span-query"
	// LiveSpanQueryPath is the endpoint of LiveFeatureSpanQuery.
	LiveSpanQueryPath = "/v1/traces/query"
	// LiveFeatureStoreContinuation: a later session whose main client
	// continues this trace's archive (the same PrimaryTraceID and
	// ArchiveContinuationToken, as `dagger agent` presents when it
	// reconnects a parked session) records into the same store, after the
	// earlier sessions' rows, with their row IDs unchanged: cursors and row
	// IDs from an earlier session stay valid, and the span, log and search
	// queries read every session's rows. Its push subscriptions start at
	// its own rows unless they name a cursor. An engine without it starts
	// each session's store afresh. Listed by every engine that implements
	// it, whether or not the session continues one.
	LiveFeatureStoreContinuation = "store-continuation"
	// LiveStoreBaseHeader is set, by an engine with
	// LiveFeatureStoreContinuation, on the live subscription responses of a
	// main client whose session did continue an earlier session's store:
	// where its own rows start (LiveStoreBase). Without it, the session's
	// store started with the session -- a continuation can still fall back
	// to that, e.g. when the earlier session was still archiving after a
	// bounded wait -- and an earlier session's cursors don't apply.
	LiveStoreBaseHeader = "X-Dagger-Telemetry-Store-Base"
	// LiveDisplayParam selects the log push's display text mode; its only
	// non-default value is LiveDisplayPresence.
	LiveDisplayParam    = "display"
	LiveDisplayPresence = "presence"

	liveFrameHeaderSize = 16
	// MaxLivePayloadSize bounds each protobuf frame while allowing a stream to
	// carry any number of frames.
	MaxLivePayloadSize = 64 << 20
	maxLiveErrorSize   = 4 << 10
)

// LiveFlushResult answers POST LiveFlushPath: the cursors (row IDs) of the
// last span and log record in the client's store after the flush. Its trace
// and log subscriptions reach them once they have delivered everything up
// to there, rows they leave out included.
type LiveFlushResult struct {
	Spans int64 `json:"spans"`
	Logs  int64 `json:"logs"`
}

// LiveStoreBase is the value of LiveStoreBaseHeader: the last row ID of each
// stream that earlier sessions recorded into a continued store. The
// continuing session's rows follow them.
type LiveStoreBase struct {
	Spans, Logs, Metrics int64
}

// String formats the base as LiveStoreBaseHeader carries it:
// "<spans>,<logs>,<metrics>".
func (b LiveStoreBase) String() string {
	return fmt.Sprintf("%d,%d,%d", b.Spans, b.Logs, b.Metrics)
}

// ParseLiveStoreBase parses a LiveStoreBaseHeader value.
func ParseLiveStoreBase(s string) (LiveStoreBase, error) {
	parts := strings.Split(s, ",")
	if len(parts) != 3 {
		return LiveStoreBase{}, fmt.Errorf("invalid %s %q", LiveStoreBaseHeader, s)
	}
	var rows [3]int64
	for i, part := range parts {
		n, err := strconv.ParseInt(part, 10, 64)
		if err != nil || n < 0 {
			return LiveStoreBase{}, fmt.Errorf("invalid %s %q", LiveStoreBaseHeader, s)
		}
		rows[i] = n
	}
	return LiveStoreBase{Spans: rows[0], Logs: rows[1], Metrics: rows[2]}, nil
}

// LiveFrameKind distinguishes the frames a live telemetry stream carries.
type LiveFrameKind uint8

const (
	// LiveFrameData carries one cursor-addressed protobuf payload.
	LiveFrameData LiveFrameKind = iota
	// LiveFrameHello opens a subscription. Its cursor is the position the
	// server resumed from, and it carries no payload. That is the cursor the
	// consumer sent, if it sent one. A consumer that sent none starts from
	// the hello cursor, which is above zero for the push subscriptions of a
	// session that continued an earlier session's store
	// (LiveFeatureStoreContinuation).
	LiveFrameHello
	// LiveFrameTerminal marks a cleanly drained subscription. Its cursor is
	// the last delivered cursor and it carries no payload.
	LiveFrameTerminal
)

func (k LiveFrameKind) String() string {
	switch k {
	case LiveFrameData:
		return "data"
	case LiveFrameHello:
		return "hello"
	case LiveFrameTerminal:
		return "terminal"
	default:
		return fmt.Sprintf("LiveFrameKind(%d)", uint8(k))
	}
}

var (
	liveFrameMagic    = [4]byte{'D', 'T', 'P', 1}
	liveHelloMagic    = [4]byte{'D', 'T', 'S', 1}
	liveTerminalMagic = [4]byte{'D', 'T', 'E', 1}
	liveErrorMagic    = [4]byte{'D', 'T', 'X', 1}
)

var (
	// ErrInvalidLiveFrame identifies malformed or out-of-bounds frame metadata.
	ErrInvalidLiveFrame = errors.New("invalid live telemetry frame")
	// ErrLiveStream identifies an error reported by the stream producer. It is
	// not a transport interruption and must not be retried at the same cursor.
	ErrLiveStream = errors.New("live telemetry stream error")
)

// WriteLiveFrame writes one cursor-addressed protobuf payload.
func WriteLiveFrame(w io.Writer, cursor int64, payload []byte) error {
	return writeLiveFrame(w, liveFrameMagic, cursor, payload)
}

// WriteLiveHello writes the marker sent as soon as a subscription is attached,
// before any data is available. Sending body bytes (rather than relying on a
// header-only flush) lets the stream announce itself through intermediaries
// that only flush on body writes.
func WriteLiveHello(w io.Writer, cursor int64) error {
	return writeLiveFrame(w, liveHelloMagic, cursor, nil)
}

// WriteLiveTerminal writes the marker sent after the server has drained the
// subscription.
func WriteLiveTerminal(w io.Writer, cursor int64) error {
	return writeLiveFrame(w, liveTerminalMagic, cursor, nil)
}

// WriteLiveError reports a producer error that a consumer must not retry at the
// same cursor. Error text is truncated to keep error frames tightly bounded.
func WriteLiveError(w io.Writer, cursor int64, streamErr error) error {
	if streamErr == nil {
		return fmt.Errorf("%w: nil stream error", ErrInvalidLiveFrame)
	}
	message := []byte(streamErr.Error())
	if len(message) > maxLiveErrorSize {
		message = message[:maxLiveErrorSize]
	}
	return writeLiveFrame(w, liveErrorMagic, cursor, message)
}

func writeLiveFrame(w io.Writer, magic [4]byte, cursor int64, payload []byte) error {
	if cursor < 0 {
		return fmt.Errorf("%w: negative cursor %d", ErrInvalidLiveFrame, cursor)
	}
	if len(payload) > MaxLivePayloadSize {
		return fmt.Errorf("%w: payload is %d bytes (maximum %d)", ErrInvalidLiveFrame, len(payload), MaxLivePayloadSize)
	}

	var header [liveFrameHeaderSize]byte
	copy(header[:4], magic[:])
	binary.BigEndian.PutUint64(header[4:12], uint64(cursor))
	binary.BigEndian.PutUint32(header[12:16], uint32(len(payload)))
	if err := writeLiveFramePart(w, header[:]); err != nil {
		return fmt.Errorf("write live telemetry frame header: %w", err)
	}
	if len(payload) > 0 {
		if err := writeLiveFramePart(w, payload); err != nil {
			return fmt.Errorf("write live telemetry frame payload: %w", err)
		}
	}
	return nil
}

func writeLiveFramePart(w io.Writer, data []byte) error {
	n, err := w.Write(data)
	if err != nil {
		return err
	}
	if n != len(data) {
		return io.ErrShortWrite
	}
	return nil
}

// ReadLiveFrame reads one frame. Data frames carry a cursor-addressed protobuf
// payload; hello and terminal frames carry only a cursor. A producer-reported
// error frame is returned as an error wrapping ErrLiveStream.
func ReadLiveFrame(r io.Reader) (kind LiveFrameKind, cursor int64, payload []byte, err error) {
	var header [liveFrameHeaderSize]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return 0, 0, nil, fmt.Errorf("read live telemetry frame header: %w", err)
	}
	magic := [4]byte(header[:4])
	streamError := false
	switch magic {
	case liveFrameMagic:
		kind = LiveFrameData
	case liveHelloMagic:
		kind = LiveFrameHello
	case liveTerminalMagic:
		kind = LiveFrameTerminal
	case liveErrorMagic:
		streamError = true
	default:
		return 0, 0, nil, fmt.Errorf("%w: bad magic %x", ErrInvalidLiveFrame, header[:4])
	}

	wireCursor := binary.BigEndian.Uint64(header[4:12])
	if wireCursor > (^uint64(0) >> 1) {
		return 0, 0, nil, fmt.Errorf("%w: cursor %d overflows int64", ErrInvalidLiveFrame, wireCursor)
	}
	cursor = int64(wireCursor)

	payloadSize := binary.BigEndian.Uint32(header[12:16])
	if payloadSize > MaxLivePayloadSize {
		return 0, 0, nil, fmt.Errorf("%w: payload is %d bytes (maximum %d)", ErrInvalidLiveFrame, payloadSize, MaxLivePayloadSize)
	}
	if kind == LiveFrameHello || kind == LiveFrameTerminal {
		if payloadSize != 0 {
			return 0, 0, nil, fmt.Errorf("%w: %s frame has %d-byte payload", ErrInvalidLiveFrame, kind, payloadSize)
		}
		return kind, cursor, nil, nil
	}
	if streamError && payloadSize > maxLiveErrorSize {
		return 0, 0, nil, fmt.Errorf("%w: error payload is %d bytes (maximum %d)", ErrInvalidLiveFrame, payloadSize, maxLiveErrorSize)
	}

	payload = make([]byte, int(payloadSize))
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, 0, nil, fmt.Errorf("read live telemetry frame payload: %w", err)
	}
	if streamError {
		return 0, cursor, nil, fmt.Errorf("%w: %s", ErrLiveStream, payload)
	}
	return LiveFrameData, cursor, payload, nil
}
