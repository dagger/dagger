package core

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	telemetry "github.com/dagger/otel-go"

	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/slog"
)

// ModuleDeclaredGitClients returns the git clients that the config governing a
// module declares for it, in the tree the module was loaded from, the same
// tree its local clients resolve in. It is empty for a module without one.
//
// Every call of the module's functions asks, to key the call, and so does the
// decision to lend git credentials to one of those clients. A local module's
// are read from its host once, as its source is loaded, and kept on the source
// (LoadDeclaredGitClients). A git or directory module's tree is an immutable
// result, so the session reads its declarations once per tree.
func ModuleDeclaredGitClients(ctx context.Context, dag *dagql.Server, src *ModuleSource) ([]string, error) {
	// A call-anchored module may have been loaded from another version of
	// the workspace than the one this call acts in, whose config governs it.
	src, err := src.AtCallWorkspace(ctx, dag)
	if err != nil {
		return nil, err
	}
	if src.Kind == ModuleSourceKindLocal {
		return loadedGitClients(src)
	}
	read := func() ([]string, error) {
		reader := moduleTreeReader(ctx, dag, src)
		if reader == nil {
			return nil, nil
		}
		return workspace.DeclaredGitClients(ctx, src.SourceRootSubpath, reader)
	}
	tree, ok := moduleTree(src)
	if !ok {
		return read()
	}
	memo := currentSessionSchemaBuilderMemo(ctx)
	id, err := tree.ID()
	if memo == nil || err != nil {
		return read()
	}
	// The tree's result is new whenever a file in it changes, dagger.toml
	// included, and result IDs are never reused.
	return memo.declaredGitClients(declaredGitClientsKey{treeID: id.EngineResultID(), moduleDir: src.SourceRootSubpath}, read)
}

// LoadDeclaredGitClients reads, from a local source's host, the git clients
// that the config governing it declares, and keeps the outcome on the source,
// for ModuleDeclaredGitClients to answer from. Whatever builds a local source
// calls it. A failed read is kept too, and doesn't fail the load. Other
// sources, and a local one whose host belongs to another engine, keep nothing.
func (src *ModuleSource) LoadDeclaredGitClients(ctx context.Context) {
	if src.Kind != ModuleSourceKindLocal || src.Local == nil || src.Local.Foreign {
		return
	}
	ctx, span := Tracer(ctx).Start(ctx, "loading declared git clients", telemetry.Internal())
	declared, err := readHostDeclaredGitClients(ctx, src)
	telemetry.EndWithCause(span, &err)
	if err != nil {
		slog.Warn("reading a module's declared git clients failed; its calls will not be cached",
			"module", src.AsString(), "error", err)
		src.Local.GitClients = &LocalGitClients{ReadError: err.Error()}
		return
	}
	src.Local.GitClients = &LocalGitClients{Declared: declared}
}

func readHostDeclaredGitClients(ctx context.Context, src *ModuleSource) ([]string, error) {
	reader, err := hostFileReader(ctx, src)
	if err != nil {
		return nil, err
	}
	return workspace.DeclaredGitClients(ctx, src.SourceRootSubpath, reader)
}

// loadedGitClients answers for a local source from what its load kept. It
// never reads the host: the key of a call and the lending of credentials to it
// must see the same list. One from another engine declares none.
func loadedGitClients(src *ModuleSource) ([]string, error) {
	switch {
	case src.Local != nil && src.Local.Foreign:
		return nil, nil
	case src.Local == nil || src.Local.GitClients == nil:
		return nil, fmt.Errorf("declared git clients of module %q were not read when it was loaded", src.ModuleName)
	case src.Local.GitClients.ReadError != "":
		return nil, fmt.Errorf("read declared git clients when module %q was loaded: %s", src.ModuleName, src.Local.GitClients.ReadError)
	default:
		return src.Local.GitClients.Declared, nil
	}
}

// moduleTreeLocalClients reads the local clients that the config at
// configPath, in the tree a module was loaded from, declares for each module
// scope. For a module loaded through a workspace, given that workspace's
// selected config, they are what a host workspace holds as its module clients.
// It is empty without a config there.
func moduleTreeLocalClients(ctx context.Context, dag *dagql.Server, src *ModuleSource, configPath string) (map[string][]string, error) {
	read := func() (map[string][]string, error) {
		reader := moduleTreeReader(ctx, dag, src)
		if reader == nil {
			return nil, nil
		}
		data, found, err := reader(configPath)
		if err != nil || !found {
			return nil, err
		}
		cfg, err := workspace.ParseConfigAt(ctx, data, path.Dir(configPath))
		if err != nil {
			return nil, nil //nolint:nilerr // deliberate: a config that does not parse declares nothing
		}
		return workspace.ModuleScopeLocalClients(cfg, path.Dir(configPath)), nil
	}
	tree, ok := moduleTree(src)
	if !ok {
		return read()
	}
	memo := currentSessionSchemaBuilderMemo(ctx)
	id, err := tree.ID()
	if memo == nil || err != nil {
		return read()
	}
	return memo.declaredLocalClients(declaredLocalClientsKey{treeID: id.EngineResultID(), configPath: configPath}, read)
}

// moduleTree is the immutable tree a git or directory module was loaded
// from.
func moduleTree(src *ModuleSource) (dagql.ObjectResult[*Directory], bool) {
	switch {
	case src.Kind == ModuleSourceKindGit && src.Git != nil:
		return src.Git.UnfilteredContextDir, true
	case src.Kind == ModuleSourceKindDir && src.DirSrc != nil:
		return src.DirSrc.OriginalContextDir, true
	default:
		return dagql.ObjectResult[*Directory]{}, false
	}
}

// moduleTreeReader is nil for a module without a tree, such as a local one,
// or whose tree this engine cannot reach.
func moduleTreeReader(ctx context.Context, dag *dagql.Server, src *ModuleSource) workspace.TreeFileReader {
	if tree, ok := moduleTree(src); ok {
		// A module loaded through a Git workspace has that workspace's tree.
		if ws := src.Workspace.Self(); ws != nil {
			if fs, ok := ws.GitSparseTreeFS(); ok {
				type file struct {
					data []byte
					ok   bool
				}
				return func(rel string) ([]byte, bool, error) {
					got, err := readGitSparseTreeFS(ctx, fs, rel, func(dir dagql.ObjectResult[*Directory]) (file, error) {
						data, ok, err := directoryFileReader(ctx, dag, dir)(rel)
						return file{data, ok}, err
					})
					return got.data, got.ok, err
				}
			}
		}
		return directoryFileReader(ctx, dag, tree)
	}
	return nil
}

type declaredGitClientsKey struct {
	treeID    uint64
	moduleDir string
}

type declaredLocalClientsKey struct {
	treeID     uint64
	configPath string
}

// declaredEntry holds the declarations of one key of a memo table.
type declaredEntry[T any] struct {
	mu       sync.Mutex
	declared T
	loaded   bool
}

// declaredGitClients returns the declarations read for key, reading them at
// most once while reads succeed. A failed read is retried by the next call.
func (m *SchemaBuilderMemo) declaredGitClients(key declaredGitClientsKey, read func() ([]string, error)) ([]string, error) {
	return memoEntry(m, m.gitClients, key).get(read)
}

// declaredLocalClients is declaredGitClients for a config's local clients.
func (m *SchemaBuilderMemo) declaredLocalClients(key declaredLocalClientsKey, read func() (map[string][]string, error)) (map[string][]string, error) {
	return memoEntry(m, m.localClients, key).get(read)
}

func (entry *declaredEntry[T]) get(read func() (T, error)) (T, error) {
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.loaded {
		return entry.declared, nil
	}
	declared, err := read()
	if err == nil {
		entry.declared, entry.loaded = declared, true
	}
	return declared, err
}

func directoryFileReader(ctx context.Context, dag *dagql.Server, tree dagql.ObjectResult[*Directory]) workspace.TreeFileReader {
	if tree.Self() == nil {
		return nil
	}
	return func(rel string) ([]byte, bool, error) {
		var exists dagql.Boolean
		if err := dag.Select(ctx, tree, &exists, dagql.Selector{
			Field: "exists",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.String(rel)},
				{Name: "expectedType", Value: dagql.Opt(ExistsTypeRegular)},
			},
		}); err != nil || !exists {
			return nil, false, err
		}
		var contents dagql.String
		if err := dag.Select(ctx, tree, &contents,
			dagql.Selector{Field: "file", Args: []dagql.NamedInput{{Name: "path", Value: dagql.String(rel)}}},
			dagql.Selector{Field: "contents"},
		); err != nil {
			return nil, false, err
		}
		return []byte(contents), true, nil
	}
}

func hostFileReader(ctx context.Context, src *ModuleSource) (workspace.TreeFileReader, error) {
	root, err := src.LocalContextDirectoryPath()
	if err != nil {
		return nil, err
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	hostMetadata, err := localSourceLoadClientMetadata(ctx, query, src)
	if err != nil {
		return nil, err
	}
	hostCtx := engine.ContextWithClientMetadata(ctx, hostMetadata)
	bk, err := query.Engine(hostCtx)
	if err != nil {
		return nil, err
	}
	return func(rel string) ([]byte, bool, error) {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		stat, err := bk.StatCallerHostPath(hostCtx, abs, false)
		if status.Code(err) == codes.NotFound {
			return nil, false, nil
		}
		if err != nil || stat.IsDir() {
			return nil, false, err
		}
		data, err := bk.ReadCallerHostFile(hostCtx, abs)
		if err != nil {
			return nil, false, err
		}
		return data, true, nil
	}, nil
}
