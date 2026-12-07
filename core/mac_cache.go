package core

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/session/mac"
)

// Version the observations so module calls cannot reuse results from the
// earlier withExec API, which captured the VM filesystem by default.
const macCacheSelectorPrefix = "mac:v2:base:"
const macStateSelectorPrefix = "mac:v2:state:"
const privateMacCacheSelector = "mac:private"

type macStateSelector struct {
	Requirements *mac.Requirements
	Environment  string
	State        string
	Root         bool
}

// The selector describes what to check. Its identity names the provider's
// private store, so identical base images on different Macs cannot share it.
func macStateObservation(requirements *mac.Requirements, env *mac.Environment, id string, asRoot bool) (dagql.ObservedInput, error) {
	payload, err := json.Marshal(macStateSelector{requirements, env.GetId(), id, asRoot})
	if err != nil {
		return dagql.ObservedInput{}, err
	}
	observation := dagql.ObservedInput{Selector: macStateSelectorPrefix + string(payload)}
	if env.GetId() != "" && requirements.GetPrivateMachine() && env.GetPrivateMachine() && env.GetRevision() != "" && (!asRoot || env.GetRootAllowed()) {
		observation.Identity = env.GetActionStateScope()
	}
	return observation, nil
}

// ObserveMacStatePolicy records the provider and root policy of a deferred
// action. Evaluation adds the immutable checkpoint the result actually uses.
func ObserveMacStatePolicy(ctx context.Context, requirements *mac.Requirements, asRoot bool) error {
	recorder, err := macObservationRecorder(ctx)
	if err != nil || recorder == nil {
		return err
	}
	client, err := macClientForMethod(ctx, "/dagger.mac.Machines/PinActionState")
	if err != nil {
		return ObservePrivateMac(ctx)
	}
	env, err := client.ResolveCache(ctx, requirements)
	if err != nil {
		return ObservePrivateMac(ctx)
	}
	observation, err := macStateObservation(requirements, env, "", asRoot)
	if err != nil {
		return err
	}
	recorder.record(observation)
	return nil
}

func resolveMacStateObservation(ctx context.Context, client mac.Client, payload string) string {
	var sel macStateSelector
	if err := json.Unmarshal([]byte(payload), &sel); err != nil || !sel.Requirements.GetPrivateMachine() || sel.Environment == "" {
		return ""
	}
	env, err := client.ResolveCache(ctx, sel.Requirements)
	if err != nil || env.GetId() != sel.Environment || env.GetRevision() == "" || !env.GetPrivateMachine() ||
		env.GetActionStateScope() == "" || sel.Root && !env.GetRootAllowed() {
		return ""
	}
	if sel.State != "" || sel.Root {
		if _, err := client.PinActionState(ctx, &mac.ActionStatePinRequest{Environment: env.GetId(), State: sel.State, Root: sel.Root}); err != nil {
			return ""
		}
	}
	return env.GetActionStateScope()
}

func ObserveMacBase(ctx context.Context, requirements *mac.Requirements) error {
	return observeMacBase(ctx, requirements, "")
}

func observeMacBase(ctx context.Context, requirements *mac.Requirements, expected string) error {
	recorder, err := macObservationRecorder(ctx)
	if err != nil || recorder == nil {
		return err
	}
	selector, err := macBaseCacheSelector(requirements)
	if err != nil {
		return err
	}
	identity := recorder.baseIdentity(ctx, selector, requirements)
	if expected != "" && identity != expected {
		identity = ""
	}
	recorder.record(dagql.ObservedInput{Selector: selector, Identity: identity})
	return nil
}

type macBaseObservationKey struct {
	session, client, selector string
}

// A provider's configured base is pinned for its client. Share metadata for
// repeated selections in one invocation, while qualifying later cache hits
// against the current client's provider again.
func (o *functionCallMacObservations) baseIdentity(ctx context.Context, selector string, requirements *mac.Requirements) string {
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil || md == nil || md.ClientID == "" {
		return resolveMacBaseIdentity(ctx, requirements)
	}
	key := macBaseObservationKey{session: md.SessionID, client: md.ClientID, selector: selector}
	o.mu.Lock()
	resolve := o.macBases[key]
	if resolve == nil {
		if o.macBases == nil {
			o.macBases = make(map[macBaseObservationKey]func() string)
		}
		resolve = sync.OnceValue(func() string { return resolveMacBaseIdentity(ctx, requirements) })
		o.macBases[key] = resolve
	}
	o.mu.Unlock()
	return resolve()
}

func resolveMacBaseIdentity(ctx context.Context, requirements *mac.Requirements) string {
	client, err := macClientForMethod(ctx, "/dagger.mac.Machines/ResolveCache")
	if err != nil {
		return ""
	}
	return macCacheIdentity(ctx, client, requirements)
}

func macCacheIdentity(ctx context.Context, client mac.Client, requirements *mac.Requirements) string {
	env, err := client.ResolveCache(ctx, requirements)
	if err != nil || env.GetRevision() == "" || requirements.GetPrivateMachine() && !env.GetPrivateMachine() {
		return ""
	}
	return env.GetId()
}

func macBaseCacheSelector(requirements *mac.Requirements) (string, error) {
	payload, err := json.Marshal(requirements)
	return macCacheSelectorPrefix + string(payload), err
}

func observeResolvedMacBase(ctx context.Context, machine *Mac, state resolvedMacState) error {
	if machine.HasSystemChanges() || state.environment.GetRevision() == "" {
		return ObservePrivateMac(ctx)
	}
	return observeMacBase(ctx, &machine.Requirements, state.environment.GetId())
}

func ObservePrivateMac(ctx context.Context) error {
	return noteMacObservations(ctx, []dagql.ObservedInput{{Selector: privateMacCacheSelector}})
}

// ResolveObservedMacInputs checks base identities using the current caller's
// provider. An empty identity prevents sharing when the check is unavailable.
func ResolveObservedMacInputs(ctx context.Context, selectors []string) ([]string, error) {
	identities := make([]string, len(selectors))
	var client mac.Client
	for i, selector := range selectors {
		if payload, ok := strings.CutPrefix(selector, macStateSelectorPrefix); ok {
			if client == nil {
				client, _ = macClientForMethod(ctx, "/dagger.mac.Machines/PinActionState")
			}
			if client != nil {
				identities[i] = resolveMacStateObservation(ctx, client, payload)
			}
			continue
		}
		payload, ok := strings.CutPrefix(selector, macCacheSelectorPrefix)
		if !ok {
			continue
		}
		var requirements *mac.Requirements
		if err := json.Unmarshal([]byte(payload), &requirements); err != nil || requirements == nil {
			continue
		}
		if client == nil {
			var err error
			client, err = macClientForMethod(ctx, "/dagger.mac.Machines/ResolveCache")
			if err != nil {
				// Empty identities let the caller run with a private cache key.
				return identities, nil //nolint:nilerr
			}
		}
		identities[i] = macCacheIdentity(ctx, client, requirements)
	}
	return identities, nil
}
