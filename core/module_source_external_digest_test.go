package core

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core/modules"
	"github.com/dagger/dagger/dagql"
)

// externalDigestTestSDK is an SDK that reads files from outside the module.
type externalDigestTestSDK struct {
	moduleSourceSelfCallsTestSDK
	digest string
	err    error
}

func (sdk *externalDigestTestSDK) ExternalImplementationDigest(context.Context, *ModuleSource) (string, error) {
	return sdk.digest, sdk.err
}

// The digest of what an SDK reads from outside the module is set when the SDK
// is, replaced when it changes, and cleared when the SDK reads nothing from
// outside.
func TestResolveExternalImplementation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	src := &ModuleSource{SDKImpl: &externalDigestTestSDK{digest: "one"}}
	require.NoError(t, src.ResolveExternalImplementation(ctx))
	require.Equal(t, "one", src.ExternalImplementationDigest)

	src.SDKImpl = &externalDigestTestSDK{digest: "two"}
	require.NoError(t, src.ResolveExternalImplementation(ctx))
	require.Equal(t, "two", src.ExternalImplementationDigest, "another SDK replaces the digest")

	src.SDKImpl = &externalDigestTestSDK{}
	require.NoError(t, src.ResolveExternalImplementation(ctx))
	require.Equal(t, "", src.ExternalImplementationDigest, "an SDK that reads nothing outside clears it")

	src.ExternalImplementationDigest = "stale"
	src.SDKImpl = &moduleSourceSelfCallsTestSDK{}
	require.NoError(t, src.ResolveExternalImplementation(ctx))
	require.Equal(t, "", src.ExternalImplementationDigest, "an SDK that does not digest anything clears it")

	src.ExternalImplementationDigest = "stale"
	src.SDKImpl = nil
	require.NoError(t, src.ResolveExternalImplementation(ctx))
	require.Equal(t, "", src.ExternalImplementationDigest, "no SDK clears it")

	boom := errors.New("boom")
	src.SDKImpl = &externalDigestTestSDK{err: boom}
	require.ErrorIs(t, src.ResolveExternalImplementation(ctx), boom)
	require.Equal(t, "", src.ExternalImplementationDigest, "a failure leaves no digest behind")
}

// A module source's implementation digests do not depend on which object holds
// its SDK: after the source is saved and restored, when its SDK is no longer
// the object that digested the files it reads from outside the module, the
// source has the same SourceImplementationDigest, and the module loaded from it
// the same StaticImplementationDigest.
func TestPersistedModuleSourceKeepsItsImplementationDigests(t *testing.T) {
	env := newPersistedFamiliesTestEnv(t, "source-implementation-digests")
	ctx, cache, srv := env.open(t)
	dagql.Fields[*Directory]{
		dagql.NodeFunc("digest", func(context.Context, dagql.ObjectResult[*Directory], struct{}) (dagql.String, error) {
			return dagql.String("context-digest"), nil
		}),
	}.Install(srv)
	enc := dagql.NewPersistEncodeContext(cache, 0, nil)
	dec := dagql.NewPersistDecodeContext(srv, 0, nil)
	contextDir := env.directory(t, ctx, cache, srv, "context", "context")

	newSource := func() *ModuleSource {
		return &ModuleSource{
			Kind:               ModuleSourceKindDir,
			ModuleName:         "app",
			ModuleOriginalName: "app",
			ContextDirectory:   contextDir,
		}
	}
	for name, src := range map[string]*ModuleSource{
		"a module that implements the SDK": func() *ModuleSource {
			src := newSource()
			src.SDK = &SDKConfig{Source: "github.com/acme/sdk"}
			src.SDKImpl = &externalDigestTestSDK{digest: "sdk-module-digest"}
			return src
		}(),
		"an entrypoint outside the module": func() *ModuleSource {
			src := newSource()
			src.Entrypoint = &modules.ModuleEntrypointConfig{Kind: modules.ModuleEntrypointKindDang, Source: "github.com/acme/entrypoint@v1"}
			src.ExternalImplementationDigest = "entrypoint-digest"
			return src
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			if src.SDKImpl != nil {
				require.NoError(t, src.ResolveExternalImplementation(ctx))
			}
			require.NotEmpty(t, src.ExternalImplementationDigest)
			original := env.attach(t, ctx, cache, srv, "source-"+name, src).(dagql.ObjectResult[*ModuleSource])

			encoded, err := original.Self().EncodePersistedObject(ctx, enc)
			require.NoError(t, err)
			restoredTyped, err := (&ModuleSource{}).DecodePersistedObject(ctx, dec, encoded.JSON)
			require.NoError(t, err)
			restored := restoredTyped.(*ModuleSource)
			if src.SDKImpl != nil {
				require.NotSame(t, src.SDKImpl, restored.SDKImpl, "the restored source holds another SDK object")
				_, digests := restored.SDKImpl.(ExternalImplementationDigester)
				require.False(t, digests, "which cannot digest the files itself")
			}
			require.Equal(t, src.ExternalImplementationDigest, restored.ExternalImplementationDigest)

			before, err := original.Self().SourceImplementationDigest(ctx)
			require.NoError(t, err)
			after, err := restored.SourceImplementationDigest(ctx)
			require.NoError(t, err)
			require.Equal(t, before, after, "the source's implementation digest survives being saved and restored")

			restoredRes := env.attach(t, ctx, cache, srv, "restored-"+name, restored).(dagql.ObjectResult[*ModuleSource])
			staticOf := func(source dagql.ObjectResult[*ModuleSource]) string {
				mod := &Module{NameField: "app", OriginalName: "app", Source: dagql.NonNull(source), Deps: NewSchemaBuilder(nil, nil)}
				dgst, err := mod.StaticImplementationDigest(ctx)
				require.NoError(t, err)
				return dgst.String()
			}
			require.Equal(t, staticOf(original), staticOf(restoredRes), "so does the module's static implementation digest")

			// Without the files' digest the source is another one.
			bare := restored.Clone()
			bare.ExternalImplementationDigest = ""
			without, err := bare.SourceImplementationDigest(ctx)
			require.NoError(t, err)
			require.NotEqual(t, before, without)
		})
	}
}
