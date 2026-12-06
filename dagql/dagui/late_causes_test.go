package dagui

import (
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// lateCauseTrace is a trace whose span x arrives after the spans beneath
// it, as a span read back into a folding DB holding its descendants does.
// Each span beneath x has a cause in the top layer of a lattice of calls,
// each caused by two calls of the layer below, all under a long parent
// chain: the shape of hours of work, which every cause leads back up.
type lateCauseTrace struct {
	early []sdktrace.ReadOnlySpan
	x     sdktrace.ReadOnlySpan
}

func lateCauseSpanID(n int) trace.SpanID {
	var id trace.SpanID
	binary.BigEndian.PutUint64(id[:], uint64(n)+1)
	return id
}

func newLateCauseTrace(depth, layers, width, beneath int) lateCauseTrace {
	var tr lateCauseTrace
	n := 0
	ctx := func(id int) trace.SpanContext {
		return trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: trace.TraceID{2},
			SpanID:  lateCauseSpanID(id),
		})
	}
	span := func(name string, parent int, causes ...int) (int, sdktrace.ReadOnlySpan) {
		id := n
		n++
		stub := tracetest.SpanStub{
			Name:        name,
			SpanContext: ctx(id),
			StartTime:   time.Unix(int64(id), 0),
			EndTime:     time.Unix(int64(id)+1, 0),
		}
		if parent >= 0 {
			stub.Parent = ctx(parent)
		}
		for _, c := range causes {
			stub.Links = append(stub.Links, sdktrace.Link{SpanContext: ctx(c)})
		}
		return id, stub.Snapshot()
	}
	add := func(name string, parent int, causes ...int) int {
		id, s := span(name, parent, causes...)
		tr.early = append(tr.early, s)
		return id
	}

	root := add("root", -1)
	top := root
	for i := range depth {
		top = add(fmt.Sprintf("step %d", i), top)
	}
	var below []int
	for l := range layers {
		layer := make([]int, width)
		for j := range width {
			name := fmt.Sprintf("call %d.%d", l, j)
			if j == 0 && l%3 == 1 {
				// a lazy evaluation, which roll-ups pass through
				name = "resume " + name
			}
			if below == nil {
				layer[j] = add(name, top)
			} else {
				layer[j] = add(name, top, below[j], below[(j+1)%width])
			}
		}
		below = layer
	}
	p := add("p", root)
	x, xSpan := span("x", p)
	tr.x = xSpan
	group := x
	for i := range beneath {
		parent := x
		if i%10 != 0 {
			parent = group
		}
		id := add(fmt.Sprintf("work %d", i), parent, below[i%width])
		if i%10 == 0 {
			group = id
		}
	}
	return tr
}

// naiveRollUpAncestors is rollUpAncestors walking every path of causes,
// as it first did: the reference for what it visits. A span's counts go
// where its time does (see eachRollUpCause), so it follows the causes
// attributedCausesUntil reports as timed.
func naiveRollUpAncestors(span, stop *Span, visit func(*Span)) (reachedStop bool) {
	updated := map[*Span]bool{}
	var queue []*Span
	enqueue := func(s *Span) {
		if s.ParentSpan != nil {
			queue = append(queue, s.ParentSpan)
		}
		s.attributedCausesUntil(stop, func(causal *Span, timed bool) bool {
			if timed {
				queue = append(queue, causal)
			}
			return true
		})
	}
	enqueue(span)
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		if updated[current] {
			continue
		}
		updated[current] = true
		visit(current)
		if current == stop {
			reachedStop = true
			continue
		}
		enqueue(current)
	}
	return reachedStop
}

// checkClosureRollUps checks that each span's roll-up counts are the
// categories of every span reaching it, as naiveRollUpAncestors finds them.
func checkClosureRollUps(t *testing.T, db *DB) {
	t.Helper()
	want := map[*Span]*RollUpState{}
	for _, span := range db.Spans.Order {
		if span.lastRollUpCategory == stateUnknown {
			continue
		}
		naiveRollUpAncestors(span, nil, func(a *Span) {
			if want[a] == nil {
				want[a] = &RollUpState{}
			}
			want[a].incrementCategory(span.lastRollUpCategory)
		})
	}
	var wrong int
	for _, span := range db.Spans.Order {
		var expected RollUpState
		if w := want[span]; w != nil {
			expected = *w
		}
		if got := rollUpCounts(span); got != expected {
			if wrong < 5 {
				t.Errorf("span %s (%s): counts %+v, want %+v", span.ID, span.Name, got, expected)
			}
			wrong++
		}
	}
	if wrong > 0 {
		t.Errorf("%d of %d spans have wrong roll-up counts", wrong, len(db.Spans.Order))
	}
}

// A span arriving after a subtree whose causes lead elsewhere credits its
// ancestors with exactly what reaches them only through it.
func TestLateParentCausesRollUpCounts(t *testing.T) {
	tr := newLateCauseTrace(5, 7, 3, 300)
	for _, late := range []bool{false, true} {
		name := "in order"
		if late {
			name = "late"
		}
		t.Run(name, func(t *testing.T) {
			db := NewDB()
			batches := [][]sdktrace.ReadOnlySpan{append(tr.early[:len(tr.early):len(tr.early)], tr.x)}
			if late {
				batches = [][]sdktrace.ReadOnlySpan{tr.early, {tr.x}}
			}
			for _, batch := range batches {
				if err := db.ExportSpans(t.Context(), batch); err != nil {
					t.Fatal(err)
				}
			}
			checkClosureRollUps(t, db)
		})
	}
}

// BenchmarkLateParentCauses measures the arrival of a span over a big
// subtree whose causes lead back up a long ancestry: a folding DB reading
// back an ancestor of what it retained.
//
// Run it with -benchtime=Nx: each iteration builds the DB the span arrives
// in untimed, which takes seconds, far longer than the arrival it times.
func BenchmarkLateParentCauses(b *testing.B) {
	for _, bc := range []struct {
		name                          string
		depth, layers, width, beneath int
	}{
		// causes that meet again and again on the way up
		{"diamonds", 50, 8, 4, 2000},
		// causes that don't, but lead up a long way
		{"deep", 300, 1, 64, 5000},
	} {
		b.Run(bc.name, func(b *testing.B) {
			tr := newLateCauseTrace(bc.depth, bc.layers, bc.width, bc.beneath)
			for b.Loop() {
				b.StopTimer()
				db := NewDB()
				if err := db.ExportSpans(b.Context(), tr.early); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				if err := db.ExportSpans(b.Context(), []sdktrace.ReadOnlySpan{tr.x}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
