package engine

import (
	"context"
	"sync/atomic"
)

type nestedMacUseKey struct{}

// WithNestedMacUse tracks attempts to use the Mac provider through this exec.
func WithNestedMacUse(ctx context.Context) (context.Context, *atomic.Bool) {
	used := new(atomic.Bool)
	return context.WithValue(ctx, nestedMacUseKey{}, used), used
}

func NestedMacUse(ctx context.Context) *atomic.Bool {
	used, _ := ctx.Value(nestedMacUseKey{}).(*atomic.Bool)
	return used
}

type inheritedMacDisabledKey struct{}

func WithoutInheritedMacProvisioning(ctx context.Context) context.Context {
	return context.WithValue(ctx, inheritedMacDisabledKey{}, true)
}

func InheritedMacProvisioningDisabled(ctx context.Context) bool {
	disabled, _ := ctx.Value(inheritedMacDisabledKey{}).(bool)
	return disabled
}
