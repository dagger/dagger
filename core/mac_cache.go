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

const macCacheSelectorPrefix = "mac:base:"
const privateMacCacheSelector = "mac:private"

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
