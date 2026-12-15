package idtui

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/stretchr/testify/require"
	"github.com/vito/tuist"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/dagger/dagger/dagql/call/callpbv1"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/engine/telemetryattrs"
	telemetry "github.com/dagger/otel-go"
)

// reasonFixture is a trace with the calls a test names and the spans that ran
// them, built the way the frontends receive them: calls by digest, spans with
// the attributes the engine records.
type reasonFixture struct {
	t     *testing.T
	db    *dagui.DB
	spans []sdktrace.ReadOnlySpan
	next  uint64
}

func newReasonFixture(t *testing.T) *reasonFixture {
	return &reasonFixture{t: t, db: dagui.NewDB()}
}

func refArg(name, dig string) *callpbv1.Argument {
	return &callpbv1.Argument{Name: name, Value: &callpbv1.Literal{Value: &callpbv1.Literal_CallDigest{CallDigest: dig}}}
}

func witnessArg(name, value, dig string) *callpbv1.Argument {
	return &callpbv1.Argument{Name: name, Value: &callpbv1.Literal{Value: &callpbv1.Literal_DigestedString{
		DigestedString: &callpbv1.DigestedString{Value: value, Digest: dig},
	}}}
}

func listArg(name string, digs ...string) *callpbv1.Argument {
	var values []*callpbv1.Literal
	for _, dig := range digs {
		values = append(values, &callpbv1.Literal{Value: &callpbv1.Literal_CallDigest{CallDigest: dig}})
	}
	return &callpbv1.Argument{Name: name, Value: &callpbv1.Literal{Value: &callpbv1.Literal_List{
		List: &callpbv1.List{Values: values},
	}}}
}

func objectArg(name, field, dig string) *callpbv1.Argument {
	return &callpbv1.Argument{Name: name, Value: &callpbv1.Literal{Value: &callpbv1.Literal_Object{
		Object: &callpbv1.Object{Values: []*callpbv1.Argument{refArg(field, dig)}},
	}}}
}

func implicitArg(name, value string) *callpbv1.Argument {
	return &callpbv1.Argument{Name: name, Value: &callpbv1.Literal{Value: &callpbv1.Literal_String_{String_: value}}}
}

func (f *reasonFixture) call(dig, typ, field, receiver string, args ...*callpbv1.Argument) *callpbv1.Call {
	c := &callpbv1.Call{
		Digest:         dig,
		Type:           &callpbv1.Type{NamedType: typ},
		Field:          field,
		ReceiverDigest: receiver,
		Args:           args,
	}
	f.db.Calls[dig] = c
	return c
}

// span records a span for the call with the given attributes.
func (f *reasonFixture) span(name, dig string, attrs ...attribute.KeyValue) *dagui.Span {
	f.next++
	id := trace.SpanID{byte(f.next)}
	start := time.Unix(100, 0).Add(time.Duration(f.next) * time.Millisecond)
	stub := tracetest.SpanStub{
		Name: name,
		SpanContext: trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: trace.TraceID{1}, SpanID: id,
		}),
		StartTime: start,
		EndTime:   start.Add(time.Millisecond),
		Attributes: append([]attribute.KeyValue{
			attribute.String(telemetry.DagDigestAttr, dig),
		}, attrs...),
	}
	require.NoError(f.t, f.db.ExportSpans(context.Background(), []sdktrace.ReadOnlySpan{stub.Snapshot()}))
	span := f.db.Spans.Map[dagui.SpanID{SpanID: id}]
	require.NotNil(f.t, span)
	return span
}

// executed are the attributes of a call that ran, with the structural inputs
// its lookup used.
func executed(structural []string, extra ...attribute.KeyValue) []attribute.KeyValue {
	return append([]attribute.KeyValue{
		attribute.String(telemetryattrs.CacheContractAttr, telemetryattrs.CacheContractV1),
		attribute.String(telemetryattrs.CacheOutcomeAttr, telemetryattrs.CacheOutcomeExecuted),
		attribute.StringSlice(telemetryattrs.CacheStructuralInputsAttr, structural),
	}, extra...)
}

func fresh(indices ...string) attribute.KeyValue {
	return attribute.StringSlice(telemetryattrs.CacheMissFreshInputsAttr, indices)
}

func flagged(name string) attribute.KeyValue { return attribute.String(name, "true") }

func TestCacheReasonOwnReasons(t *testing.T) {
	cases := []struct {
		name  string
		attrs []attribute.KeyValue
		want  string
	}{
		{"secret or socket", []attribute.KeyValue{flagged(telemetryattrs.CacheMissIncompatibleCandidatesAttr)},
			"ran: a cached result needs a secret or socket this session has not loaded"},
		{"requirements grew", []attribute.KeyValue{flagged(telemetryattrs.CacheMissRequirementsGrewAttr)},
			"ran: a cached result needs a secret or socket this session has not loaded"},
		{"missing part", []attribute.KeyValue{flagged(telemetryattrs.CacheMissUnavailablePartsAttr)},
			"ran: a cached result was missing a part that is no longer available"},
		{"expired", []attribute.KeyValue{flagged(telemetryattrs.CacheMissSawExpiredAttr)},
			"ran: a cached result was past its freshness window"},
		{"released", []attribute.KeyValue{flagged(telemetryattrs.CacheMissProducerReleasedAttr)},
			"ran: a cached result was released with the session that made it"},
		{"refusal beats expiry", []attribute.KeyValue{
			flagged(telemetryattrs.CacheMissSawExpiredAttr),
			flagged(telemetryattrs.CacheMissIncompatibleCandidatesAttr),
		}, "ran: a cached result needs a secret or socket this session has not loaded"},
		{"missing part beats expiry", []attribute.KeyValue{
			flagged(telemetryattrs.CacheMissSawExpiredAttr),
			flagged(telemetryattrs.CacheMissUnavailablePartsAttr),
		}, "ran: a cached result was missing a part that is no longer available"},
		// Qualifiers of a reason are not reasons.
		{"remote qualifier alone", []attribute.KeyValue{flagged(telemetryattrs.CacheMissExpiredRemoteAttr)}, ""},
		{"remote lookup alone", []attribute.KeyValue{attribute.String(telemetryattrs.CacheMissRemoteLookupAttr, "queued")}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newReasonFixture(t)
			f.call("xxh3:op", "Container", "sync", "")
			span := f.span("Container.sync", "xxh3:op", executed(nil, tc.attrs...)...)
			require.Equal(t, tc.want, cacheReason(f.db, span))
		})
	}
}

func TestCacheReasonOwnReasonWinsOverNewInputs(t *testing.T) {
	f := newReasonFixture(t)
	f.call("xxh3:recv", "Directory", "directory", "")
	f.call("xxh3:op", "Container", "withDirectory", "", refArg("source", "xxh3:recv"))
	span := f.span("Container.withDirectory", "xxh3:op",
		executed([]string{"xxh3:recv"}, fresh("0"), flagged(telemetryattrs.CacheMissSawExpiredAttr))...)
	require.Equal(t, "ran: a cached result was past its freshness window", cacheReason(f.db, span))
}

func TestCacheReasonNamesTheNewInputs(t *testing.T) {
	cases := []struct {
		name  string
		build func(f *reasonFixture) (structural []string, call *callpbv1.Call)
		fresh []string
		extra []attribute.KeyValue
		want  string
	}{
		{
			name: "an argument",
			build: func(f *reasonFixture) ([]string, *callpbv1.Call) {
				return []string{"xxh3:a", "xxh3:b"}, f.call("xxh3:op", "Container", "withDirectory", "xxh3:a", refArg("source", "xxh3:b"))
			},
			fresh: []string{"1"},
			want:  "ran: argument `source` was new to the cache",
		},
		{
			name: "two arguments",
			build: func(f *reasonFixture) ([]string, *callpbv1.Call) {
				return []string{"xxh3:a", "xxh3:b"}, f.call("xxh3:op", "Container", "withDirectories", "", refArg("left", "xxh3:a"), refArg("right", "xxh3:b"))
			},
			fresh: []string{"0", "1"},
			want:  "ran: arguments `left` and `right` were new to the cache",
		},
		{
			name: "three arguments",
			build: func(f *reasonFixture) ([]string, *callpbv1.Call) {
				return []string{"xxh3:a", "xxh3:b", "xxh3:c"}, f.call("xxh3:op", "Container", "withThree", "",
					refArg("a", "xxh3:a"), refArg("b", "xxh3:b"), refArg("c", "xxh3:c"))
			},
			fresh: []string{"0", "1", "2"},
			want:  "ran: arguments `a`, `b` and `c` were new to the cache",
		},
		{
			name: "the receiver names its type",
			build: func(f *reasonFixture) ([]string, *callpbv1.Call) {
				f.call("xxh3:recv", "Directory", "directory", "")
				return []string{"xxh3:recv"}, f.call("xxh3:op", "Directory", "entries", "xxh3:recv")
			},
			fresh: []string{"0"},
			want:  "ran: the Directory it was called on was new to the cache",
		},
		{
			name: "a receiver whose call the trace lacks",
			build: func(f *reasonFixture) ([]string, *callpbv1.Call) {
				return []string{"xxh3:recv"}, f.call("xxh3:op", "Directory", "entries", "xxh3:recv")
			},
			fresh: []string{"0"},
			want:  "ran: the object it was called on was new to the cache",
		},
		{
			name: "receiver and argument",
			build: func(f *reasonFixture) ([]string, *callpbv1.Call) {
				f.call("xxh3:recv", "Container", "from", "")
				return []string{"xxh3:recv", "xxh3:b"}, f.call("xxh3:op", "Container", "withDirectory", "xxh3:recv", refArg("source", "xxh3:b"))
			},
			fresh: []string{"0", "1"},
			want:  "ran: the Container it was called on and argument `source` were new to the cache",
		},
		{
			name: "a digest-witnessed string",
			build: func(f *reasonFixture) ([]string, *callpbv1.Call) {
				return []string{"xxh3:image"}, f.call("xxh3:op", "Container", "from", "", witnessArg("address", "alpine", "xxh3:image"))
			},
			fresh: []string{"0"},
			want:  "ran: argument `address` was new to the cache",
		},
		{
			name: "an element of a list names its argument",
			build: func(f *reasonFixture) ([]string, *callpbv1.Call) {
				return []string{"xxh3:a", "xxh3:b"}, f.call("xxh3:op", "Directory", "withFiles", "", listArg("files", "xxh3:a", "xxh3:b"))
			},
			fresh: []string{"1"},
			want:  "ran: argument `files` was new to the cache",
		},
		{
			name: "a field of an object names its argument",
			build: func(f *reasonFixture) ([]string, *callpbv1.Call) {
				return []string{"xxh3:a"}, f.call("xxh3:op", "Container", "withOptions", "", objectArg("options", "source", "xxh3:a"))
			},
			fresh: []string{"0"},
			want:  "ran: argument `options` was new to the cache",
		},
		{
			name: "every element of a list is new",
			build: func(f *reasonFixture) ([]string, *callpbv1.Call) {
				return []string{"xxh3:a", "xxh3:b"}, f.call("xxh3:op", "Directory", "withFiles", "", listArg("files", "xxh3:a", "xxh3:b"))
			},
			fresh: []string{"0", "1"},
			want:  "ran: argument `files` was new to the cache",
		},
		{
			name: "one value passed twice, new at both positions",
			build: func(f *reasonFixture) ([]string, *callpbv1.Call) {
				return []string{"xxh3:a", "xxh3:a"}, f.call("xxh3:op", "Directory", "diff", "xxh3:a", refArg("other", "xxh3:a"))
			},
			fresh: []string{"0", "1"},
			want:  "ran: the object it was called on and argument `other` were new to the cache",
		},
		{
			name: "the module",
			build: func(f *reasonFixture) ([]string, *callpbv1.Call) {
				c := f.call("xxh3:op", "String", "fn", "")
				c.Module = &callpbv1.Module{CallDigest: "xxh3:mod", Name: "m"}
				return []string{"xxh3:mod"}, c
			},
			fresh: []string{"0"},
			want:  "ran: its module was new to the cache",
		},
		{
			name: "an implicit input",
			build: func(f *reasonFixture) ([]string, *callpbv1.Call) {
				c := f.call("xxh3:op", "String", "fn", "")
				c.ImplicitInputs = []*callpbv1.Argument{refArg("scope", "xxh3:s")}
				return []string{"xxh3:s"}, c
			},
			fresh: []string{"0"},
			want:  "ran: implicit input `scope` was new to the cache",
		},
		{
			name: "one value passed twice names both places",
			build: func(f *reasonFixture) ([]string, *callpbv1.Call) {
				return []string{"xxh3:a", "xxh3:a"}, f.call("xxh3:op", "Directory", "diff", "xxh3:a", refArg("other", "xxh3:a"))
			},
			fresh: []string{"0"},
			want:  "ran: the object it was called on and argument `other` were new to the cache",
		},
		{
			name: "a digest the payload does not hold stays unnamed",
			build: func(f *reasonFixture) ([]string, *callpbv1.Call) {
				return []string{"xxh3:elsewhere"}, f.call("xxh3:op", "Directory", "entries", "")
			},
			fresh: []string{"0"},
			want:  "ran: an input was new to the cache",
		},
		{
			name: "an index past the list stays unnamed",
			build: func(f *reasonFixture) ([]string, *callpbv1.Call) {
				return []string{"xxh3:a"}, f.call("xxh3:op", "Directory", "entries", "xxh3:a")
			},
			fresh: []string{"4"},
			want:  "ran: an input was new to the cache",
		},
		{
			name: "two unnamed inputs are counted",
			build: func(f *reasonFixture) ([]string, *callpbv1.Call) {
				return []string{"xxh3:x", "xxh3:y"}, f.call("xxh3:op", "Directory", "entries", "")
			},
			fresh: []string{"0", "1"},
			want:  "ran: 2 inputs were new to the cache",
		},
		{
			name: "the unknown input is new too",
			build: func(f *reasonFixture) ([]string, *callpbv1.Call) {
				return []string{"xxh3:a", "xxh3:b"}, f.call("xxh3:op", "Container", "withDirectory", "xxh3:a", refArg("source", "xxh3:b"))
			},
			extra: []attribute.KeyValue{attribute.String(telemetryattrs.CacheMissUnknownInputAttr, "1")},
			want:  "ran: argument `source` was new to the cache",
		},
		{
			name: "an input both lists name is said once",
			build: func(f *reasonFixture) ([]string, *callpbv1.Call) {
				return []string{"xxh3:a", "xxh3:b"}, f.call("xxh3:op", "Container", "withDirectory", "xxh3:a", refArg("source", "xxh3:b"))
			},
			fresh: []string{"1"},
			extra: []attribute.KeyValue{attribute.String(telemetryattrs.CacheMissUnknownInputAttr, "1")},
			want:  "ran: argument `source` was new to the cache",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newReasonFixture(t)
			structural, call := tc.build(f)
			attrs := executed(structural, tc.extra...)
			if tc.fresh != nil {
				attrs = append(attrs, fresh(tc.fresh...))
			}
			span := f.span(call.GetType().GetNamedType()+"."+call.GetField(), call.GetDigest(), attrs...)
			require.Equal(t, tc.want, cacheReason(f.db, span))
		})
	}
}

func TestCacheReasonReadsDecodedFactForms(t *testing.T) {
	// A trace read back from a service can hand the facts over as booleans and
	// numbers: each fact reads the same either way.
	f := newReasonFixture(t)
	f.call("xxh3:a", "Directory", "directory", "")
	f.call("xxh3:op", "Container", "withDirectory", "", refArg("source", "xxh3:a"))
	span := f.span("Container.withDirectory", "xxh3:op")
	set := func(name string, value any) {
		raw, err := json.Marshal(value)
		require.NoError(t, err)
		span.ExtraAttributes.SetJSON(name, raw)
	}
	set(telemetryattrs.CacheContractAttr, 1)
	set(telemetryattrs.CacheOutcomeAttr, "executed")
	set(telemetryattrs.CacheStructuralInputsAttr, []string{"xxh3:a"})
	set(telemetryattrs.CacheMissFreshInputsAttr, []int{0})
	require.Equal(t, "ran: argument `source` was new to the cache", cacheReason(f.db, span))

	set(telemetryattrs.CacheMissUnknownInputAttr, 0)
	require.Equal(t, "ran: argument `source` was new to the cache", cacheReason(f.db, span))

	set(telemetryattrs.CacheMissSawExpiredAttr, true)
	require.Equal(t, "ran: a cached result was past its freshness window", cacheReason(f.db, span))
}

func TestCacheReasonNeedsAnExecutedCallWithTheContract(t *testing.T) {
	f := newReasonFixture(t)
	f.call("xxh3:a", "Directory", "directory", "")
	f.call("xxh3:op", "Container", "withDirectory", "", refArg("source", "xxh3:a"))
	structural := []string{"xxh3:a"}
	facts := []attribute.KeyValue{fresh("0"), flagged(telemetryattrs.CacheMissSawExpiredAttr)}

	for _, outcome := range []string{
		telemetryattrs.CacheOutcomeHit,
		telemetryattrs.CacheOutcomeJoined,
		telemetryattrs.CacheOutcomeUncached,
	} {
		attrs := executed(structural, facts...)
		attrs[1] = attribute.String(telemetryattrs.CacheOutcomeAttr, outcome)
		span := f.span("not run "+outcome, "xxh3:op", attrs...)
		require.Empty(t, cacheReason(f.db, span), outcome)
	}

	// Facts under another contract version, or none, are not read.
	attrs := executed(structural, facts...)
	attrs[0] = attribute.String(telemetryattrs.CacheContractAttr, "2")
	require.Empty(t, cacheReason(f.db, f.span("other contract", "xxh3:op", attrs...)))
	require.Empty(t, cacheReason(f.db, f.span("no contract", "xxh3:op", attrs[1:]...)))

	// An executed call that recorded no reason has none to give.
	require.Empty(t, cacheReason(f.db, f.span("no facts", "xxh3:op", executed(structural)...)))
	// A span that is no call has nothing recorded.
	require.Empty(t, cacheReason(f.db, f.span("plain span", "")))
}

func TestCacheReasonLeavesOutNewInputsOfCallsKeyedToTheirScope(t *testing.T) {
	scoped := map[string][]*callpbv1.Argument{
		"client":                {implicitArg("cachePerClient", "client-1")},
		"session":               {implicitArg("cachePerSession", "session-1")},
		"call":                  {implicitArg("cachePerCall", "call-1")},
		"requested":             {implicitArg("cacheAsRequested:noCache", "client-1")},
		"client lock":           {implicitArg("cachePerClientLock:address", "lock-1")},
		"from the session":      {implicitArg("fromSessionScope", "session-1")},
		"among other implicits": {implicitArg("engineDefaultPlatform", "linux/amd64"), implicitArg("cachePerSession", "session-1")},
	}
	for name, implicit := range scoped {
		t.Run(name, func(t *testing.T) {
			f := newReasonFixture(t)
			f.call("xxh3:a", "Directory", "directory", "")
			c := f.call("xxh3:op", "Container", "withDirectory", "", refArg("source", "xxh3:a"))
			c.ImplicitInputs = implicit
			// The new input is not a reason for a call that runs for every
			// client, session or call.
			span := f.span("Container.withDirectory", "xxh3:op", executed([]string{"xxh3:a"}, fresh("0"))...)
			require.Empty(t, cacheReason(f.db, span))
			// Its own recorded reason is still its reason.
			own := f.span("Container.withDirectory", "xxh3:op",
				executed([]string{"xxh3:a"}, fresh("0"), flagged(telemetryattrs.CacheMissSawExpiredAttr))...)
			require.Equal(t, "ran: a cached result was past its freshness window", cacheReason(f.db, own))
		})
	}

	// Inputs that only look like scopes key nothing to one.
	for name, implicit := range map[string][]*callpbv1.Argument{
		"schema":           {implicitArg("cachePerSchema", "digest")},
		"an empty lock":    {implicitArg("cachePerClientLock:address", "")},
		"an empty session": {implicitArg("fromSessionScope", "")},
	} {
		t.Run("not scoped by "+name, func(t *testing.T) {
			f := newReasonFixture(t)
			f.call("xxh3:a", "Directory", "directory", "")
			c := f.call("xxh3:op", "Container", "withDirectory", "", refArg("source", "xxh3:a"))
			c.ImplicitInputs = implicit
			span := f.span("Container.withDirectory", "xxh3:op", executed([]string{"xxh3:a"}, fresh("0"))...)
			require.Equal(t, "ran: argument `source` was new to the cache", cacheReason(f.db, span))
		})
	}
}

func noLockArg(live bool) *callpbv1.Argument {
	return &callpbv1.Argument{Name: "noLock", Value: &callpbv1.Literal{Value: &callpbv1.Literal_Bool{Bool: live}}}
}

func TestCacheReasonSaysWhyAnInputFromAScopedCallWasNew(t *testing.T) {
	cases := []struct {
		name     string
		producer func(*callpbv1.Call)
		want     string
	}{
		{"per client", func(c *callpbv1.Call) {
			c.ImplicitInputs = []*callpbv1.Argument{implicitArg("cachePerClient", "client-1")}
		}, "`Workspace.resolve` runs again for every client"},
		{"per session", func(c *callpbv1.Call) {
			c.ImplicitInputs = []*callpbv1.Argument{implicitArg("cachePerSession", "session-1")}
		}, "`Workspace.resolve` runs again in every session"},
		{"per call", func(c *callpbv1.Call) {
			c.ImplicitInputs = []*callpbv1.Argument{implicitArg("cachePerCall", "call-1")}
		}, "`Workspace.resolve` runs again on every call"},
		{"requested not to cache", func(c *callpbv1.Call) {
			c.Args = []*callpbv1.Argument{{Name: "noCache", Value: &callpbv1.Literal{Value: &callpbv1.Literal_Bool{Bool: true}}}}
			c.ImplicitInputs = []*callpbv1.Argument{implicitArg("cacheAsRequested:noCache", "call-1")}
		}, "`Workspace.resolve` runs again on every call"},
		{"requested to cache", func(c *callpbv1.Call) {
			c.Args = []*callpbv1.Argument{{Name: "noCache", Value: &callpbv1.Literal{Value: &callpbv1.Literal_Bool{Bool: false}}}}
			c.ImplicitInputs = []*callpbv1.Argument{implicitArg("cacheAsRequested:noCache", "client-1")}
		}, "`Workspace.resolve` runs again for every client"},
		// A live lookup (noLock: true) keeps the input's name and gets a key of
		// its own for every call.
		{"live lookup requested to cache", func(c *callpbv1.Call) {
			c.Args = []*callpbv1.Argument{noLockArg(true)}
			c.ImplicitInputs = []*callpbv1.Argument{implicitArg("cacheAsRequested:noCache", "call-1")}
		}, "`Workspace.resolve` runs again on every call"},
		{"live lookup per client", func(c *callpbv1.Call) {
			c.Args = []*callpbv1.Argument{noLockArg(true)}
			c.ImplicitInputs = []*callpbv1.Argument{implicitArg("cachePerClient", "call-1")}
		}, "`Workspace.resolve` runs again on every call"},
		{"live lookup per client and lock", func(c *callpbv1.Call) {
			c.Args = []*callpbv1.Argument{noLockArg(true)}
			c.ImplicitInputs = []*callpbv1.Argument{implicitArg("cachePerClientLock:ref", "call-1")}
		}, "`Workspace.resolve` runs again on every call"},
		{"lookup per client and lock", func(c *callpbv1.Call) {
			c.Args = []*callpbv1.Argument{noLockArg(false)}
			c.ImplicitInputs = []*callpbv1.Argument{implicitArg("cachePerClientLock:ref", "client-1")}
		}, "`Workspace.resolve` runs again for every client"},
		{"an empty lock scope keys the call to nothing", func(c *callpbv1.Call) {
			c.ImplicitInputs = []*callpbv1.Argument{implicitArg("cachePerClientLock:ref", "")}
		}, ""},
		{"a live lookup with an empty lock scope", func(c *callpbv1.Call) {
			c.Args = []*callpbv1.Argument{noLockArg(true)}
			c.ImplicitInputs = []*callpbv1.Argument{implicitArg("cachePerClientLock:ref", "")}
		}, ""},
		{"an ordinary call says nothing more", func(c *callpbv1.Call) {}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newReasonFixture(t)
			f.call("xxh3:ws", "Workspace", "currentWorkspace", "")
			tc.producer(f.call("xxh3:dir", "Directory", "resolve", "xxh3:ws"))
			f.span("Directory.resolve", "xxh3:dir")
			f.call("xxh3:op", "Directory", "entries", "xxh3:dir")
			span := f.span("Directory.entries", "xxh3:op", executed([]string{"xxh3:dir"}, fresh("0"))...)
			want := "ran: the Directory it was called on was new to the cache"
			if tc.want != "" {
				want += ", because " + tc.want
			}
			require.Equal(t, want, cacheReason(f.db, span))
		})
	}

	t.Run("a producer that ran without a cache lookup", func(t *testing.T) {
		f := newReasonFixture(t)
		f.call("xxh3:dir", "Directory", "directory", "")
		f.span("Query.directory", "xxh3:dir",
			attribute.String(telemetryattrs.CacheContractAttr, telemetryattrs.CacheContractV1),
			attribute.String(telemetryattrs.CacheOutcomeAttr, telemetryattrs.CacheOutcomeUncached))
		f.call("xxh3:op", "Directory", "entries", "xxh3:dir")
		span := f.span("Directory.entries", "xxh3:op", executed([]string{"xxh3:dir"}, fresh("0"))...)
		require.Equal(t,
			"ran: the Directory it was called on was new to the cache, because `directory` runs again on every call",
			cacheReason(f.db, span))
	})

	t.Run("a producer the trace lacks", func(t *testing.T) {
		f := newReasonFixture(t)
		f.call("xxh3:op", "Directory", "entries", "xxh3:dir")
		span := f.span("Directory.entries", "xxh3:op", executed([]string{"xxh3:dir"}, fresh("0"))...)
		require.Equal(t, "ran: the object it was called on was new to the cache", cacheReason(f.db, span))
	})

	// The clause names the call whose digest the input has, and only when the
	// trace holds a span of it that began no later than the call it fed.
	const entries = "ran: the Directory it was called on was new to the cache"
	scopedDir := func(f *reasonFixture) {
		f.call("xxh3:ws", "Workspace", "currentWorkspace", "")
		dir := f.call("xxh3:dir", "Directory", "resolve", "xxh3:ws")
		dir.ImplicitInputs = []*callpbv1.Argument{implicitArg("cachePerClient", "client-1")}
		f.call("xxh3:op", "Directory", "entries", "xxh3:dir")
	}
	consume := func(f *reasonFixture) *dagui.Span {
		return f.span("Directory.entries", "xxh3:op", executed([]string{"xxh3:dir"}, fresh("0"))...)
	}

	t.Run("a producer with a payload but no span", func(t *testing.T) {
		f := newReasonFixture(t)
		scopedDir(f)
		require.Equal(t, entries, cacheReason(f.db, consume(f)))
	})

	t.Run("a producer that began after the call it fed", func(t *testing.T) {
		f := newReasonFixture(t)
		scopedDir(f)
		span := consume(f)
		f.span("Directory.resolve", "xxh3:dir")
		require.Equal(t, entries, cacheReason(f.db, span))
	})

	t.Run("a producer the trace holds twice", func(t *testing.T) {
		// One call made by two clients is still the one call.
		f := newReasonFixture(t)
		scopedDir(f)
		f.span("Directory.resolve", "xxh3:dir")
		f.span("Directory.resolve", "xxh3:dir")
		require.Len(t, f.db.Intervals["xxh3:dir"], 2)
		require.Equal(t, entries+", because `Workspace.resolve` runs again for every client", cacheReason(f.db, consume(f)))
	})

	t.Run("a producer of which only one span began first", func(t *testing.T) {
		f := newReasonFixture(t)
		scopedDir(f)
		f.span("Directory.resolve", "xxh3:dir")
		span := consume(f)
		f.span("Directory.resolve", "xxh3:dir")
		require.Equal(t, entries+", because `Workspace.resolve` runs again for every client", cacheReason(f.db, span))
	})

	t.Run("a scoped call that only shares the output", func(t *testing.T) {
		// The input's digest is the output of an ordinary call and of a scoped
		// one. Neither is the call the digest names, so neither is credited.
		f := newReasonFixture(t)
		f.call("xxh3:ws", "Workspace", "currentWorkspace", "")
		f.call("xxh3:ordinary", "Directory", "directory", "")
		scoped := f.call("xxh3:scoped", "Directory", "resolve", "xxh3:ws")
		scoped.ImplicitInputs = []*callpbv1.Argument{implicitArg("cachePerCall", "call-1")}
		f.span("Query.directory", "xxh3:ordinary", attribute.String(telemetry.DagOutputAttr, "xxh3:dir"))
		f.span("Directory.resolve", "xxh3:scoped", attribute.String(telemetry.DagOutputAttr, "xxh3:dir"))
		f.call("xxh3:op", "Directory", "entries", "xxh3:dir")
		require.Equal(t, "ran: the object it was called on was new to the cache", cacheReason(f.db, consume(f)))
	})
}

// Each clause names the inputs its call made, and only those.
func TestCacheReasonBindsEachCauseToTheInputsItFed(t *testing.T) {
	// scoped records a call that runs again, and the span that ran it.
	scoped := func(f *reasonFixture, dig, typ, field, scope string) {
		f.call("xxh3:r-"+dig, typ, "make", "")
		c := f.call(dig, "Secret", field, "xxh3:r-"+dig)
		c.ImplicitInputs = []*callpbv1.Argument{implicitArg(scope, "x")}
		f.span(typ+"."+field, dig)
	}
	ordinary := func(f *reasonFixture, dig string) {
		f.call(dig, "Directory", "directory", "")
		f.span("Query.directory", dig)
	}

	cases := []struct {
		name       string
		setup      func(f *reasonFixture)
		structural []string
		fresh      []string
		// list makes the call withSecrets(files: [a, b]) and not
		// withSecrets(ws, key).
		list bool
		want string
	}{
		{
			name: "one input of two came from a call that runs again",
			setup: func(f *reasonFixture) {
				ordinary(f, "xxh3:ws")
				scoped(f, "xxh3:key", "Address", "secret", "cachePerCall")
			},
			structural: []string{"xxh3:ws", "xxh3:key"},
			fresh:      []string{"0", "1"},
			want: "ran: arguments `ws` and `key` were new to the cache; " +
				"argument `key` came from `Address.secret`, which runs again on every call",
		},
		{
			name: "every input came from the same call",
			setup: func(f *reasonFixture) {
				scoped(f, "xxh3:ws", "Address", "secret", "cachePerCall")
				scoped(f, "xxh3:key", "Address", "secret", "cachePerCall")
			},
			structural: []string{"xxh3:ws", "xxh3:key"},
			fresh:      []string{"0", "1"},
			want:       "ran: arguments `ws` and `key` were new to the cache, because `Address.secret` runs again on every call",
		},
		{
			name: "each input came from a different call",
			setup: func(f *reasonFixture) {
				scoped(f, "xxh3:ws", "Host", "directory", "cachePerClient")
				scoped(f, "xxh3:key", "Address", "secret", "cachePerCall")
			},
			structural: []string{"xxh3:ws", "xxh3:key"},
			fresh:      []string{"0", "1"},
			want: "ran: arguments `ws` and `key` were new to the cache; " +
				"argument `ws` came from `Host.directory`, which runs again for every client; " +
				"argument `key` came from `Address.secret`, which runs again on every call",
		},
		{
			name: "an input that is not placed is not credited to the call",
			setup: func(f *reasonFixture) {
				scoped(f, "xxh3:key", "Address", "secret", "cachePerCall")
			},
			structural: []string{"xxh3:key", "xxh3:elsewhere"},
			fresh:      []string{"0", "1"},
			want: "ran: argument `key` and an input were new to the cache; " +
				"argument `key` came from `Address.secret`, which runs again on every call",
		},
		{
			name: "a list whose elements came from different calls",
			setup: func(f *reasonFixture) {
				ordinary(f, "xxh3:a")
				scoped(f, "xxh3:b", "Address", "secret", "cachePerCall")
			},
			structural: []string{"xxh3:a", "xxh3:b"},
			fresh:      []string{"0", "1"},
			list:       true,
			want:       "ran: argument `files` was new to the cache",
		},
		{
			name: "a list whose elements came from two calls that run again",
			setup: func(f *reasonFixture) {
				scoped(f, "xxh3:a", "Host", "directory", "cachePerClient")
				scoped(f, "xxh3:b", "Address", "secret", "cachePerCall")
			},
			structural: []string{"xxh3:a", "xxh3:b"},
			fresh:      []string{"0", "1"},
			list:       true,
			want:       "ran: argument `files` was new to the cache",
		},
		{
			name: "a list whose elements came from the same call",
			setup: func(f *reasonFixture) {
				scoped(f, "xxh3:a", "Address", "secret", "cachePerCall")
				scoped(f, "xxh3:b", "Address", "secret", "cachePerCall")
			},
			structural: []string{"xxh3:a", "xxh3:b"},
			fresh:      []string{"0", "1"},
			list:       true,
			want:       "ran: argument `files` was new to the cache, because `Address.secret` runs again on every call",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newReasonFixture(t)
			tc.setup(f)
			args := []*callpbv1.Argument{refArg("ws", "xxh3:ws"), refArg("key", "xxh3:key")}
			if tc.list {
				args = []*callpbv1.Argument{listArg("files", "xxh3:a", "xxh3:b")}
			}
			f.call("xxh3:op", "Container", "withSecrets", "", args...)
			span := f.span("Container.withSecrets", "xxh3:op", executed(tc.structural, fresh(tc.fresh...))...)
			require.Equal(t, tc.want, cacheReason(f.db, span))
		})
	}
}

func TestRenderCacheReasonShowsFromTheLevelCompletedRowsShow(t *testing.T) {
	f := newReasonFixture(t)
	f.call("xxh3:a", "Directory", "directory", "")
	f.call("xxh3:op", "Container", "withDirectory", "", refArg("source", "xxh3:a"))
	reason := f.span("Container.withDirectory", "xxh3:op", executed([]string{"xxh3:a"}, fresh("0"))...)
	plain := f.span("Container.sync", "xxh3:op", executed([]string{"xxh3:a"})...)

	render := func(verbosity int, span *dagui.Span) string {
		var buf strings.Builder
		out := termenv.NewOutput(&buf, termenv.WithProfile(termenv.Ascii))
		newRenderer(f.db, -1, dagui.FrontendOpts{Verbosity: verbosity}, true).renderCacheReason(out, span)
		return buf.String()
	}
	require.Empty(t, render(dagui.HideCompletedVerbosity, reason), "hidden below the level that shows completed rows")
	require.Equal(t, " ◆ ran: argument `source` was new to the cache", render(dagui.ShowCompletedVerbosity, reason))
	require.Equal(t, " ◆ ran: argument `source` was new to the cache", render(dagui.ShowSpammyVerbosity, reason))
	require.Empty(t, render(dagui.ShowCompletedVerbosity, plain), "a call with no reason prints nothing")
}

// plainRows renders the spans through the plain frontend at a verbosity and
// returns the lines it printed.
func plainRows(t *testing.T, verbosity int, spans ...sdktrace.ReadOnlySpan) []string {
	t.Helper()
	var out strings.Builder
	fe := NewPlain(&out).(*frontendPlain)
	t.Cleanup(fe.ticker.Stop)
	fe.FrontendOpts.Verbosity = verbosity
	require.NoError(t, fe.SpanExporter().ExportSpans(context.Background(), spans))
	fe.render()
	return strings.Split(ansi.Strip(strings.TrimSpace(out.String())), "\n")
}

// rowSpan is a finished span for a row test: span 1 is the root and the others
// hang from the span their parent names.
func rowSpan(id, parent int, name string, attrs ...attribute.KeyValue) sdktrace.ReadOnlySpan {
	start := time.Unix(100, 0)
	stub := tracetest.SpanStub{
		Name: name,
		SpanContext: trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: trace.TraceID{1}, SpanID: trace.SpanID{byte(id)},
		}),
		StartTime:  start.Add(time.Duration(id) * time.Millisecond),
		EndTime:    start.Add(time.Second),
		Attributes: attrs,
	}
	if parent != 0 {
		stub.Parent = trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: trace.TraceID{1}, SpanID: trace.SpanID{byte(parent)},
		})
	}
	return stub.Snapshot()
}

// rowTrace is a root with two calls under it, the first with the engine's facts
// that it ran because its input was new, or without them.
func rowTrace(withFacts bool) []sdktrace.ReadOnlySpan {
	facts := executed([]string{"xxh3:a"})
	if withFacts {
		facts = append(facts, fresh("0"))
	}
	return []sdktrace.ReadOnlySpan{
		rowSpan(1, 0, "root"),
		rowSpan(2, 1, "first call", append([]attribute.KeyValue{attribute.String(telemetry.DagDigestAttr, "xxh3:first")}, facts...)...),
		rowSpan(3, 1, "second call", append([]attribute.KeyValue{attribute.String(telemetry.DagDigestAttr, "xxh3:second")}, executed([]string{"xxh3:a"})...)...),
	}
}

func TestPlainRowsEndWithTheReasonAndGainNoLines(t *testing.T) {
	without := plainRows(t, dagui.ShowCompletedVerbosity, rowTrace(false)...)
	with := plainRows(t, dagui.ShowCompletedVerbosity, rowTrace(true)...)
	require.Len(t, with, len(without), "a reason adds no row:\n%s", strings.Join(with, "\n"))

	var reasons []string
	for _, row := range with {
		if strings.Contains(row, "ran:") {
			reasons = append(reasons, row)
		}
	}
	require.Len(t, reasons, 1, "only the call that has a reason prints one:\n%s", strings.Join(with, "\n"))
	require.Contains(t, reasons[0], "first call")
	require.True(t, strings.HasSuffix(reasons[0], " "+Diamond+" ran: an input was new to the cache"), reasons[0])
	for _, row := range without {
		require.NotContains(t, row, "ran:")
	}

	// Below the level completed rows show at, the line is not printed.
	for _, row := range plainRows(t, dagui.HideCompletedVerbosity, rowTrace(true)...) {
		require.NotContains(t, row, "ran:")
	}
}

// prettyRows renders the spans through the pretty frontend, wide enough that no
// row wraps, and returns the lines of the frame.
func prettyRows(t *testing.T, verbosity int, spans ...sdktrace.ReadOnlySpan) []string {
	t.Helper()
	db := dagui.NewDB()
	require.NoError(t, db.ExportSpans(context.Background(), spans))
	rootID := prettyTestSpanID(1)
	db.SetPrimarySpan(rootID)

	fe := newWithTerminal(io.Discard, db, tuist.NewHeadlessTerminal(300, 30))
	fe.FrontendOpts.Verbosity = verbosity
	fe.FrontendOpts.GCThreshold = time.Hour
	fe.FrontendOpts.SpanExpanded = map[dagui.SpanID]bool{rootID: true}
	fe.recalculateViewLocked()
	return strings.Split(ansi.Strip(strings.Join(fe.tui.Frame(), "\n")), "\n")
}

func TestPrettyRowsEndWithTheReasonAndGainNoLines(t *testing.T) {
	without := prettyRows(t, dagui.ShowCompletedVerbosity, rowTrace(false)...)
	with := prettyRows(t, dagui.ShowCompletedVerbosity, rowTrace(true)...)
	require.Len(t, with, len(without), "a reason adds no row:\n%s", strings.Join(with, "\n"))

	var reasons []string
	for _, row := range with {
		if strings.Contains(row, "ran:") {
			reasons = append(reasons, row)
		}
	}
	require.Len(t, reasons, 1, "only the call that has a reason prints one:\n%s", strings.Join(with, "\n"))
	require.Contains(t, reasons[0], "first call")
	require.True(t, strings.HasSuffix(strings.TrimRight(reasons[0], " "), " "+Diamond+" ran: an input was new to the cache"), reasons[0])
	for _, row := range without {
		require.NotContains(t, row, "ran:")
	}

	// Below the level completed rows show at, the line is not printed.
	for _, row := range prettyRows(t, dagui.HideCompletedVerbosity, rowTrace(true)...) {
		require.NotContains(t, row, "ran:")
	}
}
