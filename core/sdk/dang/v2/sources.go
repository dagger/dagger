package dangv2

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/Khan/genqlient/graphql"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/vito/dang/v2/pkg/dang"

	"github.com/dagger/dagger/core"
	dangshared "github.com/dagger/dagger/core/sdk/dang/shared"
	"github.com/dagger/dagger/core/sdk/entrypoint"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
)

// EntrypointSourcesMember is the optional entrypoint member that returns the
// files the module builds from. Declaring it selects the entrypoint contract
// in which types and call receive no workspace.
const EntrypointSourcesMember = "sources"

// DeclaresEntrypointSources reports whether a type that implements
// ModuleEntrypoint in the top-level Dang files of dir declares a public
// sources member, in its body or in an extension of the type. A comment, a
// string, a private member or a member of another type does not count. A file
// that does not parse declares nothing, so its error surfaces when the
// entrypoint runs. dangVersion is the Dang version the files are written in
// (ModuleSource.DangVersion). The files are read within dir (see
// readConfinedDangFiles).
func DeclaresEntrypointSources(ctx context.Context, dir string, dangVersion string) (bool, error) {
	ctx, err := contextWithEntrypointVersion(ctx, dangVersion)
	if err != nil {
		return false, err
	}
	staged, err := stageDangSource(ctx, dir, ".", "entrypoint")
	if err != nil {
		return false, fmt.Errorf("read module entrypoint source: %w", err)
	}
	defer staged.release()
	return stagedEntrypointDeclaresSources(ctx, staged.dir)
}

// stagedEntrypointDeclaresSources is DeclaresEntrypointSources for an
// entrypoint staged in dir, at the Dang version on ctx.
func stagedEntrypointDeclaresSources(ctx context.Context, dir string) (bool, error) {
	key := preparedDangKey(dir, dang.VersionFromContext(ctx).String())
	if declared, ok := sourcesDeclarations.Get(key); ok {
		return declared, nil
	}
	declared, err := declaresEntrypointMember(ctx, dir, EntrypointSourcesMember)
	// A negative scan may be a parse failure; let the next load retry it.
	if declared {
		sourcesDeclarations.Add(key, true)
	}
	return declared, err
}

// Even a syntax cache hit copies the entire syntax tree. Remember the one
// bit a source load needs by staged content and language version instead.
var sourcesDeclarations, _ = lru.New[string, bool](maxStagedDangSources)

// declaresEntrypointMember reports whether a type that implements
// ModuleEntrypoint in the engine's copy of the entrypoint declares the
// public member name, in its body or in an extension, which can be in another
// file. Parse through the engine's Dang syntax cache at the same version as
// the run (contextWithEntrypointVersion).
func declaresEntrypointMember(ctx context.Context, dir, name string) (bool, error) {
	files, err := entrypointFiles(dir)
	if err != nil {
		return false, err
	}
	var (
		entrypoints []*dang.ObjectDecl
		extensions  []*dang.ExtendDecl // that declare the member
		others      []string           // files that may declare an entrypoint, but not the member
	)
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			return false, fmt.Errorf("read module entrypoint file %q: %w", filepath.Base(path), err)
		}
		if !bytes.Contains(data, []byte(name)) {
			if bytes.Contains(data, []byte(moduleEntrypointTypeName)) {
				others = append(others, path)
			}
			continue
		}
		file, err := parseDangSource(ctx, path)
		if err != nil {
			return false, nil //nolint:nilerr
		}
		for _, decl := range entrypointDecls(file) {
			if declaresMember(decl.Value, name) {
				return true, nil
			}
			entrypoints = append(entrypoints, decl)
		}
		for _, form := range file.Forms {
			if decl, ok := form.(*dang.ExtendDecl); ok && declaresMember(decl.Value, name) {
				extensions = append(extensions, decl)
			}
		}
	}
	if len(extensions) == 0 {
		return false, nil
	}
	for _, path := range others {
		file, err := parseDangSource(ctx, path)
		if err != nil {
			return false, nil //nolint:nilerr
		}
		entrypoints = append(entrypoints, entrypointDecls(file)...)
	}
	for _, extension := range extensions {
		for _, decl := range entrypoints {
			if extendsEveryInstance(extension, decl) {
				return true, nil
			}
		}
	}
	return false, nil
}

func entrypointFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read module entrypoint directory: %w", err)
	}
	var files []string
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".dang" {
			continue
		}
		files = append(files, filepath.Join(dir, entry.Name()))
	}
	return files, nil
}

// entrypointDecls returns the types of file that implement ModuleEntrypoint.
func entrypointDecls(file *dang.FileBlock) []*dang.ObjectDecl {
	var decls []*dang.ObjectDecl
	for _, form := range file.Forms {
		if decl, ok := form.(*dang.ObjectDecl); ok && implementsModuleEntrypoint(decl) {
			decls = append(decls, decl)
		}
	}
	return decls
}

func declaresMember(body *dang.Block, name string) bool {
	if body == nil {
		return false
	}
	for _, member := range body.Forms {
		field, ok := member.(*dang.FieldDecl)
		if ok && field.Name != nil && field.Name.Name == name && field.Visibility >= dang.PublicVisibility {
			return true
		}
	}
	return false
}

// extendsEveryInstance reports whether extension adds its members to the type
// decl itself. An extension of a generic type can ask more of the type's
// parameters than the type does, `extend type Bag[a: Ordered]`, or name one
// instance, `extend type Bag[Int!]`. Its members are then not the type's.
func extendsEveryInstance(extension *dang.ExtendDecl, decl *dang.ObjectDecl) bool {
	if extension.Name == nil || decl.Name == nil || extension.Name.Name != decl.Name.Name ||
		len(extension.List) != len(decl.TypeParams) {
		return false
	}
	for i, arg := range extension.List {
		own, param := decl.TypeParams[i], extensionParam(arg)
		if param == nil || param.Name != own.Name || asksNonNull(param) && !asksNonNull(own) {
			return false
		}
		for _, bound := range param.Bounds {
			if !slices.ContainsFunc(own.Bounds, func(b dang.TypeBound) bool { return b.Name == bound.Name }) {
				return false
			}
		}
	}
	return true
}

// extensionParam returns the type parameter that an extension's argument names,
// or nil for one that is a type. A parameter without bounds parses as a type.
func extensionParam(arg dang.ExtendArg) *dang.TypeParam {
	if arg.Param != nil {
		return arg.Param
	}
	typ := arg.Type
	nonNull, isNonNull := typ.(dang.NonNullTypeNode)
	if isNonNull {
		typ = nonNull.Elem
	}
	if variable, ok := typ.(dang.VariableTypeNode); ok {
		return &dang.TypeParam{Name: variable.Name, NonNull: isNonNull}
	}
	return nil
}

func asksNonNull(param *dang.TypeParam) bool {
	return param.NonNull || slices.ContainsFunc(param.Bounds, func(b dang.TypeBound) bool { return b.NonNull })
}

func implementsModuleEntrypoint(decl *dang.ObjectDecl) bool {
	for _, iface := range decl.Implements {
		if iface != nil && iface.Name == moduleEntrypointTypeName {
			return true
		}
	}
	return false
}

// EntrypointSources calls the sources member of the entrypoint in entryDir
// with workspace and returns the Directory it returns. No module exists yet,
// so the program runs without currentModule. Its nested client has what a
// module function has: the Dagger API, and the host only through the
// workspace it is given.
func EntrypointSources(
	ctx context.Context,
	src *core.ModuleSource,
	entryDir dagql.ObjectResult[*core.Directory],
	schemaFile dagql.Result[*core.File],
	workspace dagql.ObjectResult[*core.Workspace],
) (dagql.ObjectResult[*core.Directory], error) {
	var sources dagql.ObjectResult[*core.Directory]
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return sources, err
	}
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return sources, err
	}
	workspaceArg, err := entrypoint.WorkspaceCallArg(workspace)
	if err != nil {
		return sources, err
	}
	nestedClientMetadata, err := dangshared.NewNestedClientMetadata(ctx)
	if err != nil {
		return sources, err
	}
	nestedClientMetadata.SDKEntrypoint = true
	// The program is type checked against the module's API view, but with no
	// module context its client would be served at its client version's view,
	// the engine's own. Declare the module's view as the client version, so
	// sources runs against the API it was checked against, as types and call
	// do through their module context.
	nestedClientMetadata.ClientVersion = engine.ModuleAPIViewVersion(src.EngineVersion)
	module := dangModule{name: src.ModuleName, originalName: src.ModuleOriginalName, namer: src.Namer()}

	callSources := func(ctx context.Context, env dang.ValueScope) error {
		entrypointName, err := findModuleEntrypoint(env)
		if err != nil {
			return err
		}
		value, err := callDangFunction(ctx, env, &core.FunctionCall{
			Name:       EntrypointSourcesMember,
			ParentName: entrypointName,
			Parent:     core.JSON("{}"),
			InputArgs:  []*core.FunctionCallArgValue{workspaceArg},
		}, module, nil)
		if err != nil {
			return err
		}
		sources, err = loadEntrypointDirectory(ctx, dag, value)
		return err
	}
	_, err = dangshared.WithNestedClientServer(ctx, query, nestedClientMetadata, true, nil, dagql.ObjectResult[*core.Module]{}, func(ctx context.Context, client graphql.Client) ([]byte, error) {
		return nil, entryDir.Self().Mount(ctx, entryDir, func(dir string) error {
			return withSourcesEntrypoint(ctx, dir, src, schemaFile, client, callSources)
		})
	})
	if err != nil {
		return sources, convertError(err)
	}
	return sources, nil
}

// withSourcesEntrypoint reuses the program, not the Directory. A live
// workspace can change outside the module, and sources decides what to read.
func withSourcesEntrypoint(
	ctx context.Context,
	dir string,
	src *core.ModuleSource,
	schemaFile dagql.Result[*core.File],
	client graphql.Client,
	withEnv func(context.Context, dang.ValueScope) error,
) error {
	ctx, err := contextWithEntrypointVersion(ctx, src.DangVersion)
	if err != nil {
		return err
	}
	schema, err := loadDangSchema(ctx, schemaFile)
	if err != nil {
		return err
	}

	// Stage the contract alongside the confined entrypoint files, but don't
	// include it in the module's own declarations.
	files, err := readConfinedDangFiles(dir, ".")
	if err != nil {
		return fmt.Errorf("read module entrypoint source: %w", err)
	}
	for _, file := range files {
		if file.name == entrypointInterfaceFile {
			return fmt.Errorf("install module entrypoint interface: %s: %w", file.name, os.ErrExist)
		}
	}
	contract := dangSourceFile{name: entrypointInterfaceFile, content: []byte(sourcesEntrypointInterface)}
	staged, err := stageDangFiles(ctx, append(files, contract), ".", "entrypoint")
	if err != nil {
		return err
	}
	defer staged.release()
	schema = withModuleSelfTypes(schema, src, func(moduleName string) []string {
		return declaredTypeNamesOf(moduleName, staged.version, files, true, func(file dangSourceFile) (*dang.FileBlock, error) {
			return parseDangSource(ctx, filepath.Join(staged.dir, file.name))
		})
	})

	ctx = withDangCallClient(ctx, client)
	ctx = dang.ContextWithImportConfigs(ctx, dang.ImportConfig{
		Name: "Dagger", Client: dangCallClient{}, Schema: schema, AutoImport: true,
	})
	moduleKey := preparedDangKey("sources", src.ModuleName, src.ModuleOriginalName)
	env, _, err := runPreparedDangDir(withDangSyntaxCache(ctx), staged, src.EngineVersion, schemaFile, moduleKey)
	if err != nil {
		if isDangSourceError(err) {
			return &dangSourceError{err: err}
		}
		return fmt.Errorf("run module entrypoint: %w", err)
	}
	return withEnv(ctx, env)
}

func loadEntrypointDirectory(ctx context.Context, dag *dagql.Server, value dang.Value) (dagql.ObjectResult[*core.Directory], error) {
	var directory dagql.ObjectResult[*core.Directory]
	object, ok := value.(dang.GraphQLValue)
	if !ok || object.TypeName != "Directory" {
		return directory, fmt.Errorf("%s returned %T instead of a Directory", EntrypointSourcesMember, value)
	}
	encoded, err := object.ID(ctx)
	if err != nil {
		return directory, fmt.Errorf("get %s directory ID: %w", EntrypointSourcesMember, err)
	}
	var id dagql.ID[*core.Directory]
	if err := id.Decode(encoded); err != nil {
		return directory, fmt.Errorf("decode %s directory ID: %w", EntrypointSourcesMember, err)
	}
	return id.Load(ctx, dag)
}
