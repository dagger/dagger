package core

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"weak"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/dagql"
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

// scopedImplementationMark labels the digest of a module's
// _implementationScoped.
const scopedImplementationMark = "Module._implementationScoped"

// ImplementationScope is what the digest of a module's _implementationScoped is
// made of: what its source decides, and the revision of the tree it was loaded
// from.
type ImplementationScope struct {
	// inputs are all of them, in the order the digest takes them, and static
	// the same without the revisions (the commits).
	inputs, static []string
	// workspace is the workspace that the module is loaded through, when it
	// carries edits or mounts on top of its commit. Its content identity ends
	// the digest, and covers them.
	workspace *Workspace
}

// ImplementationScope returns what mod's _implementationScoped digest is made
// of.
func (mod *Module) ImplementationScope(ctx context.Context) (*ImplementationScope, error) {
	// What no revision decides, then the revision.
	implementationInputs, err := mod.ImplementationInputs(ctx)
	if err != nil {
		return nil, err
	}
	scope := &ImplementationScope{}
	add := func(revision bool, inputs ...string) {
		scope.inputs = append(scope.inputs, inputs...)
		if !revision {
			scope.static = append(scope.static, inputs...)
		}
	}
	add(false, scopedImplementationMark)
	add(false, implementationInputs...)
	src := mod.GetSource()
	// A git module's code can serve modules beside it in its repository, which
	// its own files do not cover; its commit covers the whole tree.
	if src.Kind == ModuleSourceKindGit && src.Git != nil {
		add(true, "gitCommit:"+src.Git.Commit)
		// Loaded through a workspace, it serves from the workspace's tree, which
		// can carry edits or mounts on top of the commit; the workspace's
		// content identity covers them. Any overlay counts as an edit, even one
		// that changes nothing; a workspace without one keeps the commit's key.
		if ws := src.Workspace.Self(); ws != nil {
			_, edited := ws.OverlayChanges()
			if _, mounted := ws.MountsDir(); edited || mounted {
				scope.workspace = ws
			}
		}
	}
	// A module served from a git workspace module's tree resolves contextual
	// git to that module's repository, at a commit its own files do not cover.
	if src.Kind == ModuleSourceKindDir && src.DirSrc != nil {
		if repo := src.DirSrc.OriginGit.Self(); repo != nil && repo.Remote != nil && repo.Remote.Head != nil {
			add(true, "originGitCommit:"+repo.Remote.Head.SHA)
		}
	}
	if origin := mod.OriginInput(); origin != "" {
		add(false, origin)
	}
	return scope, nil
}

// AtRevision reports whether the scope names a revision of the tree the module
// was loaded from.
func (scope *ImplementationScope) AtRevision() bool {
	return len(scope.inputs) != len(scope.static)
}

// Digest is the digest of the scope, with each result it holds counted by
// digests. It is the module's _implementationScoped digest when atRevision is
// true. When it is false it leaves out the commits: it is then equal for the
// module of one source at any two commits, and for that module loaded from a
// directory, which has none.
func (scope *ImplementationScope) Digest(ctx context.Context, digests dagql.InputDigests, atRevision bool) (digest.Digest, error) {
	inputs := slices.Clone(scope.static)
	if atRevision {
		inputs = slices.Clone(scope.inputs)
	}
	identity, ok, err := scope.workspace.ContentIdentity(ctx, digests)
	if err != nil {
		return "", fmt.Errorf("failed to get git module workspace identity: %w", err)
	}
	if ok {
		inputs = append(inputs, "workspace:"+identity.String())
	}
	return hashutil.HashStrings(inputs...), nil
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
