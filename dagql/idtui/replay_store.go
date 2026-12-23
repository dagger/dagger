package idtui

import (
	"bytes"
	"cmp"
	"maps"
	"slices"

	telemetry "github.com/dagger/otel-go"
	"github.com/klauspost/compress/zstd"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/dagger/dagger/dagql/dagui"
)

// replayStore holds the spans of a trace being read back, compressed as the
// batches they arrived in, to read the folded ones again.
type replayStore struct {
	enc    *zstd.Encoder
	dec    *zstd.Decoder
	frames [][]byte
	// at locates each span's newest snapshot.
	at map[[8]byte]replayAt
	// raw and packed are scratch space for add.
	raw, packed []byte
}

// replayAt is the frame holding a span's newest snapshot, and whether that
// snapshot has ended: a running one stored after it doesn't replace it.
type replayAt struct {
	frame uint32
	ended bool
}

// add keeps a batch of spans.
func (s *replayStore) add(groups []*tracepb.ResourceSpans) (err error) {
	if s.enc == nil {
		s.enc, err = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
		if err != nil {
			return err
		}
		s.dec, err = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
		if err != nil {
			return err
		}
		s.at = map[[8]byte]replayAt{}
	}
	s.raw, err = proto.MarshalOptions{}.MarshalAppend(s.raw[:0], &tracepb.TracesData{ResourceSpans: groups})
	if err != nil {
		return err
	}
	s.packed = s.enc.EncodeAll(s.raw, s.packed[:0])
	frame := uint32(len(s.frames))
	s.frames = append(s.frames, bytes.Clone(s.packed))
	for _, resource := range groups {
		for _, scope := range resource.GetScopeSpans() {
			for _, span := range scope.GetSpans() {
				key, ended := replayKey(span), replayEnded(span)
				if at, ok := s.at[key]; ok && at.ended && !ended {
					continue
				}
				s.at[key] = replayAt{frame, ended}
			}
		}
	}
	return nil
}

func replayKey(span *tracepb.Span) (key [8]byte) {
	copy(key[:], span.GetSpanId())
	return key
}

// replayEnded reports whether a snapshot is of a span that ended: a running
// one is exported with an end before its start.
func replayEnded(span *tracepb.Span) bool {
	return int64(span.GetEndTimeUnixNano()) >= int64(span.GetStartTimeUnixNano())
}

// read returns the newest snapshot of each of the spans it holds, in the order
// their batches arrived.
func (s *replayStore) read(ids []dagui.SpanID) ([]sdktrace.ReadOnlySpan, error) {
	wanted := map[uint32]map[[8]byte]*tracepb.Span{}
	for _, id := range ids {
		at, ok := s.at[id.SpanID]
		if !ok {
			continue
		}
		if wanted[at.frame] == nil {
			wanted[at.frame] = map[[8]byte]*tracepb.Span{}
		}
		wanted[at.frame][id.SpanID] = nil
	}
	var spans []sdktrace.ReadOnlySpan
	for _, frame := range slices.Sorted(maps.Keys(wanted)) {
		raw, err := s.dec.DecodeAll(s.frames[frame], nil)
		if err != nil {
			return spans, err
		}
		var data tracepb.TracesData
		if err := proto.Unmarshal(raw, &data); err != nil {
			return spans, err
		}
		spans = append(spans, telemetry.SpansFromPB(pickSpans(data.ResourceSpans, wanted[frame]))...)
	}
	return spans, nil
}

// pickSpans filters a batch down to one snapshot of each wanted span: the last
// one that ended, or else the last.
func pickSpans(batch []*tracepb.ResourceSpans, wanted map[[8]byte]*tracepb.Span) []*tracepb.ResourceSpans {
	for _, resource := range batch {
		for _, scope := range resource.GetScopeSpans() {
			for _, span := range scope.GetSpans() {
				key := replayKey(span)
				if picked, ok := wanted[key]; ok && (picked == nil || replayEnded(span) || !replayEnded(picked)) {
					wanted[key] = span
				}
			}
		}
	}
	var out []*tracepb.ResourceSpans
	for _, resource := range batch {
		var scopes []*tracepb.ScopeSpans
		for _, scope := range resource.GetScopeSpans() {
			var picked []*tracepb.Span
			for _, span := range scope.GetSpans() {
				if wanted[replayKey(span)] == span {
					picked = append(picked, span)
				}
			}
			if len(picked) > 0 {
				scopes = append(scopes, &tracepb.ScopeSpans{Scope: scope.GetScope(), SchemaUrl: scope.GetSchemaUrl(), Spans: picked})
			}
		}
		if len(scopes) > 0 {
			out = append(out, &tracepb.ResourceSpans{Resource: resource.GetResource(), SchemaUrl: resource.GetSchemaUrl(), ScopeSpans: scopes})
		}
	}
	return out
}

// folded returns the spans it holds that fold holds as stubs, in the order
// their batches arrived.
func (s *replayStore) folded(fold *dagui.Fold) []dagui.SpanID {
	var ids []dagui.SpanID
	for key := range s.at {
		id := dagui.SpanID{SpanID: key}
		if fold.IsFolded(id) {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b dagui.SpanID) int {
		return cmp.Or(
			cmp.Compare(s.at[a.SpanID].frame, s.at[b.SpanID].frame),
			bytes.Compare(a.SpanID[:], b.SpanID[:]),
		)
	})
	return ids
}
