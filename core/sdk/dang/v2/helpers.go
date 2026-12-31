package dangv2

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/Khan/genqlient/graphql"
	"github.com/charmbracelet/x/ansi"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/iancoleman/strcase"
	"github.com/zeebo/xxh3"

	"github.com/dagger/dagger/core"
	dangshared "github.com/dagger/dagger/core/sdk/dang/shared"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	telemetry "github.com/dagger/otel-go"
	"github.com/vito/dang/v2/pkg/dang"
	"github.com/vito/dang/v2/pkg/hm"
	"github.com/vito/dang/v2/pkg/introspection"
	"github.com/vito/dang/v2/pkg/ioctx"
	"github.com/vito/dang/v2/pkg/querybuilder"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/singleflight"
)

type dangSourceRunner func(context.Context, string) (dang.ValueScope, error)

// stagedDangSourceRunner runs a module's source from where it is staged (see
// stageDangSource), at the version it was staged with.
type stagedDangSourceRunner func(context.Context, stagedDangSource) (dang.ValueScope, error)

// dangModule identifies the module currently being evaluated. It lets the
// runtime map the module's own local type names (e.g. an interface "Overlay")
// to the namespaced names present in its runtime schema (e.g. "ModuleAOverlay")
// when marshaling received values back into GraphQL queries.
type dangModule struct {
	name         string     // installed, namespaced module name
	originalName string     // module name as written in source
	namer        core.Namer // the naming rules of the module's engine version
	// result is the module whose own objects arrive as IDs; unset when its
	// calls are given objects as fields.
	result dagql.ObjectResult[*core.Module]
}

func (r *runtime) eval(
	ctx context.Context,
	query *core.Query,
	schemaFile dagql.Result[*core.File],
	nestedClientMetadata *engine.ClientMetadata,
	inertAttachables bool,
	fnCall *core.FunctionCall,
	moduleContext dagql.ObjectResult[*core.Module],
) ([]byte, error) {
	// Only the module-initialization call builds type definitions from the
	// environment; a function call never reads object directives.
	forTypeDefs := fnCall.ParentName == ""
	src := r.modSource.Self()
	// The objects built in a shared evaluation, which its calls share.
	var built *builtObjects
	return evalDangSource(ctx, query, r.modSource, schemaFile, nestedClientMetadata, inertAttachables, fnCall, moduleContext, forTypeDefs, func(ctx context.Context, source stagedDangSource) (dang.ValueScope, error) {
		self := moduleContext.Self()
		if forTypeDefs || self == nil {
			return dang.RunDir(ctx, source.dir, false)
		}
		moduleKey := preparedDangKey(self.Name(), self.OriginalName)
		env, shared, err := runPreparedDangDir(ctx, source, src.EngineVersion, schemaFile, moduleKey)
		built = shared
		return env, err
	}, func(ctx context.Context, env dang.ValueScope) ([]byte, error) {
		if fnCall.ParentName == "" {
			srv, err := core.CurrentDagqlServer(ctx)
			if err != nil {
				return nil, fmt.Errorf("get dagql server: %w", err)
			}
			dagMod, err := initDangModule(ctx, srv, env, src.EngineVersion)
			if err != nil {
				return nil, err
			}
			return json.Marshal(dagMod)
		}

		self := moduleContext.Self()
		module := dangModule{name: self.Name(), originalName: self.OriginalName, namer: self.Namer(), result: moduleContext}

		result, err := callDangFunction(ctx, env, fnCall, module, built)
		if err != nil {
			return nil, returnRaisedError(ctx, fnCall, err)
		}

		if flushErr := query.Server.FlushSessionTracesAndLogs(ctx); flushErr != nil {
			slog.Debug("failed to flush telemetry after Dang eval", "error", flushErr)
		}

		encoded, err := encodeDangResult(ctx, env, result)
		if err != nil {
			return nil, fmt.Errorf("encode result: %w", err)
		}
		return json.Marshal(encoded)
	})
}

// moduleDangVersion is the Dang version src's source is written in, as
// ModuleSource.DangVersion holds it. A module source that has none (one given
// the Dang SDK by withSDK, or persisted before the field existed) gets the
// default for its engine version.
func moduleDangVersion(src *core.ModuleSource) string {
	if src.DangVersion != "" || src.Entrypoint != nil {
		return src.DangVersion
	}
	return DefaultModuleVersions(src.EngineVersion).DangString()
}

// isDang1Module reports whether src's source is written in Dang 1.0, the
// language of the Dang v1 line, before Dang 2.
func isDang1Module(src *core.ModuleSource) bool {
	v, err := dang.ParseVersion(moduleDangVersion(src))
	return err == nil && v.Before(dang.Version2_0)
}

// evalDangSource runs a module's Dang source and calls withEnv with the
// resulting environment.
//
// forTypeDefs says that withEnv builds the module's type definitions from the
// environment (initDangModule), which is the only reader of object directives
// such as @collection. See retainDangObjectDirectives.
func evalDangSource(
	ctx context.Context,
	query *core.Query,
	modSource dagql.ObjectResult[*core.ModuleSource],
	schemaFile dagql.Result[*core.File],
	nestedClientMetadata *engine.ClientMetadata,
	inertAttachables bool,
	fnCall *core.FunctionCall,
	moduleContext dagql.ObjectResult[*core.Module],
	forTypeDefs bool,
	runSource stagedDangSourceRunner,
	withEnv func(context.Context, dang.ValueScope) ([]byte, error),
) ([]byte, error) {
	ctx = withDangSyntaxCache(ctx)
	if src := modSource.Self(); src != nil {
		// Name the module's typedefs by the module's naming rules.
		ctx = dangshared.WithModuleNaming(ctx, src)
		// Parse the module's source as the Dang version it is written in
		// (ModuleSource.DangVersion, which the engine resolves from the
		// dang.toml that governs the module). The staged source has no
		// dang.toml of its own for Dang to find.
		var err error
		ctx, err = ContextWithDangVersion(ctx, moduleDangVersion(src))
		if err != nil {
			return nil, err
		}
	}
	return dangshared.WithNestedClientServer(ctx, query, nestedClientMetadata, inertAttachables, fnCall, moduleContext, func(ctx context.Context, gqlClient graphql.Client) ([]byte, error) {
		schema, err := loadDangSchema(ctx, schemaFile)
		if err != nil {
			return nil, err
		}

		// Route the program's stdout/stderr to the USER-FACING span, not
		// whatever span happens to be current. A module function call runs
		// under dagql's call_exec profiling span (dagql/otelprof_hooks.go
		// beginOTelCallExec), which is telemetry.Passthrough() — no frontend
		// renders it as a row, and log capture treats it as nested work. Logs
		// parented there vanish from the row that should show them: a Dang
		// `print` would land one hop deeper than the function call the user
		// sees. Containerized SDKs get this right by construction, since the
		// executor injects the same user-facing span context as the
		// container's traceparent (engineutil executor_spec.go); an in-engine
		// runtime has to ask for it explicitly.
		stdio := userFacingStdio(ctx)
		defer stdio.Close()
		ctx = ioctx.StdoutToContext(ctx, stdio.Stdout)
		ctx = ioctx.StderrToContext(ctx, stdio.Stderr)

		modCtx := modSource.Self().ContextDirectory
		var env dang.ValueScope
		err = modCtx.Self().Mount(ctx, modCtx, func(path string) error {
			// The source is read within the mount and run from its staged
			// copy, so Dang and the engine's reads of the source see only
			// the files that were read.
			source, err := stageDangSource(ctx, path, modSource.Self().SourceSubpath, modSource.Self().ModuleOriginalName)
			if err != nil {
				return err
			}
			defer source.release()
			modSrcDir := source.dir

			// During the typedef/declaration phase (ModuleTypes) the schema
			// handed to us is deps-only: it does not yet carry the module's own
			// object/interface/enum types, because those are exactly what this
			// pass produces. Self-call fields annotate their return as
			// Dagger.<T> — the module's own type as it lives in the runtime
			// schema, carrying a GraphQL id + Node, not the bare local type — so
			// make every such name resolvable here by parsing the module source
			// for its declared types. At runtime the served schema already
			// includes the module's own types (Module.IncludeSelfInDeps), so
			// this is a no-op then. The stand-in sources keep the engine
			// version, which picks the naming rules the types are namespaced
			// by.
			selfSource := modSource.Self()
			if forTypeDefs {
				selfSource = &core.ModuleSource{ModuleName: selfSource.ModuleOriginalName, ModuleOriginalName: selfSource.ModuleOriginalName, EngineVersion: selfSource.EngineVersion}
			} else if self := moduleContext.Self(); self != nil {
				selfSource = &core.ModuleSource{ModuleName: self.Name(), ModuleOriginalName: self.OriginalName, EngineVersion: selfSource.EngineVersion}
			}
			ctx = withDangCallClient(ctx, gqlClient)
			ctx = dang.ContextWithImportConfigs(ctx, dang.ImportConfig{
				Name: "Dagger", Client: dangCallClient{}, Schema: ensureModuleSelfTypes(ctx, schema, selfSource, modSrcDir), AutoImport: true,
			})

			env, err = runSource(ctx, source)
			if err != nil {
				if isDangSourceError(err) {
					return reportDangSourceError(stdio.Stderr, err)
				}
				return fmt.Errorf("run dir: %w", err)
			}
			return retainDangObjectDirectives(ctx, env, modSrcDir, forTypeDefs)
		})
		if err != nil {
			if errors.As(err, new(*dangSourceError)) {
				// Already reported to stderr; the message is intentionally
				// short, so don't bury it under mount plumbing.
				return nil, err
			}
			return nil, fmt.Errorf("mount source: %w", err)
		}

		return withEnv(ctx, env)
	})
}

// userFacingStdio is the stdout and stderr of ctx's user-facing span (see
// evalDangSource).
func userFacingStdio(ctx context.Context) telemetry.SpanStreams {
	return telemetry.SpanStdio(trace.ContextWithSpanContext(ctx, dagql.UserFacingSpanContext(ctx)), core.InstrumentationLibrary)
}

// loadDangSchema reuses decoding of an immutable schema File through the engine
// cache. Clients and inferred types remain local to each native invocation.
func loadDangSchema(ctx context.Context, file dagql.Result[*core.File]) (*introspection.Schema, error) {
	read := func(ctx context.Context) (*introspection.Schema, error) {
		f, err := file.Self().Open(ctx, dagql.ObjectResult[*core.File]{Result: file})
		if err != nil {
			return nil, fmt.Errorf("open schema file: %w", err)
		}
		defer f.Close()
		var intro introspection.Response
		if err := json.NewDecoder(f).Decode(&intro); err != nil {
			return nil, fmt.Errorf("decode schema: %w", err)
		}
		return intro.Schema, nil
	}
	id, idErr := file.ID()
	if idErr != nil {
		return read(ctx)
	}
	key, err := id.Encode()
	if err != nil {
		return nil, err
	}
	return cachedDangSchema(ctx, key, read)
}

func cachedDangSchema(ctx context.Context, key string, read func(context.Context) (*introspection.Schema, error)) (*introspection.Schema, error) {
	cache, cacheErr := dagql.EngineCache(ctx)
	metadata, metadataErr := engine.ClientMetadataFromContext(ctx)
	if cacheErr != nil || metadataErr != nil {
		return read(ctx)
	}
	result, err := cache.GetOrInitArbitrary(ctx, metadata.SessionID, "native-dang-schema:"+key,
		func(ctx context.Context) (any, error) { return read(ctx) })
	if err != nil {
		return nil, err
	}
	schema, ok := result.Value().(*introspection.Schema)
	if !ok {
		return nil, fmt.Errorf("invalid Dang schema cache result %T", result.Value())
	}
	// Every call of the session shares this schema, which lets a prepared
	// program recognize it by pointer. Callers must not modify it.
	return schema, nil
}

// dangSourceError is the span error for a module whose Dang source failed to
// parse, infer, or evaluate. Dang renders those failures as full reports —
// multi-line, ANSI-colored source excerpts, one per inference error — and an
// error string is copied verbatim into tool results and the TUI's error line,
// where a report of that size is unreadable. The report goes to the
// user-facing span's stderr instead (reportDangSourceError); this error carries
// the first diagnostic's message. The original error stays reachable through
// Unwrap so errors.As-based handling (e.g. dangshared.ConvertError extracting a
// GraphQL error raised during top-level evaluation) keeps working.
type dangSourceError struct {
	err error
}

func (e *dangSourceError) Error() string {
	return dangSourceMessage(e.err)
}

// dangSourceMessage selects the first diagnostic from an aggregate and removes
// source-report wrappers before rendering. Keep ordinary error context, and
// normalize user-provided messages (including raised errors) to one plain line.
func dangSourceMessage(err error) string {
	switch e := err.(type) {
	case *dang.SourceError:
		return dangSourceMessage(e.Inner)
	case *dang.InferError:
		return dangSourceMessage(e.Inner)
	case interface{ Unwrap() []error }:
		for _, inner := range e.Unwrap() {
			if inner != nil {
				return dangSourceMessage(inner)
			}
		}
	default:
		// Includes Dang's unexported uncaught-error report, which unwraps
		// to a RaisedError whose Error method returns only its message.
		if inner := errors.Unwrap(err); inner != nil && isDangSourceError(err) {
			return dangSourceMessage(inner)
		}
	}
	return strings.Join(strings.Fields(ansi.Strip(err.Error())), " ")
}

func (e *dangSourceError) Unwrap() error {
	return e.err
}

// isDangSourceError reports whether err is one Dang renders as a source
// report: inference errors, source-located parse/eval errors, or an uncaught
// raise. Anything else (a missing source dir, I/O failures) is infrastructure
// whose plain message should surface as-is.
func isDangSourceError(err error) bool {
	var (
		inferErrs *dang.InferenceErrors
		inferErr  *dang.InferError
		srcErr    *dang.SourceError
		raised    *dang.RaisedError
	)
	return errors.As(err, &inferErrs) ||
		errors.As(err, &inferErr) ||
		errors.As(err, &srcErr) ||
		errors.As(err, &raised)
}

// reportDangSourceError writes Dang's rendered report for err to stderr (see
// dangSourceReport) and returns the short dangSourceError to surface as the
// span error.
func reportDangSourceError(stderr io.Writer, err error) error {
	fmt.Fprint(stderr, strings.TrimRight(dangSourceReport(err), "\n")+"\n")
	return &dangSourceError{err: err}
}

// dangSourceReport is Dang's rendered report for err, without the context
// Dang wraps around a report that names its file already ("failed to parse
// file <path>: "), and with the paths of staged sources relative to the
// module's context directory, as the user knows them, not the engine's copy.
func dangSourceReport(err error) string {
	for {
		inner := errors.Unwrap(err)
		if inner == nil || !strings.HasSuffix(err.Error(), ": "+inner.Error()) {
			break
		}
		err = inner
	}
	return stagedDangSourcePath.ReplaceAllString(err.Error(), "")
}

// Dang validates object directives but does not retain them on its runtime
// Type. Keep these declarations alongside the field directives for registration.
//
// Only type registration reads them (createObjectTypeDef), so nothing is
// parsed unless forTypeDefs says the environment is used for that.
func retainDangObjectDirectives(ctx context.Context, env dang.ValueScope, dir string, forTypeDefs bool) error {
	if !forTypeDefs {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".dang" {
			continue
		}
		file, err := parseDangSource(ctx, filepath.Join(dir, entry.Name()))
		if err != nil {
			return err
		}
		for _, form := range file.Forms {
			decl, ok := form.(*dang.ObjectDecl)
			if !ok || len(decl.Directives) == 0 {
				continue
			}
			value, found, err := env.Lookup(ctx, decl.Name.Name)
			if err != nil {
				return err
			}
			if constructor, ok := value.(*dang.ConstructorFunction); found && ok {
				constructor.ObjectType.SetDirectives("", decl.Directives)
			}
		}
	}
	return nil
}

// ensureModuleSelfTypes makes each of the module's own declared object,
// interface, enum and scalar types resolvable as Dagger.<T> during the
// deps-only declaration phase (ModuleTypes), where the schema does not yet
// carry the module's own installed types — those are exactly what that pass
// produces. Self-call fields declare their return as Dagger.<T> because a
// self-call (e.g. `tuiQa`, or `test.fresh` returning the module's own type)
// yields the type as it lives in the runtime schema (carrying a GraphQL id,
// implementing Node), not the bare local type.
//
// The names are namespaced (via core.Namer.NamespaceObject, by the module's
// naming rules) to match what the engine
// installs and what the runtime schema exposes once Module.IncludeSelfInDeps is
// in effect: the main object keeps the module's final name, secondary types are
// module-prefixed (a `type Widget` in module `Test` becomes `TestWidget`).
//
// The synthesized types are only ever used for name resolution and typedef
// references (via `withObject(name:)` / `withInterface(name:)`, which core then
// namespaces consistently); they are never emitted as TypeDefs, so a minimal
// shape suffices. Once the served runtime schema already carries the types
// (Module.IncludeSelfInDeps), this is a no-op.
//
// The given schema is never modified, since it may be shared with other calls
// (cachedDangSchema). When types are missing, they are added to a copy, which
// is returned; otherwise the schema itself is returned.
func ensureModuleSelfTypes(ctx context.Context, schema *introspection.Schema, src *core.ModuleSource, modSrcDir string) *introspection.Schema {
	return withModuleSelfTypes(schema, src, func(moduleName string) []string {
		return moduleDeclaredTypeNames(ctx, modSrcDir, moduleName)
	})
}

// ensureModuleSelfTypesFS is ensureModuleSelfTypes for a module whose source is
// the directory dir of fsys, read through it, as the tools read it.
func ensureModuleSelfTypesFS(ctx context.Context, schema *introspection.Schema, src *core.ModuleSource, fsys fs.FS, dir string) *introspection.Schema {
	return withModuleSelfTypes(schema, src, func(moduleName string) []string {
		return moduleDeclaredTypeNamesFS(ctx, fsys, dir, moduleName)
	})
}

// withModuleSelfTypes is ensureModuleSelfTypes with the module's declared type
// names, which declared finds under the module's name.
func withModuleSelfTypes(schema *introspection.Schema, src *core.ModuleSource, declared func(moduleName string) []string) *introspection.Schema {
	if schema == nil || src == nil {
		return schema
	}
	moduleName := src.ModuleName
	if moduleName == "" {
		moduleName = src.ModuleOriginalName
	}
	if moduleName == "" {
		return schema
	}

	shared := schema
	namer := src.Namer()
	for _, localName := range declared(moduleName) {
		schemaName := namer.NamespaceObject(localName, moduleName, src.ModuleOriginalName)
		if schema.Types.Get(schemaName) != nil {
			continue
		}
		if schema == shared {
			local := *shared
			local.Types = slices.Clone(shared.Types)
			schema = &local
		}
		schema.Types = append(schema.Types, &introspection.Type{
			Kind: introspection.TypeKindObject,
			Name: schemaName,
			Fields: []*introspection.Field{
				{
					Name: "id",
					TypeRef: &introspection.TypeRef{
						Kind: introspection.TypeKindNonNull,
						OfType: &introspection.TypeRef{
							Kind: introspection.TypeKindScalar,
							Name: "ID",
						},
					},
				},
			},
		})
	}
	return schema
}

// moduleDeclaredTypeNames parses the module's .dang source files and returns the
// local names of every public top-level type declaration (object, interface,
// enum, scalar). Only top-level declarations become module types in the schema,
// so types nested inside a body are intentionally ignored. The main object type
// — whose local name matches the module name — is always included even if the
// source can't be parsed, so the common case keeps working. Parsing here is
// best-effort: it drives name resolution only, and any genuine syntax error
// surfaces later when the source is actually declared/run.
// declaredTypeNames memoizes moduleDeclaredTypeNames. The names are a pure
// function of the module name and of the module's .dang files, and finding
// them means parsing every file, which each function call would otherwise
// repeat only to learn that the runtime schema already has all of them.
//
// It holds at most 256 modules' names; an entry is a 16-byte key and the
// module's type names.
var declaredTypeNames, _ = lru.New[string, []string](256) // error is impossible on positive size

// parseDangSource parses a module's source file for the engine's own reads
// of its syntax, through the engine's Dang syntax cache, which RunDir and
// DeclareDir use too: a module's source is parsed once for all of them. It
// is replaceable so tests can count parses.
var parseDangSource = func(ctx context.Context, filename string) (*dang.FileBlock, error) {
	return dang.ParseSourceFile(withDangSyntaxCache(ctx), filename)
}

// dangSourceFile is one .dang file of a module's source directory.
type dangSourceFile struct {
	name    string
	content []byte
}

// readDangSourceFiles reads the .dang files at the top level of dir. It
// reports false when the directory or one of the files could not be read; the
// files that could be read are still returned.
func readDangSourceFiles(dir string) ([]dangSourceFile, bool) {
	return readDangSourceFilesFS(os.DirFS(dir), ".")
}

// readDangSourceFilesFS is readDangSourceFiles for the directory dir of fsys.
func readDangSourceFilesFS(fsys fs.FS, dir string) ([]dangSourceFile, bool) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		slog.Debug("ensureModuleSelfTypes: read module dir", "dir", dir, "error", err)
		return nil, false
	}
	complete := true
	var files []dangSourceFile
	for _, entry := range entries {
		if entry.IsDir() || path.Ext(entry.Name()) != ".dang" {
			continue
		}
		content, err := fs.ReadFile(fsys, path.Join(dir, entry.Name()))
		if err != nil {
			slog.Debug("ensureModuleSelfTypes: read module file", "file", entry.Name(), "error", err)
			complete = false
			continue
		}
		files = append(files, dangSourceFile{name: entry.Name(), content: content})
	}
	return files, complete
}

// moduleDeclaredTypeNames returns the local names of the types a module
// declares at the top level of its source. The result is shared between
// callers and must not be modified.
//
// The memo key is the Dang version the source is parsed as and the content
// of the files that were read, and a module's source is an immutable mount,
// so what is parsed is that content: a file that fails to parse fails for
// its content and version and can be remembered. A directory, file or
// dang.toml that cannot be read is not: the names found are returned, and
// the next call tries again.
func moduleDeclaredTypeNames(ctx context.Context, modSrcDir, moduleName string) []string {
	files, complete := readDangSourceFiles(modSrcDir)
	version, err := dang.VersionForDir(ctx, modSrcDir)
	if err != nil {
		slog.Debug("ensureModuleSelfTypes: determine Dang version", "dir", modSrcDir, "error", err)
		complete = false
	}
	// The parse reads the files from the first caller's modSrcDir, so that
	// caller returns only once it is done, even when its context is canceled,
	// and its directory stays in place until then.
	return declaredTypeNamesOf(moduleName, version, files, complete, func(file dangSourceFile) (*dang.FileBlock, error) {
		return parseDangSource(ctx, filepath.Join(modSrcDir, file.name))
	})
}

// moduleDeclaredTypeNamesFS is moduleDeclaredTypeNames for the module source in
// the directory dir of fsys, read through it. There is no dang.toml to find
// there, so the version is the one ctx has, which for a module is the one the
// engine resolved for it (ModuleSource.DangVersion).
func moduleDeclaredTypeNamesFS(ctx context.Context, fsys fs.FS, dir, moduleName string) []string {
	files, complete := readDangSourceFilesFS(fsys, dir)
	version := dang.VersionFromContext(ctx)
	return declaredTypeNamesOf(moduleName, version, files, complete, func(file dangSourceFile) (*dang.FileBlock, error) {
		parsed, err := dang.Parse(path.Join(dir, file.name), file.content, dang.WithVersion(version))
		if err != nil {
			return nil, err
		}
		block, ok := parsed.(*dang.FileBlock)
		if !ok {
			return nil, fmt.Errorf("parsed result for %s is not a FileBlock", file.name)
		}
		return block, nil
	})
}

// declaredTypeNamesOf returns the names of the types declared by files, which
// the module's source holds at version, parsing each with parse and
// remembering the names when the files were all read (complete). A module's
// prebuild (PrebuildRuntime) parses the same source while its dependencies
// load; a load that needs the names before it is done waits for that parse
// rather than parsing the source a second time.
func declaredTypeNamesOf(
	moduleName string,
	version dang.Version,
	files []dangSourceFile,
	complete bool,
	parse func(dangSourceFile) (*dang.FileBlock, error),
) []string {
	if !complete {
		return parseDeclaredTypeNames(moduleName, files, parse)
	}
	key := declaredTypeNamesKey(moduleName, version, files)
	if names, ok := declaredTypeNames.Get(key); ok {
		return names
	}
	names, _, _ := declaredTypeNamesParses.Do(key, func() (any, error) {
		names := parseDeclaredTypeNames(moduleName, files, parse)
		declaredTypeNames.Add(key, names)
		return names, nil
	})
	return names.([]string)
}

// declaredTypeNamesParses lets concurrent moduleDeclaredTypeNames calls for
// the same source share one parse.
var declaredTypeNamesParses singleflight.Group

// declaredTypeNamesKey identifies a module's declared type names by its name,
// the Dang version its source is parsed as, and the names and content of its
// .dang files.
func declaredTypeNamesKey(moduleName string, version dang.Version, files []dangSourceFile) string {
	h := xxh3.New()
	writeField := func(b []byte) {
		var size [8]byte
		binary.LittleEndian.PutUint64(size[:], uint64(len(b)))
		h.Write(size[:])
		h.Write(b)
	}
	writeField([]byte(moduleName))
	writeField([]byte(version.String()))
	for _, file := range files {
		writeField([]byte(file.name))
		writeField(file.content)
	}
	sum := h.Sum128().Bytes()
	return string(sum[:])
}

// parseDeclaredTypeNames parses the module's source files for its declared
// type names.
func parseDeclaredTypeNames(moduleName string, files []dangSourceFile, parse func(dangSourceFile) (*dang.FileBlock, error)) []string {
	seen := map[string]struct{}{}
	var names []string
	add := func(name string) {
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}

	// The main object's local name matches the module name (capitalized camel
	// case); NamespaceObject collapses it to the module's final name. Seed it
	// unconditionally so a self-call returning the main type resolves even if
	// the rest of the source fails to parse.
	add(strcase.ToCamel(moduleName))

	for _, src := range files {
		file, err := parse(src)
		if err != nil {
			slog.Debug("ensureModuleSelfTypes: parse module file", "file", src.name, "error", err)
			continue
		}
		// Only top-level type declarations become module types in the schema;
		// types declared inside a body are not hoisted, so iterate the file's
		// own forms rather than walking the AST recursively.
		for _, form := range file.Forms {
			switch decl := form.(type) {
			case *dang.ObjectDecl:
				if decl.Visibility >= dang.PublicVisibility && decl.Name != nil {
					add(decl.Name.Name)
				}
			case *dang.InterfaceDecl:
				if decl.Visibility >= dang.PublicVisibility && decl.Name != nil {
					add(decl.Name.Name)
				}
			case *dang.EnumDecl:
				if decl.Visibility >= dang.PublicVisibility && decl.Name != nil {
					add(decl.Name.Name)
				}
			case *dang.ScalarDecl:
				if decl.Visibility >= dang.PublicVisibility && decl.Name != nil {
					add(decl.Name.Name)
				}
			}
		}
	}
	return names
}

func runDangDirForModuleTypes(ctx context.Context, dirPath string) (dang.ValueScope, error) {
	env, err := dang.DeclareDir(ctx, dirPath, false)
	if err != nil {
		if isDangSourceError(err) {
			// Rendered verbatim to stderr; a prefix would mangle the report.
			return nil, err
		}
		return nil, fmt.Errorf("declare Dang module types: %w", err)
	}
	return env, nil
}

func callDangFunction(ctx context.Context, env dang.ValueScope, fnCall *core.FunctionCall, module dangModule, built *builtObjects) (dang.Value, error) {
	inputArgs := make(map[string][]byte, len(fnCall.InputArgs))
	for _, arg := range fnCall.InputArgs {
		inputArgs[arg.Name] = []byte(arg.Value)
	}

	parentModBase, found, err := env.Lookup(ctx, fnCall.ParentName)
	if err != nil {
		return nil, fmt.Errorf("lookup parent type %s: %w", fnCall.ParentName, err)
	}
	if !found {
		return nil, fmt.Errorf("unknown parent type: %s", fnCall.ParentName)
	}

	parentID, parentState, err := decodeReceivedParent(ctx, fnCall.Parent)
	if err != nil {
		return nil, fmt.Errorf("unmarshal parent: %w", err)
	}

	parentConstructor := parentModBase.(*dang.ConstructorFunction)
	parentModType := parentConstructor.ObjectType
	// Use the class file's captured env so rehydrated method calls keep the
	// imports that were in scope when the type was declared.
	parentClosure := parentConstructor.Closure

	// Argument and parent-state values are converted against the captured
	// closure and the executing module's identity (for local-type namespacing).
	conv := dangConverter{env: parentClosure, module: module, objects: map[receivedObjectKey]dang.Value{}}
	if module.result.Self() != nil {
		conv.local = collectDangLocalTypes(env)
		conv.readObject = func(ctx context.Context, typeName, id string) (map[string]any, error) {
			return core.ModuleObjectSDKFields(ctx, module.result, typeName, id)
		}
		conv.built = built
		conv.handles = &sync.Map{}
		conv.defs = dangObjectDefs(module.result.Self())
	}
	// calling is the context the module's own code runs with, whose calls of
	// engine objects go through the engine.
	calling := ctx
	if module.result.Self() != nil {
		calling = dang.ContextWithMethodDispatch(ctx, newDangDispatch(ctx, conv))
	}

	var fnType *hm.FunctionType
	if fnCall.Name == "" {
		fnType = parentConstructor.FnType
	} else {
		fnScheme, found := parentModType.SchemeOf(fnCall.Name)
		if !found {
			return nil, fmt.Errorf("unknown function: %s", fnCall.Name)
		}
		t, mono := fnScheme.Type()
		if !mono {
			return nil, fmt.Errorf("non-monotype function %s", fnCall.Name)
		}
		var ok bool
		fnType, ok = t.(*hm.FunctionType)
		if !ok {
			return nil, fmt.Errorf("expected function type, got %T", fnScheme)
		}
	}

	var args dang.Record
	argMap := make(map[string]dang.Value, len(args))
	for _, arg := range fnType.Arg().(*dang.RecordType).Fields {
		argType, mono := arg.Value.Type()
		if !mono {
			return nil, fmt.Errorf("non-monotype argument %s", arg.Key)
		}
		jsonValue, provided := inputArgs[arg.Key]
		if !provided {
			continue
		}
		val, err := decodeReceived(ctx, jsonValue)
		if err != nil {
			return nil, fmt.Errorf("unmarshal arg %s: %w", arg.Key, err)
		}
		dangVal, err := conv.convert(ctx, val, argType)
		if err != nil {
			return nil, fmt.Errorf("convert arg %s: %w", arg.Key, err)
		}
		argMap[arg.Key] = dangVal
		args = append(args, dang.Keyed[dang.Node]{
			Key:   arg.Key,
			Value: &dang.ValueNode{Val: dangVal},
		})
	}

	if fnCall.Name == "" {
		return parentConstructor.Call(calling, env, argMap)
	}

	parentModEnv, selfEnv, err := conv.receiver(ctx, parentConstructor, parentID, parentState)
	if err != nil {
		return nil, err
	}

	bodyEnv := dang.CreateOverlayValueScope(selfEnv, parentClosure)
	bodyEnv.EnterSelf(selfEnv)

	// The function the engine asked for is entered here: selecting it is not a
	// call the module makes, which would go back to the engine.
	entry, err := (&dang.Select{
		Receiver: &dang.ValueNode{Val: parentModEnv},
		Field:    &dang.Symbol{Name: fnCall.Name},
	}).Eval(ctx, bodyEnv)
	if err != nil {
		return nil, err
	}
	call := &dang.FunCall{Fun: &dang.ValueNode{Val: entry}, Args: args}
	return call.Eval(calling, bodyEnv)
}

// receiver is the object a function is called on, and the scope for the call to
// make its own: the object itself, unless it is one built from its ID, which
// other calls share and which this one must not write.
func (c dangConverter) receiver(ctx context.Context, constructor *dang.ConstructorFunction, id string, state map[string]any) (receiver, self *dang.Object, _ error) {
	if id != "" {
		val, err := c.convertOwnHandle(ctx, id, constructor.ObjectType)
		if err != nil {
			return nil, nil, fmt.Errorf("receiver: %w", err)
		}
		obj, ok := val.(*dang.Object)
		if !ok {
			return nil, nil, fmt.Errorf("receiver: expected an object, got %T", val)
		}
		return obj, obj.Derive(true).(*dang.Object), nil
	}

	val, err := c.convertObject(ctx, &receivedObject{fields: state}, constructor.ObjectType)
	if err != nil {
		return nil, nil, fmt.Errorf("receiver: %w", err)
	}
	obj, ok := val.(*dang.Object)
	if !ok {
		return nil, nil, fmt.Errorf("receiver: expected an object, got %T", val)
	}
	return obj, obj, nil
}

// dangObjectDefs are mod's object types, by their names in its source.
func dangObjectDefs(mod *core.Module) map[string]*core.ObjectTypeDef {
	defs := map[string]*core.ObjectTypeDef{}
	for _, res := range mod.ObjectDefs {
		if def := res.Self(); def != nil && def.AsObject.Valid {
			obj := def.AsObject.Value.Self()
			defs[obj.OriginalName] = obj
		}
	}
	return defs
}

type dangLocalTypes struct {
	modules map[*dang.Type]struct{}
	// preludeTypes keeps the types of Dang's prelude in the schema of a module
	// that declares an engine version before v1.0.0-beta.34, as its engines
	// served it, so that its generated clients do not change.
	preludeTypes bool
}

func dangEvalModule(env dang.ValueScope) (dang.TypeScope, bool) {
	modVal, ok := env.(*dang.Object)
	if !ok {
		return nil, false
	}
	return modVal.Mod, true
}

func collectDangLocalTypes(env dang.ValueScope) dangLocalTypes {
	local := dangLocalTypes{modules: map[*dang.Type]struct{}{}}
	mod, ok := dangEvalModule(env)
	if !ok {
		return local
	}
	for name, namedType := range mod.NamedTypes() {
		origin, found := mod.LocalTypeOrigin(name)
		if !found || origin.Kind != dang.BindingOriginLocal {
			continue
		}
		if localMod, ok := namedType.(*dang.Type); ok {
			local.modules[localMod] = struct{}{}
		}
	}
	return local
}

// isDangLocalValueBinding reports whether the public binding name of env is a
// declaration of the module itself. env's bindings also hold what the module
// does not declare: its imports, and the declarations of Dang's prelude, which
// Dang binds in a frame below the module's, such as the type LocalDateTime.
// Only the module's own declarations are recorded in its scope as local, the
// way collectDangLocalTypes finds its local types, so a binding with no
// recorded origin is not the module's. The scope records a declaration by its
// name, whether or not Dang binds a value of the module for it, as it does not
// for a computed variable while the module is only declared. So the module's
// own frame must also hold the binding, or a variable named like a prelude
// type would make the prelude's binding of that name the module's. With
// preludeTypes, it keeps the rule of the engines before v1.0.0-beta.34, under
// which a binding with no recorded origin, such as the prelude's, is the
// module's.
func isDangLocalValueBinding(env dang.ValueScope, name string, preludeTypes bool) bool {
	mod, ok := dangEvalModule(env)
	if !ok {
		return true
	}
	origin, found := mod.LocalValueOrigin(name)
	if !found {
		return preludeTypes
	}
	if origin.Kind != dang.BindingOriginLocal {
		return false
	}
	_, own := env.LookupLocal(name)
	return own || preludeTypes
}

// isDangPreludeType reports whether t is a type that Dang's prelude declares,
// such as LocalDateTime, and not one that the module declares or imports.
func isDangPreludeType(t *dang.Type) bool {
	for _, declared := range dang.PreludeModule().NamedTypes() {
		if declared == dang.TypeScope(t) {
			return true
		}
	}
	return false
}

func (local dangLocalTypes) contains(mod *dang.Type) bool {
	_, ok := local.modules[mod]
	return ok
}

func dangLocalTypeName(name string) string {
	return "DangSDKLocalType" + name
}

func withDangLocalName[T dagql.Typed](
	ctx context.Context,
	srv *dagql.Server,
	typeDef dagql.ObjectResult[*core.TypeDef],
	res dagql.ObjectResult[T],
	temporaryName string,
	kind string,
	withField string,
	argName string,
) (dagql.ObjectResult[*core.TypeDef], error) {
	var renamed dagql.ObjectResult[T]
	if err := srv.Select(ctx, res, &renamed, dagql.Selector{
		Field: "__withName",
		Args:  []dagql.NamedInput{{Name: "name", Value: dagql.String(temporaryName)}},
	}); err != nil {
		return typeDef, fmt.Errorf("mark local %s type: %w", kind, err)
	}
	renamedID, err := core.ResultIDInput(renamed)
	if err != nil {
		return typeDef, fmt.Errorf("local %s type ID: %w", kind, err)
	}
	var updated dagql.ObjectResult[*core.TypeDef]
	if err := srv.Select(ctx, typeDef, &updated, dagql.Selector{
		Field: withField,
		Args:  []dagql.NamedInput{{Name: argName, Value: renamedID}},
	}); err != nil {
		return typeDef, fmt.Errorf("mark local %s typedef: %w", kind, err)
	}
	return updated, nil
}

// markDangLocalType gives a local Dang type a temporary, non-core schema name
// while preserving its OriginalName. Core's Module.WithObject namespacing later
// uses OriginalName to produce the final module-prefixed name; the temporary
// Name only prevents local references like Container from being mistaken for
// daggercore.Container before namespacing runs.
func markDangLocalType(ctx context.Context, srv *dagql.Server, typeDef dagql.ObjectResult[*core.TypeDef], name string) (dagql.ObjectResult[*core.TypeDef], error) {
	if name == "" || typeDef.Self() == nil {
		return typeDef, nil
	}
	temporaryName := dangLocalTypeName(name)
	switch typeDef.Self().Kind {
	case core.TypeDefKindObject:
		return withDangLocalName(ctx, srv, typeDef, typeDef.Self().AsObject.Value, temporaryName, "object", "__withObjectTypeDef", "objectTypeDef")
	case core.TypeDefKindInterface:
		return withDangLocalName(ctx, srv, typeDef, typeDef.Self().AsInterface.Value, temporaryName, "interface", "__withInterfaceTypeDef", "interfaceTypeDef")
	case core.TypeDefKindEnum:
		return withDangLocalName(ctx, srv, typeDef, typeDef.Self().AsEnum.Value, temporaryName, "enum", "__withEnumTypeDef", "enumTypeDef")
	default:
		return typeDef, nil
	}
}

func initDangModule(ctx context.Context, srv *dagql.Server, env dang.ValueScope, engineVersion string) (res dagql.ObjectResult[*core.Module], _ error) {
	localTypes := collectDangLocalTypes(env)
	localTypes.preludeTypes = !engine.APIVersionAtLeast(engineVersion, "v1.0.0-beta.34")
	sels := []dagql.Selector{
		{
			Field: "module",
		},
	}

	binds := env.Bindings(dang.PublicVisibility)
	for _, binding := range binds {
		if !isDangLocalValueBinding(env, binding.Key, localTypes.preludeTypes) {
			continue
		}
		switch val := binding.Value.(type) {
		case *dang.ConstructorFunction:
			objDef, err := createObjectTypeDef(ctx, srv, binding.Key, val, localTypes)
			if err != nil {
				return res, fmt.Errorf("failed to create object %s: %w", binding.Key, err)
			}
			fnDef, err := createFunction(ctx, srv, val.ObjectType, binding.Key, val.FnType, val.Closure, localTypes)
			if err != nil {
				return res, fmt.Errorf("failed to create constructor for %s: %w", binding.Key, err)
			}
			fnDefID, err := fnDef.ID()
			if err != nil {
				return res, fmt.Errorf("failed to get constructor ID for %s: %w", binding.Key, err)
			}

			var objDefWithCtor dagql.ObjectResult[*core.TypeDef]
			if err := srv.Select(ctx, objDef, &objDefWithCtor, dagql.Selector{
				Field: "withConstructor",
				Args:  []dagql.NamedInput{{Name: "function", Value: dagql.NewID[*core.Function](fnDefID)}},
			}); err != nil {
				return res, fmt.Errorf("failed to add constructor to object: %w", err)
			}
			objDefWithCtorID, err := objDefWithCtor.ID()
			if err != nil {
				return res, fmt.Errorf("failed to get object typedef ID for %s: %w", binding.Key, err)
			}

			sels = append(sels, dagql.Selector{
				Field: "withObject",
				Args:  []dagql.NamedInput{{Name: "object", Value: dagql.NewID[*core.TypeDef](objDefWithCtorID)}},
			})

		case *dang.Object:
			mod, ok := dangDeclaredType(val)
			if !ok {
				slog.Warn("skipping non-module module value", "name", binding.Key)
				break
			}
			switch mod.Kind {
			case dang.EnumKind:
				enumDef, err := createEnumTypeDef(ctx, srv, binding.Key, val, localTypes)
				if err != nil {
					return res, fmt.Errorf("failed to create enum %s: %w", binding.Key, err)
				}
				enumDefID, err := enumDef.ID()
				if err != nil {
					return res, fmt.Errorf("failed to get enum typedef ID for %s: %w", binding.Key, err)
				}
				sels = append(sels, dagql.Selector{
					Field: "withEnum",
					Args:  []dagql.NamedInput{{Name: "enum", Value: dagql.NewID[*core.TypeDef](enumDefID)}},
				})
			case dang.ScalarKind:
				slog.Info("skipping scalar module value (handled as string type)", "name", binding.Key)
			case dang.InterfaceKind:
				interfaceDef, err := createInterfaceTypeDef(ctx, srv, binding.Key, mod, env, localTypes)
				if err != nil {
					return res, fmt.Errorf("failed to create interface %s: %w", binding.Key, err)
				}
				interfaceDefID, err := interfaceDef.ID()
				if err != nil {
					return res, fmt.Errorf("failed to get interface typedef ID for %s: %w", binding.Key, err)
				}
				sels = append(sels, dagql.Selector{
					Field: "withInterface",
					Args:  []dagql.NamedInput{{Name: "iface", Value: dagql.NewID[*core.TypeDef](interfaceDefID)}},
				})
			default:
				slog.Warn("unknown module kind", "name", binding.Key, "kind", mod.Kind)
			}

		default:
			slog.Info("skipping non-class public binding", "name", binding.Key, "type", fmt.Sprintf("%T", val))
		}
	}

	if err := srv.Select(ctx, srv.Root(), &res, dangshared.NamingSelectors(ctx, srv, sels...)...); err != nil {
		return res, err
	}

	return res, nil
}

// createFunction builds a core.Function for the named slot. directiveScope is the
// file-local scope used to evaluate directive arguments; it must be the scope
// the slot is declared in, which for a type's member is that of its file or of
// the file extending the type with it (ConstructorFunction.MemberScope), so that
// directive args referencing imported symbols (e.g.
// @cache(policy: FunctionCachePolicy.Never)) resolve the same way the slot's own
// source does. See issue #13440.
func createFunction(ctx context.Context, srv *dagql.Server, mod *dang.Type, name string, fn *hm.FunctionType, directiveScope dang.ValueScope, localTypes dangLocalTypes) (dagql.ObjectResult[*core.Function], error) {
	var res dagql.ObjectResult[*core.Function]

	retTypeDef, err := dangTypeToTypeDef(ctx, srv, fn.Ret(false), localTypes)
	if err != nil {
		return res, fmt.Errorf("failed to convert return type for %s: %w", fn, err)
	}
	retTypeDefID, err := retTypeDef.ID()
	if err != nil {
		return res, fmt.Errorf("failed to get return type ID for %s: %w", name, err)
	}

	sels := []dagql.Selector{
		{
			Field: "function",
			Args: []dagql.NamedInput{
				{Name: "name", Value: dagql.String(name)},
				{Name: "returnType", Value: dagql.NewID[*core.TypeDef](retTypeDefID)},
			},
		},
	}

	if desc, ok := mod.GetDocString(name); ok {
		sels = append(sels, dagql.Selector{
			Field: "withDescription",
			Args:  []dagql.NamedInput{{Name: "description", Value: dagql.String(desc)}},
		})
	}

	dirSels, err := functionDirectiveSelectors(ctx, directiveScope, mod.GetDirectives(name))
	if err != nil {
		return res, fmt.Errorf("directives for %s: %w", name, err)
	}
	sels = append(sels, dirSels...)

	args := fn.Arg().(*dang.RecordType)
	for _, arg := range args.Fields {
		argType, mono := arg.Value.Type()
		if !mono {
			return res, fmt.Errorf("non-monotype argument %s", arg.Key)
		}
		typeDef, err := dangTypeToTypeDef(ctx, srv, argType, localTypes)
		if err != nil {
			return res, fmt.Errorf("failed to convert argument type for %s: %w", arg.Key, err)
		}

		if _, isNonNull := argType.(hm.NonNullType); !isNonNull {
			var optTypeDef dagql.ObjectResult[*core.TypeDef]
			if err := srv.Select(ctx, typeDef, &optTypeDef, dagql.Selector{
				Field: "withOptional",
				Args:  []dagql.NamedInput{{Name: "optional", Value: dagql.Boolean(true)}},
			}); err != nil {
				return res, fmt.Errorf("failed to make argument optional: %w", err)
			}
			typeDef = optTypeDef
		}
		typeDefID, err := typeDef.ID()
		if err != nil {
			return res, fmt.Errorf("failed to get argument type ID for %s: %w", arg.Key, err)
		}

		argArgs := []dagql.NamedInput{
			{Name: "name", Value: dagql.String(arg.Key)},
			{Name: "typeDef", Value: dagql.NewID[*core.TypeDef](typeDefID)},
		}

		if doc := args.DocStrings[arg.Key]; doc != "" {
			argArgs = append(argArgs, dagql.NamedInput{Name: "description", Value: dagql.String(doc)})
		}

		argArgs, err = applyArgDirectives(ctx, directiveScope, argArgs, arg.Key, args.Directives)
		if err != nil {
			return res, err
		}

		sels = append(sels, dagql.Selector{
			Field: "withArg",
			Args:  argArgs,
		})
	}

	if err := srv.Select(ctx, srv.Root(), &res, dangshared.NamingSelectors(ctx, srv, sels...)...); err != nil {
		return res, fmt.Errorf("failed to create function: %w", err)
	}

	return res, nil
}

// functionDirectiveSelectors converts function-level directives (@check,
// @generate, @up, @agent, @cache) into dagql selectors.
func functionDirectiveSelectors(ctx context.Context, env dang.ValueScope, directives []*dang.DirectiveApplication) ([]dagql.Selector, error) {
	var sels []dagql.Selector
	for _, directive := range directives {
		switch directive.Name {
		case "check":
			sels = append(sels, dagql.Selector{Field: "withCheck"})
		case "generate":
			sels = append(sels, dagql.Selector{Field: "withGenerator"})
		case "up":
			sels = append(sels, dagql.Selector{Field: "withUp"})
		case "agent":
			sels = append(sels, dagql.Selector{Field: "withAgent"})
		case "cache":
			sel, err := cacheDirectiveSelector(ctx, env, directive)
			if err != nil {
				return nil, err
			}
			sels = append(sels, sel)
		}
	}
	return sels, nil
}

// cacheDirectiveSelector converts a @cache directive into a withCachePolicy selector.
func cacheDirectiveSelector(ctx context.Context, env dang.ValueScope, directive *dang.DirectiveApplication) (dagql.Selector, error) {
	var policy core.FunctionCachePolicy
	var ttl string
	for _, arg := range directive.Args {
		val, err := evalDirectiveArg(ctx, env, arg.Value)
		if err != nil {
			return dagql.Selector{}, fmt.Errorf("failed to evaluate @cache argument %s: %w", arg.Key, err)
		}
		switch arg.Key {
		case "policy":
			if s, ok := val.(string); ok {
				// The member is spelled for the module's view: NEVER, or Never
				// before engine.IdentifierCasingVersion. Both decode to the policy.
				policy, err = core.FunctionCachePolicyEnum.Lookup(s)
				if err != nil {
					return dagql.Selector{}, fmt.Errorf("@cache policy: %w", err)
				}
			}
		case "ttl":
			if s, ok := val.(string); ok {
				ttl = s
			}
		}
	}
	if policy == "" {
		policy = core.FunctionCachePolicyDefault
	}
	args := []dagql.NamedInput{
		{Name: "policy", Value: policy},
	}
	if ttl != "" {
		args = append(args, dagql.NamedInput{Name: "timeToLive", Value: dagql.Opt(dagql.String(ttl))})
	}
	return dagql.Selector{Field: "withCachePolicy", Args: args}, nil
}

// applyArgDirectives processes argument-level directives (@defaultPath,
// @ignorePatterns) and appends the resulting inputs to argArgs.
func applyArgDirectives(ctx context.Context, env dang.ValueScope, argArgs []dagql.NamedInput, argName string, allDirs []dang.Keyed[[]*dang.DirectiveApplication]) ([]dagql.NamedInput, error) {
	for _, argDirs := range allDirs {
		if argDirs.Key != argName {
			continue
		}
		for _, dir := range argDirs.Value {
			switch dir.Name {
			case "defaultPath":
				for _, a := range dir.Args {
					if a.Key == "path" { // TODO: positional
						val, err := evalDirectiveArg(ctx, env, a.Value)
						if err != nil {
							return nil, fmt.Errorf("@defaultPath.path for %s: %w", argName, err)
						}
						if path, ok := val.(string); ok {
							argArgs = append(argArgs, dagql.NamedInput{Name: "defaultPath", Value: dagql.String(path)})
						}
					}
				}
			case "ignorePatterns":
				for _, a := range dir.Args {
					if a.Key == "patterns" {
						val, err := evalDirectiveArg(ctx, env, a.Value)
						if err != nil {
							return nil, fmt.Errorf("@ignorePatterns.patterns for %s: %w", argName, err)
						}
						ignore, ok := val.([]any)
						if !ok {
							return nil, fmt.Errorf("@ignorePatterns for %s: expected []any, got %T", argName, val)
						}
						var patterns []string
						for _, p := range ignore {
							str, ok := p.(string)
							if !ok {
								return nil, fmt.Errorf("@ignorePatterns for %s: expected string element, got %T", argName, p)
							}
							patterns = append(patterns, str)
						}
						if len(patterns) > 0 {
							argArgs = append(argArgs, dagql.NamedInput{Name: "ignore", Value: dagql.ArrayInput[dagql.String](dagql.NewStringArray(patterns...))})
						}
					}
				}
			}
		}
	}
	return argArgs, nil
}

// evalDirectiveArg evaluates a directive argument AST node through the Dang
// runtime and converts the resulting Value to a plain Go value.
func evalDirectiveArg(ctx context.Context, env dang.ValueScope, node dang.Node) (any, error) {
	val, err := dang.EvalNode(ctx, env, node)
	if err != nil {
		return nil, err
	}
	return dangValToGo(val)
}

// dangValToGo converts a Dang Value to a plain Go value.
func dangValToGo(val dang.Value) (any, error) {
	switch v := val.(type) {
	case dang.StringValue:
		return v.Val, nil
	case dang.IntValue:
		return v.Val, nil
	case dang.BoolValue:
		return v.Val, nil
	case dang.EnumValue:
		return v.Val, nil
	case dang.ListValue:
		elements := make([]any, len(v.Elements))
		for i, elem := range v.Elements {
			g, err := dangValToGo(elem)
			if err != nil {
				return nil, fmt.Errorf("list element %d: %w", i, err)
			}
			elements[i] = g
		}
		return elements, nil
	case dang.NullValue:
		return nil, nil
	default:
		return nil, fmt.Errorf("unsupported directive argument value type: %T", val)
	}
}

func createObjectTypeDef(ctx context.Context, srv *dagql.Server, name string, module *dang.ConstructorFunction, localTypes dangLocalTypes) (dagql.ObjectResult[*core.TypeDef], error) {
	var res dagql.ObjectResult[*core.TypeDef]

	classMod := module.ObjectType
	withObjectArgs := []dagql.NamedInput{{Name: "name", Value: dagql.String(name)}}
	if desc := classMod.GetTypeDocString(); desc != "" {
		withObjectArgs = append(withObjectArgs, dagql.NamedInput{Name: "description", Value: dagql.String(desc)})
	}

	sels := []dagql.Selector{
		{Field: "typeDef"},
		{
			Field: "withObject",
			Args:  withObjectArgs,
		},
	}
	for _, directive := range classMod.GetDirectives("") {
		if directive.Name == "collection" {
			sels = append(sels, dagql.Selector{Field: "withCollection"})
		}
	}

	for _, form := range module.ObjectBodyForms {
		slot, ok := form.(*dang.FieldDecl)
		if !ok || slot.Visibility < dang.PublicVisibility {
			continue
		}

		bindingName := slot.Name.Name
		scheme, found := classMod.LocalSchemeOf(bindingName)
		if !found {
			return res, fmt.Errorf("missing local slot %s for %s", bindingName, name)
		}

		slotType, isMono := scheme.Type()
		if !isMono {
			return res, fmt.Errorf("non-monotype method %s", bindingName)
		}
		switch x := slotType.(type) {
		case *hm.FunctionType:
			fnDef, err := createFunction(ctx, srv, classMod, bindingName, x, module.MemberScope(bindingName), localTypes)
			if err != nil {
				return res, fmt.Errorf("failed to create method %s for %s: %w", bindingName, name, err)
			}
			fnDefID, err := fnDef.ID()
			if err != nil {
				return res, fmt.Errorf("failed to get function ID for %s: %w", bindingName, err)
			}

			sels = append(sels, dagql.Selector{
				Field: "withFunction",
				Args:  []dagql.NamedInput{{Name: "function", Value: dagql.NewID[*core.Function](fnDefID)}},
			})
		default:
			fieldDef, err := dangTypeToTypeDef(ctx, srv, slotType, localTypes)
			if err != nil {
				return res, fmt.Errorf("failed to create field %s: %w", bindingName, err)
			}
			fieldDefID, err := fieldDef.ID()
			if err != nil {
				return res, fmt.Errorf("failed to get field type ID for %s: %w", bindingName, err)
			}

			fieldArgs := []dagql.NamedInput{
				{Name: "name", Value: dagql.String(bindingName)},
				{Name: "typeDef", Value: dagql.NewID[*core.TypeDef](fieldDefID)},
			}

			if desc, ok := classMod.GetDocString(bindingName); ok {
				fieldArgs = append(fieldArgs, dagql.NamedInput{Name: "description", Value: dagql.String(desc)})
			}

			sels = append(sels, dagql.Selector{
				Field: "withField",
				Args:  fieldArgs,
			})
		}
		for _, directive := range classMod.GetDirectives(bindingName) {
			var field string
			switch directive.Name {
			case "keys":
				if _, isFunction := slotType.(*hm.FunctionType); isFunction {
					return res, fmt.Errorf("collection keys must be a stored field")
				}
				field = "withCollectionKeys"
			case "get":
				if _, isFunction := slotType.(*hm.FunctionType); !isFunction {
					return res, fmt.Errorf("collection get must be a function")
				}
				field = "withCollectionGet"
			case "delta":
				if _, isFunction := slotType.(*hm.FunctionType); isFunction {
					return res, fmt.Errorf("collection delta must be a stored field")
				}
				field = "withCollectionDelta"
			default:
				continue
			}
			sels = append(sels, dagql.Selector{Field: field, Args: []dagql.NamedInput{{Name: "name", Value: dagql.String(bindingName)}}})
		}
	}

	if err := srv.Select(ctx, srv.Root(), &res, dangshared.NamingSelectors(ctx, srv, sels...)...); err != nil {
		return res, fmt.Errorf("failed to create object typedef: %w", err)
	}
	if localTypes.contains(classMod) {
		var err error
		res, err = markDangLocalType(ctx, srv, res, name)
		if err != nil {
			return res, fmt.Errorf("failed to mark local object typedef: %w", err)
		}
	}

	return res, nil
}

func dangTypeToTypeDef(ctx context.Context, srv *dagql.Server, dangType hm.Type, localTypes dangLocalTypes) (dagql.ObjectResult[*core.TypeDef], error) {
	var res dagql.ObjectResult[*core.TypeDef]

	sels := []dagql.Selector{{Field: "typeDef"}}

	if nonNull, isNonNull := dangType.(hm.NonNullType); isNonNull {
		inner, err := dangTypeToTypeDef(ctx, srv, nonNull.Type, localTypes)
		if err != nil {
			return res, fmt.Errorf("failed to convert non-null type: %w", err)
		}
		if err := srv.Select(ctx, inner, &res, dagql.Selector{
			Field: "withOptional",
			Args:  []dagql.NamedInput{{Name: "optional", Value: dagql.Boolean(false)}},
		}); err != nil {
			return res, err
		}
		return res, nil
	}

	sels = append(sels, dagql.Selector{
		Field: "withOptional",
		Args:  []dagql.NamedInput{{Name: "optional", Value: dagql.Boolean(true)}},
	})

	// Lists and maps are types named List and Map, which a module can declare
	// types of its own under, so they are told apart by identity, before names.
	if _, isMap := dang.MapElem(dangType); isMap {
		return res, fmt.Errorf("%s cannot be exposed via GraphQL; store maps in private (let) fields instead", dangType)
	}
	if elemType, isList := dang.ListElem(dangType); isList {
		elemTypeDef, err := dangTypeToTypeDef(ctx, srv, elemType, localTypes)
		if err != nil {
			return res, fmt.Errorf("failed to convert list element type: %w", err)
		}
		elemTypeDefID, err := elemTypeDef.ID()
		if err != nil {
			return res, fmt.Errorf("failed to get list element type ID: %w", err)
		}
		sels = append(sels, dagql.Selector{
			Field: "withListOf",
			Args: []dagql.NamedInput{
				{Name: "elementType", Value: dagql.NewID[*core.TypeDef](elemTypeDefID)},
			},
		})
		if err := srv.Select(ctx, srv.Root(), &res, dangshared.NamingSelectors(ctx, srv, sels...)...); err != nil {
			return res, fmt.Errorf("failed to select typedef: %w", err)
		}
		return res, nil
	}

	switch t := dangType.(type) {
	case *dang.Type:
		switch t.Named {
		case "String":
			sels = append(sels, dagql.Selector{
				Field: "withKind",
				Args:  []dagql.NamedInput{{Name: "kind", Value: core.TypeDefKindString}},
			})
		case "Int":
			sels = append(sels, dagql.Selector{
				Field: "withKind",
				Args:  []dagql.NamedInput{{Name: "kind", Value: core.TypeDefKindInteger}},
			})
		case "Boolean":
			sels = append(sels, dagql.Selector{
				Field: "withKind",
				Args:  []dagql.NamedInput{{Name: "kind", Value: core.TypeDefKindBoolean}},
			})
		case "Void":
			sels = append(sels, dagql.Selector{
				Field: "withKind",
				Args:  []dagql.NamedInput{{Name: "kind", Value: core.TypeDefKindVoid}},
			})
		case "":
			return res, fmt.Errorf("cannot directly expose ad-hoc object type: %s", t)
		default:
			// The prelude's scalars, such as DateTime, are exposed as strings,
			// as the module's own are. Its other types are not the module's, so
			// the module's schema does not hold them.
			if t.Kind != dang.ScalarKind && !localTypes.preludeTypes && isDangPreludeType(t) {
				return res, fmt.Errorf("%s is declared by Dang's prelude, not by the module, so it cannot appear in the module's API; use it inside function bodies, and expose a value made from it, such as a DateTime, a String or an Int", t.Named)
			}
			switch t.Kind {
			case dang.EnumKind:
				sels = append(sels, dagql.Selector{
					Field: "withEnum",
					Args:  []dagql.NamedInput{{Name: "name", Value: dagql.String(t.Named)}},
				})
			case dang.ScalarKind:
				sels = append(sels, dagql.Selector{
					Field: "withKind",
					Args:  []dagql.NamedInput{{Name: "kind", Value: core.TypeDefKindString}},
				})
			case dang.InterfaceKind:
				sels = append(sels, dagql.Selector{
					Field: "withInterface",
					Args:  []dagql.NamedInput{{Name: "name", Value: dagql.String(t.Named)}},
				})
			default:
				sels = append(sels, dagql.Selector{
					Field: "withObject",
					Args:  []dagql.NamedInput{{Name: "name", Value: dagql.String(t.Named)}},
				})
			}
		}
	default:
		return res, fmt.Errorf("unknown type: %T: %s", dangType, dangType)
	}

	if err := srv.Select(ctx, srv.Root(), &res, dangshared.NamingSelectors(ctx, srv, sels...)...); err != nil {
		return res, fmt.Errorf("failed to select typedef: %w", err)
	}
	if mod, ok := dangType.(*dang.Type); ok && localTypes.contains(mod) {
		var err error
		res, err = markDangLocalType(ctx, srv, res, mod.Named)
		if err != nil {
			return res, fmt.Errorf("failed to mark local typedef: %w", err)
		}
	}

	return res, nil
}

func createEnumTypeDef(ctx context.Context, srv *dagql.Server, name string, enumMod *dang.Object, localTypes dangLocalTypes) (dagql.ObjectResult[*core.TypeDef], error) {
	var res dagql.ObjectResult[*core.TypeDef]

	sels := []dagql.Selector{
		{Field: "typeDef"},
		{
			Field: "withEnum",
			Args:  []dagql.NamedInput{{Name: "name", Value: dagql.String(name)}},
		},
	}

	// Register the members in the order the module declares them, which Dang
	// keeps in the enum's values list. enumMod.Values is a map, so ranging over
	// it would give a different order on every load.
	members, ok := enumMod.Values["values"].(dang.ListValue)
	if !ok {
		return res, fmt.Errorf("enum %s has no values list", name)
	}
	for _, member := range members.Elements {
		enumVal, ok := member.(dang.EnumValue)
		if !ok {
			return res, fmt.Errorf("enum %s: unexpected member %T", name, member)
		}
		sels = append(sels, dagql.Selector{
			Field: "withEnumMember",
			Args:  []dagql.NamedInput{{Name: "name", Value: dagql.String(enumVal.Val)}},
		})
	}

	if err := srv.Select(ctx, srv.Root(), &res, dangshared.NamingSelectors(ctx, srv, sels...)...); err != nil {
		return res, fmt.Errorf("failed to create enum typedef: %w", err)
	}
	if mod, ok := enumMod.Mod.(*dang.Type); ok && localTypes.contains(mod) {
		var err error
		res, err = markDangLocalType(ctx, srv, res, name)
		if err != nil {
			return res, fmt.Errorf("failed to mark local enum typedef: %w", err)
		}
	}

	return res, nil
}

// dangDeclaredType is the type a module's top-level value declares. Dang
// binds an interface's name to its namespace, an object of the interface's
// meta-type, which has no members of its own; the interface is the type that
// meta-type describes.
func dangDeclaredType(val *dang.Object) (*dang.Type, bool) {
	mod, ok := val.Mod.(*dang.Type)
	if !ok {
		return nil, false
	}
	if instance := mod.InstanceType(); instance != nil {
		return instance, true
	}
	return mod, true
}

func createInterfaceTypeDef(ctx context.Context, srv *dagql.Server, name string, mod *dang.Type, env dang.ValueScope, localTypes dangLocalTypes) (dagql.ObjectResult[*core.TypeDef], error) {
	var res dagql.ObjectResult[*core.TypeDef]

	// A module's imports are file-local: evaluate the methods' directive
	// arguments in the scope of the file declaring the interface, so they
	// can name its imports.
	directiveScope := dang.DeclarationScope(env, name)

	sels := []dagql.Selector{
		{Field: "typeDef"},
		{
			Field: "withInterface",
			Args:  []dagql.NamedInput{{Name: "name", Value: dagql.String(name)}},
		},
	}

	for fieldName, scheme := range mod.Bindings(dang.PublicVisibility) {
		fieldType, isMono := scheme.Type()
		if !isMono {
			return res, fmt.Errorf("non-monotype field %s in interface %s", fieldName, name)
		}
		switch x := fieldType.(type) {
		case *hm.FunctionType:
			fnDef, err := createFunction(ctx, srv, mod, fieldName, x, directiveScope, localTypes)
			if err != nil {
				return res, fmt.Errorf("failed to create method %s for interface %s: %w", fieldName, name, err)
			}
			fnDefID, err := fnDef.ID()
			if err != nil {
				return res, fmt.Errorf("failed to get function ID for %s: %w", fieldName, err)
			}
			sels = append(sels, dagql.Selector{
				Field: "withFunction",
				Args:  []dagql.NamedInput{{Name: "function", Value: dagql.NewID[*core.Function](fnDefID)}},
			})
		default:
			fieldTypeDef, err := dangTypeToTypeDef(ctx, srv, fieldType, localTypes)
			if err != nil {
				return res, fmt.Errorf("failed to create field %s for interface %s: %w", fieldName, name, err)
			}
			fieldTypeDefID, err := fieldTypeDef.ID()
			if err != nil {
				return res, fmt.Errorf("failed to get field type ID for %s: %w", fieldName, err)
			}
			fieldArgs := []dagql.NamedInput{
				{Name: "name", Value: dagql.String(fieldName)},
				{Name: "typeDef", Value: dagql.NewID[*core.TypeDef](fieldTypeDefID)},
			}
			if desc, ok := mod.GetDocString(fieldName); ok {
				fieldArgs = append(fieldArgs, dagql.NamedInput{Name: "description", Value: dagql.String(desc)})
			}
			sels = append(sels, dagql.Selector{
				Field: "withField",
				Args:  fieldArgs,
			})
		}
	}

	if err := srv.Select(ctx, srv.Root(), &res, dangshared.NamingSelectors(ctx, srv, sels...)...); err != nil {
		return res, fmt.Errorf("failed to create interface typedef: %w", err)
	}
	if localTypes.contains(mod) {
		var err error
		res, err = markDangLocalType(ctx, srv, res, name)
		if err != nil {
			return res, fmt.Errorf("failed to mark local interface typedef: %w", err)
		}
	}

	return res, nil
}

// dangConverter converts the JSON values decoded from a function call's
// arguments and parent state into Dang values. It resolves names against a
// fixed scope (the parent type's captured closure) and carries the executing
// module's identity, so a module's own local type names can be mapped to the
// namespaced names its runtime schema actually exposes.
type dangConverter struct {
	env    dang.ValueScope
	module dangModule

	// objects holds the objects this call has rebuilt, so an object received
	// in many places is rebuilt once.
	objects map[receivedObjectKey]dang.Value

	// local are the module's own types, whose objects arrive as IDs, and
	// readObject reads one's fields from the engine. built keeps the objects
	// built from them for the calls sharing the evaluation; handles keeps this
	// call's, when it has an evaluation of its own.
	local      dangLocalTypes
	readObject func(ctx context.Context, typeName, id string) (map[string]any, error)
	built      *builtObjects
	handles    *sync.Map // by type name and ID
	// defs are the module's object types, by their names in its source.
	defs map[string]*core.ObjectTypeDef

	// within is the object whose fields are being converted, if its type
	// declares types in its body, or the nearest object around it whose does.
	within *enclosingObject
}

// enclosingObject is an object being rebuilt whose type declares types in its
// body. Each such object has constructors of its own for them, whose methods
// read its fields.
type enclosingObject struct {
	obj   *dang.Object
	types []dang.Node // the declarations
	outer *enclosingObject
}

type receivedObjectKey struct {
	obj *receivedObject
	mod dang.TypeScope
	// within tells apart equal objects of a type declared in another's body
	// that belong to different objects of the other.
	within *enclosingObject
}

// convert turns a decoded JSON value into the Dang value expected by fieldType.
func (c dangConverter) convert(ctx context.Context, val any, fieldType hm.Type) (dang.Value, error) {
	if nonNull, ok := fieldType.(hm.NonNullType); ok {
		return c.convert(ctx, val, nonNull.Type)
	}
	switch v := val.(type) {
	case string:
		return c.convertString(ctx, v, fieldType)
	case int:
		return dang.IntValue{Val: v}, nil
	case json.Number:
		i, err := v.Int64()
		if err != nil {
			return nil, fmt.Errorf("failed to convert json.Number to int64: %w", err)
		}
		return dang.IntValue{Val: int(i)}, nil
	case bool:
		return dang.BoolValue{Val: v}, nil
	case []any:
		return c.convertList(ctx, v, fieldType)
	case *receivedObject:
		return c.convertObject(ctx, v, fieldType)
	case nil:
		return dang.NullValue{}, nil
	default:
		return nil, fmt.Errorf("unsupported type %T", val)
	}
}

func (c dangConverter) convertString(ctx context.Context, val string, fieldType hm.Type) (dang.Value, error) {
	modType, isMod := fieldType.(*dang.Type)
	if !isMod || modType == dang.StringType {
		return dang.StringValue{Val: val}, nil
	}

	switch modType.Kind {
	case dang.CollectionKind:
		return nil, fmt.Errorf("expected %s, got a string", modType)
	case dang.EnumKind:
		return c.convertEnum(ctx, val, modType)
	case dang.ScalarKind:
		return dang.ScalarValue{Val: val, ScalarType: modType}, nil
	default:
		if modType.Kind == dang.ObjectKind && c.local.contains(modType) {
			return c.convertHandle(ctx, val, modType)
		}
		return c.convertObjectID(ctx, val, modType)
	}
}

func (c dangConverter) convertEnum(ctx context.Context, val string, modType *dang.Type) (dang.Value, error) {
	for in := c.within; in != nil; in = in.outer {
		nested, _ := in.obj.LookupLocal(modType.Named)
		if enumMod, ok := nested.(*dang.Object); ok && enumMod.Mod == dang.TypeScope(modType) {
			return enumMember(ctx, enumMod, val, modType)
		}
	}
	enumVal, found, err := c.env.Lookup(ctx, modType.Named)
	if err != nil {
		return nil, fmt.Errorf("lookup enum type %s: %w", modType.Named, err)
	}
	if !found {
		return nil, fmt.Errorf("enum type %s not found in environment", modType.Named)
	}

	enumMod, ok := enumVal.(*dang.Object)
	if !ok {
		return nil, fmt.Errorf("enum type %s not found in environment", modType.Named)
	}
	return enumMember(ctx, enumMod, val, modType)
}

func enumMember(ctx context.Context, enumMod *dang.Object, val string, modType *dang.Type) (dang.Value, error) {
	member, found, err := enumMod.Lookup(ctx, val)
	if err != nil {
		return nil, fmt.Errorf("lookup enum value %s.%s: %w", modType.Named, val, err)
	}
	if !found {
		return nil, fmt.Errorf("unknown enum value %s.%s", modType.Named, val)
	}
	return member, nil
}

func (c dangConverter) convertObjectID(ctx context.Context, id string, modType *dang.Type) (dang.Value, error) {
	nodeVal, found, err := c.env.Lookup(ctx, "node")
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("node field not found in environment")
	}
	nodeFn, ok := nodeVal.(dang.GraphQLFunction)
	if !ok {
		return nil, fmt.Errorf("node field is %T, not dang.GraphQLFunction", nodeVal)
	}

	// A module's own types are local in its source (e.g. "Overlay") but
	// module-namespaced in the schema it queries against ("ModuleAOverlay").
	// Resolve the local name to its namespaced schema name so the node query and
	// inline fragment reference a type that actually exists in the schema.
	schemaName := c.schemaTypeName(nodeFn.Schema, modType)

	field := *nodeFn.Field
	field.TypeRef = &introspection.TypeRef{
		Kind: introspection.TypeKindNonNull,
		OfType: &introspection.TypeRef{
			Kind: introspection.TypeKindObject,
			Name: schemaName,
		},
	}
	if schemaType := nodeFn.Schema.Types.Get(schemaName); schemaType != nil {
		field.TypeRef.OfType.Kind = schemaType.Kind
	}

	return dang.GraphQLValue{
		Name:       "node",
		TypeName:   schemaName,
		Field:      &field,
		ValType:    hm.NonNullType{Type: modType},
		Client:     nodeFn.Client,
		Schema:     nodeFn.Schema,
		TypeScope:  nodeFn.TypeScope,
		QueryChain: querybuilder.Query().Select("node").Arg("id", id).InlineFragment(schemaName),
		KnownID:    knownObjectID(id),
	}, nil
}

// knownObjectID returns id if selecting `id` on node(id:) would hand back the
// same ID, and "" otherwise. That holds for a handle: the engine scopes the
// objects it passes in before encoding them. A recipe is evaluated by node(id:)
// into a handle, which is what the module should pass on.
func knownObjectID(id string) string {
	var idp call.ID
	if err := idp.Decode(id); err != nil || !idp.IsHandle() {
		return ""
	}
	return id
}

// schemaTypeName is the name typ has in the given schema. One of the executing
// module's own types is namespaced to match what the engine installed (requires
// the SELF_CALLS feature so the module's own types are present in its runtime
// schema), even when its name also is a core type's, which it shadows. Any
// other name already present is returned as-is (e.g. a dependency type, already
// namespaced).
func (c dangConverter) schemaTypeName(schema *introspection.Schema, typ *dang.Type) string {
	name := typ.Named
	if !c.local.contains(typ) && schema != nil && schema.Types.Get(name) != nil {
		return name
	}
	namespaced := c.module.namer.NamespaceObject(name, c.module.name, c.module.originalName)
	if schema == nil || schema.Types.Get(namespaced) != nil {
		return namespaced
	}
	return name
}

func (c dangConverter) convertList(ctx context.Context, vals []any, fieldType hm.Type) (dang.Value, error) {
	elemType, isList := dang.ListElem(fieldType)
	if !isList {
		return nil, fmt.Errorf("expected list type, got %s", fieldType)
	}

	listVal := dang.ListValue{ElemType: elemType}
	for _, item := range vals {
		itemVal, err := c.convert(ctx, item, elemType)
		if err != nil {
			return nil, fmt.Errorf("failed to convert list item: %w", err)
		}
		listVal.Elements = append(listVal.Elements, itemVal)
	}
	return listVal, nil
}

// convertMap rehydrates a map of valType from its serialized JSON object.
// JSON decoding does not preserve key order, so keys are sorted to keep
// rehydrated maps deterministic.
func (c dangConverter) convertMap(ctx context.Context, vals map[string]any, valType hm.Type) (dang.Value, error) {
	mapVal := dang.MapValue{
		Keys:    make([]string, 0, len(vals)),
		Entries: make(map[string]dang.Value, len(vals)),
		ValType: valType,
	}
	for _, key := range slices.Sorted(maps.Keys(vals)) {
		entryVal, err := c.convert(ctx, vals[key], valType)
		if err != nil {
			return nil, fmt.Errorf("failed to convert map entry %q: %w", key, err)
		}
		mapVal.Keys = append(mapVal.Keys, key)
		mapVal.Entries[key] = entryVal
	}
	return mapVal, nil
}

func (c dangConverter) convertObject(ctx context.Context, obj *receivedObject, fieldType hm.Type) (dang.Value, error) {
	if valType, isMap := dang.MapElem(fieldType); isMap {
		return c.convertMap(ctx, obj.fields, valType)
	}
	// A list type is a scope as an object type is, holding List's methods.
	if _, isList := dang.ListElem(fieldType); isList {
		return nil, fmt.Errorf("expected %s, got an object", fieldType)
	}

	mod, isMod := fieldType.(dang.TypeScope)
	if !isMod {
		return nil, fmt.Errorf("expected module type, got %T", fieldType)
	}

	constructor, within, err := constructorIn(ctx, c.env, c.within, mod)
	if err != nil {
		return nil, err
	}
	key := receivedObjectKey{obj: obj, mod: mod, within: within}
	if modVal, ok := c.objects[key]; ok {
		return modVal, nil
	}

	modVal := dang.NewObject(mod)
	fields := c
	fields.within = within
	var types, members []dang.Node
	var body dang.ValueScope
	if constructor != nil {
		// The class is built in the scope of the file declaring it, whichever
		// call builds the object: its methods keep that scope.
		body = dang.CreateOverlayValueScope(modVal, constructor.Closure)
		body.EnterSelf(modVal)
		types, members = splitTypeDeclarations(constructor.ObjectBodyForms)
	}
	if len(types) > 0 {
		fields.within = &enclosingObject{obj: modVal, types: types, outer: within}
	}

	for name, val := range obj.fields {
		convert, err := fields.fieldConversion(mod, name, val)
		if err != nil {
			return nil, err
		}
		if len(types) > 0 {
			// Converted once the types it may be of are declared, or when
			// declaring them reads it.
			modVal.BindLazy(name, convert, dang.PrivateVisibility)
			continue
		}
		dangVal, err := convert(ctx)
		if err != nil {
			return nil, err
		}
		modVal.Bind(name, dangVal, dang.PrivateVisibility)
	}
	if len(types) > 0 {
		if _, err := dang.EvaluateFormsWithPhases(ctx, types, body); err != nil {
			return nil, fmt.Errorf("evaluating class body for %s: %w", mod.Name(), err)
		}
		for name := range obj.fields {
			if _, _, err := modVal.Lookup(ctx, name); err != nil {
				return nil, err
			}
		}
	}
	if len(members) > 0 {
		if _, err := dang.EvaluateFormsWithPhases(ctx, members, body); err != nil {
			return nil, fmt.Errorf("evaluating class body for %s: %w", mod.Name(), err)
		}
	}
	c.objects[key] = modVal
	return modVal, nil
}

// fieldConversion returns what converts val to the value of mod's field name.
func (c dangConverter) fieldConversion(mod dang.TypeScope, name string, val any) (func(context.Context) (dang.Value, error), error) {
	if name == "__daggerCollectionBase" {
		base, ok := val.(string)
		if !ok {
			return nil, fmt.Errorf("invalid collection base %T", val)
		}
		return func(context.Context) (dang.Value, error) { return dang.StringValue{Val: base}, nil }, nil
	}
	scheme, found := mod.SchemeOf(name)
	if !found {
		return nil, fmt.Errorf("module %q does not have a scheme for %q", mod.Name(), name)
	}
	t, isMono := scheme.Type()
	if !isMono {
		return nil, fmt.Errorf("expected monomorphic type, got %T", t)
	}
	return func(ctx context.Context) (dang.Value, error) {
		dangVal, err := c.convert(ctx, val, t)
		if err != nil {
			return nil, fmt.Errorf("failed to convert map item %q: %w", name, err)
		}
		return dangVal, nil
	}, nil
}

// constructorIn finds the constructor of mod for a value within the given
// object, nil if it has none, and the object whose type declares mod in its
// body, if one does. Without a constructor, the value belongs to the object
// around it.
func constructorIn(ctx context.Context, env dang.ValueScope, within *enclosingObject, mod dang.TypeScope) (*dang.ConstructorFunction, *enclosingObject, error) {
	typ, ok := mod.(*dang.Type)
	if !ok || typ.Named == "" {
		return nil, within, nil
	}
	for in := within; in != nil; in = in.outer {
		if constructor, ok := boundConstructor(in.obj, typ); ok {
			return constructor, in, nil
		}
	}
	constructor, err := dangConstructor(ctx, env, typ)
	if err != nil || constructor == nil {
		return nil, within, err
	}
	return constructor, nil, nil
}

func boundConstructor(scope dang.ValueScope, typ *dang.Type) (*dang.ConstructorFunction, bool) {
	found, _ := scope.LookupConstructor(typ.Origin())
	constructor, ok := found.(*dang.ConstructorFunction)
	return constructor, ok
}

// dangConstructor finds the constructor of typ in env, or nil. A type imported
// from another Dang module has its constructor bound there, so it is found by
// its name, which another type can have too.
func dangConstructor(ctx context.Context, env dang.ValueScope, typ *dang.Type) (*dang.ConstructorFunction, error) {
	if constructor, ok := boundConstructor(env, typ); ok {
		return constructor, nil
	}
	found, _, err := env.Lookup(ctx, typ.Named)
	if err != nil {
		return nil, fmt.Errorf("lookup constructor %s: %w", typ.Named, err)
	}
	if constructor, ok := found.(*dang.ConstructorFunction); ok && constructor.ObjectType == typ.Origin() {
		return constructor, nil
	}
	return nil, nil
}

// splitTypeDeclarations separates the types a type body declares from its
// members.
func splitTypeDeclarations(forms []dang.Node) (types, members []dang.Node) {
	for _, form := range forms {
		switch form.(type) {
		case *dang.ObjectDecl, *dang.InterfaceDecl, *dang.EnumDecl, *dang.UnionDecl, *dang.ScalarDecl, *dang.FragmentDecl:
			types = append(types, form)
		default:
			members = append(members, form)
		}
	}
	return types, members
}
