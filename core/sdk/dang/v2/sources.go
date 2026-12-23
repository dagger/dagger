package dangv2

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Khan/genqlient/graphql"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/vito/dang/v2/pkg/dang"
	"github.com/vito/dang/v2/pkg/introspection"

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
// sources member. A comment, a string, a private member or a member of another
// type does not count. A file that does not parse declares nothing, so its
// error surfaces when the entrypoint runs. dangVersion is the Dang version the
// files are written in (ModuleSource.DangVersion). The files are read within
// dir (see copyEntrypointDir).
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
	key := preparedDangKey(staged.dir, staged.version.String())
	if declared, ok := sourcesDeclarations.Get(key); ok {
		return declared, nil
	}
	declared, err := declaresEntrypointMember(ctx, staged.dir, EntrypointSourcesMember)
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
// ModuleEntrypoint in the top-level Dang files of dir, a copy from
// copyEntrypointDir, declares the public member name, as
// DeclaresEntrypointSources does for sources. Every module source load and
// every entrypoint run asks, so it parses the files where the entrypoint runs
// from, through the engine's Dang syntax cache: they parse as the run parses
// them, and an entrypoint is parsed once for all of them. ctx carries the
// entrypoint's Dang version (contextWithEntrypointVersion), so the files
// parse at the version the run parses them at.
func declaresEntrypointMember(ctx context.Context, dir, name string) (bool, error) {
	files, err := entrypointFiles(dir)
	if err != nil {
		return false, err
	}
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			return false, fmt.Errorf("read module entrypoint file %q: %w", filepath.Base(path), err)
		}
		if !bytes.Contains(data, []byte(name)) {
			continue
		}
		file, err := parseDangSource(ctx, path)
		if err != nil {
			return false, nil //nolint:nilerr
		}
		if declaresMember(file, name) {
			return true, nil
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

func declaresMember(file *dang.FileBlock, name string) bool {
	for _, form := range file.Forms {
		decl, ok := form.(*dang.ObjectDecl)
		if !ok || decl.Value == nil || !implementsModuleEntrypoint(decl) {
			continue
		}
		for _, member := range decl.Value.Forms {
			field, ok := member.(*dang.FieldDecl)
			if ok && field.Name != nil && field.Name.Name == name && field.Visibility >= dang.PublicVisibility {
				return true
			}
		}
	}
	return false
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

	_, err = dangshared.WithNestedClientServer(ctx, query, nestedClientMetadata, true, nil, dagql.ObjectResult[*core.Module]{}, func(ctx context.Context, client graphql.Client) ([]byte, error) {
		return nil, entryDir.Self().Mount(ctx, entryDir, func(dir string) error {
			ctx, err := contextWithEntrypointVersion(ctx, src.DangVersion)
			if err != nil {
				return err
			}
			staged, schema, err := stageSourcesEntrypoint(ctx, dir, src, schemaFile)
			if err != nil {
				return err
			}
			defer staged.release()
			ctx = withDangCallClient(ctx, client)
			ctx = dang.ContextWithImportConfigs(ctx, dang.ImportConfig{
				Name: "Dagger", Client: dangCallClient{}, Schema: schema, AutoImport: true,
			})
			// Reuse the program, not the Directory. A live workspace can
			// change outside the module, and sources decides what to read.
			moduleKey := preparedDangKey("sources", module.name, module.originalName)
			env, _, err := runPreparedDangDir(withDangSyntaxCache(ctx), staged, src.EngineVersion, schemaFile, moduleKey)
			if err != nil {
				if isDangSourceError(err) {
					return &dangSourceError{err: err}
				}
				return fmt.Errorf("run module entrypoint: %w", err)
			}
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
		})
	})
	if err != nil {
		return sources, convertError(err)
	}
	return sources, nil
}

// Stage the contract alongside the confined entrypoint files, but don't
// include it in the module's own declarations. The staged path identifies
// the program across repeated mounts of the same entrypoint.
func stageSourcesEntrypoint(ctx context.Context, dir string, src *core.ModuleSource, schemaFile dagql.Result[*core.File]) (stagedDangSource, *introspection.Schema, error) {
	schema, err := loadDangSchema(ctx, schemaFile)
	if err != nil {
		return stagedDangSource{}, nil, err
	}
	files, err := readConfinedDangFiles(dir, ".")
	if err != nil {
		return stagedDangSource{}, nil, fmt.Errorf("read module entrypoint source: %w", err)
	}
	for _, file := range files {
		if file.name == entrypointInterfaceFile {
			return stagedDangSource{}, nil, fmt.Errorf("install module entrypoint interface: %s: %w", file.name, os.ErrExist)
		}
	}
	contract := dangSourceFile{name: entrypointInterfaceFile, content: []byte(sourcesEntrypointInterface)}
	staged, err := stageDangFiles(ctx, append(files, contract), ".", src.ModuleOriginalName)
	if err != nil {
		return stagedDangSource{}, nil, err
	}
	schema = withModuleSelfTypes(schema, src, func(moduleName string) []string {
		return declaredTypeNamesOf(moduleName, staged.version, files, true, func(file dangSourceFile) (*dang.FileBlock, error) {
			return parseDangSource(ctx, filepath.Join(staged.dir, file.name))
		})
	})
	return staged, schema, nil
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
