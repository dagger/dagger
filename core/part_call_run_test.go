package core

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
)

// callRunContent is the content digest of the File at the end of the chain on
// both engines, as a File read from a content-keyed directory has.
var callRunContent = digest.FromString("call-run-file-content")

// callRunRuns counts how often the fields of the chain have run on an engine.
type callRunRuns struct{ head, copy, file atomic.Int32 }

type callRunCopyArgs struct {
	Source dagql.ID[*Directory]
}

type callRunFileArgs struct {
	Path string
}

// installCallRunChain installs the fields of a chain on srv:
//
//   - Query.callRunDirectory is the head, a Directory that follows from its
//     inputs and whose snapshot its call makes itself, as a Git repository's
//     sparse files do. With headImplicit set it has an implicit input, as the
//     field has on an engine whose release added one to it, so that its call
//     is keyed another way than the other engine's.
//   - Directory.callRunCopy is Directory.withDirectory, lazy as it is.
//   - Directory.callRunFile is Directory.file, lazy as it is, with a content
//     digest that doesn't depend on its receiver.
//
// With fileReplayable unset, callRunFile is a field that no replay may run.
func installCallRunChain(t *testing.T, srv *dagql.Server, store *testutil.Store, headImplicit, fileReplayable bool) *callRunRuns {
	t.Helper()
	runs := new(callRunRuns)
	spec := &dagql.FieldSpec{Name: "callRunDirectory", Type: &Directory{}, IsPersistable: true, FollowsFromInputs: true}
	if headImplicit {
		spec.ImplicitInputs = []dagql.ImplicitInput{{
			Name:     "callRunRelease",
			Resolver: func(context.Context, map[string]dagql.Input) (dagql.Input, error) { return dagql.NewString("2"), nil },
		}}
	}
	dagql.Fields[*Query]{{
		Spec: spec,
		Func: func(ctx context.Context, _ dagql.ObjectResult[*Query], _ map[string]dagql.Input, _ call.View) (dagql.AnyResult, error) {
			runs.head.Add(1)
			ref, _ := store.Build(t, nil, "payload", "call bytes")
			return dagql.NewObjectResultForCurrentCall(ctx, srv, partTestDirectory(ref, "/"))
		},
	}}.Install(srv)

	dagql.Fields[*Directory]{
		dagql.NodeFunc("callRunCopy", func(ctx context.Context, parent dagql.ObjectResult[*Directory], args callRunCopyArgs) (dagql.ObjectResult[*Directory], error) {
			runs.copy.Add(1)
			return lazyCopy(ctx, srv, parent, args)
		}).IsPersistable(),
	}.Install(srv)

	file := dagql.NodeFunc("callRunFile", func(ctx context.Context, parent dagql.ObjectResult[*Directory], args callRunFileArgs) (dagql.ObjectResult[*File], error) {
		runs.file.Add(1)
		file, err := parent.Self().Subfile(ctx, parent, args.Path)
		if err != nil {
			return dagql.ObjectResult[*File]{}, err
		}
		res, err := dagql.NewObjectResultForCurrentCall(ctx, srv, file)
		if err != nil {
			return dagql.ObjectResult[*File]{}, err
		}
		return res.WithContentDigest(ctx, callRunContent)
	}).IsPersistable()
	if !fileReplayable {
		file = file.NotReplayable("test: the file's call needs its first engine")
	}
	dagql.Fields[*Directory]{file}.Install(srv)
	return runs
}

// lazyCopy returns parent with the source of args copied over it, which is done
// when it is evaluated.
func lazyCopy(ctx context.Context, srv *dagql.Server, parent dagql.ObjectResult[*Directory], args callRunCopyArgs) (dagql.ObjectResult[*Directory], error) {
	src, err := args.Source.Load(ctx, srv)
	if err != nil {
		return dagql.ObjectResult[*Directory]{}, err
	}
	dir := &Directory{
		Platform: parent.Self().Platform,
		Lazy:     &DirectoryWithDirectoryLazy{LazyState: NewLazyState(), Parent: parent, DestDir: "/", Source: src},
		Dir:      new(LazyAccessor[string, *Directory]),
		Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
	}
	if parentDir, ok := parent.Self().Dir.Peek(); ok {
		dir.SetPath(parentDir)
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
}

// callRunB is engine B, where a File's chain was merged and the layers of
// every level are gone.
type callRunB struct {
	ctx      context.Context
	cache    *dagql.Cache
	runs     *callRunRuns
	provider *testutil.Provider
	// head is B's copy of the chain's head and file of its File, as merged.
	head dagql.ObjectResult[*Directory]
	file dagql.ObjectResult[*File]
}

// withCallRunChainOnB makes and evaluates, on engine A, the chain
// callRunDirectory, callRunCopy levels times, callRunFile, and sends it to
// engine B with every level's snapshot offered. B's source for the layers
// fails every read, and B's head has an implicit input A's has not, so B's
// call of the head is keyed another way: whatever it makes is not a source
// for the head. check runs with B.
func withCallRunChainOnB(t *testing.T, levels int, fileReplayable bool, check func(*callRunB)) {
	t.Helper()
	aStore, bStore := testutil.NewStore(t), testutil.NewStore(t)
	actx, a, asrv := transferCache(t, aStore, "", "a")
	bctx, b, bsrv := transferCache(t, bStore, filepath.Join(t.TempDir(), "b.db"), "b")
	installCallRunChain(t, asrv, aStore, false, fileReplayable)
	bRuns := installCallRunChain(t, bsrv, bStore, true, fileReplayable)

	var head dagql.ObjectResult[*Directory]
	require.NoError(t, asrv.Select(actx, asrv.Root(), &head, dagql.Selector{Field: "callRunDirectory"}))
	headID, err := head.ID()
	require.NoError(t, err)
	chain := []dagql.AnyResult{head}
	tail := head
	for range levels {
		require.NoError(t, asrv.Select(actx, tail, &tail, dagql.Selector{Field: "callRunCopy", Args: []dagql.NamedInput{
			{Name: "source", Value: dagql.NewID[*Directory](headID)},
		}}))
		chain = append(chain, tail)
	}
	var file dagql.ObjectResult[*File]
	require.NoError(t, asrv.Select(actx, tail, &file, dagql.Selector{Field: "callRunFile", Args: []dagql.NamedInput{
		{Name: "path", Value: dagql.NewString("payload")},
	}}))
	chain = append(chain, file)
	require.NoError(t, a.Evaluate(actx, file), "engine A evaluates the whole chain")

	selection := dagql.ValueSelection{Roots: []dagql.AnyResult{head, file}}
	for _, result := range chain {
		selection.Outputs = append(selection.Outputs, dagql.SelectedValueOutput{Result: result, Address: dagql.PersistedPartAddress{Part: "snapshot"}})
	}
	require.NoError(t, a.WithExportedValues(actx, selection, config.RefConfig{Compression: compression.New(compression.Uncompressed)}, func(_ context.Context, exported *dagql.ExportedValues) error {
		require.NotEmpty(t, exported.Chains.Entries, "the levels' chains are offered")
		provider := &testutil.Provider{InfoReaderProvider: exported.Chains.Entries[0].Provider}
		provider.BeforeRead = func(context.Context, ocispec.Descriptor) error { return errPartInjectedProvider }
		b.SetPartContentSource(partTestContentSource{provider})
		reply, err := b.MergeValues(bctx, dagql.CloudCacheID, protocoltest.Download(exported.Bundle))
		require.NoError(t, err)
		require.Len(t, reply.Imported(), 2, "the head and the file are merged")
		cb := &callRunB{ctx: bctx, cache: b, runs: bRuns, provider: provider}
		for _, imported := range reply.Imported() {
			loaded, err := b.LoadResultByResultID(bctx, "", bsrv, imported.ResultID)
			require.NoError(t, err)
			switch result := loaded.(type) {
			case dagql.ObjectResult[*Directory]:
				cb.head = result
			case dagql.ObjectResult[*File]:
				cb.file = result
			default:
				t.Fatalf("merged a %T", loaded)
			}
		}
		require.NotNil(t, cb.head.Self(), "the head is merged")
		require.NotNil(t, cb.file.Self(), "the file is merged")
		check(cb)
		return nil
	}))
}

// A File that another engine sent unevaluated, whose lazy operation reads a
// Directory whose layers are gone from where that engine put them, is a miss:
// a value whose input cannot be made is the value of an entry that was
// pruned. Reading the File makes its own call run on this engine, once, as it
// runs on an engine that never had the File, and the File takes its snapshot
// from the value that call makes.
//
// The Directory's own call also runs, because the File's call needs its value,
// and its value is keyed another way here, so it is not a source for the
// Directory: reading the Directory itself stays unavailable. Each level of
// the chain above the Directory runs its call, because the one below it could
// not be made, and none runs its operation again.
func TestPartCallRunsWhenAnInputPartIsUnavailable(t *testing.T) {
	t.Parallel()
	for _, levels := range []int{0, 2} {
		t.Run(map[int]string{0: "the file reads the head", 2: "the file reads the head through two copies"}[levels], func(t *testing.T) {
			t.Parallel()
			withCallRunChainOnB(t, levels, true, func(b *callRunB) {
				require.NoError(t, b.cache.Evaluate(b.ctx, b.file))
				require.Positive(t, b.provider.Reads.Load(), "the head's offered layers were tried first")
				require.Equal(t, "call bytes", string(demandedFileContents(t, b.ctx, b.file)))

				require.EqualValues(t, 1, b.runs.file.Load(), "the file's call ran once")
				// A level's call that runs while the level below it is not yet
				// marked unavailable replays over that level's merged row, so it
				// can run more than once: how often depends on which level's
				// demand gets there first.
				require.GreaterOrEqual(t, int(b.runs.copy.Load()), levels, "each copy's call ran")
				require.EqualValues(t, 1, b.runs.head.Load(), "the head's call ran once, and every level's call found its value")
				// A level that two demands read runs its call for each, and
				// the second finds the first's value: the counts are at least
				// one per level, and the runs above are the exact ones.
				without := b.cache.PartsWithoutSource()
				require.GreaterOrEqual(t, int(without["call_run"]), 1, "the head had no operation, so its call ran")
				require.GreaterOrEqual(t, int(without["call_run_input"]), levels+1, "each level above the head ran its call because an input's part was unavailable")

				require.ErrorIs(t, b.cache.Evaluate(b.ctx, b.head), dagql.ErrUnavailablePart, "the head's value under this engine's key is not a source for it")
			})
		})
	}
}

// When the call of a File whose input cannot be made is one that no engine
// but the first may run, nothing runs it, and the part stays unavailable.
func TestPartCallStaysUnavailableWhenTheCallCannotBeReplayed(t *testing.T) {
	t.Parallel()
	withCallRunChainOnB(t, 2, false, func(b *callRunB) {
		require.ErrorIs(t, b.cache.Evaluate(b.ctx, b.file), dagql.ErrUnavailablePart)
		require.Zero(t, b.runs.file.Load(), "the file's call was not run")
	})
}
