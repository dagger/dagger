package dagql

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"slices"
	"sync"

	"github.com/dagger/dagger/engine"
	"github.com/opencontainers/go-digest"
)

const observedInputKey = "cacheObservedInputsV1"
const emptyObservedIdentity = "empty"

// ObservedInput describes a value the resolver used that its arguments did
// not specify. Selector names the lookup. An empty identity makes the result
// private to this execution.
type ObservedInput struct {
	Selector string
	Identity string
}

type observedCallKey struct{}

type observedCall struct {
	hint         observedSelectorHint
	nonce        string
	runtimeNonce string
	failureKey   observedFailureKey
	mu           sync.Mutex
	inputs       []ObservedInput
}

type observedFailureKey struct {
	recipe digest.Digest
	client string
}

type observedPublication struct {
	frame  *ResultCall
	self   digest.Digest
	inputs []digest.Digest
}

type observedSelectorHint struct {
	Base      digest.Digest   `json:"base"`
	Self      digest.Digest   `json:"self,omitempty"`
	Inputs    []digest.Digest `json:"inputs,omitempty"`
	Selectors []string        `json:"selectors"`
}

func (hint *observedSelectorHint) clone() *observedSelectorHint {
	if hint == nil {
		return nil
	}
	cp := *hint
	cp.Inputs = slices.Clone(hint.Inputs)
	cp.Selectors = slices.Clone(hint.Selectors)
	return &cp
}

func observedSelectors(hint observedSelectorHint, inputs []ObservedInput) *observedSelectorHint {
	if len(inputs) == 0 {
		return nil
	}
	hint.Selectors = make([]string, len(inputs))
	for i, input := range inputs {
		hint.Selectors[i] = input.Selector
	}
	return &hint
}

func withObservedCall(ctx context.Context, call *observedCall) context.Context {
	if call == nil {
		previous, _ := ctx.Value(observedCallKey{}).(*observedCall)
		if previous == nil {
			return ctx
		}
	}
	return context.WithValue(ctx, observedCallKey{}, call)
}

// RecordObservedInputs records inputs used by the current resolver. It does
// nothing outside a resolver that enables observed inputs.
func RecordObservedInputs(ctx context.Context, inputs ...ObservedInput) {
	call, _ := ctx.Value(observedCallKey{}).(*observedCall)
	if call == nil || len(inputs) == 0 {
		return
	}
	call.mu.Lock()
	call.inputs = append(call.inputs, inputs...)
	call.mu.Unlock()
}

// ObservedCallNonce scopes nested executions that discover inputs. A retry
// can reuse the scope of a failed execution that observed no inputs. It is
// empty outside a resolver that enables observed inputs.
func ObservedCallNonce(ctx context.Context) string {
	call, _ := ctx.Value(observedCallKey{}).(*observedCall)
	if call == nil {
		return ""
	}
	if call.runtimeNonce != "" {
		return call.runtimeNonce
	}
	return call.nonce
}

func (call *observedCall) load() []ObservedInput {
	call.mu.Lock()
	inputs := slices.Clone(call.inputs)
	call.mu.Unlock()
	slices.SortFunc(inputs, func(a, b ObservedInput) int {
		return cmp.Compare(a.Selector, b.Selector)
	})
	n := 0
	for _, input := range inputs {
		if n > 0 && inputs[n-1].Selector == input.Selector {
			if inputs[n-1].Identity != input.Identity {
				inputs[n-1].Identity = ""
			}
			continue
		}
		inputs[n] = input
		n++
	}
	return inputs[:n]
}

func observedIdentity(inputs []ObservedInput) (string, bool) {
	if len(inputs) == 0 {
		return emptyObservedIdentity, true
	}
	for _, input := range inputs {
		if input.Selector == "" || input.Identity == "" {
			return "", false
		}
	}
	// The type consists only of strings. JSON gives pairs unambiguous bounds.
	encoded, _ := json.Marshal(inputs)
	return digest.FromBytes(encoded).String(), true
}

func observedFrame(frame *ResultCall, identity string) *ResultCall {
	frame = frame.fork()
	arg := &ResultCallArg{Name: observedInputKey, Value: &ResultCallLiteral{
		Kind: ResultCallLiteralKindString, StringValue: identity,
	}}
	for i, input := range frame.ImplicitInputs {
		if input != nil && input.Name == observedInputKey {
			frame.ImplicitInputs[i] = arg
			return frame
		}
	}
	frame.ImplicitInputs = append(frame.ImplicitInputs, arg)
	return frame
}

func (c *Cache) prepareObservedCall(ctx context.Context, req *CallRequest) (*CallRequest, error) {
	call := &observedCall{nonce: rand.Text()}
	prepared := *req
	prepared.observations = call
	prepared.ObservedInputs = nil
	prepared.EffectiveResultCall = nil
	if req.DoNotCache {
		return &prepared, nil
	}
	base, err := req.deriveRecipeDigest(c)
	if err != nil {
		return nil, err
	}
	self, refs, err := req.selfDigestAndInputRefs(c)
	if err != nil {
		return nil, err
	}
	inputDigests := make([]digest.Digest, len(refs))
	for i, ref := range refs {
		inputDigests[i], err = ref.inputDigest(c)
		if err != nil {
			return nil, err
		}
	}
	call.hint = observedSelectorHint{Base: base, Self: self, Inputs: inputDigests}
	// A resolver can discover inputs its caller's provider supplies. Share
	// discovery only within the originating client, even in one session.
	if md, err := engine.ClientMetadataFromContext(ctx); err == nil && md.SessionID != "" && md.ClientID != "" && prepared.ConcurrencyKey != "" {
		prepared.ConcurrencyKey += "\x00" + md.SessionID + "\x00" + md.ClientID
		call.failureKey = observedFailureKey{recipe: base, client: prepared.ConcurrencyKey}
	} else {
		prepared.ConcurrencyKey = ""
	}
	selectors := c.observedSelectorsFor(call.hint)
	if len(selectors) == 0 && call.failureKey.client != "" {
		c.observedHintsMu.Lock()
		call.runtimeNonce = c.pureObservedFailures[call.failureKey]
		c.observedHintsMu.Unlock()
	}
	if len(selectors) > 0 {
		identities, err := req.ResolveObservedInputs(ctx, slices.Clone(selectors))
		if err == nil && len(identities) == len(selectors) {
			prepared.ObservedInputs = make([]ObservedInput, len(selectors))
			for i, selector := range selectors {
				prepared.ObservedInputs[i] = ObservedInput{Selector: selector, Identity: identities[i]}
			}
		} else {
			prepared.ResultCall = observedFrame(req.ResultCall, call.nonce)
			return &prepared, nil
		}
	}
	identity, usable := observedIdentity(prepared.ObservedInputs)
	if !usable {
		identity = call.nonce
	}
	prepared.ResultCall = observedFrame(req.ResultCall, identity)
	return &prepared, nil
}

func (c *Cache) recordObservedExecution(call *observedCall, inputs []ObservedInput, err error) {
	if err != nil && len(inputs) != 0 {
		c.rememberObservedSelectors(observedSelectors(call.hint, inputs))
	}
	if call.failureKey.client == "" {
		return
	}
	c.observedHintsMu.Lock()
	defer c.observedHintsMu.Unlock()
	if err == nil || len(inputs) != 0 {
		delete(c.pureObservedFailures, call.failureKey)
		return
	}
	// An ordinary failed function can reuse the nested exec that produced its
	// error. Retain that scope only within its originating client, after the
	// function showed it used no discovered inputs. A new or evicted entry
	// always gets a fresh scope, including after a cache restart.
	if c.pureObservedFailures == nil {
		c.pureObservedFailures = make(map[observedFailureKey]string)
	}
	if _, exists := c.pureObservedFailures[call.failureKey]; !exists && len(c.pureObservedFailures) >= 8192 {
		for key := range c.pureObservedFailures {
			delete(c.pureObservedFailures, key)
			break
		}
	}
	nonce := call.runtimeNonce
	if nonce == "" {
		nonce = call.nonce
	}
	c.pureObservedFailures[call.failureKey] = nonce
}

func (c *Cache) observedSelectorsFor(lookup observedSelectorHint) []string {
	c.observedHintsMu.Lock()
	selectors := c.observedHints[lookup.Base]
	candidates := c.structuralObservedHints[lookup.Self]
	c.observedHintsMu.Unlock()
	if len(selectors) != 0 || len(candidates) == 0 {
		return selectors
	}
	// Compare classes at lookup so later graph unions also apply to hints.
	// The hint gives selectors only. The qualified call still needs a normal
	// cache match after it resolves those selectors.
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	inputClasses, missing := c.termInputClassesLocked(lookup.Inputs)
	if missing >= 0 {
		return nil
	}
	for _, candidate := range candidates {
		classes, missing := c.termInputClassesLocked(candidate.Inputs)
		if missing < 0 && slices.Equal(inputClasses, classes) {
			return candidate.Selectors
		}
	}
	return nil
}

func observationsCurrent(ctx context.Context, req *CallRequest) bool {
	if len(req.ObservedInputs) == 0 {
		return true
	}
	selectors := make([]string, len(req.ObservedInputs))
	for i, input := range req.ObservedInputs {
		if input.Identity == "" {
			return false
		}
		selectors[i] = input.Selector
	}
	identities, err := req.ResolveObservedInputs(ctx, selectors)
	if err != nil || len(identities) != len(selectors) {
		return false
	}
	for i, input := range req.ObservedInputs {
		if identities[i] != input.Identity {
			return false
		}
	}
	return true
}

func (c *Cache) rememberObservedSelectors(hint *observedSelectorHint) {
	if hint == nil || hint.Base == "" || len(hint.Selectors) == 0 {
		return
	}
	c.observedHintsMu.Lock()
	defer c.observedHintsMu.Unlock()
	if c.observedHints == nil {
		c.observedHints = make(map[digest.Digest][]string)
		c.structuralObservedHints = make(map[digest.Digest][]*observedSelectorHint)
	}
	// These entries are hints. Eviction can only cause another execution.
	if _, existing := c.observedHints[hint.Base]; !existing && len(c.observedHints) >= 8192 {
		for key := range c.observedHints {
			delete(c.observedHints, key)
			break
		}
	}
	c.observedHints[hint.Base] = hint.Selectors
	if hint.Self == "" {
		return
	}
	if _, existing := c.structuralObservedHints[hint.Self]; !existing && len(c.structuralObservedHints) >= 8192 {
		for self := range c.structuralObservedHints {
			delete(c.structuralObservedHints, self)
			break
		}
	}
	// Readers keep the previous slice after releasing observedHintsMu.
	previous := c.structuralObservedHints[hint.Self]
	next := make([]*observedSelectorHint, 1, min(len(previous)+1, 8))
	next[0] = hint
	for _, candidate := range previous {
		if len(next) == cap(next) {
			break
		}
		if !slices.Equal(candidate.Inputs, hint.Inputs) {
			next = append(next, candidate)
		}
	}
	c.structuralObservedHints[hint.Self] = next
}

func (c *Cache) rememberFrameObservedSelectors(frame *ResultCall) {
	if frame == nil {
		return
	}
	c.rememberObservedSelectors(frame.ObservedSelectors)
	for _, hint := range frame.ObservedAliases {
		c.rememberObservedSelectors(hint)
	}
}

// rememberObservedAliasLocked adds discovery metadata to a row that the
// observed call returned. The row keeps the identity of its own call. The
// cache already records the qualified alias in the e-graph. Requires egraphMu.
func (c *Cache) rememberObservedAliasLocked(res *sharedResult, hint *observedSelectorHint) {
	if res.requiredSessionResources != nil && !res.requiredSessionResources.Empty() {
		return
	}
	frame := res.loadResultCall()
	if frame == nil || frame.SessionBound() {
		return
	}
	for _, previous := range frame.ObservedAliases {
		if previous != nil && previous.Base == hint.Base && slices.Equal(previous.Selectors, hint.Selectors) {
			return
		}
	}
	next := frame.fork()
	next.ObservedAliases = make([]*observedSelectorHint, 1, min(len(frame.ObservedAliases)+1, 8))
	next.ObservedAliases[0] = hint
	for _, previous := range frame.ObservedAliases {
		if len(next.ObservedAliases) == cap(next.ObservedAliases) {
			break
		}
		if previous != nil && previous.Base != hint.Base {
			next.ObservedAliases = append(next.ObservedAliases, previous)
		}
	}
	res.storeResultCall(next)
}
