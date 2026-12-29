package core

import (
	"context"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/call/callpbv1"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/telemetryattrs"
	telemetry "github.com/dagger/otel-go"
)

type callExtrasTestObject struct{ Name string }

func (*callExtrasTestObject) Type() *ast.Type {
	return &ast.Type{NamedType: "CallExtrasTestObject", NonNull: true}
}

type callExtrasTestKey struct{ Key string }

type callExtrasTestPair struct {
	Other dagql.ID[*callExtrasTestObject]
}

// A call that returned the entry of another call reports the extra digests of
// its own request, on whichever span reports it. With the span's other facts of
// the call, they are the call that the span encodes, for the remote cache to keep.
func TestACallThatReturnedAnotherEntryReportsItsExtraDigests(t *testing.T) {
	t.Parallel()

	type object = dagql.ObjectResult[*callExtrasTestObject]
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSpanProcessor(sr))
	ctx, srv := declineReuseTestServer(t)
	ctx, root := tp.Tracer("call-extras-test").Start(ctx, "root")
	defer root.End()
	srv.Around(AroundFunc)
	srv.InstallObject(dagql.NewClass[*callExtrasTestObject](srv))

	content := func(key string) digest.Digest { return digest.FromString(key[:1]) }
	withContent := func(req *dagql.CallRequest, key string) {
		req.ExtraDigests = append(req.ExtraDigests, call.ExtraDigest{Label: call.ExtraDigestLabelContent, Digest: content(key)})
	}
	dagql.Fields[*Query]{
		// The calls of two keys with one first letter have one content.
		dagql.NodeFuncWithDynamicInputs("made", func(ctx context.Context, _ dagql.ObjectResult[*Query], args callExtrasTestKey) (object, error) {
			return dagql.NewObjectResultForCurrentCall(ctx, srv, &callExtrasTestObject{Name: args.Key})
		}, func(_ context.Context, _ dagql.ObjectResult[*Query], args callExtrasTestKey, req *dagql.CallRequest) error {
			withContent(req, args.Key)
			return nil
		}),
	}.Install(srv)

	// Each of these returns its receiver's entry, but own, which makes one.
	receiver := func(ctx context.Context, self object, _ struct{}) (object, error) { return self, nil }
	hidden := dagql.NodeFunc("unlisted", receiver)
	hidden.Spec.NoTelemetry = true
	dagql.Fields[*callExtrasTestObject]{
		dagql.NodeFunc("again", receiver),
		dagql.NodeFunc("skipped", receiver),
		hidden,
		dagql.NodeFunc("paired", func(ctx context.Context, self object, _ callExtrasTestPair) (object, error) {
			return self, nil
		}),
		dagql.NodeFunc("given", func(ctx context.Context, self object, _ callExtrasTestKey) (object, error) {
			return self, nil
		}),
		dagql.NodeFunc("own", func(ctx context.Context, self object, _ struct{}) (object, error) {
			return dagql.NewObjectResultForCurrentCall(ctx, srv, &callExtrasTestObject{Name: "own"})
		}),
		dagql.NodeFunc("uncached", receiver).DoNotCache("test"),
		dagql.NodeFunc("declines", func(ctx context.Context, self object, _ struct{}) (object, error) {
			dagql.DeclineReuse(ctx)
			return self, nil
		}),
		dagql.NodeFunc("mine", receiver).WithInput(dagql.PerSessionInput),
		dagql.NodeFuncWithDynamicInputs("mineByContent", func(ctx context.Context, self object, _ callExtrasTestKey) (object, error) {
			return self, nil
		}, func(_ context.Context, _ object, args callExtrasTestKey, req *dagql.CallRequest) error {
			withContent(req, args.Key)
			return nil
		}).WithInput(dagql.PerSessionInput),
	}.Install(srv)

	// values are the Vs of the results so far, by their recipe digests.
	values := map[string]string{}
	// selects makes one call and returns what its span reports.
	selects := func(ctx context.Context, parent dagql.AnyObjectResult, field string, args ...dagql.NamedInput) (object, map[attribute.Key]attribute.Value) {
		t.Helper()
		before := len(sr.Ended())
		var res object
		require.NoError(t, srv.Select(ctx, parent, &res, dagql.Selector{Field: field, Args: args}))
		frame, err := res.ResultCall()
		require.NoError(t, err)
		recipe, err := frame.RecipeDigest(ctx)
		require.NoError(t, err)
		value, err := dagql.ValueDigest(ctx, res)
		require.NoError(t, err)
		values[recipe.String()] = value.String()
		// The call's own span is the one that reports its cache decision. The
		// others that the cache makes under it time its work.
		var reports []map[attribute.Key]attribute.Value
		for _, span := range sr.Ended()[before:] {
			attrs := map[attribute.Key]attribute.Value{}
			for _, kv := range span.Attributes() {
				attrs[kv.Key] = kv.Value
			}
			if _, ok := attrs[telemetryattrs.CacheContractAttr]; ok {
				reports = append(reports, attrs)
			}
		}
		require.Len(t, reports, 1, "%s is reported on one span", field)
		return res, reports[0]
	}
	key := func(key string) dagql.NamedInput { return dagql.NamedInput{Name: "key", Value: dagql.String(key)} }
	extrasOf := func(attrs map[attribute.Key]attribute.Value) []call.ExtraDigest {
		t.Helper()
		payload, ok := attrs[telemetryattrs.CallExtrasAttr]
		require.True(t, ok, "the span has the call's extra digests")
		extras, err := protocol.DecodeCallExtras(payload.AsString())
		require.NoError(t, err)
		return append([]call.ExtraDigest{}, extras...)
	}
	// keptAsEncoded checks that the span's facts are of the call that the span
	// encodes.
	keptAsEncoded := func(attrs map[attribute.Key]attribute.Value) {
		t.Helper()
		var encoded callpbv1.Call
		require.NoError(t, encoded.Decode(attrs[telemetry.DagCallAttr].AsString()))
		require.Equal(t, encoded.Digest, attrs[telemetry.DagDigestAttr].AsString())
		require.NotEmpty(t, attrs[telemetryattrs.CacheSelfDigestAttr].AsString())
		// In order: a call's term hashes its inputs in the order it has them, the
		// receiver and then the arguments. The encoded call has their recipe
		// digests, and the term has their Vs.
		inputs := []string{}
		if encoded.ReceiverDigest != "" {
			inputs = append(inputs, values[encoded.ReceiverDigest])
		}
		for _, arg := range encoded.Args {
			if dig := arg.Value.GetCallDigest(); dig != "" {
				inputs = append(inputs, values[dig])
			}
		}
		require.Equal(t, inputs, append([]string{}, attrs[telemetryattrs.CacheStructuralInputsAttr].AsStringSlice()...))
		extras := []call.ExtraDigest{}
		for _, extra := range encoded.ExtraDigests {
			extras = append(extras, call.ExtraDigest{Digest: digest.Digest(extra.Digest), Label: extra.Label})
		}
		require.Equal(t, extras, extrasOf(attrs))
	}

	first, attrs := selects(ctx, srv.Root(), "made", key("a1"))
	require.NotContains(t, attrs, attribute.Key(telemetryattrs.CallExtrasAttr), "a call that made its entry")

	// A hit by content on another call's entry.
	second, attrs := selects(ctx, srv.Root(), "made", key("a2"))
	require.Equal(t, "a1", second.Self().Name)
	require.Equal(t, "hit", attrs[telemetryattrs.CacheOutcomeAttr].AsString())
	require.Equal(t, []call.ExtraDigest{{Label: call.ExtraDigestLabelContent, Digest: content("a2")}}, extrasOf(attrs))
	keptAsEncoded(attrs)

	// A call that ran and returned another call's entry, with no extra digest.
	_, attrs = selects(ctx, first, "again")
	require.Equal(t, "executed", attrs[telemetryattrs.CacheOutcomeAttr].AsString())
	require.Equal(t, "[]", attrs[telemetryattrs.CallExtrasAttr].AsString())
	keptAsEncoded(attrs)

	// A call with two inputs, its receiver and then its argument.
	other, _ := selects(ctx, srv.Root(), "made", key("c1"))
	otherID, err := other.ID()
	require.NoError(t, err)
	_, attrs = selects(ctx, first, "paired", dagql.NamedInput{Name: "other", Value: dagql.NewID[*callExtrasTestObject](otherID)})
	inputs := attrs[telemetryattrs.CacheStructuralInputsAttr].AsStringSlice()
	require.Len(t, inputs, 2)
	require.NotEqual(t, inputs[0], inputs[1])
	require.NotContains(t, values, inputs[0], "each is a run, which its recipe digest doesn't name")
	keptAsEncoded(attrs)

	// Another session can match a session's call by its content digest.
	_, attrs = selects(ctx, first, "mineByContent", key("b"))
	require.Equal(t, content("b"), extrasOf(attrs)[0].Digest)
	keptAsEncoded(attrs)

	// Spans that carry no encoded call: a hidden call's, the one of a call that
	// shows no span of its own, and one whose encoded call is too large.
	_, attrs = selects(dagql.WithSkip(ctx), first, "skipped")
	require.Contains(t, attrs, attribute.Key(telemetryattrs.CacheRecipeAttr))
	require.NotContains(t, attrs, attribute.Key(telemetry.DagCallAttr))
	require.Empty(t, extrasOf(attrs))
	_, attrs = selects(ctx, first, "unlisted")
	require.NotContains(t, attrs, attribute.Key(telemetry.DagCallAttr))
	require.Empty(t, extrasOf(attrs))
	_, attrs = selects(ctx, first, "given", key(strings.Repeat("x", maxSpanCallPayloadBytes)))
	require.NotContains(t, attrs, attribute.Key(telemetry.DagCallAttr))
	require.Empty(t, extrasOf(attrs))

	// Nothing is kept of these, though all but own return another call's entry.
	for _, field := range []string{"own", "uncached", "declines", "mine"} {
		res, attrs := selects(ctx, first, field)
		require.Equal(t, field == "own", res.Self().Name == "own", field)
		require.NotContains(t, attrs, attribute.Key(telemetryattrs.CallExtrasAttr), field)
		require.Contains(t, attrs, attribute.Key(telemetry.DagOutputAttr), field)
		require.Equal(t, field == "own", attrs[telemetry.DagOutputAttr] == attrs[telemetry.DagDigestAttr], field)
	}
}
