package dagql

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// BenchmarkCacheHitOverResults measures a hit of a call that refers to results,
// as its receiver and as an argument. Its two cases differ in whether every step
// below follows from its inputs, or one can differ between runs. A cache that
// looks a call up the same way either way does the same work in both.
func BenchmarkCacheHitOverResults(b *testing.B) {
	for _, tc := range []struct {
		name          string
		sourceFollows bool
	}{
		{"every step below follows from its inputs", true},
		{"a step below can differ", false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ctx := b.Context()
			c, err := NewCache(ctx, "", nil, nil)
			require.NoError(b, err)
			const sessionID = "hit-over-results"

			// ref is a result as a frame of an engine refers to it.
			ref := func(res AnyResult) *ResultCallRef {
				shared := res.cacheSharedResult()
				return &ResultCallRef{ResultID: uint64(shared.id), shared: shared}
			}
			request := func(field string, follows bool, receiver, arg AnyResult) *CallRequest {
				frame := &ResultCall{Kind: ResultCallKindField, Type: NewResultCallType(Int(0).Type()), Field: field, FollowsFromInputs: follows}
				if receiver != nil {
					frame.Receiver = ref(receiver)
				}
				if arg != nil {
					frame.Args = []*ResultCallArg{{Name: "other", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: ref(arg)}}}
				}
				return &CallRequest{ResultCall: frame}
			}
			made := 0
			run := func(req *CallRequest) AnyResult {
				made++
				res, err := c.GetOrInitCall(ctx, sessionID, noopTypeResolver{}, req, func(context.Context) (AnyResult, error) {
					return cacheTestIntResult(req.ResultCall, made), nil
				})
				require.NoError(b, err)
				require.False(b, res.HitCache())
				return res
			}
			source := run(request("source", tc.sourceFollows, nil, nil))
			receiver := run(request("receiver", true, source, nil))
			arg := run(request("arg", true, nil, source))
			fields := make([]string, 64)
			for i := range fields {
				fields[i] = fmt.Sprint("over-", i)
				run(request(fields[i], true, receiver, arg))
			}

			// Each call has a frame of its own, as an engine builds one for
			// each. A frame keeps the recipe digest that was once derived for it.
			requests := make([]*CallRequest, 16*len(fields))
			next := len(requests)
			missed := func(context.Context) (AnyResult, error) { return nil, errors.New("a hit ran the call") }
			b.ReportAllocs()
			for b.Loop() {
				if next == len(requests) {
					b.StopTimer()
					for i := range requests {
						requests[i] = request(fields[i%len(fields)], true, receiver, arg)
					}
					next = 0
					b.StartTimer()
				}
				res, err := c.GetOrInitCall(ctx, sessionID, noopTypeResolver{}, requests[next], missed)
				next++
				if err != nil || !res.HitCache() {
					b.Fatalf("expected a hit: %v", err)
				}
			}
		})
	}
}
