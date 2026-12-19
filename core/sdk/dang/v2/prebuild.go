package dangv2

import (
	"context"
	"log/slog"

	lru "github.com/hashicorp/golang-lru/v2"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/util/hashutil"
)

// PrebuildRuntime parses src's Dang source. The source doesn't depend on
// the module's dependencies, so the engine parses it while they load (see
// core.RuntimePrebuilder). Reading the module's types and running its calls
// both start from the parsed source: the syntax cache holds it, and the
// declared type names that ModuleTypes reads first are kept with it.
func (Impl) PrebuildRuntime(ctx context.Context, src dagql.ObjectResult[*core.ModuleSource]) error {
	self := src.Self()
	modCtx := self.ContextDirectory
	// A module is loaded again in every session that uses it, and its load
	// waits for this prebuild to end. Once this engine has parsed a source,
	// later loads of it don't mount it again only to find it parsed.
	contextDigest, err := modCtx.ContentPreferredDigest(ctx)
	if err != nil {
		return err
	}
	key := hashutil.HashStrings(
		contextDigest.String(),
		self.SourceRootSubpath,
		self.SourceSubpath,
		moduleDangVersion(self),
		self.ModuleOriginalName,
	).String()
	if prebuiltSources.Contains(key) {
		return nil
	}

	ctx = withDangSyntaxCache(ctx)
	ctx, err = ContextWithDangVersion(ctx, moduleDangVersion(self))
	if err != nil {
		return err
	}
	parsed := false
	err = modCtx.Self().Mount(ctx, modCtx, func(path string) error {
		parsed = prebuildSourceTypes(ctx, path, self)
		return nil
	})
	if err != nil {
		return err
	}
	if parsed {
		prebuiltSources.Add(key, struct{}{})
	}
	return nil
}

// prebuildSourceTypes reads the source of src in the directory SourceSubpath
// of root, the root of the mount of the module's context, and parses it for
// the module's declared type names, which ModuleTypes reads under the
// module's original name. It reports whether it parsed the source.
//
// The prebuild only warms what the module's load reads next, so a source it
// cannot read, such as one with a link to a file its context does not have, is
// left to that load, which reports it to the user: the prebuild logs it and
// carries on.
func prebuildSourceTypes(ctx context.Context, root string, src *core.ModuleSource) bool {
	source, err := stageDangSource(ctx, root, src.SourceSubpath, src.ModuleOriginalName)
	if err != nil {
		slog.Debug("prebuild Dang module source", "module", src.ModuleOriginalName, "error", err)
		return false
	}
	defer source.release()
	moduleDeclaredTypeNames(ctx, source.dir, src.ModuleOriginalName)
	return true
}

// prebuiltSources holds the sources PrebuildRuntime has parsed, by their
// content, up to 256 of them.
var prebuiltSources, _ = lru.New[string, struct{}](256) // error is impossible on positive size
