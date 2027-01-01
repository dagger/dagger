package dagql

import (
	"context"
	"sync/atomic"
)

// CallReport is what an invocation of GetOrInitCall tells the code that made
// it, when it returns, an error included. The code that makes the call
// allocates it (NewCallReport) and gives it to the call by the context
// (ContextWithCallReport), because the request is not the invocation's: calls
// made together can share a request, which the cache neither copies nor locks,
// so the cache writes none of what the invocation reports into it.
type CallReport struct {
	reuseDeclined     atomic.Bool
	answeredFromCache atomic.Bool
}

// NewCallReport returns the report of one call.
func NewCallReport() *CallReport {
	return &CallReport{}
}

// ReuseDeclined reports whether the resolver of the call declined reuse of its
// result (DeclineReuse), whatever the call then returned.
func (r *CallReport) ReuseDeclined() bool {
	return r != nil && r.reuseDeclined.Load()
}

// AnsweredFromCache reports whether the resolver of the call said a cache hit
// answered it (AnsweredBy).
func (r *CallReport) AnsweredFromCache() bool {
	return r != nil && r.answeredFromCache.Load()
}

type callReportKey struct{}

// ContextWithCallReport returns ctx with the report of the call made under it.
// A call that has no report, as one that reports nothing has none, leaves ctx
// as it is.
func ContextWithCallReport(ctx context.Context, report *CallReport) context.Context {
	if report == nil {
		return ctx
	}
	return context.WithValue(ctx, callReportKey{}, report)
}

// callReportFrom returns the report the invocation was given, if it was given
// one.
func callReportFrom(ctx context.Context) *CallReport {
	report, _ := ctx.Value(callReportKey{}).(*CallReport)
	return report
}

// withoutCallReport returns ctx without the report in it, as withoutCallScopes
// does for the scopes: the report is the invocation's own, and no call made
// under its context writes it. The shared work of a call takes its context from
// the caller that started it, and it goes on for a caller that joined after the
// first has returned, so a report that stayed in the context would be written
// by calls that the caller that owns it no longer waits for.
func withoutCallReport(ctx context.Context) context.Context {
	return context.WithValue(ctx, callReportKey{}, (*CallReport)(nil))
}
