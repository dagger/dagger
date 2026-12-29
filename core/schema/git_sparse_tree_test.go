package schema

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
	"github.com/dagger/dagger/util/gitutil"
)

// sparseTreeTestEntry is one path of a commit's tree as a sparse workspace
// tree lists it: its mark in the manifest ('f' when the sparse tree holds it,
// 'a' when only the full tree does), its mode and its object ID.
type sparseTreeTestEntry struct {
	mark       byte
	mode, oid  string
	path, body string
}

// sparseTreeTestFixture is a commit's tree three ways, as a Git workspace has
// it: the lists of its sparse workspace tree, its manifest and objects, as
// __sparseWorkspaceLists writes them; the sparse tree's files under tree/, as
// __sparseWorkspaceTree writes them; and its full checkout. Each is a
// persistable call of the engine's, so a later session's selection of any is
// the same result.
func sparseTreeTestFixture(t *testing.T, e *transferTestEngine, entries []sparseTreeTestEntry) {
	t.Helper()
	sparseTreeTestFixtureOn(t, e, entries, true)
}

// sparseTreeTestFixtureOn is sparseTreeTestFixture, on an engine that builds
// no sparse tree of its own when buildSparse is false: its sparseListsTest and
// sparseTreeTest fail if they run, so its lists and its tree can only be
// another engine's record.
func sparseTreeTestFixtureOn(t *testing.T, e *transferTestEngine, entries []sparseTreeTestEntry, buildSparse bool) {
	t.Helper()
	var manifest, objects strings.Builder
	for _, entry := range entries {
		manifest.WriteString(string(entry.mark) + entry.path + "\x00")
		objects.WriteString(entry.mode + " " + entry.oid + " " + entry.path + "\x00")
	}
	write := func(root, p, body string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, p), []byte(body), 0o644))
	}
	listsRef, _ := e.store.BuildWith(t, nil, func(root string) {
		write(root, "manifest", manifest.String())
		write(root, "objects", objects.String())
	})
	sparseRef, _ := e.store.BuildWith(t, nil, func(root string) {
		require.NoError(t, os.MkdirAll(filepath.Join(root, "tree"), 0o755))
		for _, entry := range entries {
			if entry.mark == 'f' {
				write(root, filepath.Join("tree", entry.path), entry.body)
			}
		}
	})
	fullRef, _ := e.store.BuildWith(t, nil, func(root string) {
		for _, entry := range entries {
			write(root, entry.path, entry.body)
		}
	})
	directory := func(ref bkcache.ImmutableRef, dir string) *core.Directory {
		d := &core.Directory{
			Platform: core.Platform{OS: "linux", Architecture: "amd64"},
			Dir:      new(core.LazyAccessor[string, *core.Directory]),
			Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]),
		}
		d.SetPath(dir)
		d.SetSnapshot(ref)
		return d
	}
	own := func() error {
		if !buildSparse {
			return fmt.Errorf("this engine builds no sparse tree of its own")
		}
		return nil
	}
	dagql.Fields[*core.Query]{
		dagql.Func("sparseListsTest", func(context.Context, *core.Query, struct{}) (*core.Directory, error) {
			if err := own(); err != nil {
				return nil, err
			}
			return directory(listsRef, "/"), nil
		}).IsPersistable(),
		dagql.Func("sparseTreeTest", func(context.Context, *core.Query, struct{}) (*core.Directory, error) {
			if err := own(); err != nil {
				return nil, err
			}
			return directory(sparseRef, "/tree"), nil
		}).IsPersistable(),
		dagql.Func("fullTreeTest", func(context.Context, *core.Query, struct{}) (*core.Directory, error) {
			return directory(fullRef, "/"), nil
		}).IsPersistable(),
	}.Install(e.dag)
}

// sparseTreeTestTrees selects the fixture's trees in ctx's session: the sparse
// tree, with its lists, and the full tree.
func sparseTreeTestTrees(t *testing.T, e *transferTestEngine, ctx context.Context) (sparse *core.GitSparseTree, full dagql.ObjectResult[*core.Directory]) {
	t.Helper()
	var root, lists dagql.ObjectResult[*core.Directory]
	require.NoError(t, e.dag.Select(ctx, e.dag.Root(), &root, dagql.Selector{Field: "sparseTreeTest"}))
	require.NoError(t, e.dag.Select(ctx, e.dag.Root(), &lists, dagql.Selector{Field: "sparseListsTest"}))
	require.NoError(t, e.dag.Select(ctx, e.dag.Root(), &full, dagql.Selector{Field: "fullTreeTest"}))
	return &core.GitSparseTree{Root: root, ListsDir: lists}, full
}

// sparseTreeTestOutputs are the parts of a sparse tree a record offers to
// another engine: the files, then the lists.
func sparseTreeTestOutputs(sparse *core.GitSparseTree) []dagql.SelectedValueOutput {
	return []dagql.SelectedValueOutput{
		{Result: sparse.Root, Address: dagql.PersistedPartAddress{Part: "snapshot"}},
		{Result: sparse.ListsDir, Address: dagql.PersistedPartAddress{Part: "snapshot"}},
	}
}

// sparseTreeTestSource serves each part an offer names from the provider of
// the directory path its value has: the sparse tree's lists are at / and its
// files at /tree.
type sparseTreeTestSource map[string]content.InfoReaderProvider

func (sparseTreeTestSource) Available(dagql.PersistedPartOffer, time.Time) bool { return true }

func (s sparseTreeTestSource) Provider(_ context.Context, offer dagql.PersistedPartOffer, _ *dagql.PartDemandState) content.InfoReaderProvider {
	return s[offer.Value.Path]
}

// sparseTreeTestServing is what serves a sparse tree's two directories to an
// engine that holds them only as another engine's record. Each provider counts
// its reads, and fails them while its flag is set.
type sparseTreeTestServing struct {
	Tree, Lists         *testutil.Provider
	TreeDown, ListsDown atomic.Bool
}

// serveSparseTree makes exported, which has the parts of
// sparseTreeTestOutputs, the content b is served the sparse tree's two
// directories from.
func serveSparseTree(t *testing.T, b *transferTestEngine, exported *dagql.ExportedValues) *sparseTreeTestServing {
	t.Helper()
	require.Len(t, exported.Chains.Entries, 2, "the sparse tree's chain and its lists' are offered")
	serving := &sparseTreeTestServing{}
	down := func(flag *atomic.Bool) func(context.Context, ocispec.Descriptor) error {
		return func(context.Context, ocispec.Descriptor) error {
			if flag.Load() {
				return errors.New("the sparse tree's content can't be had")
			}
			return nil
		}
	}
	// The entries are in the order of the outputs.
	serving.Tree = &testutil.Provider{InfoReaderProvider: exported.Chains.Entries[0].Provider, BeforeRead: down(&serving.TreeDown)}
	serving.Lists = &testutil.Provider{InfoReaderProvider: exported.Chains.Entries[1].Provider, BeforeRead: down(&serving.ListsDown)}
	b.cache.SetPartContentSource(sparseTreeTestSource{"/tree": serving.Tree, "/": serving.Lists})
	return serving
}

// sparseTreeTestEndSession ends a session, as a check's does.
func sparseTreeTestEndSession(t *testing.T, e *transferTestEngine, name string) {
	t.Helper()
	require.NoError(t, e.cache.ReleaseSession(e.base, name+"-session"))
	require.NoError(t, e.cache.WaitSessionRelease(e.base, name+"-session"))
}

// A later session that loads a Git workspace at a commit the engine already
// has asks its sparse tree the same questions as the first, for detection and
// the config readers: does looking a path up in it answer as the full checkout
// does. On a warm engine with no remote cache, the later session gets the
// first session's answers and reads nothing of the tree: the engine reports no
// read of it for that session, as it would to the remote cache, and so neither
// evaluates nor mounts it. A fresh engine served the same answers from another
// engine's records likewise never unpacks the tree to learn what it holds.
func TestGitSparseTreeQuestionsReadNothingOfTheTreeInALaterSession(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var reads []dagql.PartRead
	e := newTransferTestEngineWith(t, transferTestSalt(t), dagql.WithPartReadReport(func(batch []dagql.PartRead) {
		mu.Lock()
		defer mu.Unlock()
		reads = append(reads, batch...)
	}))
	sparseTreeTestFixture(t, e, []sparseTreeTestEntry{
		{'f', "100644", "1111111111111111111111111111111111111111", "dagger.toml", "[modules.mod]\nsource = \"mod\"\n"},
		{'f', "100644", "2222222222222222222222222222222222222222", "mod/dagger.json", `{"name": "mod"}`},
		{'f', "100644", "3333333333333333333333333333333333333333", "mod/main.go", "package main\n"},
		{'a', "100644", "4444444444444444444444444444444444444444", "mod/big.bin", "only in the full tree"},
		{'a', "100644", "5555555555555555555555555555555555555555", "outside/z.txt", "only in the full tree"},
	})

	// A session that holds both trees throughout, as the engine's cache holds
	// a commit's trees between its sessions.
	holder := e.session(t, "holder")
	sparseTreeTestTrees(t, e, holder)

	ask := func(ctx context.Context) *core.GitSparseTree {
		t.Helper()
		sparse, full := sparseTreeTestTrees(t, e, ctx)
		fs := &core.GitSparseTreeFS{Sparse: sparse, Full: full}

		// The sparse tree holds dagger.toml, so it answers for it; it doesn't
		// hold big.bin, which only the full tree then finds.
		_, exists, err := fs.Exists(ctx, "dagger.toml")
		require.NoError(t, err)
		require.True(t, exists)
		_, exists, err = fs.Exists(ctx, "mod/big.bin")
		require.NoError(t, err)
		require.True(t, exists, "a file only the full tree has is looked up there")

		return sparse
	}

	first := e.session(t, "first")
	sparse := ask(first)
	sparseTreeTestEndSession(t, e, "first")

	second := e.session(t, "second")
	rootID, ok := dagql.CacheResultNumber(sparse.Root)
	require.True(t, ok)
	listsID, ok := dagql.CacheResultNumber(sparse.ListsDir)
	require.True(t, ok)
	secondSparse := ask(second)
	secondRootID, ok := dagql.CacheResultNumber(secondSparse.Root)
	require.True(t, ok)
	secondListsID, ok := dagql.CacheResultNumber(secondSparse.ListsDir)
	require.True(t, ok)
	require.Equal(t, rootID, secondRootID, "the later session's tree is the engine's")
	require.Equal(t, listsID, secondListsID, "and so are its lists")
	// A read the later session makes of the full tree at its top, which the
	// engine reports: the report would show a read of the sparse tree too.
	_, full := sparseTreeTestTrees(t, e, second)
	require.NoError(t, e.cache.Evaluate(second, full))
	// Closing the cache reports every read not yet reported.
	require.NoError(t, e.cache.Close(e.base))

	fullID, ok := dagql.CacheResultNumber(full)
	require.True(t, ok)
	mu.Lock()
	defer mu.Unlock()
	var secondReads []uint64
	for _, read := range reads {
		if read.Session == "second-session" {
			secondReads = append(secondReads, read.ResultID)
		}
	}
	require.Contains(t, secondReads, fullID, "the later session's read of the full tree is reported")
	require.NotContains(t, secondReads, rootID, "the later session reads nothing of the sparse tree to learn what it holds")
	require.NotContains(t, secondReads, listsID, "nor of its lists")
}

// A commit's path can be any bytes, not only UTF-8. A read that selects a file
// the sparse tree doesn't hold is written from the files ReadFiles lists, so
// the list must name each file with its own bytes: a path that came back
// changed would name a file the commit doesn't have.
func TestGitSparseReadFilesKeepsAPathsBytes(t *testing.T) {
	t.Parallel()
	e := newTransferTestEngine(t, transferTestSalt(t))
	oid := strings.Repeat("7", 40)
	sparseTreeTestFixture(t, e, []sparseTreeTestEntry{
		{'f', "100644", strings.Repeat("1", 40), "dagger.toml", "[modules]\n"},
		{'a', "100644", oid, "outside/caf\xe9.txt", "Latin-1, as some commits name their files"},
	})
	ctx := e.session(t, "reader")
	sparse, _ := sparseTreeTestTrees(t, e, ctx)
	files, err := sparse.ReadFiles(ctx, "outside", core.CopyFilter{Include: []string{"*.txt"}})
	require.NoError(t, err)
	require.Equal(t, []string{"100644 " + oid + " outside/caf\xe9.txt"}, files.Files)
}

// An engine served another engine's records gets that engine's answers to
// detection's lookups in a Git workspace's sparse tree and never evaluates the
// tree or its lists, or reads any of their content, as an engine running a
// check that another engine ran at the same commit is served them.
//
// An answer can then send a read to the sparse tree on an engine that can't
// get what it holds. Such a read reads the full tree, and never fails: a
// lookup's own read the cache has no answer for, a read of files the sparse
// tree holds, which the lists route and the tree's files would serve, and a
// read of files it doesn't, which the lists name.
func TestGitSparseTreeOnAnEngineServedAnothersAnswers(t *testing.T) {
	t.Parallel()
	entries := []sparseTreeTestEntry{
		{'f', "100644", strings.Repeat("1", 40), "dagger.toml", "[modules.mod]\nsource = \"mod\"\n"},
		{'f', "100644", strings.Repeat("2", 40), "mod/dagger.json", `{"name": "mod"}`},
		{'a', "100644", strings.Repeat("4", 40), "mod/big.bin", "only in the full tree"},
		{'a', "100644", strings.Repeat("5", 40), "outside/z.txt", "only in the full tree"},
		{'a', "100644", strings.Repeat("6", 40), "outside/y.txt", "only in the full tree"},
	}
	// serve makes the tree on engine A, whose session asks the lookups
	// detection does, and passes use an engine B that was served A's answers
	// and holds the tree's directories only as A's record.
	serve := func(t *testing.T, use func(b *transferTestEngine, b1 context.Context, serving *sparseTreeTestServing, sparse *core.GitSparseTree, full dagql.ObjectResult[*core.Directory])) {
		t.Helper()
		salt := transferTestSalt(t)
		a := newTransferTestEngine(t, salt)
		sparseTreeTestFixture(t, a, entries)
		a1 := a.session(t, "a1")
		sparseA, _ := sparseTreeTestTrees(t, a, a1)
		require.NoError(t, a.cache.Evaluate(a1, sparseA.Root))
		require.NoError(t, a.cache.Evaluate(a1, sparseA.ListsDir))

		// What A's session asked, as detection asks: the lookups of dagger.toml
		// and big.bin, and dagger.toml's existence. It never read dagger.toml's
		// contents.
		sel := func(from dagql.AnyObjectResult, field string, args ...dagql.NamedInput) dagql.AnyResult {
			t.Helper()
			var res dagql.AnyResult
			require.NoError(t, a.dag.Select(a1, from, &res, dagql.Selector{Field: field, Args: args}))
			return res
		}
		path := func(p string) dagql.NamedInput { return dagql.NamedInput{Name: "path", Value: dagql.NewString(p)} }
		roots := []dagql.AnyResult{
			sel(sparseA.ListsDir, "__gitSparseCovers", path("dagger.toml")),
			sel(sparseA.ListsDir, "__gitSparseCovers", path("mod/big.bin")),
			sel(sparseA.Root, "exists", path("dagger.toml")),
		}

		b := newTransferTestEngine(t, salt)
		sparseTreeTestFixtureOn(t, b, entries, false)
		selection := dagql.ValueSelection{Roots: roots, Outputs: sparseTreeTestOutputs(sparseA)}
		require.NoError(t, a.cache.WithExportedValues(a1, selection, config.RefConfig{Compression: compression.New(compression.Uncompressed)}, func(_ context.Context, exported *dagql.ExportedValues) error {
			serving := serveSparseTree(t, b, exported)
			b1 := b.session(t, "b1")
			_, err := b.cache.MergeValues(b1, dagql.CloudCacheID, protocoltest.Download(exported.Bundle))
			require.NoError(t, err)
			sparse, full := sparseTreeTestTrees(t, b, b1)
			use(b, b1, serving, sparse, full)
			return nil
		}))
	}
	// lookups are detection's questions, which A's answers serve.
	lookups := func(t *testing.T, b1 context.Context, serving *sparseTreeTestServing, sparse *core.GitSparseTree, full dagql.ObjectResult[*core.Directory]) *core.GitSparseTreeFS {
		t.Helper()
		fs := &core.GitSparseTreeFS{Sparse: sparse, Full: full}
		_, exists, err := fs.Exists(b1, "dagger.toml")
		require.NoError(t, err)
		require.True(t, exists)
		_, exists, err = fs.Exists(b1, "mod/big.bin")
		require.NoError(t, err)
		require.True(t, exists, "a file only the full tree has is looked up there")
		require.Zero(t, serving.Tree.Reads.Load(), "no file of the sparse tree is read")
		require.Zero(t, serving.Lists.Reads.Load(), "nor its lists")
		require.True(t, dagql.HasPendingLazyComputation(sparse.Root), "the sparse tree is never evaluated")
		require.True(t, dagql.HasPendingLazyComputation(sparse.ListsDir), "nor are its lists")
		return fs
	}
	// fullTree is whether a read came from the full tree.
	fullTree := func(t *testing.T, got, full dagql.ObjectResult[*core.Directory]) {
		t.Helper()
		gotID, ok := dagql.CacheResultNumber(got)
		require.True(t, ok)
		fullID, ok := dagql.CacheResultNumber(full)
		require.True(t, ok)
		require.Equal(t, fullID, gotID, "the read comes from the full tree")
	}

	t.Run("the files can't be had", func(t *testing.T) {
		t.Parallel()
		serve(t, func(b *transferTestEngine, b1 context.Context, serving *sparseTreeTestServing, sparse *core.GitSparseTree, full dagql.ObjectResult[*core.Directory]) {
			fs := lookups(t, b1, serving, sparse, full)

			// The cache's answer sends the read of dagger.toml's contents to the
			// sparse tree, and it has no answer for that read itself: the full
			// tree serves it.
			serving.TreeDown.Store(true)
			data, err := fs.ReadFile(b1, "dagger.toml")
			require.NoError(t, err)
			require.Equal(t, "[modules.mod]\nsource = \"mod\"\n", string(data))
			// And a read of the module's files, which the lists say the sparse
			// tree holds: they come from the lists, and the tree's files that
			// should serve it can't be had.
			got, _, err := gitSparseReadRoot(b1, b.dag, sparse, dagql.Result[*core.GitRef]{}, full, "mod", core.CopyFilter{Include: []string{"dagger.json"}}, false, false)
			require.NoError(t, err)
			fullTree(t, got, full)
			require.Positive(t, serving.Lists.Reads.Load(), "the route came from the lists, fetched for it")
		})
	})

	t.Run("neither can be had", func(t *testing.T) {
		t.Parallel()
		serve(t, func(b *transferTestEngine, b1 context.Context, serving *sparseTreeTestServing, sparse *core.GitSparseTree, full dagql.ObjectResult[*core.Directory]) {
			fs := lookups(t, b1, serving, sparse, full)

			serving.TreeDown.Store(true)
			serving.ListsDown.Store(true)
			data, err := fs.ReadFile(b1, "dagger.toml")
			require.NoError(t, err)
			require.Equal(t, "[modules.mod]\nsource = \"mod\"\n", string(data))
			// A read of files the sparse tree doesn't hold, whose route needs the
			// lists, and one of files it does.
			got, _, err := gitSparseReadRoot(b1, b.dag, sparse, dagql.Result[*core.GitRef]{}, full, "", core.CopyFilter{Include: []string{"outside/y.txt"}}, false, false)
			require.NoError(t, err)
			fullTree(t, got, full)
			got, _, err = gitSparseReadRoot(b1, b.dag, sparse, dagql.Result[*core.GitRef]{}, full, "mod", core.CopyFilter{Include: []string{"dagger.json"}}, false, false)
			require.NoError(t, err)
			fullTree(t, got, full)
		})
	})
}

// A read of a Git workspace's files that runs asks its sparse tree where it
// comes from and which files it selects, and copies out of that tree, or a
// tree of its own, next. It works both out from the tree's list, held once a
// session, with no call per read: a generator check can make thousands of
// distinct reads, and as calls each was an entry, a record and a lookup, a
// few milliseconds each, on every run. A lookup of a path, which detection
// asks under no cached call, stays a call.
func TestGitSparseReadsAreNotCalls(t *testing.T) {
	t.Parallel()
	e := newTransferTestEngine(t, transferTestSalt(t))
	sparseTreeTestFixture(t, e, []sparseTreeTestEntry{
		{'f', "100644", strings.Repeat("1", 40), "dagger.toml", "[modules.mod]\nsource = \"mod\"\n"},
		{'f', "100644", strings.Repeat("2", 40), "mod/dagger.json", `{"name": "mod"}`},
		{'f', "100644", strings.Repeat("3", 40), "mod/main.go", "package main\n"},
		{'a', "100644", strings.Repeat("4", 40), "mod/big.bin", "only in the full tree"},
		{'a', "100644", strings.Repeat("5", 40), "outside/z.txt", "only in the full tree"},
	})
	ctx := e.session(t, "reader")
	sparse, full := sparseTreeTestTrees(t, e, ctx)

	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer provider.Shutdown(context.WithoutCancel(ctx))
	ctx, span := provider.Tracer("sparse-reads").Start(ctx, "reads")
	for i := range 20 {
		source, err := sparse.ReadSource(ctx, "mod", core.CopyFilter{Include: []string{"dagger.json", fmt.Sprintf("main%d.go", i)}})
		require.NoError(t, err)
		require.Equal(t, core.GitSparseReadPlanned, source, "a read of what the sparse tree holds")
		source, err = sparse.ReadSource(ctx, "", core.CopyFilter{Include: []string{"outside/z.txt", fmt.Sprintf("outside/%d.txt", i)}})
		require.NoError(t, err)
		require.Equal(t, core.GitSparseReadOwn, source, "a read of a file the sparse tree doesn't hold")
		files, err := sparse.ReadFiles(ctx, "", core.CopyFilter{Include: []string{"outside/z.txt", fmt.Sprintf("outside/%d.txt", i)}})
		require.NoError(t, err)
		require.Equal(t, &core.GitSparseReadFiles{
			Files: []string{"100644 " + strings.Repeat("5", 40) + " outside/z.txt"},
			Dirs:  []string{"outside"},
		}, files)
	}
	// A lookup is a call, which the recorder sees.
	_, exists, err := (&core.GitSparseTreeFS{Sparse: sparse, Full: full}).Exists(ctx, "dagger.toml")
	require.NoError(t, err)
	require.True(t, exists)
	span.End()

	calls := map[string]int{}
	for _, ended := range recorder.Ended() {
		calls[ended.Name()]++
	}
	require.Positive(t, calls["Directory.__gitSparseCovers"], "the recorder sees the engine's calls: %v", calls)
	for name := range calls {
		require.False(t, strings.HasPrefix(name, "Directory.__gitSparseRead"), "a read made a call, %s: %v", name, calls)
	}
}

// sparseTreeTestWorkspace is the Git workspace over the fixture's trees as a
// session's current workspace is (Query.currentWorkspace): a recipe of its own
// in each session, identified by its content, and attached to that session.
// edit, if set, changes it first.
func sparseTreeTestWorkspace(t *testing.T, e *transferTestEngine, ctx context.Context, session string, edit func(*core.Workspace) *core.Workspace) dagql.ObjectResult[*core.Workspace] {
	t.Helper()
	sparse, full := sparseTreeTestTrees(t, e, ctx)
	return sparseTreeTestWorkspaceOf(t, e, ctx, session, sparse, full, edit)
}

// sparseTreeTestOpenedAt gives a fixture workspace the ref it was opened at, of
// the repository at url.
func sparseTreeTestOpenedAt(t *testing.T, e *transferTestEngine, ctx context.Context, url string) func(*core.Workspace) *core.Workspace {
	t.Helper()
	var repo dagql.ObjectResult[*core.GitRepository]
	require.NoError(t, e.dag.Select(ctx, e.dag.Root(), &repo, dagql.Selector{
		Field: "__gitRepository",
		Args:  []dagql.NamedInput{{Name: "url", Value: dagql.NewString(url)}},
	}))
	sha := strings.Repeat("c", 40)
	ref := objectResult(t, e.dag, "sparse-tree-ref-"+url, &core.GitRef{Repo: repo, Ref: &gitutil.Ref{Name: sha, SHA: sha}})
	attached, err := e.cache.AttachResult(ctx, "sparse-tree-ref-session", e.dag, ref)
	require.NoError(t, err)
	return func(ws *core.Workspace) *core.Workspace {
		ws.SetSource(&core.WorkspaceSourceGitRef{
			Ref:    attached.(dagql.ObjectResult[*core.GitRef]).Result,
			Sparse: ws.Source().(*core.WorkspaceSourceGitRef).Sparse,
		})
		return ws
	}
}

// sparseTreeTestWorkspaceOf is sparseTreeTestWorkspace over the trees a test
// selected itself, and attaches the sparse tree it is given: the workspace holds
// that tree's results from then on.
func sparseTreeTestWorkspaceOf(
	t *testing.T,
	e *transferTestEngine,
	ctx context.Context,
	session string,
	sparse *core.GitSparseTree,
	full dagql.ObjectResult[*core.Directory],
	edit func(*core.Workspace) *core.Workspace,
) dagql.ObjectResult[*core.Workspace] {
	t.Helper()
	ws := &core.Workspace{}
	ws.SetRootfs(full)
	ws.SetSource(&core.WorkspaceSourceGitRef{Sparse: sparse})
	if edit != nil {
		ws = edit(ws)
	}
	res := objectResult(t, e.dag, "sparse-tree-workspace-"+session, ws)
	identity, ok, err := ws.ContentIdentity(ctx, new(dagql.HeldDigests))
	require.NoError(t, err)
	require.True(t, ok, "a Git workspace is identified by its content")
	res, err = res.WithContentDigest(ctx, identity)
	require.NoError(t, err)
	attached, err := e.cache.AttachResult(ctx, session+"-session", e.dag, res)
	require.NoError(t, err)
	return attached.(dagql.ObjectResult[*core.Workspace])
}

// sparseTreeTestModuleFS is the filesystem module loading asks of the module
// at mod/ in ws, as a module source loaded through the workspace has it.
func sparseTreeTestModuleFS(ws dagql.ObjectResult[*core.Workspace]) *core.ModuleSourceFS {
	return core.NewModuleSourceFS(nil, &core.ModuleSource{
		Kind:              core.ModuleSourceKindGit,
		SourceRootSubpath: "mod",
		Workspace:         ws,
	})
}

// The probe module loading makes of a path in its workspace: a dependency ref
// that looks remote is first tried as a local path, which a pinned Git
// workspace doesn't have, and a module's config is looked for by each of its
// file names.
const sparseTreeTestAbsentDep = "github.com/dagger/go@79a92beb4df0898400ef7f7a632009035290383b"

// Module loading asks whether paths exist in a pinned Git workspace: a
// dependency whose ref looks remote is first tried as a local path, and a
// module's config is looked for. A later session on the engine gets the first
// session's answers, for a path the workspace doesn't have as for one it has,
// from the cache: it runs nothing to get them, and so reads nothing of the
// workspace's sparse tree, which on a fresh engine would unpack the tree on the
// session's path. Each session's workspace is its own recipe, as
// Query.currentWorkspace makes it.
func TestModuleLoadingAsksAPinnedWorkspaceNothingInALaterSession(t *testing.T) {
	t.Parallel()
	e := newTransferTestEngine(t, transferTestSalt(t))
	sparseTreeTestFixture(t, e, []sparseTreeTestEntry{
		{'f', "100644", strings.Repeat("1", 40), "dagger.toml", "[modules.mod]\nsource = \"mod\"\n"},
		{'f', "100644", strings.Repeat("2", 40), "mod/dagger.json", `{"name": "mod"}`},
		{'f', "100644", strings.Repeat("3", 40), "mod/main.go", "package main\n"},
		{'a', "100644", strings.Repeat("4", 40), "mod/big.bin", "only in the full tree"},
	})
	// A session that holds both trees throughout, as the engine's cache holds
	// a commit's trees between its sessions.
	holder := e.session(t, "holder")
	sparseTreeTestTrees(t, e, holder)

	probe := func(ctx context.Context, session string) {
		t.Helper()
		fs := sparseTreeTestModuleFS(sparseTreeTestWorkspace(t, e, ctx, session, nil))
		_, exists, err := fs.Exists(ctx, sparseTreeTestAbsentDep)
		require.NoError(t, err)
		require.False(t, exists, "the workspace has no such path")
		_, exists, err = fs.Exists(ctx, "dagger.json")
		require.NoError(t, err)
		require.True(t, exists, "the module's config")
		_, exists, err = fs.Exists(ctx, "dagger-module.toml")
		require.NoError(t, err)
		require.False(t, exists, "a config file name the module doesn't use")
	}

	first := e.session(t, "first")
	probe(first, "first")
	sparseTreeTestEndSession(t, e, "first")

	second := e.session(t, "second")
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer provider.Shutdown(context.WithoutCancel(second))
	traced, span := provider.Tracer("module-loading").Start(second, "probe")
	probe(traced, "second")
	span.End()

	outcomes := map[string][]string{}
	for _, ended := range recorder.Ended() {
		for _, attr := range ended.Attributes() {
			if string(attr.Key) == "dagger.io/cache.outcome" {
				outcome := strings.Trim(attr.Value.String(), `"`)
				outcomes[outcome] = append(outcomes[outcome], ended.Name())
			}
		}
	}
	require.NotEmpty(t, outcomes["hit"], "the recorder sees the later session's calls: %v", outcomes)
	require.Empty(t, outcomes["executed"], "the later session runs nothing to learn whether paths exist: %v", outcomes)
}

// An engine served another engine's records loads a module from the same
// pinned Git workspace, as an engine running a check that another engine ran
// at the same commit does: it gets
// that engine's answers to whether paths exist, for a path the workspace
// doesn't have as for one it has, and never evaluates the workspace's sparse
// tree or reads any of its content.
func TestModuleLoadingOnAnEngineServedAnothersAnswers(t *testing.T) {
	t.Parallel()
	salt := transferTestSalt(t)
	entries := []sparseTreeTestEntry{
		{'f', "100644", strings.Repeat("1", 40), "dagger.toml", "[modules.mod]\nsource = \"mod\"\n"},
		{'f', "100644", strings.Repeat("2", 40), "mod/dagger.json", `{"name": "mod"}`},
		{'a', "100644", strings.Repeat("4", 40), "mod/big.bin", "only in the full tree"},
	}
	probe := func(t *testing.T, fs *core.ModuleSourceFS, ctx context.Context) {
		t.Helper()
		_, exists, err := fs.Exists(ctx, sparseTreeTestAbsentDep)
		require.NoError(t, err)
		require.False(t, exists, "the workspace has no such path")
		_, exists, err = fs.Exists(ctx, "dagger.json")
		require.NoError(t, err)
		require.True(t, exists, "the module's config")
	}

	a := newTransferTestEngine(t, salt)
	sparseTreeTestFixture(t, a, entries)
	a1 := a.session(t, "a1")
	sparseA, _ := sparseTreeTestTrees(t, a, a1)
	require.NoError(t, a.cache.Evaluate(a1, sparseA.Root))
	require.NoError(t, a.cache.Evaluate(a1, sparseA.ListsDir))
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer provider.Shutdown(context.WithoutCancel(a1))
	traced, span := provider.Tracer("module-loading").Start(a1, "probe")
	probe(t, sparseTreeTestModuleFS(sparseTreeTestWorkspace(t, a, a1, "a1", nil)), traced)
	span.End()

	// What A's session kept, as a set carries a check's calls to the next
	// engine: every result its probe made or hit.
	var roots []dagql.AnyResult
	var releases []func(context.Context) error
	defer func() {
		for _, release := range releases {
			require.NoError(t, release(context.WithoutCancel(a1)))
		}
	}()
	seen := map[uint64]bool{}
	for _, ended := range recorder.Ended() {
		for _, attr := range ended.Attributes() {
			if string(attr.Key) != "dagger.io/cache.result.id" {
				continue
			}
			var id uint64
			_, err := fmt.Sscan(strings.Trim(attr.Value.String(), `"`), &id)
			require.NoError(t, err)
			if seen[id] {
				continue
			}
			seen[id] = true
			res, release, err := a.cache.HoldEntry(a1, id)
			if err != nil {
				// An entry with no value of its own, which no set carries.
				continue
			}
			releases = append(releases, release)
			roots = append(roots, res)
		}
	}
	require.NotEmpty(t, roots, "A's probe made results")

	b := newTransferTestEngine(t, salt)
	sparseTreeTestFixtureOn(t, b, entries, false)
	selection := dagql.ValueSelection{Roots: roots, Outputs: sparseTreeTestOutputs(sparseA)}
	require.NoError(t, a.cache.WithExportedValues(a1, selection, config.RefConfig{Compression: compression.New(compression.Uncompressed)}, func(_ context.Context, exported *dagql.ExportedValues) error {
		serving := serveSparseTree(t, b, exported)
		b1 := b.session(t, "b1")
		_, err := b.cache.MergeValues(b1, dagql.CloudCacheID, protocoltest.Download(exported.Bundle))
		require.NoError(t, err)

		probe(t, sparseTreeTestModuleFS(sparseTreeTestWorkspace(t, b, b1, "b1", nil)), b1)
		sparse, _ := sparseTreeTestTrees(t, b, b1)
		require.Zero(t, serving.Tree.Reads.Load(), "no file of the sparse tree is read")
		require.Zero(t, serving.Lists.Reads.Load(), "nor its lists")
		require.True(t, dagql.HasPendingLazyComputation(sparse.Root), "the sparse tree is never evaluated")
		require.True(t, dagql.HasPendingLazyComputation(sparse.ListsDir), "nor are its lists")
		return nil
	}))
}

// A fresh engine that was served a Git workspace's record loads the workspace as
// a session does: it selects the sparse tree's two directories, which are its
// record's, and the load asks for the lists in the background. The workspace's
// reads then carry the digests of the files they select, the same ones the
// engine that made the record gave them, though that engine's files of the
// commit are not here and are never fetched: a file, a filtered directory and a
// subdirectory that filters nothing. Before the lists are held a read has no
// digest, and runs as it would without one.
func TestAFreshEngineNamesAWorkspacesReadsByItsListsAlone(t *testing.T) {
	t.Parallel()
	entries := []sparseTreeTestEntry{
		{'f', "100644", strings.Repeat("1", 40), "dagger.toml", "[modules.mod]\nsource = \"mod\"\n"},
		{'f', "100644", strings.Repeat("2", 40), "mod/dagger.json", `{"name": "mod"}`},
		{'f', "100644", strings.Repeat("3", 40), "mod/main.go", "package main\n"},
		{'f', "100644", strings.Repeat("4", 40), "mod/sub/x.txt", "x\n"},
		{'a', "100644", strings.Repeat("5", 40), "mod/big.bin", "only in the full tree"},
		{'a', "100644", strings.Repeat("6", 40), "outside/z.txt", "only in the full tree"},
	}
	reads := []struct {
		name string
		key  func(context.Context, dagql.ObjectResult[*core.Workspace], *dagql.CallRequest) error
		// named by the repository too, as a read that can be left unread is
		perRepository bool
	}{
		{name: "a file", key: func(ctx context.Context, ws dagql.ObjectResult[*core.Workspace], req *dagql.CallRequest) error {
			return workspaceFileReadCacheKey(ctx, ws, workspaceFileArgs{Path: "mod/dagger.json"}, req)
		}},
		{name: "a filtered directory", perRepository: true, key: func(ctx context.Context, ws dagql.ObjectResult[*core.Workspace], req *dagql.CallRequest) error {
			return workspaceDirectoryReadCacheKey(ctx, ws, workspaceDirectoryArgs{Path: "mod", CopyFilter: core.CopyFilter{Include: []string{"dagger.json"}}}, req)
		}},
		{name: "an unfiltered subdirectory", key: func(ctx context.Context, ws dagql.ObjectResult[*core.Workspace], req *dagql.CallRequest) error {
			return workspaceDirectoryReadCacheKey(ctx, ws, workspaceDirectoryArgs{Path: "mod/sub"}, req)
		}},
	}
	// manifestOf is the digest a read of ws is named by, as its call is keyed.
	manifestOf := func(t *testing.T, ctx context.Context, ws dagql.ObjectResult[*core.Workspace], key func(context.Context, dagql.ObjectResult[*core.Workspace], *dagql.CallRequest) error) (digest.Digest, bool) {
		t.Helper()
		req := &dagql.CallRequest{ResultCall: &dagql.ResultCall{}}
		require.NoError(t, key(ctx, ws, req))
		for _, extra := range req.ExtraDigests {
			if extra.Label == call.ExtraDigestLabelManifest {
				return extra.Digest, true
			}
		}
		return "", false
	}

	salt := transferTestSalt(t)
	a := newTransferTestEngine(t, salt)
	sparseTreeTestFixture(t, a, entries)
	a1 := a.session(t, "a1")
	sparseA, fullA := sparseTreeTestTrees(t, a, a1)
	require.NoError(t, a.cache.Evaluate(a1, sparseA.Root))
	require.NoError(t, a.cache.Evaluate(a1, sparseA.ListsDir))
	const repository = "https://example.com/repo.git"
	wsA := sparseTreeTestWorkspaceOf(t, a, a1, "a1", sparseA, fullA, sparseTreeTestOpenedAt(t, a, a1, repository))
	want := make([]digest.Digest, len(reads))
	for i, read := range reads {
		var ok bool
		want[i], ok = manifestOf(t, a1, wsA, read.key)
		require.True(t, ok, "the engine that made the tree names %s by its files", read.name)
	}
	require.Len(t, map[digest.Digest]bool{want[0]: true, want[1]: true, want[2]: true}, 3, "the three reads are named apart")

	// Another repository with the same files.
	elsewhere := sparseTreeTestWorkspaceOf(t, a, a1, "elsewhere", sparseA, fullA, sparseTreeTestOpenedAt(t, a, a1, "https://example.com/other.git"))
	for i, read := range reads {
		got, ok := manifestOf(t, a1, elsewhere, read.key)
		require.True(t, ok, "%s of another repository is named by its files", read.name)
		if read.perRepository {
			require.NotEqual(t, want[i], got, "%s of another repository is not found by this one's", read.name)
		} else {
			require.Equal(t, want[i], got, "%s of another repository is found by its files", read.name)
		}
	}

	// What A's session kept of the tree's directories: the record B is served.
	var covers dagql.AnyResult
	require.NoError(t, a.dag.Select(a1, sparseA.ListsDir, &covers, dagql.Selector{Field: "__gitSparseCovers", Args: []dagql.NamedInput{{Name: "path", Value: dagql.NewString("dagger.toml")}}}))
	var exists dagql.AnyResult
	require.NoError(t, a.dag.Select(a1, sparseA.Root, &exists, dagql.Selector{Field: "exists", Args: []dagql.NamedInput{{Name: "path", Value: dagql.NewString("dagger.toml")}}}))

	b := newTransferTestEngine(t, salt)
	sparseTreeTestFixtureOn(t, b, entries, false)
	selection := dagql.ValueSelection{Roots: []dagql.AnyResult{covers, exists}, Outputs: sparseTreeTestOutputs(sparseA)}
	require.NoError(t, a.cache.WithExportedValues(a1, selection, config.RefConfig{Compression: compression.New(compression.Uncompressed)}, func(_ context.Context, exported *dagql.ExportedValues) error {
		serving := serveSparseTree(t, b, exported)
		b1 := b.session(t, "b1")
		_, err := b.cache.MergeValues(b1, dagql.CloudCacheID, protocoltest.Download(exported.Bundle))
		require.NoError(t, err)

		// The session loads the workspace: its trees are the record's, and the
		// lists are asked for.
		sparse, full := sparseTreeTestTrees(t, b, b1)
		wsB := sparseTreeTestWorkspaceOf(t, b, b1, "b1", sparse, full, sparseTreeTestOpenedAt(t, b, b1, repository))
		for _, read := range reads {
			_, ok := manifestOf(t, b1, wsB, read.key)
			require.False(t, ok, "%s has no digest before the lists are held, and runs as it does without one", read.name)
		}
		require.Zero(t, serving.Lists.Reads.Load(), "naming a read does not fetch the lists")
		sparse.DemandLists(b1, b.dag)
		held := func() bool {
			_, held := sparse.ListsDir.Self().Snapshot.Peek()
			return held
		}
		require.Eventually(t, held, 30*time.Second, 5*time.Millisecond, "the lists are fetched in the background")

		for i, read := range reads {
			got, ok := manifestOf(t, b1, wsB, read.key)
			require.True(t, ok, "%s is named by its files once the lists are held", read.name)
			require.Equal(t, want[i], got, "%s has the digest the engine that made the tree gave it", read.name)
			t.Logf("%s: %s", read.name, got)
		}
		require.Positive(t, serving.Lists.Reads.Load(), "the lists came from the record's content")
		require.Zero(t, serving.Tree.Reads.Load(), "no file of the sparse tree was read")
		_, rootHeld := sparse.Root.Self().Snapshot.Peek()
		require.False(t, rootHeld, "and the tree is not held")
		return nil
	}))
}

// Where the commit's tree alone doesn't answer for a path, module loading asks
// as it did: a path only the full checkout has is looked up there, as
// detection looks it up; a path under something mounted on the workspace is
// the mount's; and a workspace that is a client's host directory is read
// through the workspace, per client, never asked of a tree.
func TestModuleLoadingAsksWhatAnswersForAPath(t *testing.T) {
	t.Parallel()
	e := newTransferTestEngine(t, transferTestSalt(t))
	sparseTreeTestFixture(t, e, []sparseTreeTestEntry{
		{'f', "100644", strings.Repeat("1", 40), "dagger.toml", "[modules.mod]\nsource = \"mod\"\n"},
		{'f', "100644", strings.Repeat("2", 40), "mod/dagger.json", `{"name": "mod"}`},
		{'a', "100644", strings.Repeat("4", 40), "mod/big.bin", "only in the full tree"},
	})

	t.Run("a path only the full tree has", func(t *testing.T) {
		ctx := e.session(t, "uncovered")
		fs := sparseTreeTestModuleFS(sparseTreeTestWorkspace(t, e, ctx, "uncovered", nil))
		_, exists, err := fs.Exists(ctx, "big.bin")
		require.NoError(t, err)
		require.True(t, exists, "the full tree has it")
	})

	t.Run("a commit with a submodule", func(t *testing.T) {
		// The sparse tree answers for no path of a commit with a submodule,
		// whose files its list can't name: the full tree answers for all.
		sub := newTransferTestEngine(t, transferTestSalt(t))
		sparseTreeTestFixture(t, sub, []sparseTreeTestEntry{
			{'g', "160000", strings.Repeat("8", 40), "mod/vendor", ""},
		})
		ctx := sub.session(t, "submodule")
		fs := sparseTreeTestModuleFS(sparseTreeTestWorkspace(t, sub, ctx, "submodule", nil))
		_, exists, err := fs.Exists(ctx, "vendor")
		require.NoError(t, err)
		require.True(t, exists, "the full tree has the submodule")
		_, exists, err = fs.Exists(ctx, sparseTreeTestAbsentDep)
		require.NoError(t, err)
		require.False(t, exists, "nor does the full tree have this")
	})

	t.Run("a path under a mount", func(t *testing.T) {
		ctx := e.session(t, "mounted")
		var mounts dagql.ObjectResult[*core.Directory]
		require.NoError(t, e.dag.Select(ctx, e.dag.Root(), &mounts,
			dagql.Selector{Field: "directory"},
			dagql.Selector{Field: "withNewFile", Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.NewString("mod/vendored/dagger.json")},
				{Name: "contents", Value: dagql.NewString(`{"name": "vendored"}`)},
			}}))
		fs := sparseTreeTestModuleFS(sparseTreeTestWorkspace(t, e, ctx, "mounted", func(ws *core.Workspace) *core.Workspace {
			return ws.WithMounted(mounts, "mod/vendored")
		}))
		_, exists, err := fs.Exists(ctx, "vendored/dagger.json")
		require.NoError(t, err)
		require.True(t, exists, "the mount has it, though the commit doesn't")
	})

	t.Run("a client's host directory", func(t *testing.T) {
		ctx := e.session(t, "host")
		recorder := tracetest.NewSpanRecorder()
		provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
		defer provider.Shutdown(context.WithoutCancel(ctx))
		traced, span := provider.Tracer("module-loading").Start(ctx, "probe")
		ws := &core.Workspace{}
		ws.SetHostPath("/work")
		ws.SetSource(core.NewWorkspaceSourceClientLocal("/work"))
		res := objectResult(t, e.dag, "host-workspace", ws)
		attached, err := e.cache.AttachResult(ctx, "host-session", e.dag, res)
		require.NoError(t, err)
		// This engine has no client host to read, so the read fails: what
		// matters is what the probe asked.
		_, _, _ = sparseTreeTestModuleFS(attached.(dagql.ObjectResult[*core.Workspace])).Exists(traced, sparseTreeTestAbsentDep)
		span.End()
		calls := map[string]int{}
		for _, ended := range recorder.Ended() {
			calls[ended.Name()]++
		}
		require.Positive(t, calls["Workspace.directory"], "the probe reads through the workspace: %v", calls)
		require.Zero(t, calls["Directory.__gitSparseCovers"], "and asks no tree: %v", calls)
	})
}
