// Package entrypoint holds the parts of module entrypoint loading that every
// entrypoint driver shares: resolving entrypoint.source to a module source,
// encoding the arguments of the ModuleEntrypoint interface, and turning the
// type definitions an entrypoint returns into a module.
//
// The one driver lives next to it: dang evaluates the entrypoint source as a
// Dang program.
package entrypoint

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
)

// TypeName is the interface an entrypoint must implement.
const TypeName = "ModuleEntrypoint"

// ResolveSource resolves entrypoint.source to a module source for the
// entrypoint itself.
func ResolveSource(
	ctx context.Context,
	dag *dagql.Server,
	src dagql.ObjectResult[*core.ModuleSource],
) (dagql.ObjectResult[*core.ModuleSource], error) {
	if src.Self().Entrypoint == nil {
		return dagql.ObjectResult[*core.ModuleSource]{}, fmt.Errorf("module entrypoint is not configured")
	}

	address := src.Self().Entrypoint.Source
	directory, err := resolveSourceDirectory(ctx, dag, src.Self(), address)
	if err != nil {
		return dagql.ObjectResult[*core.ModuleSource]{}, fmt.Errorf("resolve module entrypoint source %q: %w", address, err)
	}

	entrySrcResult, err := dagql.NewObjectResultForCurrentCall(ctx, dag, SourceForDirectory(src.Self(), directory))
	if err != nil {
		return dagql.ObjectResult[*core.ModuleSource]{}, fmt.Errorf("attach module entrypoint source: %w", err)
	}
	return entrySrcResult, nil
}

// SourceForDirectory returns a clone of src whose whole context is the
// entrypoint directory.
func SourceForDirectory(src *core.ModuleSource, directory dagql.ObjectResult[*core.Directory]) *core.ModuleSource {
	entrySrc := src.Clone()
	entrySrc.ContextDirectory = directory
	entrySrc.SourceRootSubpath = "."
	entrySrc.SourceSubpath = "."
	entrySrc.IncludePaths = nil
	entrySrc.RebasedIncludePaths = nil
	entrySrc.ConfigDependencies = nil
	entrySrc.ManifestDependencies = nil
	entrySrc.Dependencies = nil
	entrySrc.ConfigBlueprint = nil
	entrySrc.Blueprint = dagql.ObjectResult[*core.ModuleSource]{}
	entrySrc.ConfigToolchains = nil
	entrySrc.Toolchains = nil
	entrySrc.Local = nil
	entrySrc.Git = nil
	entrySrc.DirSrc = &core.DirModuleSource{OriginalContextDir: directory}
	entrySrc.Kind = core.ModuleSourceKindDir
	return entrySrc
}

// LocalDirectory returns the entrypoint directory when entrypoint.source is a
// path inside the module that exists in its context. For an address, a module
// reference, or a path that is invalid or missing, it returns false and leaves
// any error to the module's types call.
func LocalDirectory(
	ctx context.Context,
	dag *dagql.Server,
	src *core.ModuleSource,
) (dagql.ObjectResult[*core.Directory], bool, error) {
	var directory dagql.ObjectResult[*core.Directory]
	local, err := IsLocalSource(ctx, src)
	if err != nil || !local {
		return directory, false, err
	}
	subpath, err := sourceSubpath(src, src.Entrypoint.Source)
	if err != nil || src.ContextDirectory.Self() == nil {
		return directory, false, nil //nolint:nilerr
	}
	_, exists, err := core.StatFSExists(ctx, &core.DirectoryStatFS{Dir: src.ContextDirectory}, subpath)
	if err != nil || !exists {
		return directory, false, err
	}
	err = dag.Select(ctx, src.ContextDirectory, &directory, dagql.Selector{
		Field: "directory",
		Args:  []dagql.NamedInput{{Name: "path", Value: dagql.String(subpath)}},
	})
	return directory, err == nil, err
}

// IsLocalSource reports whether entrypoint.source is a path inside the module.
func IsLocalSource(ctx context.Context, src *core.ModuleSource) (bool, error) {
	if src.Entrypoint == nil {
		return false, nil
	}
	kind, err := classifySource(ctx, src, src.Entrypoint.Source)
	return kind == sourceKindLocal, err
}

// ExternalDirectory returns the entrypoint directory when entrypoint.source
// names one outside the module's context directory: a module reference or an
// address. Its files are part of the module's implementation, though its
// context holds none of them. For a path inside the module, which its context
// holds, it returns false.
func ExternalDirectory(
	ctx context.Context,
	dag *dagql.Server,
	src *core.ModuleSource,
) (dagql.ObjectResult[*core.Directory], bool, error) {
	var directory dagql.ObjectResult[*core.Directory]
	if src.Entrypoint == nil {
		return directory, false, nil
	}
	kind, err := classifySource(ctx, src, src.Entrypoint.Source)
	if err != nil || kind == sourceKindLocal {
		return directory, false, err
	}
	directory, err = resolveSourceDirectory(ctx, dag, src, src.Entrypoint.Source)
	return directory, err == nil, err
}

// FindConfigFile finds the file called name that governs the entrypoint
// source, the way Dang finds a dang.toml: the nearest one in the entrypoint
// directory or above it, but never above the module directory. It returns the
// file's path and contents, or found false when there is none.
//
// For a local entrypoint the search walks up from the entrypoint directory to
// the module directory, which every module context holds whole, so the file it
// finds is the same however the module was loaded, and is part of the module
// digest. A file above the module directory never counts: a local or Git
// module context holds only the module's own files there, while a directory
// source holds whatever its caller passed. A local path that is invalid or
// missing has no file; the module's types call reports it.
//
// A module reference or an address names the entrypoint directory itself, and
// the search does not leave it: only the directory's own file counts. Finding
// it resolves the directory, which the module's types call would do anyway.
func FindConfigFile(
	ctx context.Context,
	dag *dagql.Server,
	src *core.ModuleSource,
	name string,
) (path string, contents []byte, found bool, rerr error) {
	if src.Entrypoint == nil {
		return "", nil, false, nil
	}
	local, err := IsLocalSource(ctx, src)
	if err != nil {
		return "", nil, false, err
	}
	if !local {
		address := src.Entrypoint.Source
		directory, err := resolveSourceDirectory(ctx, dag, src, address)
		if err != nil {
			return "", nil, false, fmt.Errorf("resolve module entrypoint source %q: %w", address, err)
		}
		return readIfExists(ctx, directory, name, address)
	}

	subpath, err := sourceSubpath(src, src.Entrypoint.Source)
	if err != nil || src.ContextDirectory.Self() == nil {
		return "", nil, false, nil //nolint:nilerr // the types call reports a bad path
	}
	return FindConfigFileInContext(ctx, src.ContextDirectory, subpath, src.SourceRootSubpath, name)
}

// FindConfigFileInContext finds the file called name nearest to the directory
// from of contextDir, walking up from it to moduleDir and never above it, the
// way Dang finds a dang.toml within a module. When from is not inside
// moduleDir, only from's own file counts. It returns the file's path in
// contextDir and its contents, or found false when there is none, or when
// from does not exist.
func FindConfigFileInContext(
	ctx context.Context,
	contextDir dagql.ObjectResult[*core.Directory],
	from string,
	moduleDir string,
	name string,
) (path string, contents []byte, found bool, rerr error) {
	from = cleanSubpath(from)
	moduleDir = cleanSubpath(moduleDir)
	if _, exists, err := core.CallDirExists(ctx, contextDir, from); err != nil || !exists {
		return "", nil, false, err
	}
	within := moduleDir == "." || from == moduleDir || strings.HasPrefix(from, moduleDir+string(filepath.Separator))
	for dir := from; ; dir = filepath.Dir(dir) {
		path, contents, found, err := readIfExists(ctx, contextDir, filepath.Join(dir, name), "")
		if err != nil || found {
			return path, contents, found, err
		}
		if !within || dir == moduleDir || dir == "." {
			return "", nil, false, nil
		}
	}
}

// readIfExists reads path from dir if it exists. displayDir, when set, is
// what the returned path is reported relative to instead of the module.
func readIfExists(
	ctx context.Context,
	dir dagql.ObjectResult[*core.Directory],
	path string,
	displayDir string,
) (string, []byte, bool, error) {
	_, exists, err := core.CallDirExists(ctx, dir, path)
	if err != nil || !exists {
		return "", nil, false, err
	}
	contents, err := core.DirectoryReadFile(ctx, dir, path)
	if err != nil {
		return "", nil, false, fmt.Errorf("read %s: %w", path, err)
	}
	if displayDir != "" {
		path = displayDir + ":" + path
	}
	return path, contents, true, nil
}

// Workspace returns the workspace to pass to a module entrypoint, with its
// working directory at the module's directory.
//
// The engine already treats the workspace cwd as the module's scope when it
// hands a workspace to an SDK, so an entrypoint can find the module it serves
// through relative workspace paths, without a path generated into it. The root
// is unchanged: an entrypoint can still read above the module with an
// absolute workspace path.
//
// A git or directory source keeps the caller's cwd, because its files are not
// in the workspace at all; they are in its context directory.
func Workspace(
	ctx context.Context,
	dag *dagql.Server,
	src dagql.ObjectResult[*core.ModuleSource],
) (dagql.ObjectResult[*core.Workspace], error) {
	var workspace dagql.ObjectResult[*core.Workspace]
	if err := dag.Select(ctx, dag.Root(), &workspace, dagql.Selector{Field: "currentWorkspace"}); err != nil {
		return workspace, fmt.Errorf("get module workspace: %w", err)
	}
	subpath, ok := moduleWorkspacePath(workspace.Self(), src.Self())
	if !ok {
		return workspace, nil
	}
	// withWorkdir takes a path relative to the workspace root, so reset first
	// in case the current workspace already has a working directory.
	var scoped dagql.ObjectResult[*core.Workspace]
	if err := dag.Select(ctx, workspace, &scoped,
		dagql.Selector{Field: "withWorkdir", Args: []dagql.NamedInput{{Name: "path", Value: dagql.String(".")}}},
		dagql.Selector{Field: "withWorkdir", Args: []dagql.NamedInput{{Name: "path", Value: dagql.String(subpath)}}},
	); err != nil {
		return workspace, fmt.Errorf("set module entrypoint workspace directory %q: %w", subpath, err)
	}
	return scoped, nil
}

// moduleWorkspacePath returns the module directory relative to the workspace
// root, and whether the module is in the workspace at all.
//
// A source loaded through Workspace.moduleSource carries its workspace, and its
// SourceRootSubpath is already workspace-root-relative. The engine's own module
// loader goes through Query.moduleSource instead, which attaches no workspace:
// there SourceRootSubpath is relative to the source's context directory, and
// the two directories are related on the host, so the path is derived from
// their host paths. A git or directory source has neither.
func moduleWorkspacePath(ws *core.Workspace, src *core.ModuleSource) (string, bool) {
	if ws == nil || src == nil {
		return "", false
	}
	if src.Workspace.Self() != nil {
		return cleanSubpath(src.SourceRootSubpath), true
	}
	if src.Kind != core.ModuleSourceKindLocal || src.Local == nil {
		return "", false
	}
	root := ws.HostPath()
	if root == "" || src.Local.ContextDirectoryPath == "" {
		return "", false
	}
	moduleDir := filepath.Join(src.Local.ContextDirectoryPath, cleanSubpath(src.SourceRootSubpath))
	rel, err := filepath.Rel(root, moduleDir)
	if err != nil || !filepath.IsLocal(rel) {
		// The module is not under the workspace root.
		return "", false
	}
	return rel, true
}

func cleanSubpath(p string) string {
	if p == "" {
		return "."
	}
	return filepath.Clean(p)
}

// resolveSourceDirectory loads the directory named by entrypoint.source. A
// local path is relative to the directory that contains dagger-module.toml and
// is read from the module's own context directory, so it resolves the same way
// for local, git and directory module sources. A module reference resolves the
// way a dependency reference does. Any other value is an address that resolves
// to a Directory.
func resolveSourceDirectory(
	ctx context.Context,
	dag *dagql.Server,
	src *core.ModuleSource,
	address string,
) (dagql.ObjectResult[*core.Directory], error) {
	var directory dagql.ObjectResult[*core.Directory]

	kind, err := classifySource(ctx, src, address)
	if err != nil {
		return directory, err
	}
	switch kind {
	case sourceKindAddress:
		err := dag.Select(ctx, dag.Root(), &directory,
			dagql.Selector{Field: "address", Args: []dagql.NamedInput{{Name: "value", Value: dagql.String(address)}}},
			dagql.Selector{Field: "directory"},
		)
		return directory, err
	case sourceKindModuleRef:
		return resolveModuleRefDirectory(ctx, dag, address)
	}

	subpath, err := sourceSubpath(src, address)
	if err != nil {
		return directory, err
	}
	contextDir := src.ContextDirectory
	if contextDir.Self() == nil {
		return directory, fmt.Errorf("module source has no context directory")
	}
	err = dag.Select(ctx, contextDir, &directory, dagql.Selector{
		Field: "directory",
		Args:  []dagql.NamedInput{{Name: "path", Value: dagql.String(subpath)}},
	})
	return directory, err
}

// sourceKind is how entrypoint.source is resolved to a directory.
type sourceKind int

const (
	// sourceKindLocal is a path under the module directory.
	sourceKindLocal sourceKind = iota
	// sourceKindAddress is resolved by Address.directory: a module:function
	// address, or an scp-style git URL.
	sourceKindAddress
	// sourceKindModuleRef is a module reference such as
	// github.com/org/repo/dir@v1 or git://host/repo.git#main:dir. It resolves
	// the way a dependency reference resolves, so the same value names a
	// directory here and a module in runtime.source.
	sourceKindModuleRef
)

// classifySource decides how entrypoint.source resolves. An explicit path
// prefix or a dot-free value is local. A URL with a scheme, or a value the
// module reference parser recognizes as git, is a module reference. A value
// with a ":" but no scheme is an address, which covers module:function and
// scp-style git. An ambiguous value such as "example.com/repo" is local only
// when the path exists under the module directory, and a module reference
// otherwise.
func classifySource(
	ctx context.Context,
	src *core.ModuleSource,
	source string,
) (sourceKind, error) {
	if strings.HasPrefix(source, ".") || strings.HasPrefix(source, "/") {
		return sourceKindLocal, nil
	}
	if strings.Contains(source, "://") {
		return sourceKindModuleRef, nil
	}
	if strings.Contains(source, ":") {
		return sourceKindAddress, nil
	}
	switch core.FastModuleSourceKindCheck(source, "") {
	case core.ModuleSourceKindLocal:
		return sourceKindLocal, nil
	case core.ModuleSourceKindGit:
		return sourceKindModuleRef, nil
	}
	if src == nil || src.ContextDirectory.Self() == nil {
		return sourceKindModuleRef, nil
	}
	subpath, err := sourceSubpath(src, source)
	if err != nil {
		// not a usable local path, so it is a module reference
		return sourceKindModuleRef, nil //nolint:nilerr
	}
	contextDir := src.ContextDirectory
	_, exists, err := core.StatFSExists(ctx, &core.DirectoryStatFS{Dir: contextDir}, subpath)
	if err != nil {
		return sourceKindLocal, fmt.Errorf("stat %q in module directory: %w", source, err)
	}
	if exists {
		return sourceKindLocal, nil
	}
	return sourceKindModuleRef, nil
}

// resolveModuleRefDirectory loads the directory a module reference names. It
// goes through the module source resolver so that the reference parses the
// way runtime.source and dependency references parse, and allowNotExists
// keeps it a plain directory: an entrypoint directory holds Dang files, not a
// module manifest, so nothing is parsed, loaded, or resolved beyond the tree.
//
// disableFindUp keeps the reference on the directory it names. An entrypoint
// directory usually sits below the manifest of the SDK that owns it. With
// find-up the resolver walks up to that manifest, loads the SDK module, and
// moves the source root to it, so the engine would evaluate the wrong Dang
// files.
func resolveModuleRefDirectory(
	ctx context.Context,
	dag *dagql.Server,
	ref string,
) (dagql.ObjectResult[*core.Directory], error) {
	var directory dagql.ObjectResult[*core.Directory]

	var modSrc dagql.ObjectResult[*core.ModuleSource]
	if err := dag.Select(ctx, dag.Root(), &modSrc, dagql.Selector{
		Field: "moduleSource",
		Args: []dagql.NamedInput{
			{Name: "refString", Value: dagql.String(ref)},
			{Name: "disableFindUp", Value: dagql.Boolean(true)},
			{Name: "allowNotExists", Value: dagql.Boolean(true)},
		},
	}); err != nil {
		return directory, err
	}

	contextDir := modSrc.Self().ContextDirectory
	if contextDir.Self() == nil {
		return directory, fmt.Errorf("module reference %q resolved to no directory", ref)
	}
	subpath := modSrc.Self().SourceRootSubpath
	if subpath == "" {
		subpath = "."
	}
	err := dag.Select(ctx, contextDir, &directory, dagql.Selector{
		Field: "directory",
		Args:  []dagql.NamedInput{{Name: "path", Value: dagql.String(subpath)}},
	})
	return directory, err
}

// sourceSubpath converts a module-relative entrypoint path into a path
// relative to the module source context directory.
func sourceSubpath(src *core.ModuleSource, source string) (string, error) {
	if filepath.IsAbs(source) {
		return "", fmt.Errorf("entrypoint source path %q must be relative to the module directory", source)
	}
	cleaned := filepath.Clean(source)
	if !filepath.IsLocal(cleaned) {
		return "", fmt.Errorf("entrypoint source path %q escapes the module directory", source)
	}
	rootSubpath := src.SourceRootSubpath
	if rootSubpath == "" {
		rootSubpath = "."
	}
	return filepath.Join(rootSubpath, cleaned), nil
}

// WorkspaceCallArg encodes the workspace argument shared by types and call.
func WorkspaceCallArg(workspace dagql.ObjectResult[*core.Workspace]) (*core.FunctionCallArgValue, error) {
	id, err := workspace.ID()
	if err != nil {
		return nil, fmt.Errorf("get module workspace ID: %w", err)
	}
	encoded, err := id.Encode()
	if err != nil {
		return nil, fmt.Errorf("encode module workspace ID: %w", err)
	}
	return StringCallArg("workspace", encoded), nil
}

// JSONCallArg builds an argument from an already encoded JSON value.
func JSONCallArg(name string, value core.JSON) *core.FunctionCallArgValue {
	return &core.FunctionCallArgValue{Name: name, Value: value}
}

// StringCallArg builds a JSON-encoded string argument.
func StringCallArg(name, value string) *core.FunctionCallArgValue {
	data, _ := json.Marshal(value)
	return JSONCallArg(name, core.JSON(data))
}

// JSONScalarCallArg builds a JSON scalar argument, which the call codec passes
// as a JSON-encoded string.
func JSONScalarCallArg(name string, value core.JSON) *core.FunctionCallArgValue {
	return StringCallArg(name, string(value))
}

// FunctionArgsJSON encodes call arguments as one JSON object, keyed by the
// original argument names.
func FunctionArgsJSON(args []*core.FunctionCallArgValue) (core.JSON, error) {
	values := make(map[string]json.RawMessage, len(args))
	for _, arg := range args {
		if arg == nil {
			continue
		}
		if !json.Valid(arg.Value) {
			return nil, fmt.Errorf("function argument %q is not valid JSON", arg.Name)
		}
		values[arg.Name] = json.RawMessage(arg.Value)
	}
	data, err := json.Marshal(values)
	if err != nil {
		return nil, fmt.Errorf("encode function arguments: %w", err)
	}
	return core.JSON(data), nil
}

// ValidateConstructors applies the engine's current limit of at most one
// object constructor per module.
func ValidateConstructors(typeDefs dagql.ObjectResultArray[*core.TypeDef]) error {
	defs := make([]*core.TypeDef, len(typeDefs))
	for i, typeDef := range typeDefs {
		defs[i] = typeDef.Self()
	}
	return validateConstructors(defs)
}

func validateConstructors(typeDefs []*core.TypeDef) error {
	var constructors []string
	for i, typeDef := range typeDefs {
		if typeDef == nil {
			return fmt.Errorf("module entrypoint type %d is null", i)
		}
		if typeDef.Kind != core.TypeDefKindObject {
			continue
		}
		// TypeDef.withKind sets the kind alone, so an entrypoint can return an
		// object type that carries no object definition.
		if !typeDef.AsObject.Valid || typeDef.AsObject.Value.Self() == nil {
			return fmt.Errorf("module entrypoint type %d has kind %s but defines no object", i, typeDef.Kind)
		}
		object := typeDef.AsObject.Value.Self()
		if !object.Constructor.Valid {
			continue
		}
		constructors = append(constructors, object.OriginalName)
	}
	if len(constructors) > 1 {
		return fmt.Errorf("multiple object constructors are not supported: %s", strings.Join(constructors, ", "))
	}
	return nil
}

// ModuleFromTypeDefs builds a module from the description and types an
// entrypoint returned. An empty description leaves the module without one.
func ModuleFromTypeDefs(
	ctx context.Context,
	dag *dagql.Server,
	description string,
	typeDefs dagql.ObjectResultArray[*core.TypeDef],
) (dagql.ObjectResult[*core.Module], error) {
	selectors := []dagql.Selector{{Field: "module"}}
	if description != "" {
		selectors = append(selectors, dagql.Selector{Field: "withDescription", Args: []dagql.NamedInput{{Name: "description", Value: dagql.String(description)}}})
	}
	for i, typeDef := range typeDefs {
		id, err := typeDef.ID()
		if err != nil {
			return dagql.ObjectResult[*core.Module]{}, fmt.Errorf("get module entrypoint type %d ID: %w", i, err)
		}
		typeDefID := dagql.NewID[*core.TypeDef](id)
		switch typeDef.Self().Kind {
		case core.TypeDefKindObject:
			selectors = append(selectors, dagql.Selector{Field: "withObject", Args: []dagql.NamedInput{{Name: "object", Value: typeDefID}}})
		case core.TypeDefKindInterface:
			selectors = append(selectors, dagql.Selector{Field: "withInterface", Args: []dagql.NamedInput{{Name: "iface", Value: typeDefID}}})
		case core.TypeDefKindEnum:
			selectors = append(selectors, dagql.Selector{Field: "withEnum", Args: []dagql.NamedInput{{Name: "enum", Value: typeDefID}}})
		default:
			return dagql.ObjectResult[*core.Module]{}, fmt.Errorf("module entrypoint type %d has unsupported kind %q", i, typeDef.Self().Kind)
		}
	}

	var module dagql.ObjectResult[*core.Module]
	if err := dag.Select(ctx, dag.Root(), &module, selectors...); err != nil {
		return module, fmt.Errorf("create module from entrypoint types: %w", err)
	}
	return module, nil
}
