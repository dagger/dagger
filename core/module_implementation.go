package core

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"sync"
	"weak"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/util/hashutil"
)

// staticImplementationHashMix labels StaticImplementationDigest.
const staticImplementationHashMix = "Module.staticImplementation"

// ImplementationInputs are the inputs of a module's implementation digests
// that come from its source, which no revision of the tree it was loaded from
// decides: the source's implementation digest and the variant the module was
// loaded as. Both the digest that keys a module's calls by revision (the
// module's _implementationScoped) and the one that keys them apart from it
// (StaticImplementationDigest) start with them.
//
// The module's name is not one of them. Aliases of a module, which are loaded
// under another name, share what its source defines, such as its type
// definitions, so the name keys StaticImplementationDigest only.
func (mod *Module) ImplementationInputs(ctx context.Context) ([]string, error) {
	src := mod.GetSource()
	if src == nil {
		return nil, fmt.Errorf("failed to get source implementation digest for module: no module source available")
	}
	sourceDigest, err := src.SourceImplementationDigest(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get source implementation digest for module: %w", err)
	}
	inputs := []string{sourceDigest.String()}
	if mod.AsModuleVariantDigest != "" {
		inputs = append(inputs, mod.AsModuleVariantDigest)
	}
	return inputs, nil
}

// OriginInput is the input that keys the module by where its source came
// from, or "" for a source that has no origin. The origin namespaces the
// module's cache volumes, so the same files served from two origins must not
// share the execs that create them.
func (mod *Module) OriginInput() string {
	src := mod.GetSource()
	if src == nil {
		return ""
	}
	if origin := src.OriginSymbolic(); origin != "" {
		return "originSymbolic:" + origin
	}
	return ""
}

// StaticImplementationDigest identifies what a module's code does, apart from
// the revision of the tree it was loaded from: two modules with the same one
// run the same code with the same configuration, whichever commit of their
// repository they are at. It is ImplementationInputs and OriginInput plus what
// the module carries beyond its source: the name it was loaded as, which its
// code reads from currentModule, the kind of source it is loaded from, and the
// settings that give its constructor its defaults.
//
// mod is a module that nothing changes anymore, as a result of the cache is: it
// has one digest for as long as it is held, and a call asks for it each time.
func (mod *Module) StaticImplementationDigest(ctx context.Context) (digest.Digest, error) {
	key := weak.Make(mod)
	if dgst, ok := staticImplementations.Load(key); ok {
		return dgst.(digest.Digest), nil
	}
	dgst, err := mod.staticImplementationDigest(ctx)
	if err != nil {
		return "", err
	}
	if sdk := mod.GetSource().SDK; sdk != nil && sdk.Debug {
		// Its source has another digest each time, so that no call of it is
		// answered from the cache (ModuleSource.SourceImplementationDigest).
		return dgst, nil
	}
	if _, ok := staticImplementations.LoadOrStore(key, dgst); !ok {
		runtime.AddCleanup(mod, func(key weak.Pointer[Module]) { staticImplementations.Delete(key) }, key)
	}
	return dgst, nil
}

// staticImplementations maps a module to its StaticImplementationDigest while
// anything holds the module.
var staticImplementations sync.Map // weak.Pointer[Module] -> digest.Digest

func (mod *Module) staticImplementationDigest(ctx context.Context) (digest.Digest, error) {
	inputs, err := mod.ImplementationInputs(ctx)
	if err != nil {
		return "", err
	}
	inputs = append([]string{staticImplementationHashMix}, inputs...)
	if origin := mod.OriginInput(); origin != "" {
		inputs = append(inputs, origin)
	}
	inputs = append(inputs,
		"name:"+mod.Name(),
		"kind:"+string(mod.GetSource().Kind),
	)
	if len(mod.WorkspaceConfig) > 0 {
		// The encoding sorts a map's keys, so equal settings encode alike.
		config, err := json.Marshal(mod.WorkspaceConfig)
		if err != nil {
			return "", fmt.Errorf("failed to encode workspace settings of module %q: %w", mod.Name(), err)
		}
		inputs = append(inputs, "workspaceConfig:"+string(config))
	}
	if mod.DefaultsFromDotEnv {
		inputs = append(inputs, "defaultsFromDotEnv")
	}
	return hashutil.HashStrings(inputs...), nil
}
