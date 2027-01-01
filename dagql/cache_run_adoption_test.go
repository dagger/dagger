package dagql

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
	"golang.org/x/sync/errgroup"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/egraph"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/snapshots/config"
)

// adoptTestValue is a lazy value of parts it can take from another entry, as a
// core File or Container does. Its step makes their snapshots, named after the
// run.
type adoptTestValue struct {
	partTestValue
	steps *adoptTestSteps
	// makes, if set, is the value's step, and returns the name of the snapshot that it
	// makes.
	makes func(context.Context) (string, error)
	host  atomic.Pointer[PartHost]
	// lastOnly has the next evaluation run the last pending part alone.
	lastOnly atomic.Bool
	// busy is how many more captures of the value find it in use.
	busy atomic.Int64
}

func (v *adoptTestValue) EncodePersistedObject(ctx context.Context, enc *PersistEncodeContext) (PersistedObjectEncoding, error) {
	if v.busy.Add(-1) >= 0 {
		return PersistedObjectEncoding{}, fmt.Errorf("%w: adopt test value in use", ErrPersistStateNotReady)
	}
	return v.partTestValue.EncodePersistedObject(ctx, enc)
}

// adoptTestCodec is partTestCodec, with a saved operation that makes each part
// of a value of an adoptTest that asked for one.
type adoptTestCodec struct{ partTestCodec }

// adoptTestSaved holds, by the name of their values, the steps the saved
// operations of an adoptTest run.
var adoptTestSaved sync.Map

// adoptTestBare starts the names of the values whose records leave the engine without
// their snapshots, as those of core's values do.
const adoptTestBare = "bare "

func (codec adoptTestCodec) NormalizeForeign(v PersistedPayloadVisit) (ForeignPayload, error) {
	value, err := partTestPayload(v)
	if err != nil || !strings.HasPrefix(value.Name, adoptTestBare) {
		return codec.partTestCodec.NormalizeForeign(v)
	}
	for part := range value.Parts {
		value.Parts[part] = partTestState{}
	}
	raw, err := json.Marshal(value.payloadLocked())
	return ForeignPayload{JSON: raw}, err
}

func (adoptTestCodec) RouteParts(v PersistedPayloadVisit, part PartKey) (LazyOperationRoute, error) {
	value, err := partTestPayload(v)
	if err != nil {
		return LazyOperationRoute{}, err
	}
	if _, saved := adoptTestSaved.Load(value.Name); !saved {
		return LazyOperationRoute{}, nil
	}
	return LazyOperationRoute{
		Group:            LazyGroupAddress{OutputPath: v.Path, Group: LazyGroupWhole},
		WriteSet:         []PersistedPartAddress{{OutputPath: v.Path, Part: part}},
		HasLazyOperation: true,
	}, nil
}

func (adoptTestCodec) PrepareLazyOperation(_ context.Context, _ *PersistDecodeContext, record PersistedRecord, route LazyOperationRoute) (LazyOperationInvocation, error) {
	value := new(partTestValue)
	if err := json.Unmarshal(record.Envelope.ObjectJSON, value); err != nil {
		return nil, err
	}
	steps, ok := adoptTestSaved.Load(value.Name)
	if !ok {
		return nil, fmt.Errorf("adopt test: no saved operation for %q", value.Name)
	}
	return &adoptTestOperation{steps: steps.(*adoptTestSteps), value: newPartTestValue(value.Name, value.Parts), writes: route.WriteSet}, nil
}

type adoptTestOperation struct {
	steps  *adoptTestSteps
	value  *partTestValue
	writes []PersistedPartAddress
}

func (op *adoptTestOperation) Run(context.Context) error {
	snapshot := fmt.Sprintf("saved-%d", op.steps.runs.Add(1))
	parts := op.value.Parts
	for _, write := range op.writes {
		parts[string(write.Part)] = partTestState{Snapshot: snapshot}
	}
	op.value = newPartTestValue(op.value.Name, parts)
	return nil
}

func (op *adoptTestOperation) Capture(ctx context.Context, enc *PersistEncodeContext) (PersistedObjectEncoding, error) {
	return op.value.EncodePersistedObject(ctx, enc)
}

func (*adoptTestOperation) Release(context.Context) error { return nil }

// adoptTestSteps counts the runs of the steps of a server, and holds them
// while hold is set.
type adoptTestSteps struct {
	name string
	runs atomic.Int64
	hold chan struct{}
}

func (*adoptTestValue) Type() *ast.Type {
	return &ast.Type{NamedType: "AdoptTestValue", NonNull: true}
}

func (*adoptTestValue) DecodePersistedObject(ctx context.Context, dec *PersistDecodeContext, raw json.RawMessage) (Typed, error) {
	value := new(adoptTestValue)
	if err := json.Unmarshal(raw, &value.partTestValue); err != nil {
		return nil, err
	}
	links, err := dec.SnapshotRoles(ctx)
	if err != nil {
		return nil, err
	}
	value.links = links
	// A value back from a restart runs its step under another name.
	value.steps = &adoptTestSteps{name: "restored"}
	return value, nil
}

func (v *adoptTestValue) BindPartHost(host *PartHost) { v.host.Store(host) }

// pending is the parts the value has no snapshot of.
func (v *adoptTestValue) pending() (parts []PartKey) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	for _, part := range slices.Sorted(maps2Keys(v.Parts)) {
		if v.Parts[part].Snapshot == "" {
			parts = append(parts, PartKey(part))
		}
	}
	return parts
}

// run makes the snapshots of parts.
func (v *adoptTestValue) run(parts ...PartKey) {
	v.fill(v.steps.next(), parts)
}

// next names the snapshots of another run.
func (s *adoptTestSteps) next() string {
	return fmt.Sprintf("%s-%d", s.name, s.runs.Add(1))
}

// fill gives the value its snapshot of parts.
func (v *adoptTestValue) fill(snapshot string, parts []PartKey) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, part := range parts {
		v.Parts[string(part)] = partTestState{Snapshot: snapshot}
		v.links = append(v.links, PersistedSnapshotRefLink{Role: string(part), RefKey: snapshot})
	}
	slices.SortFunc(v.links, func(a, b PersistedSnapshotRefLink) int { return cmp.Compare(a.Role, b.Role) })
	v.rev.Add(1)
}

func (v *adoptTestValue) LazyEvalFunc() LazyEvalFunc {
	parts := v.pending()
	if len(parts) == 0 {
		return nil
	}
	return func(ctx context.Context) error {
		if v.lastOnly.Swap(false) {
			parts = parts[len(parts)-1:]
		}
		return v.host.Load().RunNative(ctx, LazyGroupWhole, parts, func(ctx context.Context) error {
			if v.steps.hold != nil {
				<-v.steps.hold
			}
			if v.makes != nil {
				snapshot, err := v.makes(ctx)
				if err == nil {
					v.fill(snapshot, parts)
				}
				return err
			}
			v.run(parts...)
			return nil
		})
	}
}

func init() {
	RegisterPersistedObjectFamily(PersistedObjectFamily{
		Name:     "dagql_test.AdoptTest",
		Typed:    (*adoptTestValue)(nil),
		Visitor:  adoptTestCodec{},
		Transfer: adoptTestCodec{},
	})
}

// adoptTestMadeFrom is what a step that follows from self makes: a snapshot
// that says which of self's it was made from, the same at every run.
func adoptTestMadeFrom(c *Cache, self ObjectResult[*adoptTestValue]) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		if err := c.Evaluate(ctx, self); err != nil {
			return "", err
		}
		for _, link := range partTestAppliedLinks(self) {
			if link.Role == "snapshot" {
				return "of-" + link.RefKey, nil
			}
		}
		return "", errors.New("adopt test: the value has no snapshot")
	}
}

// adoptTest is a server with x and y, two calls that can differ, the lazy step
// made over either or over one of its own values, step, which reads what lazy made
// without running it, and proj, a step that follows from its value and makes a part
// of its own when it is evaluated. A call of lazy made before x and y are found equal
// has an entry of its own.
type adoptTest struct {
	t     *testing.T
	ctx   context.Context
	c     *Cache
	srv   *Server
	steps *adoptTestSteps
	// ran has lazy return a value that has already run.
	ran bool
	// during runs in the next call of lazy, after its lookup, and duringStep
	// in the next call of step or pass.
	during     func()
	duringStep func()
	// extra, if set, names a second part of the values of lazy.
	extra string
	// saved gives the values of lazy a saved operation.
	saved  bool
	reads  atomic.Int64
	passes atomic.Int64
	// calls counts the calls of lazy that ran.
	calls atomic.Int32
}

func newAdoptTest(t *testing.T, path string) *adoptTest {
	t.Helper()
	base := cacheTestContext(t.Context())
	c, err := NewCache(base, path, &partTestManager{}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.CloseDiscardingPersistence()) })
	w := &adoptTest{t: t, c: c, srv: cacheTestServer(t), steps: &adoptTestSteps{name: "run"}}
	w.ctx = srvToContext(ContextWithCache(base, c), w.srv)

	object := func(ctx context.Context, value int) (ObjectResult[*cacheTestObject], error) {
		return NewObjectResultForCurrentCall(ctx, w.srv, &cacheTestObject{Value: value})
	}
	value := func() *adoptTestValue {
		return &adoptTestValue{partTestValue: partTestValue{Name: "value", Parts: map[string]partTestState{"snapshot": {}}}, steps: w.steps}
	}
	lazy := func(ctx context.Context) (ObjectResult[*adoptTestValue], error) {
		w.calls.Add(1)
		if during := w.during; during != nil {
			w.during = nil
			during()
		}
		made := value()
		if w.saved {
			made.Name = "saved by " + w.t.Name()
			adoptTestSaved.Store(made.Name, w.steps)
			w.t.Cleanup(func() { adoptTestSaved.Delete(made.Name) })
		}
		if w.extra != "" {
			made.Parts[w.extra] = partTestState{}
		}
		if w.ran {
			made.run(made.pending()...)
		}
		return NewObjectResultForCurrentCall(ctx, w.srv, made)
	}
	input := func(ctx context.Context) (ObjectResult[*adoptTestValue], error) {
		made := value()
		made.steps = &adoptTestSteps{name: "input"}
		made.run("snapshot")
		return NewObjectResultForCurrentCall(ctx, w.srv, made)
	}
	Fields[cacheTestQuery]{
		// base is an input whose value is its call's, unlike x, y and z.
		NodeFunc("base", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (ObjectResult[*adoptTestValue], error) {
			return input(ctx)
		}).IsPersistable().FollowsFromInputs(),
		NodeFunc("x", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (ObjectResult[*adoptTestValue], error) {
			return input(ctx)
		}).IsPersistable(),
		NodeFunc("y", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (ObjectResult[*adoptTestValue], error) {
			return input(ctx)
		}).IsPersistable(),
		NodeFunc("z", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (ObjectResult[*adoptTestValue], error) {
			return input(ctx)
		}).IsPersistable(),
		NodeFunc("p1", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (ObjectResult[*cacheTestObject], error) {
			return object(ctx, 1)
		}),
		NodeFunc("p2", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (ObjectResult[*cacheTestObject], error) {
			return object(ctx, 2)
		}),
		NodeFunc("p3", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (ObjectResult[*cacheTestObject], error) {
			return object(ctx, 3)
		}),
	}.Install(w.srv)
	Fields[*adoptTestValue]{
		NodeFunc("lazy", func(ctx context.Context, _ ObjectResult[*adoptTestValue], _ struct{}) (ObjectResult[*adoptTestValue], error) {
			return lazy(ctx)
		}).IsPersistable(),
		NodeFunc("step", func(ctx context.Context, _ ObjectResult[*adoptTestValue], _ struct{}) (ObjectResult[*cacheTestObject], error) {
			if during := w.duringStep; during != nil {
				w.duringStep = nil
				during()
			}
			return object(ctx, int(w.reads.Add(1)))
		}).IsPersistable(),
		NodeFunc("pure", func(ctx context.Context, _ ObjectResult[*adoptTestValue], _ struct{}) (ObjectResult[*adoptTestValue], error) {
			return input(ctx)
		}).IsPersistable().FollowsFromInputs(),
		NodeFunc("proj", func(ctx context.Context, self ObjectResult[*adoptTestValue], _ struct{}) (ObjectResult[*adoptTestValue], error) {
			made := value()
			made.makes = adoptTestMadeFrom(c, self)
			return NewObjectResultForCurrentCall(ctx, w.srv, made)
		}).IsPersistable().FollowsFromInputs(),
		// declared is proj found by an identity that doesn't say which run of its
		// parent it is made from, as Directory.withPlatform's result is.
		NodeFuncWithDynamicInputs("declared", func(ctx context.Context, self ObjectResult[*adoptTestValue], _ struct{}) (ObjectResult[*adoptTestValue], error) {
			made := value()
			made.makes = adoptTestMadeFrom(c, self)
			return NewObjectResultForCurrentCall(ctx, w.srv, made)
		}, func(_ context.Context, _ ObjectResult[*adoptTestValue], _ struct{}, req *CallRequest) error {
			dig := digest.FromString("declared")
			req.ExtraDigests = append(req.ExtraDigests, call.ExtraDigest{Label: call.ExtraDigestLabelContent, Digest: dig}, call.ExtraDigest{Label: ExtraDigestLabelPlatform, Digest: dig})
			return nil
		}).IsPersistable().FollowsFromInputs(),
		// both is a following step over two values: self and the other named.
		NodeFunc("both", func(ctx context.Context, _ ObjectResult[*adoptTestValue], _ struct{ Other ID[*adoptTestValue] }) (ObjectResult[*adoptTestValue], error) {
			return input(ctx)
		}).IsPersistable().FollowsFromInputs(),
		// made is a value read out of the parent's snapshot.
		NodeFunc("made", func(ctx context.Context, self ObjectResult[*adoptTestValue], _ struct{}) (String, error) {
			made, err := adoptTestMadeFrom(c, self)(ctx)
			return NewString(made), err
		}).IsPersistable().FollowsFromInputs(),
		// pass answers each call of it with a result another call made.
		NodeFunc("pass", func(ctx context.Context, _ ObjectResult[*adoptTestValue], _ struct{}) (ObjectResult[*cacheTestObject], error) {
			if during := w.duringStep; during != nil {
				w.duringStep = nil
				during()
			}
			made, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: fmt.Sprintf("p%d", w.passes.Add(1))})
			if err != nil {
				return ObjectResult[*cacheTestObject]{}, err
			}
			return made.(ObjectResult[*cacheTestObject]), nil
		}).IsPersistable(),
	}.Install(w.srv)
	return w
}

// session is the context of another session of the server.
func (w *adoptTest) session(id string) context.Context {
	return engine.ContextWithClientMetadata(w.ctx, &engine.ClientMetadata{ClientID: id, SessionID: id})
}

func (w *adoptTest) selectIn(ctx context.Context, self AnyResult, field string) AnyResult {
	w.t.Helper()
	parent := w.srv.Root()
	if self != nil {
		parent = self.(AnyObjectResult)
	}
	res, err := parent.Select(ctx, w.srv, Selector{Field: field})
	require.NoError(w.t, err)
	return res
}

func (w *adoptTest) sel(self AnyResult, field string) AnyResult {
	w.t.Helper()
	return w.selectIn(w.ctx, self, field)
}

// equate teaches the cache that x and y, or the fields named, gave the same
// value.
func (w *adoptTest) equate(fields ...string) {
	w.t.Helper()
	content := digest.FromString("the same input")
	if len(fields) == 0 {
		fields = []string{"x", "y"}
	}
	for _, field := range fields {
		require.NoError(w.t, w.c.TeachContentDigest(w.ctx, w.sel(nil, field), content))
	}
}

// evaluate runs res's step, or takes its part, and returns its snapshot.
func (w *adoptTest) evaluate(res AnyResult) string {
	w.t.Helper()
	require.NoError(w.t, w.c.Evaluate(w.ctx, res))
	require.NoError(w.t, w.c.Evaluate(w.ctx, res))
	for _, link := range partTestAppliedLinks(res) {
		if link.Role == "snapshot" {
			return link.RefKey
		}
	}
	w.t.Fatal("no snapshot")
	return ""
}

func (w *adoptTest) id(res AnyResult) sharedResultID {
	return res.cacheSharedResult().id
}

// lose takes from res the snapshot of its part.
func (w *adoptTest) lose(res AnyResult) {
	w.t.Helper()
	made, ok := UnwrapAs[*adoptTestValue](res)
	require.True(w.t, ok)
	made.mu.Lock()
	defer made.mu.Unlock()
	made.Parts["snapshot"] = partTestState{}
	made.links = nil
	made.rev.Add(1)
}

// served reports whether session, which holds nothing yet, is given res when it
// asks for lazy over the input.
func (w *adoptTest) served(session, input string, res AnyResult) bool {
	w.t.Helper()
	ctx := w.session(session)
	return w.id(w.selectIn(ctx, w.selectIn(ctx, nil, input), "lazy")) == w.id(res)
}

// restrict makes res a value that only a session holding handle may be served,
// and binds handle in session.
func (w *adoptTest) restrict(res AnyResult, session context.Context, handle SessionResourceHandle) {
	w.t.Helper()
	// res is the resource's own value, as a secret is: publications work its
	// requirements out again from it.
	res.cacheSharedResult().sessionResourceHandle = handle
	requireSessionResource(w.c, res, handle)
	client, err := engine.ClientMetadataFromContext(session)
	require.NoError(w.t, err)
	require.NoError(w.t, w.c.BindSessionResource(session, client.SessionID, client.ClientID, handle, "value"))
}

// pass is the entry that answers pass over the value of the input field.
func (w *adoptTest) pass(ctx context.Context, input string) sharedResultID {
	w.t.Helper()
	return w.id(w.selectIn(ctx, w.selectIn(ctx, nil, input), "pass"))
}

// Two entries of a step over inputs that are found equal hold one run's value,
// whichever of the two facts is learned last.
func TestCacheUnrunEntryTakesARunOfItsCall(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]func(*adoptTest) (AnyResult, AnyResult){
		"the other runs": func(w *adoptTest) (AnyResult, AnyResult) {
			a, u := w.sel(w.sel(nil, "x"), "lazy"), w.sel(w.sel(nil, "y"), "lazy")
			w.equate()
			w.evaluate(a)
			return a, u
		},
		"their inputs are found equal": func(w *adoptTest) (AnyResult, AnyResult) {
			a, u := w.sel(w.sel(nil, "x"), "lazy"), w.sel(w.sel(nil, "y"), "lazy")
			w.evaluate(a)
			w.equate()
			return a, u
		},
		"the other is published having run": func(w *adoptTest) (AnyResult, AnyResult) {
			u := w.sel(w.sel(nil, "y"), "lazy")
			x := w.sel(nil, "x")
			w.ran, w.during = true, func() { w.equate() }
			return w.sel(x, "lazy"), u
		},
		"it is published after the other ran": func(w *adoptTest) (AnyResult, AnyResult) {
			a := w.sel(w.sel(nil, "x"), "lazy")
			w.evaluate(a)
			y := w.sel(nil, "y")
			w.during = func() { w.equate() }
			return a, w.sel(y, "lazy")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w := newAdoptTest(t, "")
			a, u := tc(w)
			require.NotEqual(t, w.id(a), w.id(u))
			require.Equal(t, "run-1", w.evaluate(u))
			require.EqualValues(t, 1, w.steps.runs.Load())
			want, err := ValueDigest(w.ctx, a)
			require.NoError(t, err)
			got, err := ValueDigest(w.ctx, u)
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
}

// An entry whose step is running keeps its own run.
func TestCacheRunningEntryTakesNoRun(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	a, u := w.sel(w.sel(nil, "x"), "lazy"), w.sel(w.sel(nil, "y"), "lazy")
	require.Equal(t, "run-1", w.evaluate(a))

	w.steps.hold = make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- w.c.Evaluate(w.ctx, u) }()
	gate := u.cacheSharedResult().partGateCell()
	require.Eventually(t, func() bool {
		g := gate.gate.Load()
		if g == nil {
			return false
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		return len(g.groups) > 0 && g.groups[0].state.phase == LazyEvaluationRunning
	}, time.Minute, time.Millisecond)
	w.equate()
	close(w.steps.hold)
	require.NoError(t, <-done)
	require.Equal(t, "run-2", w.evaluate(u))
	ofA, err := ValueDigest(w.ctx, a)
	require.NoError(t, err)
	ofU, err := ValueDigest(w.ctx, u)
	require.NoError(t, err)
	require.NotEqual(t, ofA, ofU)
}

// The entries of a step over an entry that takes a run take the runs made over
// that run's value.
func TestCacheRunAdoptionReachesTheStepsAbove(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	a := w.sel(w.sel(nil, "x"), "lazy")
	w.evaluate(a)
	c := w.sel(a, "lazy")
	require.Equal(t, "run-2", w.evaluate(c))
	u := w.sel(w.sel(nil, "y"), "lazy")
	v := w.sel(u, "lazy")

	w.equate()
	require.Equal(t, "run-2", w.evaluate(v))
	require.Equal(t, "run-1", w.evaluate(u))
	require.EqualValues(t, 2, w.steps.runs.Load())
}

// What was asked over an entry before it took a run is answered the same
// after, whichever session asks, and over the other entry of the run too.
func TestCacheStepOverAnAdoptedRunKeepsItsAnswer(t *testing.T) {
	t.Parallel()

	for name, sessions := range map[string][2]string{
		"two sessions": {"first", "second"},
		"one session":  {"first", "first"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w := newAdoptTest(t, "")
			first, second := w.session(sessions[0]), w.session(sessions[1])
			a := w.selectIn(first, w.sel(nil, "x"), "lazy")
			w.evaluate(a)
			overA := w.selectIn(first, a, "step")
			u := w.selectIn(second, w.sel(nil, "y"), "lazy")
			overU := w.selectIn(second, u, "step")
			require.NotEqual(t, w.id(overA), w.id(overU))

			w.equate()
			// A request whose keys are derived before anything is named again.
			got, err := w.c.resultIDForCall(second, sessions[1], overU.cacheSharedResult().loadResultCall())
			require.NoError(t, err)
			require.Equal(t, w.id(overU), got)
			require.Equal(t, "run-1", w.evaluate(u))
			for _, ctx := range []context.Context{first, second} {
				require.Equal(t, w.id(overU), w.id(w.selectIn(ctx, u, "step")))
				require.Equal(t, w.id(overA), w.id(w.selectIn(ctx, a, "step")))
			}
			require.EqualValues(t, 2, w.reads.Load())
		})
	}
}

// A chain through a following step, asked whole again after the adoption, is
// answered as it was. The adopter's chain is made first, so that its entries
// have the lower numbers.
func TestCacheChainThroughAFollowingStepKeepsItsAnswer(t *testing.T) {
	t.Parallel()

	chain := func(w *adoptTest, input string) (pure, step AnyResult) {
		pure = w.sel(w.sel(w.sel(nil, input), "lazy"), "pure")
		return pure, w.sel(pure, "step")
	}
	t.Run("both asked before", func(t *testing.T) {
		t.Parallel()

		w := newAdoptTest(t, "")
		a := w.sel(w.sel(nil, "x"), "lazy")
		w.evaluate(a)
		pureU, overU := chain(w, "y")
		pureA, overA := chain(w, "x")
		require.NotEqual(t, w.id(overA), w.id(overU))
		ofA, err := ValueDigest(w.ctx, pureA)
		require.NoError(t, err)
		ofU, err := ValueDigest(w.ctx, pureU)
		require.NoError(t, err)

		w.equate()
		for range 2 {
			gotPure, got := chain(w, "x")
			require.Equal(t, w.id(pureA), w.id(gotPure))
			require.Equal(t, w.id(overA), w.id(got))
			gotPure, got = chain(w, "y")
			require.Equal(t, w.id(pureU), w.id(gotPure))
			require.Equal(t, w.id(overU), w.id(got))
		}
		renamed, err := ValueDigest(w.ctx, pureU)
		require.NoError(t, err)
		require.Equal(t, ofA, renamed)
		// An ID taken before the adoption loads the entry it was taken of.
		for value, made := range map[digest.Digest]AnyResult{ofA: pureA, ofU: pureU} {
			got, err := w.c.holdValue(w.ctx, "loader", nil, value)
			require.NoError(t, err)
			require.Equal(t, w.id(made), got)
		}
	})
	t.Run("a step then taught equal to its receiver", func(t *testing.T) {
		t.Parallel()

		w := newAdoptTest(t, "")
		a := w.sel(w.sel(nil, "x"), "lazy")
		w.evaluate(a)
		u := w.sel(w.sel(nil, "y"), "lazy")
		pureU, _ := chain(w, "y")
		pureA, overA := chain(w, "x")

		w.equate()
		require.NoError(t, w.c.TeachCallEquivalentToResult(w.ctx, "", pureU.cacheSharedResult().loadResultCall(), u))
		for range 2 {
			gotPure, got := chain(w, "x")
			require.Equal(t, w.id(pureA), w.id(gotPure))
			require.Equal(t, w.id(overA), w.id(got))
			require.Equal(t, w.id(pureU), w.id(w.sel(u, "pure")))
		}
	})
	t.Run("the adopter's asked before", func(t *testing.T) {
		t.Parallel()

		w := newAdoptTest(t, "")
		a := w.sel(w.sel(nil, "x"), "lazy")
		w.evaluate(a)
		pureU, overU := chain(w, "y")

		w.equate()
		for range 2 {
			gotPure, got := chain(w, "x")
			require.Equal(t, w.id(pureU), w.id(gotPure))
			require.Equal(t, w.id(overU), w.id(got))
		}
	})
}

// The value digest of a step above an entry that took a run is the one over that
// run, before any call has named the step again.
func TestValueDigestIsOverTheRunTakenBelow(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	a := w.sel(w.sel(nil, "x"), "lazy")
	w.evaluate(a)
	overA, overU := w.sel(a, "pure"), w.sel(w.sel(w.sel(nil, "y"), "lazy"), "pure")
	want, err := ValueDigest(w.ctx, overA)
	require.NoError(t, err)

	w.equate()
	require.True(t, w.c.renamesPending.Load(), "the step above waits to be named again")
	got, err := ValueDigest(w.ctx, overU)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

// A following step published while its receiver takes a run is named over that
// run too.
func TestCacheFollowingStepPublishedAcrossAnAdoptionIsNamedAgain(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	a := w.sel(w.sel(nil, "x"), "lazy")
	w.evaluate(a)
	u := w.sel(w.sel(nil, "y"), "lazy")

	w.c.testBeforePublicationIndex = func(*ongoingCall) {
		w.c.testBeforePublicationIndex = nil
		w.equate()
		w.c.renameAboveAdopted(w.ctx)
	}
	pure := w.sel(u, "pure")
	w.c.renameAboveAdopted(w.ctx)
	want, err := w.c.callKey(pure.cacheSharedResult().loadResultCall())
	require.NoError(t, err)
	got, err := ValueDigest(w.ctx, pure)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, w.id(pure), w.id(w.sel(u, "pure")))
}

// So is one published once a rename has listed the steps above the entry, and
// before it has named the one that this is over. No other step is named again
// for it, and no row names it by the V it was made with.
func TestCacheFollowingStepPublishedDuringARenameIsNamedAgain(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	w.evaluate(w.made(w.ctx, "x"))
	u := w.made(w.ctx, "y")
	pure, beside := w.sel(u, "pure"), w.sel(u, "proj")
	frame := cacheTestIntCall("over-pure")
	frame.Receiver = w.arg(pure)

	var listed [][]sharedResultID
	started, published, renamed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	w.c.testRenamesListed = func(steps []*sharedResult) {
		var ids []sharedResultID
		for _, step := range steps {
			ids = append(ids, step.id)
		}
		listed = append(listed, ids)
		if len(listed) == 1 {
			close(started)
			<-published
		}
	}
	w.c.testBeforePublicationIndex = func(*ongoingCall) {
		w.c.testBeforePublicationIndex = nil
		go func() {
			defer close(renamed)
			w.c.renameAboveAdopted(w.ctx)
		}()
		<-started
	}
	var was digest.Digest
	made, err := w.c.GetOrInitCall(w.ctx, "test-session", w.srv, &CallRequest{ResultCall: frame.clone()}, func(context.Context) (AnyResult, error) {
		w.equate()
		return NewResultForCall(&attachHookValue{Int: NewInt(1), hook: func(self AnyResult) {
			was = heldRowTestV(t, w.c, self)
			close(published)
			<-renamed
		}}, frame.clone())
	})
	require.NoError(t, err)
	require.Equal(t, entryAdopted, landingTestEntry(t, w.c, w.id(u)).state)

	want, err := w.c.callKey(made.cacheSharedResult().loadResultCall())
	require.NoError(t, err)
	require.NotEqual(t, was, want)
	require.Equal(t, want, heldRowTestV(t, w.c, made))
	require.Equal(t, RowName{EntryName: protocol.EntryName{Value: want, Was: was}}, testRowName(t, w.ctx, w.c, made.cacheSharedResult()))
	require.Len(t, listed, 2)
	require.ElementsMatch(t, []sharedResultID{w.id(pure), w.id(beside)}, listed[0])
	require.Equal(t, []sharedResultID{w.id(made)}, listed[1])
}

// hookedRoot is a root of an export that runs hook as the export first reads it,
// which is before the export takes the graph lock.
type hookedRoot struct {
	AnyResult
	once *sync.Once
	hook func()
}

func (r hookedRoot) cacheSharedResult() *sharedResult {
	r.once.Do(r.hook)
	return r.AnyResult.cacheSharedResult()
}

// A step above an entry that takes a run as an export starts isn't held for the
// recipient by the V it had until then.
func TestAnExportNamesTheStepsAboveARunTakenAsItStarts(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	w.evaluate(w.made(w.ctx, "x"))
	u := w.made(w.ctx, "y")
	pure := w.sel(u, "pure")
	known := NewKnownRows()
	export := func(root AnyResult) TransferredValue {
		t.Helper()
		var row TransferredValue
		selection := ValueSelection{Roots: []AnyResult{root}, Known: known}
		require.NoError(t, w.c.WithExportedValues(w.ctx, selection, config.RefConfig{}, func(_ context.Context, values *ExportedValues) error {
			known.Merged(values.Rows)
			row = heldTestRow(t, values.Bundle, uint64(w.id(pure)))
			return nil
		}))
		return row
	}

	export(pure)
	was := heldRowTestV(t, w.c, pure)
	require.Equal(t, &HeldRow{V: was, Unbound: true}, export(pure).Held)
	row := export(hookedRoot{AnyResult: pure, once: new(sync.Once), hook: func() { w.equate() }})
	require.Equal(t, entryAdopted, landingTestEntry(t, w.c, w.id(u)).state)
	require.Nil(t, row.Held, "its record goes again")
	require.NotEqual(t, was, heldRowTestV(t, w.c, pure))
}

// Entries take runs while sessions publish following steps above them, read
// their rows and export them. What a row or an export names as bound keeps that
// V, and every following step ends with the V its call derives.
func TestCacheStepsPublishedAmidAdoptionsAreNamedOnce(t *testing.T) {
	t.Parallel()

	const (
		rounds   = 75
		pairs    = 2
		sessions = 4
	)
	w := newAdoptTest(t, "")
	// A while in which the others go on.
	pause := func() { time.Sleep(rand.N(100 * time.Microsecond)) }
	w.c.testRenamesListed = func([]*sharedResult) { pause() }
	input := func(ctx context.Context) (ObjectResult[*adoptTestValue], error) {
		made := &adoptTestValue{partTestValue: partTestValue{Name: "value", Parts: map[string]partTestState{"snapshot": {}}}, steps: &adoptTestSteps{name: "input"}}
		made.run("snapshot")
		return NewObjectResultForCurrentCall(ctx, w.srv, made)
	}
	Fields[cacheTestQuery]{
		NodeFunc("in", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{ N Int }) (ObjectResult[*adoptTestValue], error) {
			return input(ctx)
		}).IsPersistable(),
	}.Install(w.srv)
	Fields[*adoptTestValue]{
		NodeFunc("over", func(ctx context.Context, _ ObjectResult[*adoptTestValue], _ struct{ N Int }) (ObjectResult[*adoptTestValue], error) {
			pause()
			return input(ctx)
		}).IsPersistable().FollowsFromInputs(),
	}.Install(w.srv)
	sel := func(ctx context.Context, self AnyObjectResult, field string, args ...NamedInput) (AnyObjectResult, error) {
		made, err := self.Select(ctx, w.srv, Selector{Field: field, Args: args})
		if err != nil {
			return nil, err
		}
		return made.(AnyObjectResult), nil
	}
	n := func(n int) NamedInput { return NamedInput{Name: "n", Value: NewInt(n)} }

	// bound are the Vs that entries were named by as bound, and by what.
	var mu sync.Mutex
	bound := map[sharedResultID]map[digest.Digest]string{}
	names := func(number uint64, value digest.Digest, by string) {
		mu.Lock()
		defer mu.Unlock()
		id := sharedResultID(number)
		if bound[id] == nil {
			bound[id] = map[digest.Digest]string{}
		}
		bound[id][value] = by
	}
	// report names step as its row does, with the adoptions that the row takes,
	// and as an export to a recipient that has known.
	report := func(ctx context.Context, step AnyObjectResult, known *KnownRows) error {
		state, ok := w.c.resultState(ctx, step.cacheSharedResult(), nil)
		if !ok {
			return errors.New("the step has no entry")
		}
		if !state.Name.Unbound {
			names(uint64(w.id(step)), state.Name.Value, "a row")
		}
		for _, adoption := range w.c.unreported.take() {
			if !adoption.Unbound {
				names(adoption.Number, adoption.Value, "an adoption")
			}
		}
		err := w.c.WithExportedValues(ctx, ValueSelection{Roots: []AnyResult{step}, Known: known}, config.RefConfig{}, func(_ context.Context, values *ExportedValues) error {
			known.Merged(values.Rows)
			for _, row := range values.Bundle.Rows {
				if row.Held != nil && !row.Held.Unbound {
					names(row.Number, row.Held.V, "a held row")
				}
			}
			return nil
		})
		var leftOut *RootsLeftOutError
		if errors.As(err, &leftOut) {
			return nil
		}
		return err
	}
	for round := range rounds {
		var group errgroup.Group
		start := make(chan struct{})
		var unrun [pairs]AnyObjectResult
		for pair := range pairs {
			var in [2]AnyObjectResult
			for i := range in {
				var err error
				in[i], err = sel(w.ctx, w.srv.Root(), "in", n(2*(pairs*round+pair)+i))
				require.NoError(t, err)
				unrun[pair], err = sel(w.ctx, in[i], "lazy")
				require.NoError(t, err)
				if i == 0 {
					w.evaluate(unrun[pair])
				}
			}
			content := digest.FromString(fmt.Sprint("the same input ", round, pair))
			require.NoError(t, w.c.TeachContentDigest(w.ctx, in[0], content))
			group.Go(func() error {
				<-start
				for range rand.N(10) {
					pause()
				}
				return w.c.TeachContentDigest(w.ctx, in[1], content)
			})
		}
		for session := range sessions {
			ctx, known := w.session(fmt.Sprint("session ", session)), NewKnownRows()
			group.Go(func() error {
				<-start
				// Two sessions make each step.
				who := n(session / 2)
				var over [pairs]AnyObjectResult
				for pair := range over {
					var err error
					if over[pair], err = sel(ctx, unrun[pair], "over", who); err != nil {
						return err
					}
					if err := report(ctx, over[pair], known); err != nil {
						return err
					}
				}
				other, err := over[1].ID()
				if err != nil {
					return err
				}
				both, err := sel(ctx, over[0], "both", NamedInput{Name: "other", Value: NewID[*adoptTestValue](other)})
				if err != nil {
					return err
				}
				if err := report(ctx, both, known); err != nil {
					return err
				}
				top, err := sel(ctx, both, "over", who)
				if err != nil {
					return err
				}
				return report(ctx, top, known)
			})
		}
		close(start)
		require.NoError(t, group.Wait())
		w.c.renameAboveAdopted(w.ctx)
		require.NoError(t, report(w.ctx, unrun[0], NewKnownRows()))
	}

	w.c.egraphMu.RLock()
	entries := slices.Collect(maps.Values(w.c.resultsByID))
	w.c.egraphMu.RUnlock()
	adopted, wrong := 0, 0
	for _, res := range entries {
		if res.runState == entryAdopted {
			adopted++
		}
		if !res.followsLocked() {
			continue
		}
		want, err := w.c.callKey(res.loadResultCall())
		require.NoError(t, err)
		got, err := w.c.entryValue(res, res.loadResultCall())
		require.NoError(t, err)
		if want != got {
			wrong++
		}
		for value, by := range bound[res.id] {
			if value != got {
				t.Errorf("%s named entry %d by a V it no longer has", by, res.id)
			}
		}
	}
	require.Equal(t, rounds*pairs, adopted)
	require.Zero(t, wrong, "steps that hold another V than their call derives")
}

// A step whose answer was registered while an entry took a run, under the key
// of the run the entry had before, is what the session is given when it asks
// again.
func TestCacheStepPublishedAcrossAnAdoptionKeepsItsAnswer(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	second := w.session("second")
	a := w.sel(w.sel(nil, "x"), "lazy")
	w.evaluate(a)
	overA := w.sel(a, "step")
	u := w.selectIn(second, w.sel(nil, "y"), "lazy")

	// The step's keys are derived before the adoption, and it registers after
	// the entries above the adopter were named again.
	w.c.testBeforePublicationIndex = func(*ongoingCall) {
		w.c.testBeforePublicationIndex = nil
		w.equate()
		w.c.renameAboveAdopted(w.ctx)
	}
	overU := w.selectIn(second, u, "step")
	require.NotEqual(t, w.id(overA), w.id(overU))
	require.Equal(t, w.id(overU), w.id(w.selectIn(second, u, "step")))
}

// The answer a step's publication returns, after the entry its call is on was
// taken by another, is what the next identical request gets.
func TestCacheStepRunningAcrossAnAdoptionKeepsItsAnswer(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	a := w.sel(w.sel(nil, "x"), "lazy")
	w.evaluate(a)
	u := w.sel(w.sel(nil, "y"), "lazy")
	overU := w.sel(u, "step")

	w.duringStep = func() {
		w.equate()
		w.c.renameAboveAdopted(w.ctx)
	}
	overA := w.sel(a, "step")
	require.NotEqual(t, w.id(overU), w.id(overA))
	require.Equal(t, w.id(overA), w.id(w.sel(a, "step")))
	require.Equal(t, w.id(overU), w.id(w.sel(u, "step")))
}

// A call answered with a result another call made keeps that answer for the
// session once its receiver takes a run.
func TestCacheAnswerMadeByAnotherCallIsKept(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	first, second := w.session("first"), w.session("second")
	a := w.selectIn(first, w.sel(nil, "x"), "lazy")
	w.evaluate(a)
	overA := w.selectIn(first, a, "pass")
	u := w.selectIn(second, w.sel(nil, "y"), "lazy")
	overU := w.selectIn(second, u, "pass")
	require.NotEqual(t, w.id(overA), w.id(overU))

	w.equate()
	require.Equal(t, w.id(overU), w.id(w.selectIn(second, u, "pass")))
	require.Equal(t, w.id(overA), w.id(w.selectIn(first, a, "pass")))
}

// An answer published across an adoption with a result made before another
// call's answer doesn't take that call's key.
func TestCacheOlderAnswerDoesNotTakeAnotherCallsKey(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	// The result of the second pass call is made first, and so has the lower
	// number.
	w.sel(nil, "p2")
	a := w.sel(w.sel(nil, "x"), "lazy")
	w.evaluate(a)
	u := w.sel(w.sel(nil, "y"), "lazy")
	overA := w.sel(a, "pass")

	w.duringStep = func() { w.equate() }
	overU := w.sel(u, "pass")
	require.NotEqual(t, w.id(overA), w.id(overU))
	for range 2 {
		require.Equal(t, w.id(overA), w.id(w.sel(a, "pass")))
		require.Equal(t, w.id(overU), w.id(w.sel(u, "pass")))
	}
}

// A call that has been answered keeps its answer when it is then taught equal
// to its receiver, as a call that turns out to change nothing is when it runs.
func TestCacheCallTaughtEqualToItsReceiverKeepsItsAnswer(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	x := w.sel(nil, "x")
	w.sel(x, "step")
	noop := w.sel(x, "pure")
	over := w.sel(noop, "step")

	require.NoError(t, w.c.TeachCallEquivalentToResult(w.ctx, "", noop.cacheSharedResult().loadResultCall(), x))
	require.Equal(t, w.id(noop), w.id(w.sel(x, "pure")))
	require.Equal(t, w.id(over), w.id(w.sel(w.sel(x, "pure"), "step")))
}

// A call taught equal to its receiver, which was made first, keeps answering as
// it did over another input of the same content, and so does what stands on its
// answer.
func TestCacheCallTaughtEqualToItsReceiverKeepsItsAnswerOverEqualContent(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	x, y := w.sel(nil, "x"), w.sel(nil, "y")
	noop := w.sel(x, "pure")
	over := w.sel(noop, "step")
	require.NoError(t, w.c.TeachCallEquivalentToResult(w.ctx, "", noop.cacheSharedResult().loadResultCall(), x))
	w.equate()

	require.NotEqual(t, w.id(x), w.id(y))
	require.Equal(t, w.id(noop), w.id(w.sel(y, "pure")))
	require.Equal(t, w.id(over), w.id(w.sel(w.sel(y, "pure"), "step")))
}

// Each session keeps the answer a call gave it first, however many sessions
// with other resources were given their own after it.
func TestCacheAnswerForAnotherSessionLeavesTheKeyItsEntry(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	a, b, c := w.session("a"), w.session("b"), w.session("c")
	// The result of the second pass call is made first, and that of the third
	// last, so their numbers don't give the order they answer in.
	p2, p1, p3 := w.sel(nil, "p2"), w.sel(nil, "p1"), w.sel(nil, "p3")
	w.restrict(p1, a, "r")
	w.restrict(p2, b, "s")

	require.Equal(t, w.id(p1), w.pass(a, "x"))
	require.Equal(t, w.id(p2), w.pass(b, "x"))
	require.Equal(t, w.id(p3), w.pass(c, "x"))
	for range 2 {
		require.Equal(t, w.id(p2), w.pass(b, "x"))
		require.Equal(t, w.id(p1), w.pass(a, "x"))
		require.Equal(t, w.id(p3), w.pass(c, "x"))
	}
}

// A session keeps its answer when its inputs are found equal to others, over
// which the call was answered with an older entry that it may use.
func TestCacheAnswerIsKeptWhenAnOlderEntryComesToAnswerTheCall(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	with, without := w.session("with"), w.session("without")
	p1, p3, p2 := w.sel(nil, "p1"), w.sel(nil, "p3"), w.sel(nil, "p2")
	w.restrict(p2, with, "r")

	require.Equal(t, w.id(p1), w.pass(w.ctx, "y"))
	require.Equal(t, w.id(p2), w.pass(with, "x"))
	require.Equal(t, w.id(p3), w.pass(without, "x"))
	require.Equal(t, w.id(p3), w.pass(without, "x"))
	w.equate()
	require.Equal(t, w.id(p3), w.pass(without, "x"))
	require.Equal(t, w.id(p2), w.pass(with, "x"))
}

// An entry that takes a run, and one that had already taken one over it, hold
// it under one V.
func TestCacheRunKeepsItsNameAcrossTheEntriesThatHoldIt(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	a := w.sel(w.sel(nil, "x"), "lazy")
	w.evaluate(a)
	u := w.sel(w.sel(nil, "y"), "lazy")
	b := w.sel(u, "lazy")
	require.Equal(t, "run-2", w.evaluate(b))
	c := w.sel(a, "lazy")

	w.equate()
	require.Equal(t, "run-2", w.evaluate(c))
	w.c.renameAboveAdopted(w.ctx)
	ofB, err := ValueDigest(w.ctx, b)
	require.NoError(t, err)
	ofC, err := ValueDigest(w.ctx, c)
	require.NoError(t, err)
	require.Equal(t, ofB, ofC)
}

// Each entry takes the first run it may hold what that run holds of.
func TestCacheEntryTakesARunItMayHold(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	a := w.sel(w.sel(nil, "x"), "lazy")
	b := w.sel(w.sel(nil, "y"), "lazy")
	u := w.sel(w.sel(nil, "z"), "lazy")
	require.Equal(t, "run-1", w.evaluate(a))
	require.Equal(t, "run-2", w.evaluate(b))
	requireSessionResource(w.c, a.cacheSharedResult(), "a resource the others lack")

	w.equate()
	w.equate("y", "z")
	require.EqualValues(t, w.id(b), landingTestEntry(t, w.c, w.id(u)).run.Number)
	require.Equal(t, "run-2", w.evaluate(u))
	require.EqualValues(t, 2, w.steps.runs.Load())
}

// What an entry holds of a run is kept across a restart, and so is that it
// took one.
func TestCacheRunAdoptionAcrossARestart(t *testing.T) {
	t.Parallel()

	for name, adoptFirst := range map[string]bool{"taken after": false, "taken before": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "cache.db")
			w := newAdoptTest(t, path)
			a, u := w.sel(w.sel(nil, "x"), "lazy"), w.sel(w.sel(nil, "y"), "lazy")
			w.evaluate(a)
			if adoptFirst {
				w.equate()
			}
			ids := []sharedResultID{w.id(a), w.id(u)}
			cacheTestReleaseSession(t, w.c, w.ctx)
			require.NoError(t, w.c.Close(context.Background()))

			w = newAdoptTest(t, path)
			require.Equal(t, CachePersistenceResetNone, w.c.PersistenceResetReason())
			// A lookup over y finds either entry of a run it took: the one
			// that made it is hidden while it looks.
			var made *sharedResult
			if adoptFirst {
				made = w.sel(w.sel(nil, "x"), "lazy").cacheSharedResult()
				require.Equal(t, ids[0], made.id)
				requireSessionResource(w.c, made, "a resource the session lacks")
			}
			u = w.sel(w.sel(nil, "y"), "lazy")
			require.Equal(t, ids[1], w.id(u))
			if made != nil {
				w.c.egraphMu.Lock()
				made.requiredSessionResources = nil
				made.requiredSessionResourcesGen.Add(1)
				w.c.egraphMu.Unlock()
			}
			if !adoptFirst {
				w.equate()
			}
			require.Equal(t, "run-1", w.evaluate(u))
		})
	}
}

// A record of an entry that took a run names that run, and still does after a
// restart. One that ran its step names its own run, and one that hasn't run
// names none.
func TestCacheRecordNamesTheRunItsEntryHolds(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "cache.db")
	w := newAdoptTest(t, path)
	named := func(res AnyResult) *RunName {
		return heldTestRow(t, exportTestBundle(t, w.ctx, w.c, res), uint64(w.id(res))).Run
	}
	a, u := w.sel(w.sel(nil, "x"), "lazy"), w.sel(w.sel(nil, "y"), "lazy")
	require.Nil(t, named(a))
	require.Nil(t, named(u))
	w.evaluate(a)
	run := landingTestRunOf(w, a)
	ofA := &run
	require.Equal(t, ofA, named(a))
	require.Nil(t, named(u))
	w.equate()
	require.Equal(t, ofA, named(u))
	number := uint64(w.id(u))
	// The debug snapshot shows the run an entry took, and none for an entry
	// that ran its own.
	require.Equal(t, ofA, debugSnapshotEntry(t, w.c, number).Run)
	require.Nil(t, debugSnapshotEntry(t, w.c, uint64(w.id(a))).Run)
	cacheTestReleaseSession(t, w.c, w.ctx)
	require.NoError(t, w.c.Close(context.Background()))

	w = newAdoptTest(t, path)
	restored, err := w.c.LoadResultByResultID(w.ctx, "test-session", w.srv, number)
	require.NoError(t, err)
	require.Equal(t, ofA, named(restored))
}

// An engine that starts as another release is in another pool, and names its own runs by
// it from then on. The Vs of its entries stay, both of its own runs and of one it took, which
// it goes on naming as it came. So what is sent by an old name is still found.
func TestCacheRunsKeepTheirValuesAcrossAnUpgrade(t *testing.T) {
	t.Parallel()

	other := landingTestEngine(t, "other")
	ran := other.sel(other.sel(nil, "base"), "lazy")
	other.evaluate(ran)
	record := landingTestFromCloud(t, exportTestBundle(t, other.ctx, other.c, ran), ran, true)

	path := filepath.Join(t.TempDir(), "cache.db")
	w := newAdoptTest(t, path)
	took := w.sel(w.sel(nil, "base"), "lazy")
	own := w.sel(w.sel(nil, "x"), "lazy")
	w.evaluate(own)
	landingTestMerge(t, w.ctx, w.c, record)
	fields := map[sharedResultID]string{w.id(took): "took", w.id(own): "own", w.id(w.sel(took, "pure")): "over took", w.id(w.sel(own, "pure")): "over own"}
	require.Len(t, fields, 4)
	// sent are the Vs that an export gives the entries, and the caches it names in them.
	sent := func(w *adoptTest) (values map[string]digest.Digest, caches map[string]CacheID) {
		values, caches = map[string]digest.Digest{}, map[string]CacheID{}
		for id, field := range fields {
			res, err := w.c.LoadResultByResultID(w.ctx, "test-session", w.srv, uint64(id))
			require.NoError(t, err)
			values[field] = heldRowTestV(t, w.c, res)
			if run := heldTestRow(t, exportTestBundle(t, w.ctx, w.c, res), uint64(id)).Run; run != nil {
				require.Equal(t, values[field], run.Value(), field)
				caches[field] = run.Cache
			}
		}
		return values, caches
	}
	values, caches := sent(w)
	was := w.c.ReportedIdentity().ID
	require.Equal(t, map[string]CacheID{"took": CacheID(other.c.ReportedIdentity().ID), "own": CacheID(was)}, caches)
	cacheTestReleaseSession(t, w.c, w.ctx)
	require.NoError(t, w.c.Close(context.Background()))

	w = newAdoptTest(t, path)
	require.Equal(t, CachePersistenceResetNone, w.c.PersistenceResetReason())
	w.c.pool = "v99.0.0+r99"
	require.Equal(t, w.c.Identity().ID+"@v99.0.0+r99", w.c.ReportedIdentity().ID)
	require.NotEqual(t, was, w.c.ReportedIdentity().ID)
	valuesAfter, cachesAfter := sent(w)
	require.Equal(t, values, valuesAfter)
	require.Equal(t, map[string]CacheID{"took": caches["took"], "own": CacheID(w.c.ReportedIdentity().ID)}, cachesAfter)
	for id, field := range fields {
		// As a held row names an entry.
		w.c.egraphMu.RLock()
		var found []sharedResultID
		for entry := range w.c.graph.Lookup(values[field], 0) {
			found = append(found, sharedResultID(entry))
		}
		w.c.egraphMu.RUnlock()
		require.Contains(t, found, id, field)
	}
}

// An entry that is named anew while it attaches keeps that name in the graph,
// though what its calls say of other entries is taught only after.
func TestCacheEntryRenamedAsItAttachesKeepsItsName(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	w.evaluate(w.made(w.ctx, "x"))
	u := w.made(w.ctx, "y")
	frame := cacheTestIntCall("over-u", call.ExtraDigest{Label: call.ExtraDigestLabelContent, Digest: digest.FromString("what it gave")})
	frame.Receiver = w.arg(u)
	var was digest.Digest
	made, err := w.c.GetOrInitCall(w.ctx, "test-session", w.srv, &CallRequest{ResultCall: frame.clone()}, func(context.Context) (AnyResult, error) {
		return NewResultForCall(&attachHookValue{Int: NewInt(1), hook: func(self AnyResult) {
			was = heldRowTestV(t, w.c, self)
			w.equate()
			// The next call names what is above u anew.
			w.sel(nil, "x")
		}}, frame.clone())
	})
	require.NoError(t, err)
	require.Equal(t, entryAdopted, landingTestEntry(t, w.c, w.id(u)).state)

	named := heldRowTestV(t, w.c, made)
	require.NotEqual(t, was, named)
	w.c.egraphMu.RLock()
	defer w.c.egraphMu.RUnlock()
	require.Equal(t, named, w.c.graph.Value(egraph.EntryID(w.id(made))))
}

// So does an entry that takes a run once the first of its calls has said what is
// equal to it.
func TestCacheEntryThatTakesARunByWhatItsCallSaysKeepsItsName(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	ran := w.made(w.ctx, "x")
	w.evaluate(ran)
	x, y := w.sel(nil, "x"), w.sel(nil, "y")
	// The call over y names a digest of x's content and one of y's, neither of
	// which the cache knows as the call misses.
	ofX, ofY := digest.FromString("what x holds"), digest.FromString("what y holds")
	made, err := ran.ResultCall()
	require.NoError(t, err)
	frame := made.clone()
	frame.Receiver = w.arg(y)
	frame.ExtraDigests = []call.ExtraDigest{
		{Label: call.ExtraDigestLabelContent, Digest: ofX},
		{Label: call.ExtraDigestLabelReplacedContent, Digest: ofY},
	}
	u, err := w.c.GetOrInitCall(w.ctx, "test-session", w.srv, &CallRequest{ResultCall: frame.clone()}, func(ctx context.Context) (AnyResult, error) {
		require.NoError(t, w.c.TeachContentDigest(ctx, x, ofX))
		require.NoError(t, w.c.TeachContentDigest(ctx, y, ofY))
		return NewObjectResultForCall(&adoptTestValue{
			partTestValue: partTestValue{Name: "value", Parts: map[string]partTestState{"snapshot": {}}},
			steps:         w.steps,
		}, w.srv, frame.clone())
	})
	require.NoError(t, err)
	require.NotEqual(t, w.id(ran), w.id(u))
	require.Equal(t, entryAdopted, landingTestEntry(t, w.c, w.id(u)).state)

	named := heldRowTestV(t, w.c, u)
	require.Equal(t, heldRowTestV(t, w.c, ran), named)
	w.c.egraphMu.RLock()
	defer w.c.egraphMu.RUnlock()
	require.Equal(t, named, w.c.graph.Value(egraph.EntryID(w.id(u))))
}

// An entry that ran part of its step holds a run of its own, which it keeps
// after a restart: the rest of its parts aren't another run's.
func TestCacheEntryThatRanPartOfItsStepTakesNoRun(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "cache.db")
	w := newAdoptTest(t, path)
	w.extra = "extra"
	a, u := w.sel(w.sel(nil, "x"), "lazy"), w.sel(w.sel(nil, "y"), "lazy")
	require.Equal(t, "run-1", w.evaluate(a))
	part, ok := UnwrapAs[*adoptTestValue](u)
	require.True(t, ok)
	part.lastOnly.Store(true)
	require.NoError(t, w.c.Evaluate(w.ctx, u))
	require.Equal(t, []PartKey{"extra"}, part.pending())
	ids := []sharedResultID{w.id(a), w.id(u)}
	cacheTestReleaseSession(t, w.c, w.ctx)
	require.NoError(t, w.c.Close(context.Background()))

	w = newAdoptTest(t, path)
	a, u = w.sel(w.sel(nil, "x"), "lazy"), w.sel(w.sel(nil, "y"), "lazy")
	require.Equal(t, ids, []sharedResultID{w.id(a), w.id(u)})
	w.equate()
	require.Equal(t, "run-2", w.evaluate(u))
	require.Contains(t, partTestAppliedLinks(u), PersistedSnapshotRefLink{Role: "extra", RefKey: "restored-1"})
	ofA, err := ValueDigest(w.ctx, a)
	require.NoError(t, err)
	ofU, err := ValueDigest(w.ctx, u)
	require.NoError(t, err)
	require.NotEqual(t, ofA, ofU)
}

// An entry that took a run whose part is gone runs its own step for it, by its
// saved operation or else by its call. That is a second run beside the one it
// took, so it is closed to new sessions. The run made for it doesn't take the
// same run again.
func TestCacheAdoptedEntryRunsForALostPart(t *testing.T) {
	t.Parallel()

	for name, saved := range map[string]bool{"by its saved operation": true, "by its call": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w := newAdoptTest(t, "")
			w.saved = saved
			a, u := w.sel(w.sel(nil, "x"), "lazy"), w.sel(w.sel(nil, "y"), "lazy")
			w.evaluate(a)
			w.equate()
			require.True(t, w.served("before", "y", u))
			w.lose(a)

			require.NoError(t, w.c.Evaluate(w.ctx, u))
			require.EqualValues(t, 2, w.steps.runs.Load())
			require.False(t, w.served("after", "y", u))
			require.True(t, testRowName(t, w.ctx, w.c, u.cacheSharedResult()).Mixed)
		})
	}
}

// An entry that made its own run, and after a restart lost a part of it, runs
// its step again. What was answered under it came of the first run, so it is
// closed to new sessions.
func TestCacheEntryThatLostItsOwnRunIsClosedWhenItRunsAgain(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "cache.db")
	w := newAdoptTest(t, path)
	a := w.sel(w.sel(nil, "x"), "lazy")
	require.Equal(t, "run-1", w.evaluate(a))
	id := w.id(a)
	cacheTestReleaseSession(t, w.c, w.ctx)
	require.NoError(t, w.c.Close(context.Background()))

	w = newAdoptTest(t, path)
	a = w.sel(w.sel(nil, "x"), "lazy")
	require.Equal(t, id, w.id(a))
	require.True(t, w.served("before", "x", a))
	w.lose(a)

	require.Equal(t, "restored-1", w.evaluate(a))
	require.False(t, w.served("after", "x", a))
}

// An entry that took a run waits for the entry that holds it to be free, rather
// than run its own step while that one is in use for a moment. One that stays in
// use is not waited for without end: the step runs, and the entry is closed.
func TestCacheAdoptedEntryWaitsForABusyDonor(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		busy   int64
		runs   int64
		served bool
	}{
		"for a moment": {busy: 4, runs: 1, served: true},
		"without end":  {busy: math.MaxInt64, runs: 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w := newAdoptTest(t, "")
			w.saved = true
			a, u := w.sel(w.sel(nil, "x"), "lazy"), w.sel(w.sel(nil, "y"), "lazy")
			w.evaluate(a)
			w.equate()
			donor, ok := UnwrapAs[*adoptTestValue](a)
			require.True(t, ok)
			donor.busy.Store(tc.busy)

			require.NoError(t, w.c.Evaluate(w.ctx, u))
			require.EqualValues(t, tc.runs, w.steps.runs.Load())
			require.Equal(t, tc.served, w.served("after", "y", u))
		})
	}
}

// An unrun entry that runs by its saved operation holds a run from there, which
// the unrun entries of its call take, as when it runs its own body.
func TestCacheRunBySavedOperationIsTaken(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	w.saved = true
	a, u := w.sel(w.sel(nil, "x"), "lazy"), w.sel(w.sel(nil, "y"), "lazy")
	w.equate()
	// As for a restored entry with a delegation or an offer, a's parts come
	// through part acquisition.
	cell := a.cacheSharedResult().partGateCell()
	cell.loadOrCreate().managed = true
	cell.active.Store(true)

	require.Equal(t, "saved-1", w.evaluate(a))
	require.Equal(t, "saved-1", w.evaluate(u))
	require.EqualValues(t, 1, w.steps.runs.Load())
}
