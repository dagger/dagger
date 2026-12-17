package dagql

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gotest.tools/v3/assert"
)

// A lazy value's payload grows as it is evaluated: the size taken when it was
// published is a lower bound, and the estimate follows the value once each
// group of its evaluation completes.
func TestLazyEvaluationRemeasuresThePayload(t *testing.T) {
	t.Parallel()

	ctx := cacheTestContext(t.Context())
	srv := cacheTestServer(t)
	c, err := NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)

	var size atomic.Int64
	size.Store(100)
	reqCall := &ResultCall{Type: NewResultCallType(new(cacheTestObject).Type()), Field: "remeasure"}
	res, err := c.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: reqCall}, func(context.Context) (AnyResult, error) {
		return cacheTestObjectResultWithValue(t, srv, reqCall, &cacheTestObject{
			Value:       1,
			payloadSize: size.Load,
			lazyEval: func(context.Context) error {
				size.Store(5000)
				return nil
			},
		}), nil
	})
	assert.NilError(t, err)
	shared := res.cacheSharedResult()
	assert.Equal(t, int64(100), shared.payloadBytes.Load())
	assert.Equal(t, int64(100), c.MetadataEstimate().PayloadBytes)

	assert.NilError(t, c.Evaluate(ctx, res))
	assert.Equal(t, int64(5000), shared.payloadBytes.Load())
	assert.Equal(t, int64(5000), c.MetadataEstimate().PayloadBytes)
}

// A size read before the row's payload changed is not stored over the payload
// that change measured.
func TestLazyEvaluationRemeasureKeepsAPayloadThatChangedMeanwhile(t *testing.T) {
	t.Parallel()

	ctx := cacheTestContext(t.Context())
	srv := cacheTestServer(t)
	c, err := NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)

	var shared *sharedResult
	var sizings atomic.Int32
	reqCall := &ResultCall{Type: NewResultCallType(new(cacheTestObject).Type()), Field: "remeasureRace"}
	res, err := c.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: reqCall}, func(context.Context) (AnyResult, error) {
		return cacheTestObjectResultWithValue(t, srv, reqCall, &cacheTestObject{
			Value: 1,
			payloadSize: func() int64 {
				// The first sizing, at publication, is 100. The second, after
				// the lazy evaluation, finds the payload replaced meanwhile.
				if sizings.Add(1) == 1 || shared == nil {
					return 100
				}
				shared.payloadMu.Lock()
				shared.payloadRevision++
				shared.payloadMu.Unlock()
				return 7
			},
			lazyEval: func(context.Context) error { return nil },
		}), nil
	})
	assert.NilError(t, err)
	shared = res.cacheSharedResult()
	assert.Equal(t, int64(100), shared.payloadBytes.Load())

	assert.NilError(t, c.Evaluate(ctx, res))
	assert.Assert(t, sizings.Load() >= 2, "the lazy evaluation sized the value again")
	assert.Equal(t, int64(100), shared.payloadBytes.Load())
	assert.Equal(t, int64(100), c.MetadataEstimate().PayloadBytes)
}

// Two groups of one value update it in place, so a revision doesn't tell their
// sizes apart. The group that completes later takes its size later, and the size
// it publishes must be the last, even when the earlier group's measurement is
// slow: here the first group reads 100, and waits, while the value grows to 5000
// and the second group completes.
func TestLazyEvaluationRemeasuresAreOrderedByTheirSamples(t *testing.T) {
	t.Parallel()

	ctx := cacheTestContext(t.Context())
	srv := cacheTestServer(t)
	c, err := NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)

	// The sizings are told apart by what the test has set when they run, and not
	// by their place in the sequence of sizings, so that a re-measure added
	// elsewhere in the publication does not move them. Every wait is bounded, and
	// says how far the sizings got when it gives up.
	var (
		current    atomic.Int64
		sizings    atomic.Int32
		holdNext   atomic.Bool // the next sizing waits for release
		watchOther atomic.Bool // a sizing that runs while another waits is reported on second
		firstRan   = make(chan struct{})
		release    = make(chan struct{})
		second     = make(chan struct{}, 1)
		once       sync.Once
	)
	const bound = 10 * time.Second
	releaseFirst := func() { once.Do(func() { close(release) }) }
	t.Cleanup(releaseFirst)
	current.Store(100)
	reqCall := &ResultCall{Type: NewResultCallType(new(cacheTestObject).Type()), Field: "remeasureOrder"}
	res, err := c.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: reqCall}, func(context.Context) (AnyResult, error) {
		return cacheTestObjectResultWithValue(t, srv, reqCall, &cacheTestObject{
			Value: 1,
			payloadSize: func() int64 {
				read := current.Load()
				sizings.Add(1)
				switch {
				case holdNext.CompareAndSwap(true, false): // the first group's remeasure
					close(firstRan)
					select {
					case <-release:
					case <-time.After(bound):
					}
				case watchOther.Load(): // the second group's
					select {
					case second <- struct{}{}:
					default:
					}
				}
				return read
			},
		}), nil
	})
	assert.NilError(t, err)
	shared := res.cacheSharedResult()
	assert.Equal(t, int64(100), shared.payloadBytes.Load(), "the sizings at publication read 100")

	var done sync.WaitGroup
	done.Add(2)
	holdNext.Store(true)
	go func() {
		defer done.Done()
		c.remeasurePayloadAfterLazy(shared, shared.lazyState())
	}()
	select {
	case <-firstRan:
	case <-time.After(bound):
		t.Fatalf("the first group's remeasure did not size the value within %s: %d sizings so far", bound, sizings.Load())
	}
	current.Store(5000)
	watchOther.Store(true)
	go func() {
		defer done.Done()
		c.remeasurePayloadAfterLazy(shared, shared.lazyState())
	}()
	// A second group that measured while the first waits would publish before
	// it. It must wait its turn instead: give it the time to show it doesn't.
	select {
	case <-second:
	case <-time.After(100 * time.Millisecond):
	}
	time.Sleep(50 * time.Millisecond)
	releaseFirst()
	finished := make(chan struct{})
	go func() {
		done.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(bound):
		t.Fatalf("the remeasures did not finish within %s: %d sizings so far", bound, sizings.Load())
	}

	assert.Equal(t, int64(5000), shared.payloadBytes.Load(), "the later sample is the one that stands")
	assert.Equal(t, int64(5000), c.MetadataEstimate().PayloadBytes)
}
