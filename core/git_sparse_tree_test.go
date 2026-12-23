package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
	"github.com/dagger/dagger/util/gitutil"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

// sparseManifestTestServer is the query's route to the dagql server, which is
// the only one a workspace load has: its context carries no server of its own.
type sparseManifestTestServer struct {
	queryServer
	srv *dagql.Server
}

type queryServer = Server

func (s *sparseManifestTestServer) Server(context.Context) (*dagql.Server, error) {
	return s.srv, nil
}

// TestGitSparseTreeManifestOfAMergedRecord reads the manifest of a sparse tree
// this engine holds only as another engine's record, as a question about it
// that misses does when loading a workspace asks it: from a context with no
// dagql server. Failing here leaves the workspace reading its full checkout,
// whatever the sparse tree holds.
func TestGitSparseTreeManifestOfAMergedRecord(t *testing.T) {
	aStore, bStore := testutil.NewStore(t), testutil.NewStore(t)
	actx, a, asrv := transferCache(t, aStore, filepath.Join(t.TempDir(), "a.db"), "a")
	bctx, b, bsrv := transferCache(t, bStore, filepath.Join(t.TempDir(), "b.db"), "b")

	ref, _ := aStore.Build(t, nil, gitSparseManifestFile, "fdagger.toml\x00agone.txt\x00")
	original := attachTransferObject(t, actx, a, asrv, "a", "sparseTree", partTestDirectory(ref, "/"+gitSparseTreeDir))
	require.NoError(t, a.Evaluate(actx, original))

	require.NoError(t, a.WithExportedValues(actx, dagql.ValueSelection{
		Roots:   []dagql.AnyResult{original},
		Outputs: []dagql.SelectedValueOutput{{Result: original, Address: dagql.PersistedPartAddress{Part: "snapshot"}}},
	}, config.RefConfig{Compression: compression.New(compression.Uncompressed)}, func(_ context.Context, exported *dagql.ExportedValues) error {
		require.Len(t, exported.Chains.Entries, 1)
		b.SetPartContentSource(partTestContentSource{&testutil.Provider{InfoReaderProvider: exported.Chains.Entries[0].Provider}})
		reply, err := b.MergeValues(bctx, dagql.CloudCacheID, exported.Bundle)
		require.NoError(t, err)
		imported := reply.Imported()
		loaded, err := b.LoadResultByResultID(bctx, "", bsrv, imported[0].ResultID)
		require.NoError(t, err)

		query, err := CurrentQuery(bctx)
		require.NoError(t, err)
		ctx := ContextWithQuery(dagql.ContextWithServer(bctx, nil), &Query{
			Server: &sparseManifestTestServer{queryServer: query.Server, srv: bsrv},
		})
		root := loaded.(dagql.ObjectResult[*Directory])

		covered, err := GitSparseTreeCovers(ctx, root, "dagger.toml")
		require.NoError(t, err)
		require.True(t, covered)
		covered, err = GitSparseTreeCovers(ctx, root, "gone.txt")
		require.NoError(t, err)
		require.False(t, covered)
		return nil
	}))
}

// withMergedGitWorkspace merges a Git workspace's record, with its sparse tree,
// from one cache into another, and passes use the workspace as the receiving
// engine loads it. Its sparse tree's content comes through the provider
// wrapProvider makes.
func withMergedGitWorkspace(
	t *testing.T,
	wrapProvider func(content.InfoReaderProvider) content.InfoReaderProvider,
	use func(ctx context.Context, bStore *testutil.Store, cache *dagql.Cache, srv *dagql.Server, ws *Workspace),
) {
	t.Helper()
	aStore, bStore := testutil.NewStore(t), testutil.NewStore(t)
	actx, a, asrv := transferCache(t, aStore, filepath.Join(t.TempDir(), "a.db"), "a")
	bctx, b, bsrv := transferCache(t, bStore, filepath.Join(t.TempDir(), "b.db"), "b")
	for _, srv := range []*dagql.Server{asrv, bsrv} {
		srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*GitRepository]{}))
		srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*GitRef]{}))
		srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Workspace]{}))
	}

	url, err := gitutil.ParseURL("https://example.com/repo.git")
	require.NoError(t, err)
	remote := &RemoteGitRepository{URL: url, Platform: Platform{OS: "linux", Architecture: "amd64"}}
	repo := attachTransferObject(t, actx, a, asrv, "a", "repo", &GitRepository{Backend: remote, Remote: &gitutil.Remote{}})
	gitRef := &gitutil.Ref{SHA: strings.Repeat("a", 40)}
	ref := attachTransferObject(t, actx, a, asrv, "a", "ref", &GitRef{Repo: repo, Ref: gitRef, Backend: &RemoteGitRef{Ref: gitRef, repo: remote}})

	snapshot, _ := aStore.Build(t, nil, gitSparseManifestFile, "fdagger.toml\x00agone.txt\x00")
	root := attachTransferObject(t, actx, a, asrv, "a", "sparseTree", partTestDirectory(snapshot, "/"+gitSparseTreeDir))
	require.NoError(t, a.Evaluate(actx, root))

	ws := &Workspace{Address: "https://example.com/repo.git", Cwd: "."}
	ws.SetSource(&WorkspaceSourceGitRef{Ref: ref.Result, Sparse: &GitSparseTree{Root: root}})
	original := attachTransferObject(t, actx, a, asrv, "a", "workspace", ws)

	require.NoError(t, a.WithExportedValues(actx, dagql.ValueSelection{
		Roots:   []dagql.AnyResult{original},
		Outputs: []dagql.SelectedValueOutput{{Result: root, Address: dagql.PersistedPartAddress{Part: "snapshot"}}},
	}, config.RefConfig{Compression: compression.New(compression.Uncompressed)}, func(_ context.Context, exported *dagql.ExportedValues) error {
		require.Len(t, exported.Chains.Entries, 1)
		b.SetPartContentSource(partTestContentSource{wrapProvider(exported.Chains.Entries[0].Provider)})
		reply, err := b.MergeValues(bctx, dagql.CloudCacheID, exported.Bundle)
		require.NoError(t, err)
		imported := reply.Imported()
		loaded, err := b.LoadResultByResultID(bctx, "", bsrv, imported[0].ResultID)
		require.NoError(t, err)
		use(bctx, bStore, b, bsrv, loaded.(dagql.ObjectResult[*Workspace]).Self())
		return nil
	}))
}

// TestGitWorkspaceKeepsItsSparseTreeInAMergedRecord merges a Git workspace's
// record between two caches. An engine can use such a record in place of the
// workspace it loaded, since the two have one identity. Without its sparse
// tree, the workspace reads its config from the full tree, which checks the
// whole repository out.
func TestGitWorkspaceKeepsItsSparseTreeInAMergedRecord(t *testing.T) {
	withMergedGitWorkspace(t, func(provider content.InfoReaderProvider) content.InfoReaderProvider {
		return provider
	}, func(ctx context.Context, _ *testutil.Store, _ *dagql.Cache, _ *dagql.Server, ws *Workspace) {
		sparse, ok := ws.GitSparseTree()
		require.True(t, ok, "a merged Git workspace must keep its sparse tree")
		covered, err := GitSparseTreeCovers(ctx, sparse.Root, "dagger.toml")
		require.NoError(t, err)
		require.True(t, covered)
		covered, err = GitSparseTreeCovers(ctx, sparse.Root, "gone.txt")
		require.NoError(t, err)
		require.False(t, covered)
	})
}

// TestGitWorkspaceReadsFullTreeWithoutSparseContent checks a merged workspace
// whose sparse tree's content can't be had: its reads must come from the full
// tree, with its files, and not fail. The record promises content the engine
// doesn't hold yet, so this is where a merged sparse tree can let a read down.
func TestGitWorkspaceReadsFullTreeWithoutSparseContent(t *testing.T) {
	withMergedGitWorkspace(t, func(provider content.InfoReaderProvider) content.InfoReaderProvider {
		return &testutil.Provider{
			InfoReaderProvider: provider,
			BeforeRead: func(context.Context, ocispec.Descriptor) error {
				return errPartInjectedProvider
			},
		}
	}, func(ctx context.Context, bStore *testutil.Store, cache *dagql.Cache, srv *dagql.Server, ws *Workspace) {
		sparse, ok := ws.GitSparseTree()
		require.True(t, ok, "a merged Git workspace must keep its sparse tree")
		installGitSparseTreeQuestions(srv)

		fullRef, _ := bStore.Build(t, nil, "dagger.toml", "from the full tree")
		full := attachTransferObject(t, ctx, cache, srv, "b", "fullTree", partTestDirectory(fullRef, "/"))
		fs := &GitSparseTreeFS{Sparse: sparse, Full: full}

		// Twice: a failure must keep sending reads to the full tree, not only
		// the first one.
		for range 2 {
			dir, onSparse := fs.dirFor(ctx, "dagger.toml")
			require.False(t, onSparse)
			require.Same(t, full.Self(), dir.Self())
			dir, onSparse = fs.dirFor(ctx, "gone.txt")
			require.False(t, onSparse)
			require.Same(t, full.Self(), dir.Self())
			require.NoError(t, MountRef(ctx, fullRef, func(root string, _ *mount.Mount) error {
				got, err := os.ReadFile(filepath.Join(root, "dagger.toml"))
				require.NoError(t, err)
				require.Equal(t, "from the full tree", string(got))
				return nil
			}, mountRefAsReadOnly))

			// A filtered read's route: it reads the full tree on this error.
			_, err := sparse.ReadSource(ctx, ".", CopyFilter{Include: []string{"dagger.toml"}})
			require.ErrorIs(t, err, errPartInjectedProvider)
		}
	})
}

// installGitSparseTreeQuestions installs the sparse tree's question as
// core/schema declares it (gitSchema.sparseTreeFields), which this package
// can't import.
func installGitSparseTreeQuestions(srv *dagql.Server) {
	dagql.Fields[*Directory]{
		dagql.NodeFunc("__gitSparseCovers", func(ctx context.Context, parent dagql.ObjectResult[*Directory], args struct{ Path string }) (dagql.Boolean, error) {
			covered, err := GitSparseTreeCovers(ctx, parent, args.Path)
			return dagql.NewBoolean(covered), err
		}).IsPersistable(),
	}.Install(srv)
}

// TestGitSparseReadSource checks where each read of a Git workspace's tree
// comes from, given which of the commit's paths a sparse tree holds.
func TestGitSparseReadSource(t *testing.T) {
	manifest := func(entries ...string) *gitSparseManifest {
		return parseGitSparseManifest([]byte(strings.Join(entries, "\x00") + "\x00"))
	}
	// The plan held the module, but not the root module's files, as a
	// workspace whose modules build from them has it.
	planned := manifest(
		"f.gitignore",
		"fgo.mod",
		"autil/a.go",
		"autil/b.go",
		"fmod/dagger.json",
		"fmod/main.go",
		"amod/big.bin",
		"fmod/sub/.gitignore",
		"fmod/sub/x.txt",
		"fmod/sub/y.txt",
		"lmod/link",
		"aoutside/.gitignore",
		"aoutside/z.txt",
	)
	for _, tc := range []struct {
		name   string
		m      *gitSparseManifest
		dir    string
		filter CopyFilter
		want   GitSparseReadSource
	}{
		{"what the plan holds", planned, "mod", CopyFilter{Include: []string{"dagger.json", "main.go"}}, GitSparseReadPlanned},
		{"what the plan holds, with gitignore", planned, "mod", CopyFilter{Include: []string{"main.go"}, Gitignore: true}, GitSparseReadPlanned},
		{"files the plan missed", planned, "", CopyFilter{Include: []string{"go.mod", "util/*.go"}}, GitSparseReadOwn},
		{"files the plan missed, with gitignore", planned, "", CopyFilter{Include: []string{"go.mod", "util/*.go"}, Gitignore: true}, GitSparseReadOwn},
		{"ignore files below the read the plan missed", planned, "", CopyFilter{Include: []string{"go.mod"}, Gitignore: true}, GitSparseReadOwn},
		{"ignore files beside the read the plan missed don't count", planned, "mod", CopyFilter{Include: []string{"main.go"}, Gitignore: true}, GitSparseReadPlanned},
		{"everything in a directory the plan holds", planned, "mod/sub", CopyFilter{Exclude: []string{"**/.git"}, Gitignore: true}, GitSparseReadPlanned},
		{"every file of a directory the plan holds", planned, "mod/sub", CopyFilter{Include: []string{"**"}}, GitSparseReadPlanned},
		{"everything in a directory the plan missed", planned, "outside", CopyFilter{Include: []string{"**"}}, GitSparseReadOwn},
		{"everything in a directory the plan missed, with gitignore", planned, "outside", CopyFilter{Exclude: []string{"**/.git"}, Gitignore: true}, GitSparseReadOwn},
		{"everything in a directory with a symlink out of it", manifest("fapp/main.go", "lapp/outward", "foutside/x.txt"), "app", CopyFilter{Exclude: []string{"**/.git"}, Gitignore: true}, GitSparseReadPlanned},
		{"everything in the repository the plan holds", manifest("fapp/main.go", "lapp/outward", "foutside/x.txt"), "", CopyFilter{Exclude: []string{"**/.git"}}, GitSparseReadPlanned},
		{"everything in the repository the plan missed", planned, "", CopyFilter{Exclude: []string{"**/.git"}}, GitSparseReadOwn},
		{"through a symlink", planned, "mod/link", CopyFilter{Include: []string{"x"}}, GitSparseReadFull},
		{"a path the commit doesn't have", planned, "no/such/dir", CopyFilter{Include: []string{"x"}}, GitSparseReadPlanned},
		{"a tree from before sparse trees held ignore files", manifest("a.gitignore", "fmod/dagger.json", "fmod/main.go"), "mod", CopyFilter{Include: []string{"main.go"}, Gitignore: true}, GitSparseReadOwn},
		{"an ignore file that's a symlink", manifest("l.gitignore", "fmod/dagger.json", "fmod/main.go"), "mod", CopyFilter{Include: []string{"main.go"}, Gitignore: true}, GitSparseReadFull},
		{"submodules", manifest("gvendor/sub"), "", CopyFilter{Include: []string{"vendor/sub/x"}}, GitSparseReadFull},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.m.readSource(tc.dir, tc.filter)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// TestGitSparseReadFiles checks what identifies a read that gets a sparse tree
// of its own: its files with their modes and object IDs, the attribute files
// that apply to them, the ignore files a gitignore filter reads, and the
// directories it holds. Anything that can change the read's result must be in
// it, or a later commit could reuse an earlier commit's files.
func TestGitSparseReadFiles(t *testing.T) {
	var objects, manifest strings.Builder
	for _, e := range []struct{ mode, oid, path string }{
		{"100644", "a0", ".gitattributes"},
		{"100644", "a1", "data/.gitattributes"},
		{"100644", "a2", "other/.gitattributes"},
		{"100644", "i0", ".gitignore"},
		{"100644", "i1", "data/sub/.gitignore"},
		{"100644", "i2", "other/.gitignore"},
		{"100755", "f0", "data/run.sh"},
		{"100644", "f1", "data/sub/keep.txt"},
		{"100644", "f2", "other/x.txt"},
	} {
		objects.WriteString(e.mode + " " + e.oid + " " + e.path + "\x00")
		manifest.WriteString("a" + e.path + "\x00")
	}
	m := parseGitSparseManifest([]byte(manifest.String()))
	m.objects = parseGitSparseObjects([]byte(objects.String()))

	got, err := m.readFiles("data", CopyFilter{Include: []string{"run.sh", "sub/*.txt"}})
	require.NoError(t, err)
	require.Equal(t, []string{
		"100644 a0 .gitattributes",
		"100644 a1 data/.gitattributes",
		"100644 f1 data/sub/keep.txt",
		"100755 f0 data/run.sh",
	}, got.Files)
	require.Equal(t, []string{"data", "data/sub"}, got.Dirs)

	// Everything in a directory is the same list, with every file it holds.
	got, err = m.readFiles("data", CopyFilter{Exclude: []string{"**/.git"}, Gitignore: true})
	require.NoError(t, err)
	require.Equal(t, []string{
		"100644 a0 .gitattributes",
		"100644 a1 data/.gitattributes",
		"100644 f1 data/sub/keep.txt",
		"100644 i0 .gitignore",
		"100644 i1 data/sub/.gitignore",
		"100755 f0 data/run.sh",
	}, got.Files)
	require.Equal(t, []string{"data", "data/sub"}, got.Dirs)

	got, err = m.readFiles("data", CopyFilter{Include: []string{"run.sh"}, Gitignore: true})
	require.NoError(t, err)
	require.Equal(t, []string{
		"100644 a0 .gitattributes",
		"100644 a1 data/.gitattributes",
		"100644 i0 .gitignore",
		"100644 i1 data/sub/.gitignore",
		"100755 f0 data/run.sh",
	}, got.Files)
}

// TestFetchPooled checks that a reader fetching for the readers waiting with
// it isn't failed by their objects: a pooled fetch that fails is retried with
// the reader's own objects, and with none when the mirror holds them all.
func TestFetchPooled(t *testing.T) {
	const gone = "gone"
	for _, tc := range []struct {
		name    string
		have    []string
		own     []string
		pooled  []string
		wantErr bool
		fetched [][]string
	}{
		{"own present, a pooled object gone", []string{"a"}, []string{"a"}, []string{gone}, false, [][]string{{gone}}},
		{"own missing, a pooled object gone", nil, []string{"a"}, []string{gone}, false, [][]string{{"a", gone}, {"a"}}},
		{"own gone", nil, []string{gone}, nil, true, [][]string{{gone}, {gone}}},
		{"all fetched in one request", nil, []string{"a"}, []string{"b"}, false, [][]string{{"a", "b"}}},
		{"nothing missing", []string{"a", "b"}, []string{"a"}, []string{"b"}, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			have := map[string]bool{}
			for _, oid := range tc.have {
				have[oid] = true
			}
			var fetched [][]string
			err := fetchPooled(tc.own, tc.pooled,
				func(oids []string) ([]string, error) {
					var missing []string
					for _, oid := range oids {
						if !have[oid] {
							missing = append(missing, oid)
						}
					}
					slices.Sort(missing)
					return slices.Compact(missing), nil
				},
				func(oids []string) error {
					fetched = append(fetched, oids)
					if slices.Contains(oids, gone) {
						return errors.New("remote: object " + gone + " not found")
					}
					for _, oid := range oids {
						have[oid] = true
					}
					return nil
				})
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.fetched, fetched)
		})
	}
}

// gitSparseTestPartialMirror is a blobless mirror of a one-commit source
// holding the commit's trees and only the contents of held, as a sparse tree
// leaves the engine's mirror. It returns the mirror, the commit and each
// path's object ID.
func gitSparseTestPartialMirror(t *testing.T, held ...string) (mirror, sha string, oids map[string]string) {
	t.Helper()
	source := t.TempDir()
	gitMirrorTestRun(t, source, "init", "--quiet", "--initial-branch=main")
	for _, p := range []string{"held.txt", "missing.txt", "dir/also-missing.txt"} {
		require.NoError(t, os.MkdirAll(filepath.Join(source, filepath.Dir(p)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(source, p), []byte("contents of "+p+"\n"), 0o644))
	}
	gitMirrorTestRun(t, source, "add", "-A")
	gitMirrorTestRun(t, source, "-c", "user.name=Dagger", "-c", "user.email=dagger@localhost", "commit", "--quiet", "-m", "base")
	gitMirrorTestRun(t, source, "config", "uploadpack.allowFilter", "true")
	gitMirrorTestRun(t, source, "config", "uploadpack.allowAnySHA1InWant", "true")
	sha = gitMirrorTestRun(t, source, "rev-parse", "HEAD")
	oids = map[string]string{}
	for _, p := range []string{"held.txt", "missing.txt", "dir/also-missing.txt"} {
		oids[p] = gitMirrorTestRun(t, source, "rev-parse", "HEAD:"+p)
	}

	mirror = t.TempDir()
	gitMirrorTestRun(t, mirror, "init", "--bare", "--quiet")
	gitMirrorTestRun(t, mirror, "remote", "add", "origin", "file://"+source)
	gitMirrorTestRun(t, mirror, "config", "extensions.partialClone", "origin")
	gitMirrorTestRun(t, mirror, "config", "remote.origin.promisor", "true")
	gitMirrorTestRun(t, mirror, "config", "remote.origin.partialCloneFilter", "blob:none")
	gitMirrorTestRun(t, mirror, "fetch", "--quiet", "--filter=blob:none", "--depth=1", "origin", sha)
	for _, p := range held {
		gitMirrorTestRun(t, mirror, "-c", "fetch.negotiationAlgorithm=noop", "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--filter=blob:none", "origin", oids[p])
	}
	return mirror, sha, oids
}

// TestGitTreeFilesAsksOnlyAboutTheObjectsItFetches asserts that reading a
// commit's tree in a blobless mirror lists the tree and asks the mirror about
// the contents a fetch would take, and no more: not every object of the
// commit, which on an empty mirror is all of them. What it would fetch is
// exactly the contents the mirror lacks.
func TestGitTreeFilesAsksOnlyAboutTheObjectsItFetches(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	mirror, sha, oids := gitSparseTestPartialMirror(t, "held.txt")

	type run struct {
		args  []string
		stdin string
	}
	var runs []run
	git := gitutil.NewEngineGitCLI(gitutil.WithGitDir(mirror), gitutil.WithEnv("GIT_NO_LAZY_FETCH=1"),
		gitutil.WithExec(func(_ context.Context, cmd *exec.Cmd) error {
			r := run{args: slices.Clone(cmd.Args)}
			if cmd.Stdin != nil {
				in, err := io.ReadAll(cmd.Stdin)
				if err != nil {
					return err
				}
				r.stdin = string(in)
				cmd.Stdin = strings.NewReader(r.stdin)
			}
			runs = append(runs, r)
			return cmd.Run()
		}))
	commands := func() []string {
		var out []string
		for _, r := range runs {
			out = append(out, strings.Join(r.args[1:], " "))
		}
		return out
	}

	files, err := LoadGitTreeFiles(ctx, &RemoteGitRepository{URL: &gitutil.GitURL{Scheme: "file", Path: mirror}}, git, sha)
	require.NoError(t, err)
	require.True(t, files.Has("dir/also-missing.txt"))
	for _, c := range commands() {
		require.NotContains(t, c, "rev-list", "reading the tree must not walk the commit's objects")
	}

	// Contents the mirror holds need nothing fetched, and only they are asked about.
	runs = nil
	require.NoError(t, files.Fetch(ctx, []string{"held.txt", "no/such/path"}))
	require.Len(t, runs, 1, "commands run: %v", commands())
	require.Contains(t, strings.Join(runs[0].args, " "), "cat-file --batch-check")
	require.Equal(t, oids["held.txt"]+"\n", runs[0].stdin)

	// What a fetch of all three would take is the two the mirror lacks.
	lacking, err := gitMissingObjects(ctx, git, []string{oids["held.txt"], oids["missing.txt"], oids["dir/also-missing.txt"]})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{oids["missing.txt"], oids["dir/also-missing.txt"]}, lacking)
}

// TestGitSparseDirs asserts the plan of a sparse tree's directories: every
// directory of the tree, each once, each after its parent.
func TestGitSparseDirs(t *testing.T) {
	t.Parallel()
	paths := []string{
		"top.txt",
		"a/one.txt",
		"a/two.txt",
		"a/b/c/deep.txt",
		"a/b/c/deeper.txt",
		"a.b/file.txt",
		"a-b/file.txt",
		"x/y/z/link",
		".github/workflows/ci.yml",
	}
	dirs := gitSparseDirs(paths)
	require.ElementsMatch(t, []string{".github", ".github/workflows", "a", "a/b", "a/b/c", "a.b", "a-b", "x", "x/y", "x/y/z"}, dirs)
	seen := map[string]int{}
	for i, d := range dirs {
		_, dup := seen[d]
		require.False(t, dup, "directory %q planned twice", d)
		seen[d] = i
	}
	for _, d := range dirs {
		if parent := path.Dir(d); parent != "." {
			require.Less(t, seen[parent], seen[d], "%q planned before its parent %q", d, parent)
		}
	}
	require.Empty(t, gitSparseDirs([]string{"only.txt"}))
}

// A sparse tree's lists beside its files are written in path order, so two
// runs of one commit write the same bytes: __sparseWorkspaceTree declares
// that its content follows from its inputs. A tree of many paths ranged in
// map order would write them in another order nearly every time.
func TestGitSparseTreeListsAreInPathOrder(t *testing.T) {
	t.Parallel()
	files := &GitTreeFiles{entries: map[string]gitTreeEntry{}}
	var objects, gitlinks bytes.Buffer
	var paths []string
	for i := range 64 {
		paths = append(paths, fmt.Sprintf("d%02d/f", i))
	}
	for _, p := range paths {
		mode := "100644"
		if strings.HasSuffix(p[:3], "7") {
			mode = gitModeGitlink
			gitlinks.WriteByte(gitSparseEntryGitlink)
			gitlinks.WriteString(p)
			gitlinks.WriteByte(0)
		}
		files.entries[p] = gitTreeEntry{mode: mode, oid: "oid-" + p}
		objects.WriteString(mode + " oid-" + p + " " + p)
		objects.WriteByte(0)
	}
	require.Equal(t, objects.String(), string(files.objectList()))

	root := t.TempDir()
	require.NoError(t, files.writeSubmodulesManifest(root))
	manifest, err := os.ReadFile(filepath.Join(root, gitSparseManifestFile))
	require.NoError(t, err)
	require.Equal(t, gitlinks.String(), string(manifest))
}

// A sparse tree's files have the times a full checkout of the commit gives the
// same paths, those of their object IDs, so what a read selects is the same
// from either. Its lists beside tree/, and every directory, keep the fixed time.
func TestGitSparseTreeFilesHaveTheirObjectTimes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	source := historyRepo(t, "sha1")
	for p, content := range map[string]string{
		"a.txt":              "a",
		"dir/b.txt":          "b",
		"dir/deeper/c.txt":   "c",
		"unselected.txt":     "not written to the sparse tree",
		"dir/also-not-there": "nor this",
	} {
		require.NoError(t, os.MkdirAll(filepath.Join(source, filepath.Dir(p)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(source, p), []byte(content), 0o644))
	}
	require.NoError(t, os.Symlink("b.txt", filepath.Join(source, "dir", "link")))
	gitMirrorTestRun(t, source, "add", "-A")
	gitMirrorTestRun(t, source, "commit", "-m", "base")
	sha := gitMirrorTestRun(t, source, "rev-parse", "HEAD")

	git := gitutil.NewEngineGitCLI(gitutil.WithGitDir(filepath.Join(source, ".git")))
	files, err := LoadGitTreeFiles(ctx, &RemoteGitRepository{URL: &gitutil.GitURL{Scheme: "file", Path: source}}, git, sha)
	require.NoError(t, err)
	root := t.TempDir()
	manifest, err := files.writeSparseTree(ctx, root, []string{"a.txt", "dir/deeper/c.txt"})
	require.NoError(t, err)
	require.NoError(t, files.writeSparseDirs(root))
	require.NoError(t, os.WriteFile(filepath.Join(root, gitSparseObjectsFile), files.objectList(), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, gitSparseManifestFile), manifest, 0o600))
	require.NoError(t, normalizeGitCheckoutTimes(ctx, root, "", files.checkoutObjects()))

	// The paths written are the two selected, and the symlink every sparse tree holds.
	all := gitTreeObjects(t, source, sha, "")
	written := gitCheckoutObjects{}
	for _, p := range []string{"a.txt", "dir/deeper/c.txt", "dir/link"} {
		written[p] = all[p]
	}
	tree := filepath.Join(root, gitSparseTreeDir)
	requireGitObjectTimes(t, tree, written)

	full := t.TempDir()
	require.NoError(t, doLocalGitTreeCheckout(ctx, gitutil.NewEngineGitCLI(gitutil.WithDir(source)), localTreeCheckoutCLI(full), nil, source, &gitutil.Ref{SHA: sha}))
	for p := range written {
		sparse, err := os.Lstat(filepath.Join(tree, p))
		require.NoError(t, err)
		whole, err := os.Lstat(filepath.Join(full, p))
		require.NoError(t, err)
		require.Equal(t, whole.ModTime().Unix(), sparse.ModTime().Unix(), "time of %s in a sparse tree and in a full checkout", p)
	}

	for _, list := range []string{gitSparseObjectsFile, gitSparseManifestFile} {
		info, err := os.Lstat(filepath.Join(root, list))
		require.NoError(t, err)
		require.Equal(t, gitCheckoutTime.Unix(), info.ModTime().Unix(), list)
	}
}
