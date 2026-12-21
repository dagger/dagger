package dagql

import (
	"context"
	"fmt"
	"strings"

	"github.com/dagger/dagger/engine"
)

const macProvisioningResourcePrefix = "mac-provisioning-authority:"

type resultResourceScope struct {
	sessionID    string
	macAuthority string
}

func resultResourceScopeFromContext(ctx context.Context, sessionID string) resultResourceScope {
	scope, _ := engine.ClientScopeFromContext(ctx)
	return resultResourceScope{sessionID: sessionID, macAuthority: scope.MacProvisioningAuthority()}
}

func MacProvisioningResourceHandle(ctx context.Context) (SessionResourceHandle, error) {
	scope, _ := engine.ClientScopeFromContext(ctx)
	authority := scope.MacProvisioningAuthority()
	if authority == "" {
		return "", fmt.Errorf("the Mac provisioning output requires a verified provisioning authority")
	}
	return SessionResourceHandle(macProvisioningResourcePrefix + authority), nil
}

type macProvisioningAccessKey struct{}

// WithMacProvisioningAccess records when this caller uses a Mac-dependent cached value.
func WithMacProvisioningAccess(ctx context.Context, observe func(context.Context) error) context.Context {
	return context.WithValue(ctx, macProvisioningAccessKey{}, observe)
}

func (c *Cache) observeMacProvisioningAccess(ctx context.Context, res AnyResult) error {
	if res == nil {
		return nil
	}
	return c.observeMacProvisioningRow(ctx, res.cacheSharedResult())
}

func (c *Cache) observeMacProvisioningRef(ctx context.Context, ref *ResultCallRef) error {
	if ref == nil {
		return nil
	}
	row := ref.shared
	if row == nil && ref.ResultID != 0 {
		c.egraphMu.RLock()
		row = c.resultsByID[sharedResultID(ref.ResultID)]
		c.egraphMu.RUnlock()
	}
	return c.observeMacProvisioningRow(ctx, row)
}

func (c *Cache) observeMacProvisioningCallError(ctx context.Context, req *CallRequest) error {
	_, refs, err := req.selfDigestAndInputRefs(c)
	if err != nil {
		// The call frame was not valid, so there is no shared evaluation to check.
		return nil //nolint:nilerr // An invalid call has no shared evaluation.
	}
	for _, ref := range refs {
		if ref.Result != nil && ref.Result != req.Receiver {
			if err := c.observeMacProvisioningRef(ctx, ref.Result); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Cache) observeMacProvisioningRow(ctx context.Context, row *sharedResult) error {
	if row == nil || row.flags.Load()&entryMacProvisioningScoped == 0 {
		return nil
	}
	c.egraphMu.RLock()
	var depends bool
	scope := resultResourceScopeFromContext(ctx, "")
	if row.requiredSessionResources != nil {
		for handle := range row.requiredSessionResources.Items() {
			if authority, scoped := strings.CutPrefix(string(handle), macProvisioningResourcePrefix); scoped {
				if scope.macAuthority == "" || scope.macAuthority != authority {
					c.egraphMu.RUnlock()
					return fmt.Errorf("result requires a different Mac provisioning authority. Select the recipe again from the current client")
				}
				depends = true
			}
		}
	}
	c.egraphMu.RUnlock()
	if !depends {
		return nil
	}
	clientScope, _ := engine.ClientScopeFromContext(ctx)
	if err := clientScope.RecordMacProvisioningUse(ctx); err != nil {
		return err
	}
	observe, _ := ctx.Value(macProvisioningAccessKey{}).(func(context.Context) error)
	if observe != nil {
		return observe(ctx)
	}
	return nil
}

// Store the flag with the requirements so ordinary result reads need no extra
// graph lock for the Mac-specific authorization and observation.
func (res *sharedResult) updateMacProvisioningResourceFlag() {
	if res.requiredSessionResources != nil {
		for handle := range res.requiredSessionResources.Items() {
			if strings.HasPrefix(string(handle), macProvisioningResourcePrefix) {
				res.flags.Or(entryMacProvisioningScoped)
				return
			}
		}
	}
	res.flags.And(^entryMacProvisioningScoped)
}
