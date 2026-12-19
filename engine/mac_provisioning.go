package engine

import (
	"context"
	"sync/atomic"
)

type nativeWindowsAncestorKey struct{}

// WithNativeWindowsAncestor marks a transport whose caller holds the
// provider's private Windows VM until the nested call returns.
func WithNativeWindowsAncestor(ctx context.Context) context.Context {
	return context.WithValue(ctx, nativeWindowsAncestorKey{}, true)
}

func HasNativeWindowsAncestor(ctx context.Context) bool {
	v, _ := ctx.Value(nativeWindowsAncestorKey{}).(bool)
	return v
}

type nativeMacAncestorKey struct{}

// WithNativeMacAncestor marks transport registration for a nested Mac client.
func WithNativeMacAncestor(ctx context.Context) context.Context {
	return context.WithValue(ctx, nativeMacAncestorKey{}, true)
}

func HasNativeMacAncestor(ctx context.Context) bool {
	native, _ := ctx.Value(nativeMacAncestorKey{}).(bool)
	scope, _ := ClientScopeFromContext(ctx)
	return native || scope.nativeMacAncestor
}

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
