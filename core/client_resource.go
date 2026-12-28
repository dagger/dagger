package core

import (
	"context"
	"crypto/hmac"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/dagger/dagger/dagql"
	"github.com/opencontainers/go-digest"
)

type nonModuleClientResourceKey struct{}

// ContextWithNonModuleClientResource returns ctx marked so that
// GetClientResourceAccessor scopes its accessor as it does for a client that
// is not a module, whatever module the context's client scope belongs to.
//
// It is for code that makes a resource on behalf of a client it has chosen
// itself, whose metadata its context names while the scope is another's: the
// engine's implicit Git credentials, which it takes from the nearest client
// that is not a module while a module's call asks for them. The resource then
// has the namespace of the client that gave it, not that of the module that
// asked, so the handle does not change with the module's commit.
func ContextWithNonModuleClientResource(ctx context.Context) context.Context {
	return context.WithValue(ctx, nonModuleClientResourceKey{}, struct{}{})
}

// GetClientResourceAccessor derives the accessor of a resource that the current
// client calls externalName. Where the client is a module's, the accessor is
// scoped to the module's code, which digests says what to count by. The accessor
// goes into the resource's handle, and the cache takes results with one handle for
// each other. So the handle is made from held digests, or two modules that hold
// different code could share a resource.
func GetClientResourceAccessor(ctx context.Context, digests dagql.InputDigests, parent *Query, externalName string) (string, error) {
	var m dagql.ObjectResult[*Module]
	if ctx.Value(nonModuleClientResourceKey{}) == nil {
		var err error
		m, err = parent.CurrentModule(ctx)
		if err != nil && !errors.Is(err, ErrNoCurrentModule) {
			return "", err
		}
	}

	var scopeDigest digest.Digest
	if m.Self() != nil {
		var err error
		scopeDigest, err = ModuleCodeDigest(ctx, digests, m)
		if err != nil {
			return "", err
		}
	}

	// Use an HMAC, which allows us to keep the externalName un-inferrable.
	// This also protects from length-extension attacks (where if we had
	// access to secret FOO in scope X, we could derive access to FOOBAR).
	h := hmac.New(digest.SHA256.Hash, []byte(scopeDigest))
	dt := h.Sum([]byte(externalName))
	return hex.EncodeToString(dt), nil
}

// CachePerCallerModule scopes a call to the module that makes it, by the held
// digest of the module's code. For a client that isn't a module's, the input is
// "mainClient".
var CachePerCallerModule = dagql.ImplicitInput{
	Name: "cachePerCallerModule",
	Resolver: func(ctx context.Context, _ map[string]dagql.Input) (dagql.Input, error) {
		q, err := CurrentQuery(ctx)
		if err != nil {
			return nil, fmt.Errorf("current query: %w", err)
		}
		m, err := q.CurrentModule(ctx)
		if errors.Is(err, ErrNoCurrentModule) {
			return dagql.NewString("mainClient"), nil
		}
		if err != nil {
			return dagql.NewString(""), fmt.Errorf("failed to get current module: %w", err)
		}
		if m.Self() == nil {
			return dagql.NewString("mainClient"), nil
		}

		scopeDigest, err := ModuleCodeDigest(ctx, new(dagql.HeldDigests), m)
		if err != nil {
			return nil, err
		}

		return dagql.NewString(scopeDigest.String()), nil
	},
}
