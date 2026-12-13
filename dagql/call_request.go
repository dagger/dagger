package dagql

import (
	"context"
	"slices"
)

// CallRequest is the mutable planning-time wrapper around the semantic
// ResultCall shape, plus request-only cache policy that does not belong in
// persisted provenance.
type CallRequest struct {
	*ResultCall

	ConcurrencyKey string

	// CrossSessionJoin lets the call join a run of another session, and other
	// sessions' calls join its run, when it misses the cache: they wait for the
	// run and are served the result the way a cache hit is. It applies only to a
	// call whose ConcurrencyKey is its session ID. Like ConcurrencyKey it is part
	// of the request's policy, not its identity.
	CrossSessionJoin bool

	TTL           int64
	DoNotCache    bool
	IsPersistable bool

	// AuthoredArgs are the call's arguments as the caller gave them, before
	// the field's GetDynamicInput hook adds or replaces any: Args has them
	// after. A read that a module function records is replayed with these,
	// since the hook runs again when the call is replayed.
	AuthoredArgs []*ResultCallArg

	// ReadMetadata is what the called field declares about reads
	// (FieldSpec.ReadMetadata).
	ReadMetadata ReadMetadata

	// ReadVerifyNoExec asks that this call be answered from the cache alone,
	// and that nothing run for it (Selector.ReadVerifyNoExec). It is a
	// property of this one request, never of the context, so no resolver
	// that runs can pass it on to the calls it makes.
	ReadVerifyNoExec bool

	// readMarks are what the call's planning, and its resolver when it is not
	// cached, read of the revision that no step of a plan expresses, noted
	// while a function's calls are being recorded (ReadCollector). Nil when
	// none is.
	readMarks *readMarks
	// resolverReadMarks are the marks the resolver of the call set, which
	// its caller gets when the call returns, an error included. Set by the
	// invocation, never cloned.
	resolverReadMarks uint32

	// ListItem marks a read of item Nth of the receiver, a cache-backed list
	// whose value holds the item inline. Such a read is answered only by the
	// item the receiver recorded for that position (listLinks):
	// two entries of one list recipe can hold different values, and so can a
	// transferred item whose list the cache did not take, so items matched
	// by recipe could assemble a list that is neither.
	ListItem bool

	// DeduplicateTelemetry keeps session span deduplication for uncached
	// calls that only read immutable values.
	DeduplicateTelemetry bool

	// PassthroughTelemetry keeps the call span available for trace metadata while
	// asking the UI to show its children in its place.
	PassthroughTelemetry bool

	// NoTelemetry marks a call of a field that shows no span of its own
	// (FieldSpec.NoTelemetry) and caches: the call is still the cache's, and
	// the remote cache learns calls only from what telemetry reports, so
	// core.AroundFunc reports it on a leaf span no view shows, and makes
	// no span the calls under it are made in. A call of such a field that
	// doesn't cache never reaches telemetry, so it never carries the mark.
	NoTelemetry bool

	// CallerAttributedTelemetry gives the call span's user-facing attribution
	// to the span that was current when it started (see
	// FieldSpec.CallerAttributedTelemetry).
	CallerAttributedTelemetry bool

	// ReceiverTypeName is the immediate receiver's GraphQL type name, stamped
	// lookup-free at the object call site (objects.go) from r.class.inner.Type().Name().
	// It is request-only carrier state (never digested, never persisted) consumed by
	// core.AroundFunc to compute the static profile-skip decision and stamp it onto
	// the call frame (ResultCall.ProfileSkip) — so the predicate needs no egraphMu
	// receiver-resolution lookup per call.
	ReceiverTypeName string

	// CacheReported marks a call whose cache decision telemetry reports,
	// which is how the remote cache service learns calls: core.AroundFunc
	// sets it by the one rule that decides what telemetry carries
	// (reportsCacheDecision). Evidence for its span is armed only when it is
	// set, and only a reported call's miss asks the service (noteRemoteMiss):
	// the service can't know a call telemetry never reports. Like
	// ReceiverTypeName it is request-only carrier state.
	CacheReported bool

	// ReuseDeclined is set when the call finishes, if its resolver declined
	// reuse of its result (DeclineReuse), for what runs after the call to read,
	// such as the scopes that record it (CallScopes.ReuseDeclined) and its span.
	// Like CacheEvidence it is per-invocation state, and Clone leaves it out.
	ReuseDeclined bool

	// CacheEvidence is the per-invocation cache-decision evidence carrier.
	// Like ReceiverTypeName it is request-only carrier state (never digested,
	// never persisted); unlike ReceiverTypeName it is additionally scoped to a
	// single invocation and therefore deliberately omitted by Clone — a cloned
	// request is a different (or internal) invocation and must not share the
	// record. core.AroundFunc allocates it exactly when this call's span
	// records and the call is not ProfileSkip-classified; getOrInitCallInner
	// fills it along the existing decision flow; AroundFunc's completion
	// callback stamps it onto the caller's span. Nil means "record nothing" —
	// internal CallRequest constructions that never pass through AroundFunc
	// leave it nil.
	CacheEvidence *CacheDecision

	// inlineBorrow is the host that the row of a ListItem read borrows its
	// value from, when the list holds the item inline and the item's attach
	// hook already ran with the list's. It belongs to the read, and not to the
	// item, which every reader of the list shares. Like ReceiverTypeName it is
	// request-only carrier state, never digested and never persisted.
	inlineBorrow *PartHost
}

func (req *CallRequest) Clone() *CallRequest {
	if req == nil {
		return nil
	}
	frame := req.ResultCall.clone()
	if frame == nil {
		frame = &ResultCall{}
	}
	return &CallRequest{
		ResultCall:                frame,
		ConcurrencyKey:            req.ConcurrencyKey,
		CrossSessionJoin:          req.CrossSessionJoin,
		TTL:                       req.TTL,
		DoNotCache:                req.DoNotCache,
		IsPersistable:             req.IsPersistable,
		AuthoredArgs:              slices.Clone(req.AuthoredArgs),
		ReadMetadata:              req.ReadMetadata,
		ReadVerifyNoExec:          req.ReadVerifyNoExec,
		readMarks:                 req.readMarks,
		ListItem:                  req.ListItem,
		DeduplicateTelemetry:      req.DeduplicateTelemetry,
		PassthroughTelemetry:      req.PassthroughTelemetry,
		NoTelemetry:               req.NoTelemetry,
		CallerAttributedTelemetry: req.CallerAttributedTelemetry,
		ReceiverTypeName:          req.ReceiverTypeName,
		inlineBorrow:              req.inlineBorrow,
		// CacheEvidence is deliberately NOT carried over: it is per-invocation
		// state owned by the one AroundFunc-wrapped invocation that allocated
		// it; a cloned request is a different (or internal) invocation and
		// sharing the pointer would let two invocations write into one record.
	}
}

func (req *CallRequest) ToResultCall() (*ResultCall, error) {
	if req == nil {
		return nil, nil
	}
	return req.ResultCall.clone(), nil
}

func (req *CallRequest) Arg(name string) *ResultCallArg {
	if req == nil {
		return nil
	}
	for _, arg := range req.Args {
		if arg != nil && arg.Name == name {
			return arg
		}
	}
	return nil
}

func (req *CallRequest) HasArg(name string) bool {
	return req.Arg(name) != nil
}

func (req *CallRequest) SetArg(arg *ResultCallArg) {
	if req == nil || arg == nil {
		return
	}
	for i, existing := range req.Args {
		if existing != nil && existing.Name == arg.Name {
			req.Args[i] = arg
			return
		}
	}
	req.Args = append(req.Args, arg)
}

func (req *CallRequest) DeleteArg(name string) {
	if req == nil || len(req.Args) == 0 {
		return
	}
	for i, arg := range req.Args {
		if arg == nil || arg.Name != name {
			continue
		}
		req.Args = append(req.Args[:i], req.Args[i+1:]...)
		return
	}
}

func (req *CallRequest) SetArgInput(ctx context.Context, name string, input Input, sensitive bool) error {
	if req == nil {
		return nil
	}
	arg, err := resultCallArgFromInput(ctx, name, input, sensitive)
	if err != nil {
		return err
	}
	req.SetArg(arg)
	return nil
}

// SetImplicitInput adds an engine-computed input to the call's identity. Unlike
// an argument, the resolver does not receive it and call displays omit it.
func (req *CallRequest) SetImplicitInput(ctx context.Context, name string, input Input) error {
	if req == nil {
		return nil
	}
	arg, err := resultCallArgFromInput(ctx, name, input, false)
	if err != nil {
		return err
	}
	for i, existing := range req.ImplicitInputs {
		if existing != nil && existing.Name == name {
			req.ImplicitInputs[i] = arg
			return nil
		}
	}
	req.ImplicitInputs = append(req.ImplicitInputs, arg)
	return nil
}
