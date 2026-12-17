package dagql_test

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"gotest.tools/v3/assert"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/internal/points"
)

// scheduleProbe records the order a list's elements start resolving in and
// how many resolve at once. The first fill elements to start wait until fill
// run at once, so that the slots fill however slowly the host starts them,
// then hold a moment longer, so that any element that starts beyond the
// server's bound shows in peak.
type scheduleProbe struct {
	fill    int
	mu      sync.Mutex
	started []int
	running int
	peak    int
	full    chan struct{}
	filled  bool
}

func newScheduleProbe(fill int) *scheduleProbe {
	return &scheduleProbe{fill: fill, full: make(chan struct{})}
}

func (p *scheduleProbe) run(x int) error {
	p.mu.Lock()
	p.started = append(p.started, x)
	first := len(p.started) <= p.fill
	p.running++
	p.peak = max(p.peak, p.running)
	if p.running == p.fill && !p.filled {
		p.filled = true
		close(p.full)
	}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.running--
		p.mu.Unlock()
	}()
	if !first {
		return nil
	}
	select {
	case <-p.full:
	case <-time.After(30 * time.Second):
		return fmt.Errorf("%d elements never ran at once", p.fill)
	}
	time.Sleep(20 * time.Millisecond)
	return nil
}

// newScheduleServer serves `points(n)`, a list of n points with x = 0..n-1
// in the start order order(n) names, `plainPoints(n)`, the same list without
// one, and Point.probe, which records itself in the probe.
func newScheduleServer(t *testing.T, probe *scheduleProbe, order func(n int) []int) *dagql.Server {
	srv := newExternalDagqlServerForTest(t, Query{})
	points.Install[Query](srv)
	dagql.Fields[*points.Point]{
		dagql.Func("probe", func(_ context.Context, self *points.Point, _ struct{}) (dagql.Int, error) {
			if err := probe.run(self.X); err != nil {
				return 0, err
			}
			return dagql.NewInt(self.X), nil
		}),
	}.Install(srv)
	list := func(ctx context.Context, n int) (dagql.ObjectResultArray[*points.Point], error) {
		arr := make(dagql.ObjectResultArray[*points.Point], n)
		for i := range arr {
			if err := srv.Select(ctx, srv.Root(), &arr[i], dagql.Selector{
				Field: "point",
				Args:  []dagql.NamedInput{{Name: "x", Value: dagql.NewInt(i)}},
			}); err != nil {
				return nil, err
			}
		}
		return arr, nil
	}
	dagql.Fields[Query]{
		dagql.Func("points", func(ctx context.Context, _ Query, args struct{ N int }) (dagql.ScheduledObjectResultArray[*points.Point], error) {
			arr, err := list(ctx, args.N)
			if err != nil {
				return dagql.ScheduledObjectResultArray[*points.Point]{}, err
			}
			return dagql.ScheduledObjectResultArray[*points.Point]{ObjectResultArray: arr, StartOrder: order(args.N)}, nil
		}).DoNotCache("each query lists its own points"),
		dagql.Func("plainPoints", func(ctx context.Context, _ Query, args struct{ N int }) (dagql.ObjectResultArray[*points.Point], error) {
			return list(ctx, args.N)
		}).DoNotCache("each query lists its own points"),
	}.Install(srv)
	return srv
}

func queryScheduledPoints(t *testing.T, srv *dagql.Server, field string, n int) []int {
	t.Helper()
	var res struct {
		Points []struct{ Probe int }
	}
	req(t, newTestClient(srv), `query { points: `+field+`(n: `+strconv.Itoa(n)+`) { probe } }`, &res)
	got := make([]int, len(res.Points))
	for i, point := range res.Points {
		got[i] = point.Probe
	}
	return got
}

func indexOrder(n int) []int {
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	return order
}

func TestScheduledListStartOrder(t *testing.T) {
	t.Parallel()
	// 150 elements in reverse order: the first 100 to start, the server's
	// bound, are the order's first 100, the last 100 elements of the list.
	// Results keep the list's order.
	probe := newScheduleProbe(100)
	srv := newScheduleServer(t, probe, func(n int) []int {
		order := indexOrder(n)
		slices.Reverse(order)
		return order
	})
	got := queryScheduledPoints(t, srv, "points", 150)
	assert.DeepEqual(t, indexOrder(150), got)
	assert.Equal(t, 100, probe.peak)
	first := slices.Clone(probe.started[:100])
	slices.Sort(first)
	assert.DeepEqual(t, indexOrder(150)[50:], first)
}

func TestUnscheduledListResolvesAsBefore(t *testing.T) {
	t.Parallel()
	probe := newScheduleProbe(100)
	srv := newScheduleServer(t, probe, func(int) []int { return nil })
	got := queryScheduledPoints(t, srv, "plainPoints", 150)
	assert.DeepEqual(t, indexOrder(150), got)
	assert.Equal(t, 100, probe.peak)
	first := slices.Clone(probe.started[:100])
	slices.Sort(first)
	assert.DeepEqual(t, indexOrder(100), first)
}

func TestScheduledListInvalidStartOrder(t *testing.T) {
	t.Parallel()
	for _, order := range [][]int{
		{0, 1},       // too short
		{0, 1, 1},    // a repeat
		{0, 1, 3},    // out of range
		{-1, 0, 1},   // negative
		{0, 1, 2, 0}, // too long
	} {
		srv := newScheduleServer(t, newScheduleProbe(0), func(int) []int {
			return order
		})
		reqFail(t, newTestClient(srv), `query { points(n: 3) { probe } }`, "list start order")
	}
}
