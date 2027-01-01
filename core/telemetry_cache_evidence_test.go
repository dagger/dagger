package core

// Cache-evidence stamping tests for the seam core owns: carrier allocation
// gating (initCacheEvidence), the carrier→attribute mapping
// (appendCacheEvidenceAttrs), and the AroundFunc lifecycle end-to-end against an
// in-memory SDK tracer — mirroring otelprof_services_test.go's discipline.
// Carrier POPULATION is dagql's seam and is tested there; these tests never
// re-test it.

import (
	"context"
	"maps"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	telemetry "github.com/dagger/otel-go"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"gotest.tools/v3/assert"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	enginetelemetry "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
)

func evidenceTestFrame(field string) *dagql.ResultCall {
	return &dagql.ResultCall{
		Kind:  dagql.ResultCallKindField,
		Type:  dagql.NewResultCallType(dagql.Int(0).Type()),
		Field: field,
	}
}

func evidenceTestRecordingSpan(t *testing.T) (*tracetest.SpanRecorder, trace.Span) {
	t.Helper()
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(sr),
	)
	_, span := tp.Tracer("cache-evidence-test").Start(context.Background(), "test-span")
	return sr, span
}

func evidenceTestEndedAttrs(t *testing.T, sr *tracetest.SpanRecorder, span trace.Span) []attribute.KeyValue {
	t.Helper()
	span.End()
	ended := sr.Ended()
	assert.Assert(t, len(ended) > 0)
	return ended[len(ended)-1].Attributes()
}

// evidenceTestCacheAttrs filters to the dagger.io/cache.* attributes, asserting
// the contract's wire-type rule as it goes: every contract attribute is an
// OTel STRING value except the structural-input list, which must be a native
// STRINGSLICE (collected via evidenceTestStructuralInputs) — actual value
// types, not merely Emit() text that happens to match.
func evidenceTestCacheAttrs(t *testing.T, kvs []attribute.KeyValue) map[string]string {
	t.Helper()
	cacheAttrs := map[string]string{}
	for _, kv := range kvs {
		k := string(kv.Key)
		if !strings.HasPrefix(k, "dagger.io/cache.") {
			continue
		}
		switch k {
		case telemetryattrs.CacheStructuralInputsAttr, telemetryattrs.CacheDepsAttr, telemetryattrs.CachePartsAttr,
			telemetryattrs.CacheMissFreshInputsAttr, telemetryattrs.CacheHitWaitsAttr:
			// The contract's native string slices (checked separately via
			// evidenceTestStructuralInputs and evidenceTestStringSlice).
			assert.Equal(t, attribute.STRINGSLICE, kv.Value.Type(), "contract attribute %s must be STRINGSLICE-typed", k)
			continue
		}
		assert.Equal(t, attribute.STRING, kv.Value.Type(), "contract attribute %s must be STRING-typed", k)
		cacheAttrs[k] = kv.Value.AsString()
	}
	return cacheAttrs
}

// evidenceTestStructuralInputs extracts the native structural-input slice:
// (values, present). Present-and-empty and absent are distinct recorded facts.
func evidenceTestStructuralInputs(t *testing.T, kvs []attribute.KeyValue) ([]string, bool) {
	t.Helper()
	for _, kv := range kvs {
		if string(kv.Key) != telemetryattrs.CacheStructuralInputsAttr {
			continue
		}
		assert.Equal(t, attribute.STRINGSLICE, kv.Value.Type())
		return kv.Value.AsStringSlice(), true
	}
	return nil, false
}

// evidenceTestStringSlice extracts a native string-slice attribute: (values,
// present).
func evidenceTestStringSlice(kvs []attribute.KeyValue, key string) ([]string, bool) {
	for _, kv := range kvs {
		if string(kv.Key) == key {
			return kv.Value.AsStringSlice(), true
		}
	}
	return nil, false
}

func TestInitCacheEvidenceGates(t *testing.T) {
	t.Parallel()

	// Recording span + reported call: armed.
	_, span := evidenceTestRecordingSpan(t)
	req := &dagql.CallRequest{ResultCall: evidenceTestFrame("ordinary"), CacheReported: true}
	initCacheEvidence(span, req)
	assert.Assert(t, req.CacheEvidence != nil)
	assert.Equal(t, -1, req.CacheEvidence.MissUnknownInputIndex)

	// A call telemetry doesn't report, such as a ProfileSkip-classified one,
	// which AroundFunc leaves unreported: never armed.
	skipReq := &dagql.CallRequest{ResultCall: evidenceTestFrame("skipped")}
	skipReq.ResultCall.ProfileSkip = true
	initCacheEvidence(span, skipReq)
	assert.Assert(t, skipReq.CacheEvidence == nil)

	// Non-recording span: never armed.
	_, noopSpan := tracenoop.NewTracerProvider().Tracer("t").Start(context.Background(), "noop")
	noopReq := &dagql.CallRequest{ResultCall: evidenceTestFrame("nonrecording"), CacheReported: true}
	initCacheEvidence(noopSpan, noopReq)
	assert.Assert(t, noopReq.CacheEvidence == nil)

	// Degenerate inputs: no panic, no arming.
	initCacheEvidence(nil, req)
	initCacheEvidence(span, nil)
	initCacheEvidence(span, &dagql.CallRequest{})
}

func TestRecordCacheEvidenceMappingHit(t *testing.T) {
	t.Parallel()
	sr, span := evidenceTestRecordingSpan(t)

	selfDig := digest.FromString("evidence-map-self")
	pairDig := digest.FromString("evidence-map-pair")
	inputA := digest.FromString("evidence-map-input-a")
	inputB := digest.FromString("evidence-map-input-b")
	contentDig := digest.FromString("evidence-map-content")

	resFrame := evidenceTestFrame("producer")
	resFrame.ExtraDigests = []call.ExtraDigest{{Label: call.ExtraDigestLabelContent, Digest: contentDig}}
	res, err := dagql.NewResultForCall(dagql.NewInt(1), resFrame)
	assert.NilError(t, err)

	span.SetAttributes(appendCacheEvidenceAttrs(context.Background(), nil, &dagql.CacheDecision{
		Outcome:               dagql.CacheOutcomeHit,
		HitRoute:              dagql.CacheHitRouteStructural,
		MissUnknownInputIndex: -1,
		SelfDigest:            selfDig,
		StructuralInputs:      []digest.Digest{inputA, inputB},
		PairingDigest:         pairDig,
	}, res)...)

	ended := evidenceTestEndedAttrs(t, sr, span)
	got := evidenceTestCacheAttrs(t, ended)
	assert.DeepEqual(t, got, map[string]string{
		telemetryattrs.CacheContractAttr:            telemetryattrs.CacheContractV1,
		telemetryattrs.CacheOutcomeAttr:             "hit",
		telemetryattrs.CacheHitRouteAttr:            "structural",
		telemetryattrs.CacheSelfDigestAttr:          selfDig.String(),
		telemetryattrs.CachePairingDigestAttr:       pairDig.String(),
		telemetryattrs.CacheOutputContentDigestAttr: contentDig.String(),
		telemetryattrs.CacheTypeAttr:                "Int",
	})
	inputs, present := evidenceTestStructuralInputs(t, ended)
	assert.Assert(t, present)
	// Exact values in exact order — the miss unknown-input index points here.
	assert.DeepEqual(t, inputs, []string{inputA.String(), inputB.String()})
}

// A call span names its K where that isn't its recipe digest.
func TestRecordCacheEvidenceMappingCallKey(t *testing.T) {
	t.Parallel()
	key := digest.FromString("evidence-map-call-key")
	for _, named := range []bool{true, false} {
		sr, span := evidenceTestRecordingSpan(t)
		ev := &dagql.CacheDecision{Outcome: dagql.CacheOutcomeExecuted, MissUnknownInputIndex: -1}
		if named {
			ev.CallKey = key
		}
		span.SetAttributes(appendCacheEvidenceAttrs(context.Background(), nil, ev, nil)...)
		got := evidenceTestCacheAttrs(t, evidenceTestEndedAttrs(t, sr, span))
		if named {
			assert.Equal(t, key.String(), got[telemetryattrs.CacheCallKeyAttr])
		} else {
			_, present := got[telemetryattrs.CacheCallKeyAttr]
			assert.Assert(t, !present)
		}
	}
}

// A call span names its caller's recipe digest when the call has one, and
// carries no caller attribute when it has none.
func TestRecordCacheEvidenceMappingCaller(t *testing.T) {
	t.Parallel()
	caller := digest.FromString("evidence-map-caller")
	for _, named := range []bool{true, false} {
		sr, span := evidenceTestRecordingSpan(t)
		ev := &dagql.CacheDecision{Outcome: dagql.CacheOutcomeExecuted, MissUnknownInputIndex: -1}
		if named {
			ev.Caller = caller
		}
		span.SetAttributes(appendCacheEvidenceAttrs(context.Background(), nil, ev, nil)...)
		got := evidenceTestCacheAttrs(t, evidenceTestEndedAttrs(t, sr, span))
		if named {
			assert.Equal(t, caller.String(), got[telemetryattrs.CacheCallerAttr])
		} else {
			_, present := got[telemetryattrs.CacheCallerAttr]
			assert.Assert(t, !present)
		}
	}
}

func TestRecordCacheEvidenceMappingExecutedMissFacts(t *testing.T) {
	t.Parallel()
	sr, span := evidenceTestRecordingSpan(t)

	selfDig := digest.FromString("evidence-miss-self")
	span.SetAttributes(appendCacheEvidenceAttrs(context.Background(), nil, &dagql.CacheDecision{
		Outcome:                    dagql.CacheOutcomeExecuted,
		MissIncompatibleCandidates: true,
		MissUnavailableParts:       true,
		MissSawExpired:             true,
		MissUnknownInputIndex:      2,
		SelfDigest:                 selfDig,
		StructuralInputs:           nil,
		PairingDigest:              selfDig,
	}, nil)...)

	ended := evidenceTestEndedAttrs(t, sr, span)
	got := evidenceTestCacheAttrs(t, ended)
	assert.DeepEqual(t, got, map[string]string{
		telemetryattrs.CacheContractAttr:                   telemetryattrs.CacheContractV1,
		telemetryattrs.CacheOutcomeAttr:                    "executed",
		telemetryattrs.CacheMissIncompatibleCandidatesAttr: "true",
		telemetryattrs.CacheMissUnavailablePartsAttr:       "true",
		telemetryattrs.CacheMissSawExpiredAttr:             "true",
		telemetryattrs.CacheMissUnknownInputAttr:           "2",
		telemetryattrs.CacheSelfDigestAttr:                 selfDig.String(),
		telemetryattrs.CachePairingDigestAttr:              selfDig.String(),
	})
	inputs, present := evidenceTestStructuralInputs(t, ended)
	assert.Assert(t, present)
	assert.Equal(t, 0, len(inputs), "a nil carrier list records a present-and-empty slice")
}

func TestRecordCacheEvidenceMappingJoinedStampsNoMissFacts(t *testing.T) {
	t.Parallel()
	sr, span := evidenceTestRecordingSpan(t)

	selfDig := digest.FromString("evidence-joined-self")
	span.SetAttributes(appendCacheEvidenceAttrs(context.Background(), nil, &dagql.CacheDecision{
		Outcome: dagql.CacheOutcomeJoined,
		// Populated by the joiner's pre-join lookup probe; must not stamp.
		MissIncompatibleCandidates: true,
		MissSawExpired:             true,
		MissUnknownInputIndex:      0,
		SelfDigest:                 selfDig,
		PairingDigest:              selfDig,
	}, nil)...)

	ended := evidenceTestEndedAttrs(t, sr, span)
	got := evidenceTestCacheAttrs(t, ended)
	assert.DeepEqual(t, got, map[string]string{
		telemetryattrs.CacheContractAttr:      telemetryattrs.CacheContractV1,
		telemetryattrs.CacheOutcomeAttr:       "joined",
		telemetryattrs.CacheSelfDigestAttr:    selfDig.String(),
		telemetryattrs.CachePairingDigestAttr: selfDig.String(),
	})
	inputs, present := evidenceTestStructuralInputs(t, ended)
	assert.Assert(t, present)
	assert.Equal(t, 0, len(inputs))
}

// A hit on a value from the remote cache says so, with the merge's commit
// time, route and number, and that it was the record's first use, beside
// the lookup's own time. A hit that only a digest that only finds results
// reached says that too.
func TestRecordCacheEvidenceMappingRemoteHit(t *testing.T) {
	t.Parallel()
	sr, span := evidenceTestRecordingSpan(t)

	selfDig := digest.FromString("evidence-remote-self")
	span.SetAttributes(appendCacheEvidenceAttrs(context.Background(), nil, &dagql.CacheDecision{
		Outcome:               dagql.CacheOutcomeHit,
		HitRoute:              dagql.CacheHitRouteDigest,
		HitFoundOnly:          true,
		HitRemote:             true,
		HitMergedAtUnixNano:   1760000000123456789,
		HitMergedRoute:        dagql.MergeRouteDeferred,
		HitMerge:              42,
		HitFirstUse:           true,
		LookupAtUnixNano:      1760000000987654321,
		MissUnknownInputIndex: -1,
		SelfDigest:            selfDig,
		PairingDigest:         selfDig,
	}, nil)...)

	got := evidenceTestCacheAttrs(t, evidenceTestEndedAttrs(t, sr, span))
	assert.DeepEqual(t, got, map[string]string{
		telemetryattrs.CacheContractAttr:       telemetryattrs.CacheContractV1,
		telemetryattrs.CacheOutcomeAttr:        "hit",
		telemetryattrs.CacheHitRouteAttr:       "digest",
		telemetryattrs.CacheHitFoundOnlyAttr:   "true",
		telemetryattrs.CacheHitRemoteAttr:      "true",
		telemetryattrs.CacheHitMergedAtAttr:    "1760000000123456789",
		telemetryattrs.CacheHitMergedRouteAttr: "deferred",
		telemetryattrs.CacheHitMergeAttr:       "42",
		telemetryattrs.CacheHitFirstUseAttr:    "true",
		telemetryattrs.CacheLookupAtAttr:       "1760000000987654321",
		telemetryattrs.CacheSelfDigestAttr:     selfDig.String(),
		telemetryattrs.CachePairingDigestAttr:  selfDig.String(),
	})
}

// A call of a module function whose record the cache could keep only by
// evicting plans says how many it evicted. A call that evicted none does not
// say so.
func TestRecordCacheEvidenceMappingReadPlansEvicted(t *testing.T) {
	t.Parallel()
	selfDig := digest.FromString("evidence-read-plans-evicted-self")
	for _, tc := range []struct {
		name     string
		outcome  dagql.CacheOutcome
		route    dagql.CacheHitRoute
		evicted  int
		expected map[string]string
	}{
		{
			name:    "a call that ran evicted a plan",
			outcome: dagql.CacheOutcomeExecuted,
			evicted: 1,
			expected: map[string]string{
				telemetryattrs.CacheReadPlansEvictedAttr: "1",
			},
		},
		{
			name:    "a call answered by a record evicted several",
			outcome: dagql.CacheOutcomeHit,
			route:   dagql.CacheHitRouteReadRecord,
			evicted: 3,
			expected: map[string]string{
				telemetryattrs.CacheHitRouteAttr:         "read-record",
				telemetryattrs.CacheReadPlansEvictedAttr: "3",
			},
		},
		{
			name:    "none evicted",
			outcome: dagql.CacheOutcomeExecuted,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sr, span := evidenceTestRecordingSpan(t)
			span.SetAttributes(appendCacheEvidenceAttrs(context.Background(), nil, &dagql.CacheDecision{
				Outcome:               tc.outcome,
				HitRoute:              tc.route,
				ReadPlansEvicted:      tc.evicted,
				MissUnknownInputIndex: -1,
				SelfDigest:            selfDig,
				PairingDigest:         selfDig,
			}, nil)...)

			got := evidenceTestCacheAttrs(t, evidenceTestEndedAttrs(t, sr, span))
			want := map[string]string{
				telemetryattrs.CacheContractAttr:      telemetryattrs.CacheContractV1,
				telemetryattrs.CacheOutcomeAttr:       string(tc.outcome),
				telemetryattrs.CacheSelfDigestAttr:    selfDig.String(),
				telemetryattrs.CachePairingDigestAttr: selfDig.String(),
			}
			maps.Copy(want, tc.expected)
			assert.DeepEqual(t, got, want)
		})
	}
}

// A call of a module function that checked plans of what the function read at
// other commits says how many it made again and how many steps those made,
// whether a record answered it or the function ran, and how many of those a
// manifest digest answered without a result.
func TestRecordCacheEvidenceMappingReadPlansChecked(t *testing.T) {
	t.Parallel()
	selfDig := digest.FromString("evidence-read-plans-self")
	for _, tc := range []struct {
		name       string
		outcome    dagql.CacheOutcome
		route      dagql.CacheHitRoute
		checked    [2]int
		byManifest int
		expected   map[string]string
	}{
		{
			name:       "answered by a record, a step by its manifest digest",
			outcome:    dagql.CacheOutcomeHit,
			route:      dagql.CacheHitRouteReadRecord,
			checked:    [2]int{1, 3},
			byManifest: 2,
			expected: map[string]string{
				telemetryattrs.CacheHitRouteAttr:            "read-record",
				telemetryattrs.CacheReadPlansCheckedAttr:    "1",
				telemetryattrs.CacheReadStepsCheckedAttr:    "3",
				telemetryattrs.CacheReadStepsByManifestAttr: "2",
			},
		},
		{
			name:    "answered by a record",
			outcome: dagql.CacheOutcomeHit,
			route:   dagql.CacheHitRouteReadRecord,
			checked: [2]int{2, 7},
			expected: map[string]string{
				telemetryattrs.CacheHitRouteAttr:         "read-record",
				telemetryattrs.CacheReadPlansCheckedAttr: "2",
				telemetryattrs.CacheReadStepsCheckedAttr: "7",
			},
		},
		{
			name:    "no plan answered",
			outcome: dagql.CacheOutcomeExecuted,
			checked: [2]int{3, 0},
			expected: map[string]string{
				telemetryattrs.CacheReadPlansCheckedAttr: "3",
				telemetryattrs.CacheReadStepsCheckedAttr: "0",
			},
		},
		{
			name:    "none checked",
			outcome: dagql.CacheOutcomeExecuted,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sr, span := evidenceTestRecordingSpan(t)
			span.SetAttributes(appendCacheEvidenceAttrs(context.Background(), nil, &dagql.CacheDecision{
				Outcome:               tc.outcome,
				HitRoute:              tc.route,
				ReadPlansChecked:      tc.checked[0],
				ReadStepsChecked:      tc.checked[1],
				ReadStepsByManifest:   tc.byManifest,
				MissUnknownInputIndex: -1,
				SelfDigest:            selfDig,
				PairingDigest:         selfDig,
			}, nil)...)

			got := evidenceTestCacheAttrs(t, evidenceTestEndedAttrs(t, sr, span))
			want := map[string]string{
				telemetryattrs.CacheContractAttr:      telemetryattrs.CacheContractV1,
				telemetryattrs.CacheOutcomeAttr:       string(tc.outcome),
				telemetryattrs.CacheSelfDigestAttr:    selfDig.String(),
				telemetryattrs.CachePairingDigestAttr: selfDig.String(),
			}
			maps.Copy(want, tc.expected)
			assert.DeepEqual(t, got, want)
		})
	}
}

// A call of a module function that ran and left no record of what it read says
// why, as a fixed code, and the call that ended its chance of a record when a
// call it made did. A call that kept a record, or that did not run, says
// neither.
func TestRecordCacheEvidenceMappingReadUnrecorded(t *testing.T) {
	t.Parallel()
	selfDig := digest.FromString("evidence-read-unrecorded-self")
	for _, tc := range []struct {
		name     string
		outcome  dagql.CacheOutcome
		code     string
		call     string
		expected map[string]string
	}{
		{
			name:    "a call the function made ended it",
			outcome: dagql.CacheOutcomeExecuted,
			code:    dagql.ReadUnrecordedUncheckableRead,
			call:    "Query.currentWorkspace",
			expected: map[string]string{
				telemetryattrs.CacheReadUnrecordedAttr:     "uncheckable_read",
				telemetryattrs.CacheReadUnrecordedCallAttr: "Query.currentWorkspace",
			},
		},
		{
			name:    "the hook declined",
			outcome: dagql.CacheOutcomeExecuted,
			code:    dagql.ReadUnrecordedHookDeclined,
			expected: map[string]string{
				telemetryattrs.CacheReadUnrecordedAttr: "hook_declined",
			},
		},
		{
			name:    "a record was kept",
			outcome: dagql.CacheOutcomeExecuted,
		},
		{
			name:    "a hit is not a run",
			outcome: dagql.CacheOutcomeHit,
			code:    dagql.ReadUnrecordedHookDeclined,
			call:    "Probe.head",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sr, span := evidenceTestRecordingSpan(t)
			span.SetAttributes(appendCacheEvidenceAttrs(context.Background(), nil, &dagql.CacheDecision{
				Outcome:               tc.outcome,
				ReadUnrecorded:        tc.code,
				ReadUnrecordedCall:    tc.call,
				MissUnknownInputIndex: -1,
				SelfDigest:            selfDig,
				PairingDigest:         selfDig,
			}, nil)...)

			got := evidenceTestCacheAttrs(t, evidenceTestEndedAttrs(t, sr, span))
			want := map[string]string{
				telemetryattrs.CacheContractAttr:      telemetryattrs.CacheContractV1,
				telemetryattrs.CacheOutcomeAttr:       string(tc.outcome),
				telemetryattrs.CacheSelfDigestAttr:    selfDig.String(),
				telemetryattrs.CachePairingDigestAttr: selfDig.String(),
			}
			maps.Copy(want, tc.expected)
			assert.DeepEqual(t, got, want)
		})
	}
}

// A call of a module function that returned the entry of another call carries
// the record of what the function read as dagger.io/cache.call.reads, for the
// remote cache to keep with the call. A record too large to carry is left out,
// and the span says how large it was, as a decimal string like the other
// cache facts. A call with none says neither.
func TestRecordCacheEvidenceMappingCallReads(t *testing.T) {
	t.Parallel()
	selfDig := digest.FromString("evidence-call-reads-self")
	for _, tc := range []struct {
		name    string
		reads   string
		omitted int
		want    map[string]string
		wantCap map[string]string
	}{
		{
			name:  "a record",
			reads: "cmVjb3Jk",
			want:  map[string]string{telemetryattrs.CallReadsAttr: "cmVjb3Jk"},
		},
		{
			name:    "a record too large",
			omitted: 20000,
			wantCap: map[string]string{telemetryattrs.CacheReadOmittedBytesAttr: "20000"},
		},
		{name: "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sr, span := evidenceTestRecordingSpan(t)
			span.SetAttributes(appendCacheEvidenceAttrs(context.Background(), nil, &dagql.CacheDecision{
				Outcome:               dagql.CacheOutcomeExecuted,
				CallReads:             tc.reads,
				CallReadsOmittedBytes: tc.omitted,
				MissUnknownInputIndex: -1,
				SelfDigest:            selfDig,
				PairingDigest:         selfDig,
			}, nil)...)
			attrs := evidenceTestEndedAttrs(t, sr, span)

			got := map[string]string{}
			for _, kv := range attrs {
				if string(kv.Key) == telemetryattrs.CallReadsAttr {
					assert.Equal(t, attribute.STRING, kv.Value.Type())
					got[string(kv.Key)] = kv.Value.AsString()
				}
			}
			want := map[string]string{}
			maps.Copy(want, tc.want)
			assert.DeepEqual(t, got, want)
			// The cache facts are strings (evidenceTestCacheAttrs).
			cacheAttrs := evidenceTestCacheAttrs(t, attrs)
			for key, value := range tc.wantCap {
				assert.Equal(t, cacheAttrs[key], value)
			}
			if tc.omitted == 0 {
				_, has := cacheAttrs[telemetryattrs.CacheReadOmittedBytesAttr]
				assert.Assert(t, !has)
			}
		})
	}
}

// A serve-time miss stamps its reason on the executed call. The remote fact of
// the hit it gave up rides along only as chosen_remote, never as a hit fact. A
// call that joined after one stamps neither.
func TestRecordCacheEvidenceMappingServeTimeMiss(t *testing.T) {
	t.Parallel()
	selfDig := digest.FromString("evidence-serve-miss-self")
	for _, tc := range []struct {
		name    string
		ev      dagql.CacheDecision
		reasons map[string]string
	}{
		{
			name: "producer released",
			ev:   dagql.CacheDecision{Outcome: dagql.CacheOutcomeExecuted, MissProducerReleased: true},
			reasons: map[string]string{
				telemetryattrs.CacheMissProducerReleasedAttr: "true",
				telemetryattrs.CacheMissChosenRemoteAttr:     "true",
			},
		},
		{
			name: "requirements grew",
			ev:   dagql.CacheDecision{Outcome: dagql.CacheOutcomeExecuted, MissRequirementsGrew: true},
			reasons: map[string]string{
				telemetryattrs.CacheMissRequirementsGrewAttr: "true",
				telemetryattrs.CacheMissChosenRemoteAttr:     "true",
			},
		},
		{
			name: "joined",
			ev:   dagql.CacheDecision{Outcome: dagql.CacheOutcomeJoined, MissProducerReleased: true, MissRequirementsGrew: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sr, span := evidenceTestRecordingSpan(t)
			ev := tc.ev
			// Left by the hit the serve gave up.
			ev.HitRoute = dagql.CacheHitRouteRecipe
			ev.HitRemote = true
			ev.HitMergedAtUnixNano = 1760000000123456789
			ev.LookupAtUnixNano = 1760000000987654321
			ev.MissUnknownInputIndex = -1
			ev.SelfDigest = selfDig
			ev.PairingDigest = selfDig
			span.SetAttributes(appendCacheEvidenceAttrs(context.Background(), nil, &ev, nil)...)

			want := map[string]string{
				telemetryattrs.CacheContractAttr:      telemetryattrs.CacheContractV1,
				telemetryattrs.CacheOutcomeAttr:       string(tc.ev.Outcome),
				telemetryattrs.CacheLookupAtAttr:      "1760000000987654321",
				telemetryattrs.CacheSelfDigestAttr:    selfDig.String(),
				telemetryattrs.CachePairingDigestAttr: selfDig.String(),
			}
			for k, v := range tc.reasons {
				want[k] = v
			}
			got := evidenceTestCacheAttrs(t, evidenceTestEndedAttrs(t, sr, span))
			assert.DeepEqual(t, got, want)
		})
	}
}

// The remote-candidate facts and the fresh inputs stamp on executed misses
// only, each beside the fact it qualifies.
func TestRecordCacheEvidenceMappingRemoteMissFacts(t *testing.T) {
	t.Parallel()
	selfDig := digest.FromString("evidence-remote-miss-self")
	remote := dagql.CacheDecision{
		MissSawExpired:             true,
		MissExpiredRemote:          true,
		MissIncompatibleCandidates: true,
		MissIncompatibleRemote:     true,
		MissFreshInputs:            []int{0, 2},
		MissUnknownInputIndex:      -1,
		SelfDigest:                 selfDig,
		PairingDigest:              selfDig,
	}
	for _, tc := range []struct {
		name  string
		ev    dagql.CacheDecision
		want  map[string]string
		fresh []string
	}{
		{
			name: "executed",
			ev:   remote,
			want: map[string]string{
				telemetryattrs.CacheOutcomeAttr:                    "executed",
				telemetryattrs.CacheMissSawExpiredAttr:             "true",
				telemetryattrs.CacheMissExpiredRemoteAttr:          "true",
				telemetryattrs.CacheMissIncompatibleCandidatesAttr: "true",
				telemetryattrs.CacheMissIncompatibleRemoteAttr:     "true",
			},
			fresh: []string{"0", "2"},
		},
		{
			name: "joined",
			ev:   remote,
			want: map[string]string{telemetryattrs.CacheOutcomeAttr: "joined"},
		},
		{
			// A qualifier without the fact it qualifies stamps nothing.
			name: "qualifiers alone",
			ev: dagql.CacheDecision{
				MissExpiredRemote:      true,
				MissIncompatibleRemote: true,
				HitRemote:              true,
				MissUnknownInputIndex:  -1,
				SelfDigest:             selfDig,
				PairingDigest:          selfDig,
			},
			want: map[string]string{telemetryattrs.CacheOutcomeAttr: "executed"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sr, span := evidenceTestRecordingSpan(t)
			ev := tc.ev
			ev.Outcome = dagql.CacheOutcome(tc.want[telemetryattrs.CacheOutcomeAttr])
			span.SetAttributes(appendCacheEvidenceAttrs(context.Background(), nil, &ev, nil)...)
			ended := evidenceTestEndedAttrs(t, sr, span)
			want := map[string]string{
				telemetryattrs.CacheContractAttr:      telemetryattrs.CacheContractV1,
				telemetryattrs.CacheSelfDigestAttr:    selfDig.String(),
				telemetryattrs.CachePairingDigestAttr: selfDig.String(),
			}
			for k, v := range tc.want {
				want[k] = v
			}
			assert.DeepEqual(t, evidenceTestCacheAttrs(t, ended), want)
			fresh, present := evidenceTestStringSlice(ended, telemetryattrs.CacheMissFreshInputsAttr)
			assert.Equal(t, tc.fresh != nil, present)
			assert.DeepEqual(t, tc.fresh, fresh)
		})
	}
}

// What a miss did about a remote lookup is stamped on executed calls only.
func TestRecordCacheEvidenceMappingRemoteLookup(t *testing.T) {
	t.Parallel()
	selfDig := digest.FromString("evidence-remote-lookup-self")
	for _, tc := range []struct {
		outcome dagql.CacheOutcome
		lookup  string
		want    map[string]string
	}{
		{outcome: dagql.CacheOutcomeExecuted, lookup: telemetryattrs.CacheMissRemoteLookupQueued, want: map[string]string{telemetryattrs.CacheMissRemoteLookupAttr: "queued"}},
		{outcome: dagql.CacheOutcomeExecuted, lookup: telemetryattrs.CacheMissRemoteLookupAsked, want: map[string]string{telemetryattrs.CacheMissRemoteLookupAttr: "asked"}},
		{outcome: dagql.CacheOutcomeExecuted, lookup: telemetryattrs.CacheMissRemoteLookupDropped, want: map[string]string{telemetryattrs.CacheMissRemoteLookupAttr: "dropped"}},
		{outcome: dagql.CacheOutcomeExecuted, want: map[string]string{}},
		{outcome: dagql.CacheOutcomeJoined, lookup: telemetryattrs.CacheMissRemoteLookupQueued, want: map[string]string{}},
	} {
		t.Run(string(tc.outcome)+"/"+tc.lookup, func(t *testing.T) {
			t.Parallel()
			sr, span := evidenceTestRecordingSpan(t)
			ev := dagql.CacheDecision{Outcome: tc.outcome, MissRemoteLookup: tc.lookup, MissUnknownInputIndex: -1, SelfDigest: selfDig, PairingDigest: selfDig}
			span.SetAttributes(appendCacheEvidenceAttrs(context.Background(), nil, &ev, nil)...)
			got := evidenceTestCacheAttrs(t, evidenceTestEndedAttrs(t, sr, span))
			v, ok := got[telemetryattrs.CacheMissRemoteLookupAttr]
			want, wantOK := tc.want[telemetryattrs.CacheMissRemoteLookupAttr]
			assert.Equal(t, wantOK, ok)
			assert.Equal(t, want, v)
		})
	}
}

// Adoption is a fact of the publication, so the executed call and the calls
// that joined it stamp it, with the merge's origin when the entry was remote.
func TestRecordCacheEvidenceMappingAdopted(t *testing.T) {
	t.Parallel()
	selfDig := digest.FromString("evidence-adopted-self")
	for _, tc := range []struct {
		name string
		ev   dagql.CacheDecision
		want map[string]string
	}{
		{
			name: "executed, remote",
			ev:   dagql.CacheDecision{Outcome: dagql.CacheOutcomeExecuted, Adopted: true, AdoptedRemote: true, AdoptedMergedAtUnixNano: 1760000000123456789},
			want: map[string]string{
				telemetryattrs.CacheOutcomeAttr:         "executed",
				telemetryattrs.CacheAdoptedAttr:         "true",
				telemetryattrs.CacheAdoptedRemoteAttr:   "true",
				telemetryattrs.CacheAdoptedMergedAtAttr: "1760000000123456789",
			},
		},
		{
			name: "joined, remote after a restart",
			ev:   dagql.CacheDecision{Outcome: dagql.CacheOutcomeJoined, Adopted: true, AdoptedRemote: true},
			want: map[string]string{
				telemetryattrs.CacheOutcomeAttr:       "joined",
				telemetryattrs.CacheAdoptedAttr:       "true",
				telemetryattrs.CacheAdoptedRemoteAttr: "true",
			},
		},
		{
			name: "executed, local",
			ev:   dagql.CacheDecision{Outcome: dagql.CacheOutcomeExecuted, Adopted: true},
			want: map[string]string{
				telemetryattrs.CacheOutcomeAttr: "executed",
				telemetryattrs.CacheAdoptedAttr: "true",
			},
		},
		{
			name: "hit",
			ev:   dagql.CacheDecision{Outcome: dagql.CacheOutcomeHit, Adopted: true, AdoptedRemote: true},
			want: map[string]string{telemetryattrs.CacheOutcomeAttr: "hit"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sr, span := evidenceTestRecordingSpan(t)
			ev := tc.ev
			ev.MissUnknownInputIndex = -1
			ev.SelfDigest = selfDig
			ev.PairingDigest = selfDig
			span.SetAttributes(appendCacheEvidenceAttrs(context.Background(), nil, &ev, nil)...)
			want := map[string]string{
				telemetryattrs.CacheContractAttr:      telemetryattrs.CacheContractV1,
				telemetryattrs.CacheSelfDigestAttr:    selfDig.String(),
				telemetryattrs.CachePairingDigestAttr: selfDig.String(),
			}
			for k, v := range tc.want {
				want[k] = v
			}
			assert.DeepEqual(t, evidenceTestCacheAttrs(t, evidenceTestEndedAttrs(t, sr, span)), want)
		})
	}
}

func TestRecordCacheEvidenceMappingUncached(t *testing.T) {
	t.Parallel()
	sr, span := evidenceTestRecordingSpan(t)

	span.SetAttributes(appendCacheEvidenceAttrs(context.Background(), nil, &dagql.CacheDecision{
		Outcome:               dagql.CacheOutcomeUncached,
		MissUnknownInputIndex: -1,
	}, nil)...)

	ended := evidenceTestEndedAttrs(t, sr, span)
	got := evidenceTestCacheAttrs(t, ended)
	assert.DeepEqual(t, got, map[string]string{
		telemetryattrs.CacheContractAttr: telemetryattrs.CacheContractV1,
		telemetryattrs.CacheOutcomeAttr:  "uncached",
	})
	// No structural identity stamped: the slice is ABSENT, not empty.
	_, present := evidenceTestStructuralInputs(t, ended)
	assert.Assert(t, !present)
}

func TestRecordCacheEvidenceMappingUndecidedStampsNothing(t *testing.T) {
	t.Parallel()
	sr, span := evidenceTestRecordingSpan(t)

	// Never-populated carrier (invocation errored before any decision) and nil
	// carrier both stamp nothing — the contract marker never rides a fact-free
	// span.
	span.SetAttributes(appendCacheEvidenceAttrs(context.Background(), nil, dagql.NewCacheDecision(), nil)...)
	span.SetAttributes(appendCacheEvidenceAttrs(context.Background(), nil, nil, nil)...)

	got := evidenceTestCacheAttrs(t, evidenceTestEndedAttrs(t, sr, span))
	assert.Equal(t, 0, len(got))
}

func TestAroundFuncCacheEvidenceLifecycle(t *testing.T) {
	t.Parallel()

	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(sr),
	)
	ctx, root := tp.Tracer("cache-evidence-test").Start(context.Background(), "root")
	defer root.End()

	cache, err := dagql.NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)
	ctx = dagql.ContextWithCache(ctx, cache)

	// Ordinary call: AroundFunc starts a span and arms the carrier; the done
	// callback maps whatever dagql recorded onto that span.
	req := &dagql.CallRequest{
		ResultCall:       evidenceTestFrame("evidenceLifecycle"),
		ReceiverTypeName: "Container",
	}
	_, done := AroundFunc(ctx, req)
	assert.Assert(t, req.CacheEvidence != nil)

	// Simulate dagql's population for a plain executed call.
	req.CacheEvidence.Outcome = dagql.CacheOutcomeExecuted
	req.CacheEvidence.SelfDigest = digest.FromString("lifecycle-self")
	req.CacheEvidence.PairingDigest = digest.FromString("lifecycle-self")

	var rerr error
	done(nil, false, &rerr)

	ended := sr.Ended()
	assert.Equal(t, 1, len(ended))
	var sawDigest, sawCall bool
	for _, attr := range ended[0].Attributes() {
		switch string(attr.Key) {
		case telemetry.DagDigestAttr:
			sawDigest = true
		case telemetry.DagCallAttr:
			sawCall = true
		}
	}
	assert.Assert(t, sawDigest, "call span must retain its digest")
	// A recording span is the carrier of its own call frame: clients render
	// the call from it, and the engine delivers it on a protected span lane.
	assert.Assert(t, sawCall, "call span must carry its call payload")
	got := evidenceTestCacheAttrs(t, ended[0].Attributes())
	assert.Equal(t, got[telemetryattrs.CacheContractAttr], telemetryattrs.CacheContractV1)
	assert.Equal(t, got[telemetryattrs.CacheOutcomeAttr], "executed")
	assert.Equal(t, got[telemetryattrs.CacheSelfDigestAttr], digest.FromString("lifecycle-self").String())

	// Introspection call: suppressed before any span exists — never armed.
	introReq := &dagql.CallRequest{
		ResultCall:       evidenceTestFrame("__schema"),
		ReceiverTypeName: "Query",
	}
	_, _ = AroundFunc(ctx, introReq)
	assert.Assert(t, introReq.CacheEvidence == nil)

	// ProfileSkip-classified call (reflection receiver): its span exists but
	// the carrier is never armed, so nothing can stamp.
	skipReq := &dagql.CallRequest{
		ResultCall:       evidenceTestFrame("load"),
		ReceiverTypeName: "TypeDef",
	}
	_, skipDone := AroundFunc(ctx, skipReq)
	assert.Assert(t, skipReq.ResultCall.ProfileSkip)
	assert.Assert(t, skipReq.CacheEvidence == nil)
	skipDone(nil, false, &rerr)
	for _, ended := range sr.Ended() {
		for _, kv := range ended.Attributes() {
			if string(kv.Key) == telemetryattrs.CacheContractAttr && ended.Name() == "TypeDef.load" {
				t.Fatalf("profile-skipped span must not carry the cache contract")
			}
		}
	}
}

type evidenceTestTypeResolver struct{}

func (evidenceTestTypeResolver) ObjectType(string) (dagql.ObjectType, bool) { return nil, false }
func (evidenceTestTypeResolver) ScalarType(string) (dagql.ScalarType, bool) { return nil, false }

// A cache-backed result names its engine-local result number, the number the
// cache's facts use, so the span joins them. A detached result stamps none
// (TestRecordCacheEvidenceMappingHit's exact attribute set).
func TestRecordCacheEvidenceResultID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)
	t.Cleanup(func() { assert.NilError(t, cache.CloseDiscardingPersistence()) })
	frame := evidenceTestFrame("resultNumber")
	res, err := cache.GetOrInitCall(ctx, "evidence-session", evidenceTestTypeResolver{}, &dagql.CallRequest{ResultCall: frame}, func(context.Context) (dagql.AnyResult, error) {
		return dagql.NewResultForCall(dagql.NewInt(1), frame)
	})
	assert.NilError(t, err)
	number, ok := dagql.CacheResultNumber(res)
	assert.Assert(t, ok)

	sr, span := evidenceTestRecordingSpan(t)
	span.SetAttributes(appendCacheEvidenceAttrs(context.Background(), nil, &dagql.CacheDecision{Outcome: dagql.CacheOutcomeExecuted, MissUnknownInputIndex: -1}, res)...)
	got := evidenceTestCacheAttrs(t, evidenceTestEndedAttrs(t, sr, span))
	assert.Equal(t, got[telemetryattrs.CacheResultIDAttr], strconv.FormatUint(number, 10))
}

// The span of a persistable call reports its result's state in the cache: its
// dependencies, the retention its publication adds with the edge's expiry, its
// own expiry and its type. A result with no filesystem part reports no parts.
func TestRecordCacheEvidenceCacheState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)
	t.Cleanup(func() { assert.NilError(t, cache.CloseDiscardingPersistence()) })
	frame := evidenceTestFrame("cacheState")
	req := &dagql.CallRequest{ResultCall: frame, CacheEvidence: dagql.NewCacheDecision(), IsPersistable: true, TTL: 600}
	res, err := cache.GetOrInitCall(ctx, "evidence-session", evidenceTestTypeResolver{}, req, func(context.Context) (dagql.AnyResult, error) {
		return dagql.NewResultForCall(dagql.NewInt(1), frame)
	})
	assert.NilError(t, err)
	state, ok := req.CacheEvidence.ResultState(ctx, res)
	assert.Assert(t, ok)
	assert.Assert(t, state.Retained && state.RetentionExpiresAtUnix != 0 && state.ExpiresAtUnix != 0)

	sr, span := evidenceTestRecordingSpan(t)
	span.SetAttributes(appendCacheEvidenceAttrs(ctx, nil, req.CacheEvidence, res)...)
	kvs := evidenceTestEndedAttrs(t, sr, span)
	got := evidenceTestCacheAttrs(t, kvs)
	assert.Equal(t, "true", got[telemetryattrs.CacheRetainedAttr])
	assert.Equal(t, strconv.FormatInt(state.RetentionExpiresAtUnix, 10), got[telemetryattrs.CacheRetentionExpiresAttr])
	assert.Equal(t, strconv.FormatInt(state.ExpiresAtUnix, 10), got[telemetryattrs.CacheExpiresAttr])
	assert.Equal(t, "Int", got[telemetryattrs.CacheTypeAttr])
	deps, ok := evidenceTestStringSlice(kvs, telemetryattrs.CacheDepsAttr)
	assert.Assert(t, ok, "an empty dependency list is a recorded fact")
	assert.Equal(t, 0, len(deps))
	_, hasParts := evidenceTestStringSlice(kvs, telemetryattrs.CachePartsAttr)
	assert.Assert(t, !hasParts)

	// The state maps attribute for attribute.
	mapped := cacheStateAttrs(dagql.CacheResultState{Deps: []uint64{3, 12}, Parts: []string{`{"part":"fs"}`}})
	assert.DeepEqual(t, []string{"3", "12"}, mapped[0].Value.AsStringSlice())
	assert.Equal(t, attribute.Key(telemetryattrs.CacheDepsAttr), mapped[0].Key)
	assert.Equal(t, 2, len(mapped), "no retention, expiry or empty parts are stamped")
	assert.DeepEqual(t, []string{`{"part":"fs"}`}, mapped[1].Value.AsStringSlice())
}

// A call's span says whether the call itself kept its result past its
// session, apart from the entry's retention from any source: a persistable
// call that ran or hit kept it, and so did neither a call whose field isn't
// persistable nor a persistable call or hit on a value its call declined to
// persist. A call that keeps nothing reports the edge another call gave its
// entry, as retained, and does not report it as its own.
func TestRecordCacheEvidencePersisted(t *testing.T) {
	t.Parallel()
	type call struct {
		session     string
		persistable bool
		declines    bool
	}
	for _, tc := range []struct {
		name          string
		before        []call
		call          call
		wantOutcome   dagql.CacheOutcome
		wantPersisted bool
		wantRetained  bool
	}{
		{name: "a persistable call that ran", call: call{session: "s1", persistable: true},
			wantOutcome: dagql.CacheOutcomeExecuted, wantPersisted: true, wantRetained: true},
		{name: "a call that keeps nothing", call: call{session: "s1"},
			wantOutcome: dagql.CacheOutcomeExecuted},
		{name: "a persistable call that declined", call: call{session: "s1", persistable: true, declines: true},
			wantOutcome: dagql.CacheOutcomeExecuted},
		{name: "a persistable hit", before: []call{{session: "s1", persistable: true}}, call: call{session: "s2", persistable: true},
			wantOutcome: dagql.CacheOutcomeHit, wantPersisted: true, wantRetained: true},
		{name: "a hit that keeps nothing, on an entry another call kept", before: []call{{session: "s1", persistable: true}}, call: call{session: "s2"},
			wantOutcome: dagql.CacheOutcomeHit, wantRetained: true},
		{name: "a persistable hit on a value its call declined", before: []call{{session: "s1", persistable: true, declines: true}}, call: call{session: "s2", persistable: true},
			wantOutcome: dagql.CacheOutcomeHit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			cache, err := dagql.NewCache(ctx, "", nil, nil)
			assert.NilError(t, err)
			t.Cleanup(func() { assert.NilError(t, cache.CloseDiscardingPersistence()) })
			frame := evidenceTestFrame("persisted")
			run := func(c call, ev *dagql.CacheDecision) dagql.AnyResult {
				t.Helper()
				res, err := cache.GetOrInitCall(ctx, c.session, evidenceTestTypeResolver{}, &dagql.CallRequest{ResultCall: frame, CacheEvidence: ev, IsPersistable: c.persistable}, func(ctx context.Context) (dagql.AnyResult, error) {
					if c.declines {
						dagql.DeclinePersistence(ctx)
					}
					return dagql.NewResultForCall(dagql.NewInt(1), frame)
				})
				assert.NilError(t, err)
				return res
			}
			for _, c := range tc.before {
				run(c, nil)
			}
			ev := dagql.NewCacheDecision()
			res := run(tc.call, ev)
			assert.Equal(t, tc.wantOutcome, ev.Outcome)

			sr, span := evidenceTestRecordingSpan(t)
			span.SetAttributes(appendCacheEvidenceAttrs(ctx, nil, ev, res)...)
			got := evidenceTestCacheAttrs(t, evidenceTestEndedAttrs(t, sr, span))
			_, retained := got[telemetryattrs.CacheRetainedAttr]
			assert.Equal(t, tc.wantRetained, retained, "the entry's retention, from any source")
			value, kept := got[telemetryattrs.CachePersistedAttr]
			assert.Equal(t, tc.wantPersisted, kept, "whether the call itself kept its result")
			if tc.wantPersisted {
				assert.Equal(t, "true", value)
			}
		})
	}
}

// A call span carries its parts' raw sizes beside the parts, index-aligned,
// when the state has them, as on an engine with the remote cache; without
// them, as elsewhere, it carries none.
func TestCacheStateAttrsPartSizes(t *testing.T) {
	t.Parallel()
	parts := []string{`{"part":"fs"}`, `{"part":"meta"}`}
	sizes := func(attrs []attribute.KeyValue) ([]string, bool) {
		for _, kv := range attrs {
			if kv.Key == attribute.Key(telemetryattrs.CachePartSizesAttr) {
				return kv.Value.AsStringSlice(), true
			}
		}
		return nil, false
	}
	got, ok := sizes(cacheStateAttrs(dagql.CacheResultState{Parts: parts, PartSizes: []int64{94896128, 0}}))
	assert.Assert(t, ok, "the sizes are stamped beside the parts")
	assert.DeepEqual(t, []string{"94896128", "0"}, got)
	_, ok = sizes(cacheStateAttrs(dagql.CacheResultState{Parts: parts}))
	assert.Assert(t, !ok, "no sizes are stamped without them")
}

// evidenceTestChain builds a result whose frame has a receiver chain of n
// inline calls with an argument each, like a container built up step by step.
func evidenceTestChain(t testing.TB, n int, content digest.Digest) dagql.AnyResult {
	t.Helper()
	var receiver *dagql.ResultCallRef
	for i := range n {
		step := evidenceTestFrame("step" + strconv.Itoa(i))
		step.Receiver = receiver
		step.Args = []*dagql.ResultCallArg{{Name: "value", Value: &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindString, StringValue: strings.Repeat("v", 64)}}}
		receiver = &dagql.ResultCallRef{Call: step}
	}
	frame := evidenceTestFrame("final")
	frame.Receiver = receiver
	if content != "" {
		frame.ExtraDigests = []call.ExtraDigest{{Label: call.ExtraDigestLabelContent, Digest: content}}
	}
	res, err := dagql.NewResultForCall(dagql.NewInt(1), frame)
	assert.NilError(t, err)
	return res
}

// ResultFrameFacts reads the same facts as cloning the frame with ResultCall,
// which appendCacheEvidenceAttrs used to do for every recorded span.
func TestResultFrameFacts(t *testing.T) {
	t.Parallel()
	contentDig := digest.FromString("frame-facts-content")
	for _, content := range []digest.Digest{"", contentDig} {
		res := evidenceTestChain(t, 8, content)
		frame, err := res.ResultCall()
		assert.NilError(t, err)
		gotContent, gotType, ok := dagql.ResultFrameFacts(res)
		assert.Assert(t, ok)
		assert.Equal(t, frame.ContentDigest(), gotContent)
		assert.Equal(t, frame.Type.NamedType, gotType)
		assert.Equal(t, content, gotContent)
		assert.Equal(t, "Int", gotType)
	}

	_, _, ok := dagql.ResultFrameFacts(nil)
	assert.Assert(t, !ok)
}

func BenchmarkRecordCacheEvidence(b *testing.B) {
	res := evidenceTestChain(b, 32, digest.FromString("bench-content"))
	ev := &dagql.CacheDecision{Outcome: dagql.CacheOutcomeHit, HitRoute: dagql.CacheHitRouteStructural, MissUnknownInputIndex: -1}
	ctx := context.Background()
	span := tracenoop.Span{}
	b.ReportAllocs()
	for b.Loop() {
		span.SetAttributes(appendCacheEvidenceAttrs(ctx, nil, ev, res)...)
	}
}

// A call hidden from the session's view (dagql.WithSkip) shows no line, but
// it is still the cache's: it reports its cache decision as any other call
// does, on a span the UI treats as internal, so the remote cache learns the
// entry it returns. A hidden call that is profile-skipped reports nothing.
func TestAroundFuncHiddenCallReportsCacheEvidence(t *testing.T) {
	t.Parallel()

	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(sr),
	)
	ctx, root := tp.Tracer("cache-evidence-test").Start(context.Background(), "root")
	defer root.End()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)
	t.Cleanup(func() { assert.NilError(t, cache.CloseDiscardingPersistence()) })
	ctx = dagql.WithSkip(dagql.ContextWithCache(ctx, cache))

	req := &dagql.CallRequest{
		ResultCall:       evidenceTestFrame("withEnvVariable"),
		ReceiverTypeName: "Container",
	}
	_, done := AroundFunc(ctx, req)
	assert.Assert(t, req.CacheReported, "a hidden call's miss asks the remote cache, as any reported call's does")
	assert.Assert(t, req.CacheEvidence != nil, "a hidden call reports its cache decision")
	req.CacheEvidence.Outcome = dagql.CacheOutcomeExecuted
	// The result is made outside the recorded trace, whose spans the test
	// counts.
	resCtx := dagql.ContextWithCache(context.Background(), cache)
	res, err := cache.GetOrInitCall(resCtx, "evidence-session", evidenceTestTypeResolver{}, &dagql.CallRequest{ResultCall: req.ResultCall}, func(context.Context) (dagql.AnyResult, error) {
		return dagql.NewResultForCall(dagql.NewInt(1), req.ResultCall)
	})
	assert.NilError(t, err)
	recipe, err := res.RecipeDigest(resCtx)
	assert.NilError(t, err)
	var rerr error
	done(res, false, &rerr)

	ended := sr.Ended()
	assert.Equal(t, 1, len(ended))
	var internal, passthrough, sawDigest, sawOutput, sawCall bool
	for _, attr := range ended[0].Attributes() {
		switch string(attr.Key) {
		case telemetry.UIInternalAttr:
			internal = attr.Value.AsBool()
		case telemetry.UIPassthroughAttr:
			passthrough = attr.Value.AsBool()
		case telemetry.DagDigestAttr:
			sawDigest = true
		case telemetry.DagOutputAttr:
			sawOutput = true
		case telemetry.DagCallAttr:
			sawCall = true
		}
	}
	assert.Assert(t, enginetelemetry.IsProtectedSpan(ended[0]), "the hidden call's span takes the protected export lane, as the cache report of any call span does")
	assert.Assert(t, !sawOutput, "the hidden call's span names no output: it would be the result's creator in the session's rendering")
	assert.Assert(t, !sawCall, "the hidden call's span carries no call frame: its delivery would stand for its closure's")
	assert.Assert(t, internal, "the hidden call's span is internal: hidden at the terminal's default verbosity")
	assert.Assert(t, passthrough, "the hidden call's span is passthrough: never a row, as in Cloud's trace view")
	assert.Assert(t, sawDigest, "the hidden call's span names its call")
	got := evidenceTestCacheAttrs(t, ended[0].Attributes())
	assert.Equal(t, got[telemetryattrs.CacheContractAttr], telemetryattrs.CacheContractV1)
	assert.Equal(t, got[telemetryattrs.CacheOutcomeAttr], "executed")
	assert.Equal(t, got[telemetryattrs.CacheRecipeAttr], recipe.String(), "the hidden call's span names the recipe of the entry it returned")

	// A hidden profile-skipped call reports nothing, and has no span.
	skipReq := &dagql.CallRequest{
		ResultCall:       evidenceTestFrame("load"),
		ReceiverTypeName: "TypeDef",
	}
	_, skipDone := AroundFunc(ctx, skipReq)
	skipDone(nil, false, &rerr)
	assert.Assert(t, skipReq.ResultCall.ProfileSkip)
	assert.Assert(t, !skipReq.CacheReported)
	assert.Assert(t, skipReq.CacheEvidence == nil)
	assert.Equal(t, 1, len(sr.Ended()), "a hidden profile-skipped call has no span")

	// A call of a request whose client opted out of telemetry reports
	// nothing, and has no span.
	optedOut := &dagql.CallRequest{
		ResultCall:       evidenceTestFrame("withEnvVariable"),
		ReceiverTypeName: "Container",
	}
	_, optedOutDone := AroundFunc(dagql.WithTelemetrySuppressed(ctx), optedOut)
	optedOutDone(nil, false, &rerr)
	assert.Assert(t, !optedOut.CacheReported)
	assert.Assert(t, optedOut.CacheEvidence == nil)
	assert.Equal(t, 1, len(sr.Ended()), "a call of a suppressed request has no span")
}

// A cached call of a field that shows no span of its own (the request's
// NoTelemetry) reports its cache decision on a leaf span no view shows, as a
// hidden call does, but it isn't the context of the calls under it: they are
// made in the caller's, so they sit in the session's spans where they would
// if the call reported nothing, which a span between them and the caller
// would change.
func TestAroundFuncNoTelemetryCallReportsOnALeaf(t *testing.T) {
	t.Parallel()

	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(sr),
	)
	ctx, root := tp.Tracer("cache-evidence-test").Start(context.Background(), "root")
	defer root.End()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)
	t.Cleanup(func() { assert.NilError(t, cache.CloseDiscardingPersistence()) })
	ctx = dagql.ContextWithCache(ctx, cache)

	req := &dagql.CallRequest{
		ResultCall:       evidenceTestFrame(CheckRunField),
		ReceiverTypeName: (*Check)(nil).Type().NamedType,
		NoTelemetry:      true,
	}
	callCtx, done := AroundFunc(ctx, req)
	assert.Equal(t, trace.SpanFromContext(callCtx).SpanContext().SpanID(), root.SpanContext().SpanID(),
		"the calls under the call are made in the caller's context, not in a span of the call's")
	assert.Assert(t, req.CacheReported, "the call's miss asks the remote cache, as any reported call's does")
	assert.Assert(t, req.CacheEvidence != nil, "the call reports its cache decision")
	req.CacheEvidence.Outcome = dagql.CacheOutcomeExecuted
	// The result is made outside the recorded trace, whose spans the test
	// counts.
	resCtx := dagql.ContextWithCache(context.Background(), cache)
	res, err := cache.GetOrInitCall(resCtx, "evidence-session", evidenceTestTypeResolver{}, &dagql.CallRequest{ResultCall: req.ResultCall}, func(context.Context) (dagql.AnyResult, error) {
		return dagql.NewResultForCall(dagql.NewInt(1), req.ResultCall)
	})
	assert.NilError(t, err)
	recipe, err := res.RecipeDigest(resCtx)
	assert.NilError(t, err)
	var rerr error
	done(res, false, &rerr)

	ended := sr.Ended()
	assert.Equal(t, 1, len(ended))
	assert.Equal(t, ended[0].Parent().SpanID(), root.SpanContext().SpanID(), "the call's span is a leaf in the caller's")
	var internal, passthrough, sawDigest, sawOutput bool
	for _, attr := range ended[0].Attributes() {
		switch string(attr.Key) {
		case telemetry.UIInternalAttr:
			internal = attr.Value.AsBool()
		case telemetry.UIPassthroughAttr:
			passthrough = attr.Value.AsBool()
		case telemetry.DagDigestAttr:
			sawDigest = true
		case telemetry.DagOutputAttr:
			sawOutput = true
		}
	}
	assert.Equal(t, CheckRunSpanName, ended[0].Name(), "a copy of a run leaves out the spans of this name, which belong to the session that made the call")
	assert.Equal(t, "Check.__run", CheckRunSpanName, "the name a trace shows")
	assert.Assert(t, enginetelemetry.IsProtectedSpan(ended[0]), "the call's span takes the protected export lane, as the cache report of any call span does")
	assert.Assert(t, !sawOutput, "the call's span names no output: it would be the result's creator in the session's rendering")
	assert.Assert(t, internal, "the call's span is internal")
	assert.Assert(t, passthrough, "the call's span is passthrough: never a row")
	assert.Assert(t, sawDigest, "the call's span names its call")
	got := evidenceTestCacheAttrs(t, ended[0].Attributes())
	assert.Equal(t, got[telemetryattrs.CacheOutcomeAttr], "executed")
	assert.Equal(t, got[telemetryattrs.CacheRecipeAttr], recipe.String(), "the call's span names the recipe of the entry it returned")
}

// A hit's span says what its own time after its lookup is made of: when its
// value was loaded and when the cache handed it back, as decimal-string
// nanoseconds, how many entries its load decoded, and what its work waited
// for, as a native string slice of "<kind>=<nanoseconds>" sorted by kind.
// None of them is stamped when there is nothing to say, nor on a call that
// didn't hit.
func TestRecordCacheEvidenceMappingHitLoad(t *testing.T) {
	t.Parallel()
	const loadedAt, servedAt = int64(1760000000123456789), int64(1760000000223456789)
	sr, span := evidenceTestRecordingSpan(t)
	span.SetAttributes(appendCacheEvidenceAttrs(context.Background(), nil, &dagql.CacheDecision{
		Outcome:               dagql.CacheOutcomeHit,
		HitRoute:              dagql.CacheHitRouteRecipe,
		HitLoadedAtUnixNano:   loadedAt,
		HitServedAtUnixNano:   servedAt,
		MissUnknownInputIndex: -1,
	}, nil)...)
	got := evidenceTestCacheAttrs(t, evidenceTestEndedAttrs(t, sr, span))
	assert.Equal(t, strconv.FormatInt(loadedAt, 10), got[telemetryattrs.CacheHitLoadedAtAttr])
	assert.Equal(t, strconv.FormatInt(servedAt, 10), got[telemetryattrs.CacheHitServedAtAttr])
	_, decoded := got[telemetryattrs.CacheHitDecodedAttr]
	assert.Assert(t, !decoded, "a load that decoded nothing says nothing")

	sr, span = evidenceTestRecordingSpan(t)
	span.SetAttributes(appendHitLoadAttrs(nil, loadedAt, 0, dagql.HitLoad{
		Decoded: 3,
		Waits:   map[string]time.Duration{"graph.part": 1500 * time.Millisecond, "decode": 20 * time.Millisecond, "graph.hold": 7},
	})...)
	kvs := evidenceTestEndedAttrs(t, sr, span)
	got = evidenceTestCacheAttrs(t, kvs)
	assert.Equal(t, "3", got[telemetryattrs.CacheHitDecodedAttr])
	_, served := got[telemetryattrs.CacheHitServedAtAttr]
	assert.Assert(t, !served, "a hit not handed back says nothing of when")
	waits, ok := evidenceTestStringSlice(kvs, telemetryattrs.CacheHitWaitsAttr)
	assert.Assert(t, ok)
	assert.DeepEqual(t, []string{"decode=20000000", "graph.hold=7", "graph.part=1500000000"}, waits)

	sr, span = evidenceTestRecordingSpan(t)
	span.SetAttributes(appendCacheEvidenceAttrs(context.Background(), nil, &dagql.CacheDecision{
		Outcome:               dagql.CacheOutcomeExecuted,
		HitLoadedAtUnixNano:   loadedAt,
		HitServedAtUnixNano:   servedAt,
		MissUnknownInputIndex: -1,
	}, nil)...)
	got = evidenceTestCacheAttrs(t, evidenceTestEndedAttrs(t, sr, span))
	for _, key := range []string{telemetryattrs.CacheHitLoadedAtAttr, telemetryattrs.CacheHitServedAtAttr, telemetryattrs.CacheHitDecodedAttr} {
		_, stamped := got[key]
		assert.Assert(t, !stamped, "a call that didn't hit says nothing of %s", key)
	}
}

// A call of a field whose result follows from its inputs says so on its row,
// which is how the remote cache service learns it; another call's row, and a
// row with no cache decision, carry no such attribute.
func TestRecordCacheEvidenceMappingFollowsFromInputs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		follows bool
		outcome dagql.CacheOutcome
		want    bool
	}{
		{"declared", true, dagql.CacheOutcomeExecuted, true},
		{"declared, a hit", true, dagql.CacheOutcomeHit, true},
		{"not declared", false, dagql.CacheOutcomeExecuted, false},
		{"no cache decision", true, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sr, span := evidenceTestRecordingSpan(t)
			frame := evidenceTestFrame("follows")
			frame.FollowsFromInputs = tc.follows
			req := &dagql.CallRequest{ResultCall: frame, CacheEvidence: &dagql.CacheDecision{Outcome: tc.outcome, MissUnknownInputIndex: -1}}
			span.SetAttributes(appendFollowsFromInputsAttr(nil, req)...)
			got := evidenceTestCacheAttrs(t, evidenceTestEndedAttrs(t, sr, span))
			_, present := got[telemetryattrs.CacheFollowsFromInputsAttr]
			assert.Equal(t, present, tc.want)
			if tc.want {
				assert.Equal(t, got[telemetryattrs.CacheFollowsFromInputsAttr], "true")
			}
		})
	}
}

// A call that declined reuse of its result (dagql.DeclineReuse) says so on its
// span, which is how the remote cache service learns not to answer another
// call with the result: for a result the call made and for one the cache
// held, with a cache decision or without one. Such a span says nothing of the
// result's content, which would join the request to it. It adds that a record of the
// call gives a later one the result, if the cache decided so. Another call's span
// carries none of these.
func TestCallEndAttrsReuseDeclined(t *testing.T) {
	t.Parallel()
	content := digest.FromString("reuse-declined-content")
	for _, tc := range []struct {
		name     string
		declined bool
		evidence *dagql.CacheDecision
		recorded bool
	}{
		{"a result the call made", true, &dagql.CacheDecision{Outcome: dagql.CacheOutcomeExecuted, MissUnknownInputIndex: -1}, false},
		{"a result the cache held", true, &dagql.CacheDecision{Outcome: dagql.CacheOutcomeHit, HitRoute: dagql.CacheHitRouteStructural, MissUnknownInputIndex: -1}, false},
		{"a result that its record gives a later call", true, &dagql.CacheDecision{Outcome: dagql.CacheOutcomeExecuted, ReuseRecorded: true, MissUnknownInputIndex: -1}, true},
		{"a call with no cache decision", true, nil, false},
		{"a call that kept its result reusable", false, &dagql.CacheDecision{Outcome: dagql.CacheOutcomeExecuted, ReuseRecorded: true, MissUnknownInputIndex: -1}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := evidenceTestChain(t, 2, content)
			req := &dagql.CallRequest{ResultCall: evidenceTestFrame("asks"), CacheEvidence: tc.evidence}
			sr, span := evidenceTestRecordingSpan(t)
			span.SetAttributes(callEndAttrs(context.Background(), span, req, tc.declined, res, false)...)
			kvs := evidenceTestEndedAttrs(t, sr, span)

			got := evidenceTestCacheAttrs(t, kvs)
			value, present := got[telemetryattrs.CacheReuseDeclinedAttr]
			assert.Equal(t, present, tc.declined)
			if tc.declined {
				assert.Equal(t, value, "true")
			}
			_, recorded := got[telemetryattrs.CacheReuseRecordedAttr]
			assert.Equal(t, recorded, tc.recorded)
			var preferred bool
			for _, kv := range kvs {
				preferred = preferred || string(kv.Key) == telemetryattrs.DagContentPreferredDigestAttr
			}
			assert.Equal(t, preferred, !tc.declined, "a span that declined reuse carries no content digest")
		})
	}
}

// evidenceRunKeys are the attributes that say which run an entry holds, that it
// holds none yet, and which entries took one.
var evidenceRunKeys = []string{
	telemetryattrs.CacheValueAttr,
	telemetryattrs.CacheValueWasAttr,
	telemetryattrs.CacheValueRunAttr,
	telemetryattrs.CacheUnboundAttr,
	telemetryattrs.CacheUnboundCallAttr,
	telemetryattrs.CacheMixedAttr,
	telemetryattrs.CacheRunAdoptersAttr,
}

// evidenceEngine is an engine whose call and lazy evaluation spans are recorded.
// It has the fields of installCallRunChain, whose Directory.callRunCopy is a
// lazy step that can differ, and Directory.followingCopy, the same step where
// it follows from its inputs.
type evidenceEngine struct {
	ctx   context.Context
	cache *dagql.Cache
	srv   *dagql.Server
	spans *tracetest.SpanRecorder
}

func newEvidenceEngine(t *testing.T, name string) evidenceEngine {
	t.Helper()
	store := testutil.NewStore(t)
	ctx, cache, srv := transferCache(t, store, filepath.Join(t.TempDir(), name+".db"), name)
	installCallRunChain(t, srv, store, false, true)
	// A source that no copy can read.
	dagql.Fields[*Query]{{
		Spec: &dagql.FieldSpec{Name: "missingDirectory", Type: &Directory{}, FollowsFromInputs: true},
		Func: func(ctx context.Context, _ dagql.ObjectResult[*Query], _ map[string]dagql.Input, _ call.View) (dagql.AnyResult, error) {
			ref, _ := store.Build(t, nil, "payload", "call bytes")
			return dagql.NewObjectResultForCurrentCall(ctx, srv, partTestDirectory(ref, "/missing"))
		},
	}}.Install(srv)
	dagql.Fields[*Directory]{
		dagql.NodeFunc("followingCopy", func(ctx context.Context, parent dagql.ObjectResult[*Directory], args callRunCopyArgs) (dagql.ObjectResult[*Directory], error) {
			return lazyCopy(ctx, srv, parent, args)
		}).IsPersistable().FollowsFromInputs(),
	}.Install(srv)
	srv.Around(AroundFunc)

	spans := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(spans),
	)
	ctx, root := tp.Tracer("cache-evidence-test").Start(ctx, name)
	t.Cleanup(func() { root.End() })
	return evidenceEngine{ctx: ctx, cache: cache, srv: srv, spans: spans}
}

func (e evidenceEngine) query(t *testing.T, field string) dagql.ObjectResult[*Directory] {
	t.Helper()
	var res dagql.ObjectResult[*Directory]
	assert.NilError(t, e.srv.Select(e.ctx, e.srv.Root(), &res, dagql.Selector{Field: field}))
	return res
}

func (e evidenceEngine) copyOf(t *testing.T, parent, source dagql.ObjectResult[*Directory]) dagql.ObjectResult[*Directory] {
	t.Helper()
	return e.copyBy(t, "callRunCopy", parent, source)
}

func (e evidenceEngine) copyBy(t *testing.T, field string, parent, source dagql.ObjectResult[*Directory]) dagql.ObjectResult[*Directory] {
	t.Helper()
	id, err := source.ID()
	assert.NilError(t, err)
	var res dagql.ObjectResult[*Directory]
	assert.NilError(t, e.srv.Select(e.ctx, parent, &res, dagql.Selector{Field: field, Args: []dagql.NamedInput{
		{Name: "source", Value: dagql.NewID[*Directory](id)},
	}}))
	return res
}

// named returns the evidenceRunKeys of each span that ended returns. A value is
// a string or a []string, as its attribute is.
func (e evidenceEngine) named(t *testing.T, lazy bool, do func() dagql.AnyResult) []map[string]any {
	t.Helper()
	var found []map[string]any
	for _, attrs := range e.ended(t, lazy, do) {
		found = append(found, runKeys(attrs))
	}
	return found
}

func runKeys(attrs map[attribute.Key]attribute.Value) map[string]any {
	named := map[string]any{}
	for _, key := range evidenceRunKeys {
		if value, ok := attrs[attribute.Key(key)]; ok {
			named[key] = value.AsInterface()
		}
	}
	return named
}

// ended returns the attributes of each span that do ends for the entry of the
// result it returns, in the order they ended: the spans of its calls, or with
// lazy those of its lazy evaluation.
func (e evidenceEngine) ended(t *testing.T, lazy bool, do func() dagql.AnyResult) []map[attribute.Key]attribute.Value {
	t.Helper()
	before := len(e.spans.Ended())
	number, ok := dagql.CacheResultNumber(do())
	assert.Assert(t, ok)
	var found []map[attribute.Key]attribute.Value
	for _, span := range e.spans.Ended()[before:] {
		attrs := map[attribute.Key]attribute.Value{}
		for _, kv := range span.Attributes() {
			attrs[kv.Key] = kv.Value
		}
		isLazy := attrs[attribute.Key(telemetryattrs.WcprofOpKindAttr)].AsString() == wcprof.OpKindLazy.String()
		if isLazy != lazy || attrs[attribute.Key(telemetryattrs.CacheResultIDAttr)].AsString() != strconv.FormatUint(number, 10) {
			continue
		}
		found = append(found, attrs)
	}
	return found
}

// call returns the result of the call that do makes, and what its span names.
func (e evidenceEngine) call(t *testing.T, do func() dagql.ObjectResult[*Directory]) (dagql.ObjectResult[*Directory], map[string]any) {
	t.Helper()
	var res dagql.ObjectResult[*Directory]
	found := e.named(t, false, func() dagql.AnyResult {
		res = do()
		return res
	})
	assert.Equal(t, 1, len(found))
	return res, found[0]
}

// evaluate evaluates res, which fails if fails is set, and returns what each
// lazy span of that names, in the order they ended: the last one ends the
// evaluation. The adoptions that they name are returned apart, one value for
// each span that names some.
func (e evidenceEngine) evaluate(t *testing.T, res dagql.ObjectResult[*Directory], fails bool) (spans []map[string]any, adopted []any) {
	t.Helper()
	spans = e.named(t, true, func() dagql.AnyResult {
		err := e.cache.Evaluate(e.ctx, res)
		assert.Equal(t, fails, err != nil, "%v", err)
		return res
	})
	assert.Assert(t, len(spans) > 0)
	for _, named := range spans {
		if names, ok := named[telemetryattrs.CacheRunAdoptersAttr]; ok {
			adopted = append(adopted, names)
			delete(named, telemetryattrs.CacheRunAdoptersAttr)
		}
	}
	return spans, adopted
}

// callKey is what an unbound entry goes by once every input of its call is
// bound, where that isn't its recipe digest.
func (e evidenceEngine) callKey(t *testing.T, res dagql.ObjectResult[*Directory]) string {
	t.Helper()
	frame, err := res.ResultCall()
	assert.NilError(t, err)
	key, err := frame.CallKey(e.ctx)
	assert.NilError(t, err)
	recipe, err := frame.RecipeDigest(e.ctx)
	assert.NilError(t, err)
	assert.Assert(t, key != recipe)
	return key.String()
}

// evidenceRun is engine b just after it has merged engine a's run of a step
// that it had made and not run.
type evidenceRun struct {
	b        evidenceEngine
	provider *testutil.Provider
	// head is what the step u is over, and over a step over u that only b has.
	head, u, over dagql.ObjectResult[*Directory]
	// held is what b's entry of the step names once it holds a's run, and
	// adopted how the span that names its adoption has it.
	held    map[string]any
	adopted []string
}

// plus is held and more.
func (r *evidenceRun) plus(more map[string]any) map[string]any {
	all := maps.Clone(r.held)
	maps.Copy(all, more)
	return all
}

// withEvidenceRun has engine a run a step and engine b make the same call
// without running it, merges a's into b, and runs check.
func withEvidenceRun(t *testing.T, check func(*testing.T, *evidenceRun)) {
	t.Helper()
	a, b := newEvidenceEngine(t, "a"), newEvidenceEngine(t, "b")

	// A call that follows from its inputs holds what its recipe names.
	aHead, named := a.call(t, func() dagql.ObjectResult[*Directory] { return a.query(t, "callRunDirectory") })
	assert.DeepEqual(t, map[string]any{}, named)
	aStep, named := a.call(t, func() dagql.ObjectResult[*Directory] { return a.copyOf(t, aHead, aHead) })
	assert.DeepEqual(t, map[string]any{telemetryattrs.CacheUnboundAttr: "true"}, named)
	spans, adopted := a.evaluate(t, aStep, false)
	ran, err := dagql.ValueDigest(a.ctx, aStep)
	assert.NilError(t, err)
	for _, span := range spans {
		assert.DeepEqual(t, map[string]any{telemetryattrs.CacheValueAttr: ran.String()}, span)
	}
	assert.Equal(t, 0, len(adopted))
	_, named = a.call(t, func() dagql.ObjectResult[*Directory] { return a.copyOf(t, aHead, aHead) })
	assert.DeepEqual(t, map[string]any{telemetryattrs.CacheValueAttr: ran.String()}, named)
	aNumber, ok := dagql.CacheResultNumber(aStep)
	assert.Assert(t, ok)
	runName := a.cache.ReportedIdentity().ID + "/" + strconv.FormatUint(aNumber, 10) + "/0"

	bHead := b.query(t, "callRunDirectory")
	u, named := b.call(t, func() dagql.ObjectResult[*Directory] { return b.copyOf(t, bHead, bHead) })
	assert.DeepEqual(t, map[string]any{telemetryattrs.CacheUnboundAttr: "true"}, named)
	was, err := dagql.ValueDigest(b.ctx, u)
	assert.NilError(t, err)
	// Nothing below this one has run either, so it goes by its recipe.
	over, named := b.call(t, func() dagql.ObjectResult[*Directory] { return b.copyOf(t, u, u) })
	assert.DeepEqual(t, map[string]any{telemetryattrs.CacheUnboundAttr: "true"}, named)
	uNumber, ok := dagql.CacheResultNumber(u)
	assert.Assert(t, ok)

	selection := dagql.ValueSelection{Roots: []dagql.AnyResult{aHead, aStep}}
	for _, res := range selection.Roots {
		selection.Outputs = append(selection.Outputs, dagql.SelectedValueOutput{Result: res, Address: dagql.PersistedPartAddress{Part: "snapshot"}})
	}
	assert.NilError(t, a.cache.WithExportedValues(a.ctx, selection, config.RefConfig{Compression: compression.New(compression.Uncompressed)}, func(_ context.Context, exported *dagql.ExportedValues) error {
		provider := &testutil.Provider{InfoReaderProvider: exported.Chains.Entries[0].Provider}
		b.cache.SetPartContentSource(partTestContentSource{provider})
		reply, err := b.cache.MergeValues(b.ctx, dagql.CloudCacheID, protocoltest.Download(exported.Bundle))
		assert.NilError(t, err)
		assert.Equal(t, 1, len(reply.Adopted))
		check(t, &evidenceRun{
			b: b, provider: provider, head: bHead, u: u, over: over,
			held: map[string]any{
				telemetryattrs.CacheValueAttr:    ran.String(),
				telemetryattrs.CacheValueWasAttr: was.String(),
				telemetryattrs.CacheValueRunAttr: runName,
			},
			adopted: []string{strconv.FormatUint(uNumber, 10) + "/0/" + ran.String() + "/" + was.String() + "/" + runName},
		})
		return nil
	}))
}

// The span of a call and that of a lazy evaluation name an entry as the remote
// cache reads it, and leave out what doesn't apply to it.
func TestCacheEvidenceNamesRuns(t *testing.T) {
	t.Parallel()

	t.Run("a lazy evaluation names a recipe", func(t *testing.T) {
		t.Parallel()
		e := newEvidenceEngine(t, "recipe")
		head := e.query(t, "callRunDirectory")
		var res dagql.ObjectResult[*Directory]
		calls := e.ended(t, false, func() dagql.AnyResult {
			res = e.copyBy(t, "followingCopy", head, head)
			return res
		})
		assert.Equal(t, 1, len(calls))
		// The call's span leaves out the V that is the output it gives. A lazy
		// span gives no output, so it names that V.
		assert.DeepEqual(t, map[string]any{}, runKeys(calls[0]))
		output := calls[0][attribute.Key(telemetry.DagOutputAttr)].AsString()
		assert.Assert(t, output != "")
		spans, adopted := e.evaluate(t, res, false)
		for _, span := range spans {
			assert.DeepEqual(t, map[string]any{telemetryattrs.CacheValueAttr: output}, span)
		}
		assert.Equal(t, 0, len(adopted))
	})

	t.Run("a call names the adoption", func(t *testing.T) {
		t.Parallel()
		withEvidenceRun(t, func(t *testing.T, r *evidenceRun) {
			again := func() dagql.ObjectResult[*Directory] { return r.b.copyOf(t, r.head, r.head) }
			_, named := r.b.call(t, again)
			assert.DeepEqual(t, r.plus(map[string]any{telemetryattrs.CacheRunAdoptersAttr: r.adopted}), named)
			// One span names an adoption.
			_, named = r.b.call(t, again)
			assert.DeepEqual(t, r.held, named)

			// What has not run over an entry that now holds a run goes by
			// its call over that run.
			over, named := r.b.call(t, func() dagql.ObjectResult[*Directory] { return r.b.copyOf(t, r.u, r.u) })
			assert.DeepEqual(t, map[string]any{
				telemetryattrs.CacheUnboundAttr:     "true",
				telemetryattrs.CacheUnboundCallAttr: r.b.callKey(t, over),
			}, named)
		})
	})

	t.Run("a lazy evaluation names the adoption", func(t *testing.T) {
		t.Parallel()
		withEvidenceRun(t, func(t *testing.T, r *evidenceRun) {
			spans, adopted := r.b.evaluate(t, r.u, false)
			for _, span := range spans {
				assert.DeepEqual(t, r.held, span)
			}
			assert.DeepEqual(t, []any{r.adopted}, adopted)
			_, named := r.b.call(t, func() dagql.ObjectResult[*Directory] { return r.b.copyOf(t, r.head, r.head) })
			assert.DeepEqual(t, r.held, named)

			// An evaluation that fails leaves its entry unbound.
			missing := r.b.query(t, "missingDirectory")
			bad, named := r.b.call(t, func() dagql.ObjectResult[*Directory] { return r.b.copyOf(t, r.u, missing) })
			unbound := map[string]any{
				telemetryattrs.CacheUnboundAttr:     "true",
				telemetryattrs.CacheUnboundCallAttr: r.b.callKey(t, bad),
			}
			assert.DeepEqual(t, unbound, named)
			spans, adopted = r.b.evaluate(t, bad, true)
			for _, span := range spans {
				assert.DeepEqual(t, unbound, span)
			}
			assert.Equal(t, 0, len(adopted))
		})
	})

	t.Run("the files of the run can't be fetched", func(t *testing.T) {
		t.Parallel()
		withEvidenceRun(t, func(t *testing.T, r *evidenceRun) {
			// The call runs again for them, so the entry holds another
			// run's files beside the value it names.
			r.provider.BeforeRead = func(context.Context, ocispec.Descriptor) error { return errPartInjectedProvider }
			mixed := r.plus(map[string]any{telemetryattrs.CacheMixedAttr: "true"})
			spans, adopted := r.b.evaluate(t, r.u, false)
			assert.DeepEqual(t, mixed, spans[len(spans)-1])
			for _, span := range spans {
				// A span that ended before the entry closed says nothing of it.
				if _, closed := span[telemetryattrs.CacheMixedAttr]; closed {
					assert.DeepEqual(t, mixed, span)
				} else {
					assert.DeepEqual(t, r.held, span)
				}
			}
			assert.DeepEqual(t, []any{r.adopted}, adopted)
			_, named := r.b.call(t, func() dagql.ObjectResult[*Directory] { return r.b.copyOf(t, r.head, r.head) })
			assert.DeepEqual(t, mixed, named)
		})
	})
}
