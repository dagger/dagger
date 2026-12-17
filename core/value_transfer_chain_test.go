package core

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/dagger/dagger/dagql"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
)

type transferObservedSnapshots struct {
	bkcache.SnapshotManager
	mu     sync.Mutex
	opens  []string
	failOn string
}

func (m *transferObservedSnapshots) GetBySnapshotID(ctx context.Context, id string, opts ...bkcache.RefOption) (bkcache.ImmutableRef, error) {
	m.mu.Lock()
	m.opens = append(m.opens, id)
	failed := m.failOn == id
	m.mu.Unlock()
	if failed {
		return nil, fmt.Errorf("injected snapshot open failure")
	}
	return m.SnapshotManager.GetBySnapshotID(ctx, id, opts...)
}

func TestValueTransferPartsSelectedChain(t *testing.T) {
	producer, consumer := testutil.NewStore(t), testutil.NewStore(t)
	prefix, _ := producer.Build(t, nil, "private.txt", "whole parent bytes")
	tree, _ := producer.Build(t, prefix, "visible/value.txt", "selected bytes")
	observed := &transferObservedSnapshots{SnapshotManager: producer.Manager}
	producer.Manager = observed
	ctx, cache, srv := transferCache(t, producer, filepath.Join(t.TempDir(), "a.db"), "a")
	// The nested view is built already evaluated: Directory.directory and
	// Directory.file evaluate through a read-only mount, so the real view is
	// native TestHostInputs' to prove. What is exported for a file deep inside
	// a larger snapshot is the same either way.
	file := &File{File: new(LazyAccessor[string, *File]), Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *File]), Platform: Platform{OS: "linux", Architecture: "amd64"}}
	file.SetPath("/visible/value.txt")
	file.SetSnapshot(tree)
	fileResult := attachTransferObject(t, ctx, cache, srv, "a", "nestedFile", file)
	require.NoError(t, cache.Evaluate(ctx, fileResult))
	observed.opens = nil
	var bundle dagql.ValueBundle
	var borrowed *dagql.SelectedChains
	err := cache.WithExportedValues(ctx, dagql.ValueSelection{Roots: []dagql.AnyResult{fileResult}, Outputs: []dagql.SelectedValueOutput{{Result: fileResult, Address: dagql.PersistedPartAddress{Part: "snapshot"}}}}, config.RefConfig{Compression: compression.New(compression.Uncompressed)}, func(ctx context.Context, values *dagql.ExportedValues) error {
		bundle, borrowed = values.Bundle, values.Chains
		require.Len(t, values.Chains.Entries, 1)
		entry := values.Chains.Entries[0]
		opened, err := consumer.Manager.ImportChain(ctx, &bkcache.ExportChain{Layers: entry.Layers, Provider: entry.Provider})
		require.NoError(t, err)
		defer opened.Release(context.WithoutCancel(ctx))
		require.Len(t, entry.Layers, 1, "a file's chain holds the file alone")
		require.NoFileExists(t, filepath.Join(testutil.Root(t, opened), "private.txt"))
		testutil.CheckFile(t, opened, "visible/value.txt", "selected bytes")
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []string{tree.SnapshotID()}, observed.opens, "the view opens its exact parent snapshot once")
	require.NoError(t, borrowed.Release(ctx), "chain release is idempotent after the callback")
	require.Len(t, bundle.Outputs, 1)
	require.NotNil(t, bundle.Outputs[0].Owner)
	bctx, b, bsrv := transferCache(t, consumer, filepath.Join(t.TempDir(), "b.db"), "b")
	importedReply, err := b.MergeValues(bctx, dagql.CloudCacheID, bundle)
	imported := importedReply.Imported()
	require.NoError(t, err)
	loaded, err := b.LoadResultByResultID(bctx, "b", bsrv, imported[0].ResultID)
	require.NoError(t, err)
	pending := loaded.(dagql.ObjectResult[*File])
	require.Equal(t, "/visible/value.txt", mustTransferPath(t, bctx, pending))
	require.NoError(t, b.Evaluate(bctx, pending))
	contents := demandedFileContents(t, bctx, pending)
	require.Equal(t, "selected bytes", string(contents))
	require.NoError(t, b.WithExportedValues(bctx, dagql.ValueSelection{Roots: []dagql.AnyResult{pending}}, config.RefConfig{}, func(_ context.Context, forward *dagql.ExportedValues) error {
		require.Empty(t, forward.Chains.Entries)
		require.Empty(t, forward.Bundle.Outputs)
		require.Empty(t, forward.Bundle.Values[len(forward.Bundle.Values)-1].Record.Envelope.PendingOffers)
		return nil
	}))
}

// What the File operations that look past the file see: a named chown
// resolves through the account databases of the File's filesystem, and
// withName renames next to its siblings.
type pastTheFile struct {
	owner   string
	renamed string
}

func lookPastTheFile(t *testing.T, ctx context.Context, file dagql.ObjectResult[*File]) pastTheFile {
	t.Helper()
	newFile := func() *File {
		return &File{File: new(LazyAccessor[string, *File]), Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *File]), Platform: file.Self().Platform}
	}
	chowned := newFile()
	require.NoError(t, chowned.Chown(ctx, file, "auser:agroup"))
	chownedRef, _ := chowned.Snapshot.Peek()
	t.Cleanup(func() { require.NoError(t, chownedRef.Release(context.Background())) })
	chownedPath, _ := chowned.File.Peek()
	info, err := os.Lstat(filepath.Join(testutil.Root(t, chownedRef), chownedPath))
	require.NoError(t, err)
	stat := info.Sys().(*syscall.Stat_t)
	renamed := newFile()
	require.NoError(t, renamed.WithName(ctx, file, "output"))
	renamedRef, _ := renamed.Snapshot.Peek()
	t.Cleanup(func() { require.NoError(t, renamedRef.Release(context.Background())) })
	renamedPath, _ := renamed.File.Peek()
	contents, err := os.ReadFile(filepath.Join(testutil.Root(t, renamedRef), renamedPath))
	require.NoError(t, err)
	return pastTheFile{owner: fmt.Sprintf("%d:%d", stat.Uid, stat.Gid), renamed: string(contents)}
}

// A File exported as its own content behaves on the importing cache as on the
// one that made it, for the operations that look past the file. A named chown
// resolves the source's names, and withName replaces a directory that sat
// next to the file in the source, which the File can't otherwise see.
func TestValueTransferFileLooksPastItselfTheSame(t *testing.T) {
	producer, consumer := testutil.NewStore(t), testutil.NewStore(t)
	write := func(t *testing.T, root, name, value string) {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
		require.NoError(t, os.WriteFile(path, []byte(value), 0640))
	}
	base, _ := producer.BuildWith(t, nil, func(root string) {
		write(t, root, "etc/passwd", "auser:x:1234:4321::/home/auser:/bin/sh\n")
		write(t, root, "etc/group", "agroup:x:4321:\n")
		write(t, root, "src/output/keep.txt", "sibling bytes")
	})
	tree, _ := producer.BuildWith(t, base, func(root string) { write(t, root, "src/go.mod", "module example\n") })
	ctx, cache, srv := transferCache(t, producer, filepath.Join(t.TempDir(), "a.db"), "a")
	file := &File{File: new(LazyAccessor[string, *File]), Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *File]), Platform: Platform{OS: "linux", Architecture: "amd64"}}
	file.SetPath("/src/go.mod")
	file.SetSnapshot(tree)
	fileResult := attachTransferObject(t, ctx, cache, srv, "a", "goMod", file)
	require.NoError(t, cache.Evaluate(ctx, fileResult))
	local := lookPastTheFile(t, ctx, fileResult)
	require.Equal(t, pastTheFile{owner: "1234:4321", renamed: "module example\n"}, local)

	var bundle dagql.ValueBundle
	selection := dagql.ValueSelection{Roots: []dagql.AnyResult{fileResult}, Outputs: []dagql.SelectedValueOutput{{Result: fileResult, Address: dagql.PersistedPartAddress{Part: "snapshot"}}}}
	require.NoError(t, cache.WithExportedValues(ctx, selection, config.RefConfig{Compression: compression.New(compression.Uncompressed)}, func(ctx context.Context, values *dagql.ExportedValues) error {
		bundle = values.Bundle
		require.Len(t, values.Chains.Entries, 1)
		entry := values.Chains.Entries[0]
		opened, err := consumer.Manager.ImportChain(ctx, &bkcache.ExportChain{Layers: entry.Layers, Provider: entry.Provider})
		require.NoError(t, err)
		defer opened.Release(context.WithoutCancel(ctx))
		require.NoDirExists(t, filepath.Join(testutil.Root(t, opened), "src/output"), "the importing cache gets the file's own content")
		return nil
	}))
	bctx, b, bsrv := transferCache(t, consumer, filepath.Join(t.TempDir(), "b.db"), "b")
	reply, err := b.MergeValues(bctx, dagql.CloudCacheID, bundle)
	require.NoError(t, err)
	loaded, err := b.LoadResultByResultID(bctx, "b", bsrv, reply.Imported()[0].ResultID)
	require.NoError(t, err)
	imported := loaded.(dagql.ObjectResult[*File])
	require.NoError(t, b.Evaluate(bctx, imported))
	require.Equal(t, local, lookPastTheFile(t, bctx, imported))
}

func mustTransferPath(t *testing.T, ctx context.Context, file dagql.ObjectResult[*File]) string {
	t.Helper()
	path, err := file.Self().PathOrEval(ctx, file)
	require.NoError(t, err)
	return path
}

func TestValueTransferPartsContainerMount(t *testing.T) {
	producer, consumer := testutil.NewStore(t), testutil.NewStore(t)
	sibling, _ := producer.Build(t, nil, "sibling.txt", "unselected bytes")
	selected, _ := producer.Build(t, nil, "selected.txt", "mount bytes")
	observed := &transferObservedSnapshots{SnapshotManager: producer.Manager}
	producer.Manager = observed
	ctx, cache, srv := transferCache(t, producer, filepath.Join(t.TempDir(), "a.db"), "a")
	platform := Platform{OS: "linux", Architecture: "amd64"}
	newDir := func(ref bkcache.ImmutableRef) *Directory {
		dir := &Directory{Dir: new(LazyAccessor[string, *Directory]), Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]), Platform: platform}
		dir.SetPath("/")
		dir.SetSnapshot(ref)
		return dir
	}
	ctr := NewContainer(platform)
	ctr.FS.setValue(newDir(sibling))
	mount := new(LazyAccessor[*Directory, *Container])
	mount.setValue(newDir(selected))
	ctr.Mounts = ContainerMounts{{Target: "/selected", DirectorySource: mount}}
	result := attachTransferObject(t, ctx, cache, srv, "a", "mountContainer", ctr)
	observed.opens = nil
	selection := dagql.ValueSelection{Roots: []dagql.AnyResult{result}, Outputs: []dagql.SelectedValueOutput{{Result: result, Address: dagql.PersistedPartAddress{Part: "mount:/selected"}}}}
	require.NoError(t, cache.WithExportedValues(ctx, selection, config.RefConfig{Compression: compression.New(compression.Uncompressed)}, func(ctx context.Context, values *dagql.ExportedValues) error {
		require.Len(t, values.Chains.Entries, 1)
		chain := values.Chains.Entries[0]
		ref, err := consumer.Manager.ImportChain(ctx, &bkcache.ExportChain{Layers: chain.Layers, Provider: chain.Provider})
		require.NoError(t, err)
		defer ref.Release(context.WithoutCancel(ctx))
		testutil.CheckFile(t, ref, "selected.txt", "mount bytes")
		return nil
	}))
	require.Equal(t, []string{selected.SnapshotID()}, observed.opens, "unselected filesystem sibling must not open")
	observed.failOn = selected.SnapshotID()
	err := cache.WithExportedValues(ctx, selection, config.RefConfig{}, func(context.Context, *dagql.ExportedValues) error {
		t.Fatal("broken completed link delivered")
		return nil
	})
	require.ErrorContains(t, err, "injected snapshot open failure")
}

// One export's selected outputs build their missing layers at once, up to
// the export's workers.
func TestValueTransferPartsChainsBuildTogether(t *testing.T) {
	producer, consumer := testutil.NewStore(t), testutil.NewStore(t)
	rootfs, _ := producer.Build(t, nil, "rootfs.txt", "fs bytes")
	mounted, _ := producer.Build(t, nil, "mounted.txt", "mount bytes")
	var running, peak atomic.Int64
	producer.BeforeDiff = func(ctx context.Context) error {
		n := running.Add(1)
		defer running.Add(-1)
		for {
			if p := peak.Load(); n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		deadline := time.Now().Add(5 * time.Second)
		for peak.Load() < 2 && time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Millisecond):
			}
		}
		return nil
	}
	ctx, cache, srv := transferCache(t, producer, filepath.Join(t.TempDir(), "a.db"), "a")
	platform := Platform{OS: "linux", Architecture: "amd64"}
	newDir := func(ref bkcache.ImmutableRef) *Directory {
		dir := &Directory{Dir: new(LazyAccessor[string, *Directory]), Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]), Platform: platform}
		dir.SetPath("/")
		dir.SetSnapshot(ref)
		return dir
	}
	ctr := NewContainer(platform)
	ctr.FS.setValue(newDir(rootfs))
	mount := new(LazyAccessor[*Directory, *Container])
	mount.setValue(newDir(mounted))
	ctr.Mounts = ContainerMounts{{Target: "/selected", DirectorySource: mount}}
	result := attachTransferObject(t, ctx, cache, srv, "a", "buildTogether", ctr)
	selection := dagql.ValueSelection{Roots: []dagql.AnyResult{result}, Outputs: []dagql.SelectedValueOutput{
		{Result: result, Address: dagql.PersistedPartAddress{Part: "fs"}},
		{Result: result, Address: dagql.PersistedPartAddress{Part: "mount:/selected"}},
	}}
	cfg := config.RefConfig{Compression: compression.New(compression.Uncompressed), Builds: config.LayerBuilds{Workers: 2}}
	require.NoError(t, cache.WithExportedValues(ctx, selection, cfg, func(ctx context.Context, values *dagql.ExportedValues) error {
		require.Len(t, values.Chains.Entries, 2)
		require.Equal(t, 2, values.Chains.Stats.LayersDiffed)
		found := map[string]string{}
		for _, chain := range values.Chains.Entries {
			ref, err := consumer.Manager.ImportChain(ctx, &bkcache.ExportChain{Layers: chain.Layers, Provider: chain.Provider})
			require.NoError(t, err)
			defer ref.Release(context.WithoutCancel(ctx))
			root := testutil.Root(t, ref)
			for _, name := range []string{"rootfs.txt", "mounted.txt"} {
				if data, err := os.ReadFile(filepath.Join(root, name)); err == nil {
					found[name] = string(data)
				}
			}
		}
		require.Equal(t, map[string]string{"rootfs.txt": "fs bytes", "mounted.txt": "mount bytes"}, found)
		return nil
	}))
	require.EqualValues(t, 2, peak.Load(), "both outputs' layers built at once")
}

// Containers that mount one File, each exported by an export of its own, as
// the runtime containers of an SDK mount the one binary they run, share the
// File's snapshot. The File's chain is built by one of the exports and is the
// chain of every export. When nothing holds its copy any longer and garbage
// collection removes it, the next export copies the File again and succeeds.
func TestValueExportOfAFileMountedByManyContainersBuildsItOnce(t *testing.T) {
	t.Parallel()
	producer, consumer := testutil.NewStore(t), testutil.NewStore(t)
	rootfs, _ := producer.Build(t, nil, "rootfs.txt", "fs bytes")
	tool, _ := producer.Build(t, nil, "bin/tool", "tool bytes")
	// A diff takes a moment, so that the exports overlap it.
	producer.BeforeDiff = func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
			return nil
		}
	}
	ctx, cache, srv := transferCache(t, producer, filepath.Join(t.TempDir(), "a.db"), "a")
	platform := Platform{OS: "linux", Architecture: "amd64"}
	const target = "/usr/local/bin/tool"
	const containers = 6
	selections := make([]dagql.ValueSelection, containers)
	for i := range selections {
		root := &Directory{Dir: new(LazyAccessor[string, *Directory]), Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]), Platform: platform}
		root.SetPath("/")
		root.SetSnapshot(rootfs)
		file := &File{File: new(LazyAccessor[string, *File]), Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *File]), Platform: platform}
		file.SetPath("/bin/tool")
		file.SetSnapshot(tool)
		mount := new(LazyAccessor[*File, *Container])
		mount.setValue(file)
		ctr := NewContainer(platform)
		ctr.FS.setValue(root)
		ctr.Mounts = ContainerMounts{{Target: target, FileSource: mount, Readonly: true}}
		result := attachTransferObject(t, ctx, cache, srv, "a", fmt.Sprintf("runtime%d", i), ctr)
		selections[i] = dagql.ValueSelection{Roots: []dagql.AnyResult{result}, Outputs: []dagql.SelectedValueOutput{{Result: result, Address: dagql.PersistedPartAddress{Part: dagql.PartKey("mount:" + target)}}}}
	}

	type exported struct {
		layers        []string
		built, reused int
	}
	// export runs one export of each container's mount at once, imports what
	// each exports, and returns what each reported.
	export := func(t *testing.T) []exported {
		results := make([]exported, containers)
		var group errgroup.Group
		for i := range selections {
			group.Go(func() error {
				return cache.WithExportedValues(ctx, selections[i], config.RefConfig{Compression: compression.New(compression.Uncompressed)}, func(ctx context.Context, values *dagql.ExportedValues) error {
					if len(values.Chains.Entries) != 1 {
						return fmt.Errorf("export %d has %d chains", i, len(values.Chains.Entries))
					}
					entry := values.Chains.Entries[0]
					for _, layer := range entry.Layers {
						results[i].layers = append(results[i].layers, layer.Descriptor.Digest.String())
					}
					results[i].built, results[i].reused = values.Chains.Stats.FilesBuilt, values.Chains.Stats.FilesReused
					ref, err := consumer.Manager.ImportChain(ctx, &bkcache.ExportChain{Layers: entry.Layers, Provider: entry.Provider})
					if err != nil {
						return err
					}
					defer ref.Release(context.WithoutCancel(ctx))
					data, err := os.ReadFile(filepath.Join(testutil.Root(t, ref), "bin/tool"))
					if err != nil {
						return err
					}
					if string(data) != "tool bytes" {
						return fmt.Errorf("export %d has the file %q", i, data)
					}
					if _, err := os.Stat(filepath.Join(testutil.Root(t, ref), "rootfs.txt")); err == nil {
						return fmt.Errorf("export %d has the container's filesystem", i)
					}
					return nil
				})
			})
		}
		require.NoError(t, group.Wait())
		return results
	}

	first := export(t)
	var built, reused int
	for _, got := range first {
		built += got.built
		reused += got.reused
		require.Len(t, got.layers, 1, "a file's chain holds the file alone")
		require.Equal(t, first[0].layers, got.layers, "every export has the one chain")
	}
	require.Equal(t, 1, built, "one export copied the file")
	require.Equal(t, containers-1, reused, "the others exported that copy")
	require.EqualValues(t, 1, producer.Diffs.Load(), "the file's layer was diffed once")

	// Nothing holds the copy once the exports are done.
	producer.GC(t)
	again := export(t)
	built, reused = 0, 0
	for _, got := range again {
		built += got.built
		reused += got.reused
		require.Len(t, got.layers, 1)
	}
	require.Equal(t, 1, built, "the copy was gone, and one export copied the file again")
	require.Equal(t, containers-1, reused)
	require.EqualValues(t, 2, producer.Diffs.Load())

	// And the copy made after that is reused.
	last := export(t)
	built, reused = 0, 0
	for _, got := range last {
		built += got.built
		reused += got.reused
	}
	require.Equal(t, 0, built)
	require.Equal(t, containers, reused)
	require.EqualValues(t, 2, producer.Diffs.Load())
}

// Spike 2 of the engine-service protocol design (6.2), kept as a test of
// merge, with the ancestor prefixes of 6.1. A three-container chain's leaf is
// exported with only its fs selected: the bundle carries the three records,
// the leaf's whole chain, and the parent's and base's fs as prefixes of it,
// opening only the leaf's snapshot. On B, a pipeline branching from the
// middle reads the parent's fs from its prefix offer: from no layer reads
// once the leaf's chain is local, and from its two layers otherwise. A second
// bundle of the parent's own fs lands on the same parent entry.
func TestValueMergeChainSecondBundleLandsOnTheParent(t *testing.T) {
	for _, readLeaf := range []bool{true, false} {
		name := "leaf read first"
		if !readLeaf {
			name = "leaf not read"
		}
		t.Run(name, func(t *testing.T) {
			aStore, bStore := testutil.NewStore(t), testutil.NewStore(t)
			s0, _ := aStore.Build(t, nil, "base.txt", "base bytes")
			s1, _ := aStore.Build(t, s0, "one.txt", "step one")
			s2, _ := aStore.Build(t, s1, "two.txt", "step two")
			observed := &transferObservedSnapshots{SnapshotManager: aStore.Manager}
			aStore.Manager = observed
			actx, a, asrv := transferCache(t, aStore, "", "a")
			platform := Platform{OS: "linux", Architecture: "amd64"}
			base := NewContainer(platform)
			base.FS.setValue(partTestDirectory(s0, "/"))
			pBase := attachTransferObject(t, actx, a, asrv, "a", "chainBase", base)
			c1 := NewContainer(platform)
			c1.FS.setValue(partTestDirectory(s1, "/"))
			p1 := attachDelegationChild(t, actx, a, asrv, "a", "chainStep", pBase, c1)
			c2 := NewContainer(platform)
			c2.FS.setValue(partTestDirectory(s2, "/"))
			p2 := attachDelegationChild(t, actx, a, asrv, "a", "chainStep", p1, c2)
			uncompressed := config.RefConfig{Compression: compression.New(compression.Uncompressed)}
			bctx, b, bsrv := transferCache(t, bStore, "", "b")

			observed.opens = nil
			var parentID uint64
			var parent dagql.AnyResult
			leafSelection := dagql.ValueSelection{Roots: []dagql.AnyResult{p2}, Outputs: []dagql.SelectedValueOutput{{Result: p2, Address: dagql.PersistedPartAddress{Part: "fs"}}}}
			require.NoError(t, a.WithExportedValues(actx, leafSelection, uncompressed, func(_ context.Context, ex *dagql.ExportedValues) error {
				require.Len(t, ex.Bundle.Values, 3, "the records of the whole chain travel")
				require.Len(t, ex.Chains.Entries, 1, "one selected part, one chain")
				require.Len(t, ex.Chains.Entries[0].Layers, 3, "the leaf's chain is whole")
				require.Equal(t, []string{s2.SnapshotID()}, observed.opens, "only the leaf's snapshot is opened")
				require.Equal(t, []int{1, 2, 3}, transferOutputChainLengths(ex.Bundle), "the leaf's chain and its two prefixes")

				leafProvider := &testutil.Provider{InfoReaderProvider: ex.Chains.Entries[0].Provider}
				b.SetPartContentSource(partTestContentSource{leafProvider})
				reply, err := b.MergeValues(bctx, dagql.CloudCacheID, ex.Bundle)
				require.NoError(t, err)
				leafID := reply.Imported()[0].ResultID
				leafFrame, err := b.ResultCallByResultID(bctx, "", leafID)
				require.NoError(t, err)
				parentID = leafFrame.Receiver.ResultID
				if readLeaf {
					leaf, err := b.LoadResultByResultID(bctx, "", bsrv, leafID)
					require.NoError(t, err)
					require.NoError(t, b.EvaluateParts(bctx, leaf, ContainerPartFS))
					require.Equal(t, int64(3), leafProvider.Reads.Load(), "the leaf's chain")
					dir, ok := leaf.(dagql.ObjectResult[*Container]).Self().FS.Peek()
					require.True(t, ok)
					snap, ok := dir.Snapshot.Peek()
					require.True(t, ok)
					testutil.CheckFile(t, snap, "two.txt", "step two")
					testutil.CheckFile(t, snap, "base.txt", "base bytes")
				}
				parent, err = b.LoadResultByResultID(bctx, "", bsrv, parentID)
				require.NoError(t, err)
				reads := leafProvider.Reads.Load()
				require.NoError(t, b.EvaluateParts(bctx, parent, ContainerPartFS), "the parent's fs installs from its prefix offer")
				want := int64(2)
				if readLeaf {
					want = 0
				}
				require.Equal(t, want, leafProvider.Reads.Load()-reads, "layer reads for the parent's prefix")
				dir, ok := parent.(dagql.ObjectResult[*Container]).Self().FS.Peek()
				require.True(t, ok)
				snap, ok := dir.Snapshot.Peek()
				require.True(t, ok)
				testutil.CheckFile(t, snap, "one.txt", "step one")
				testutil.CheckFile(t, snap, "base.txt", "base bytes")
				_, err = os.Stat(filepath.Join(testutil.Root(t, snap), "two.txt"))
				require.ErrorIs(t, err, os.ErrNotExist, "the parent's own snapshot, not the leaf's")
				return nil
			}))

			observed.opens = nil
			parentSelection := dagql.ValueSelection{Roots: []dagql.AnyResult{p1}, Outputs: []dagql.SelectedValueOutput{{Result: p1, Address: dagql.PersistedPartAddress{Part: "fs"}}}}
			require.NoError(t, a.WithExportedValues(actx, parentSelection, uncompressed, func(_ context.Context, ex *dagql.ExportedValues) error {
				require.Equal(t, []string{s1.SnapshotID()}, observed.opens)
				reply, err := b.MergeValues(bctx, dagql.CloudCacheID, ex.Bundle)
				require.NoError(t, err)
				require.Equal(t, parentID, reply.Imported()[0].ResultID, "the second bundle lands on the same parent entry")
				last := reply.Values[len(reply.Values)-1]
				require.Contains(t, last.Parts, dagql.PersistedPartAddress{Part: "fs"}, "whose fs is complete")
				require.Empty(t, last.OfferedParts, "and takes no offer for it")
				return nil
			}))
		})
	}
}

// transferOutputChainLengths returns the bundle's output chain lengths,
// sorted, a prefix's resolved to the layers of the chain it names.
func transferOutputChainLengths(bundle dagql.ValueBundle) []int {
	var lengths []int
	for _, output := range resolvedTransferOutputs(bundle) {
		if output.Chain != nil {
			lengths = append(lengths, len(output.Chain.Layers))
		}
	}
	slices.Sort(lengths)
	return lengths
}

// transferOutputOrdinals returns the ordinals of the bundle's outputs with a
// chain, by their chain length, a prefix's resolved to the layers of the
// chain it names.
func transferOutputOrdinals(bundle dagql.ValueBundle) map[dagql.TransferOrdinal]int {
	out := map[dagql.TransferOrdinal]int{}
	for _, output := range resolvedTransferOutputs(bundle) {
		if output.Chain != nil {
			out[output.Ordinal] = len(output.Chain.Layers)
		}
	}
	return out
}

// resolvedTransferOutputs returns the bundle's outputs with each prefix
// resolved to the layers of the chain it names, leaving the bundle as it was.
func resolvedTransferOutputs(bundle dagql.ValueBundle) []dagql.TransferredOutput {
	bundle.Outputs = slices.Clone(bundle.Outputs)
	if err := dagql.ResolveChainPrefixes(&bundle); err != nil {
		panic(err)
	}
	return bundle.Outputs
}

// transferOrdinalOf returns the bundle ordinal of a sending cache's entry.
func transferOrdinalOf(t *testing.T, cache *dagql.Cache, bundle dagql.ValueBundle, res dagql.AnyResult) dagql.TransferOrdinal {
	t.Helper()
	id, err := cache.PersistedResultID(res)
	require.NoError(t, err)
	for _, value := range bundle.Values {
		if value.SenderNumber == id {
			return value.Ordinal
		}
	}
	t.Fatalf("no record of sender entry %d", id)
	return 0
}

// Exporting the tenth step of a chain of ten with its fs selected emits the
// nine steps before it as prefixes, back to the first step's single layer,
// and opens only the tenth step's snapshot.
func TestValueExportPrefixesOfAChainOfTen(t *testing.T) {
	store := testutil.NewStore(t)
	observed := &transferObservedSnapshots{SnapshotManager: store.Manager}
	store.Manager = observed
	ctx, cache, srv := transferCache(t, store, "", "a")
	platform := Platform{OS: "linux", Architecture: "amd64"}
	var snapshot bkcache.ImmutableRef
	var step dagql.ObjectResult[*Container]
	for i := range 10 {
		snapshot, _ = store.Build(t, snapshot, fmt.Sprintf("step-%d.txt", i), fmt.Sprintf("step %d", i))
		ctr := NewContainer(platform)
		ctr.FS.setValue(partTestDirectory(snapshot, "/"))
		if i == 0 {
			step = attachTransferObject(t, ctx, cache, srv, "a", "chainTenBase", ctr)
		} else {
			step = attachDelegationChild(t, ctx, cache, srv, "a", "chainTenStep", step, ctr)
		}
	}
	observed.opens = nil
	selection := dagql.ValueSelection{Roots: []dagql.AnyResult{step}, Outputs: []dagql.SelectedValueOutput{{Result: step, Address: dagql.PersistedPartAddress{Part: "fs"}}}}
	require.NoError(t, cache.WithExportedValues(ctx, selection, config.RefConfig{Compression: compression.New(compression.Uncompressed)}, func(_ context.Context, ex *dagql.ExportedValues) error {
		require.Len(t, ex.Bundle.Values, 10)
		require.Len(t, ex.Chains.Entries, 1, "only the selected part is a chain to upload")
		require.Equal(t, []string{snapshot.SnapshotID()}, observed.opens, "only the tenth step's snapshot is opened")
		require.Positive(t, ex.ChainTime, "the time opening the chain took")
		require.Equal(t, []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, transferOutputChainLengths(ex.Bundle))
		for _, output := range resolvedTransferOutputs(ex.Bundle) {
			require.Equal(t, ex.Chains.Entries[0].Layers[:len(output.Chain.Layers)], output.Chain.Layers, "each is a prefix of the selected chain")
		}
		return nil
	}))
}

// The prefixes of a selected chain name it and how many of its layers they
// take, instead of carrying the layers again: a chain of ten's bundle carries
// ten layers, not the fifty-five of every prefix's own copy.
func TestValueExportPrefixesNameTheirChain(t *testing.T) {
	store := testutil.NewStore(t)
	ctx, cache, srv := transferCache(t, store, "", "a")
	platform := Platform{OS: "linux", Architecture: "amd64"}
	var snapshot bkcache.ImmutableRef
	var step dagql.ObjectResult[*Container]
	for i := range 10 {
		snapshot, _ = store.Build(t, snapshot, fmt.Sprintf("named-%d.txt", i), fmt.Sprintf("named %d", i))
		ctr := NewContainer(platform)
		ctr.FS.setValue(partTestDirectory(snapshot, "/"))
		if i == 0 {
			step = attachTransferObject(t, ctx, cache, srv, "a", "namedBase", ctr)
		} else {
			step = attachDelegationChild(t, ctx, cache, srv, "a", "namedStep", step, ctr)
		}
	}
	fs := dagql.PersistedPartAddress{Part: "fs"}
	selection := dagql.ValueSelection{Roots: []dagql.AnyResult{step}, Outputs: []dagql.SelectedValueOutput{{Result: step, Address: fs}}}
	require.NoError(t, cache.WithExportedValues(ctx, selection, config.RefConfig{Compression: compression.New(compression.Uncompressed)}, func(_ context.Context, ex *dagql.ExportedValues) error {
		selected := transferOrdinalOf(t, cache, ex.Bundle, step)
		var layers int
		var prefixes []int
		for _, output := range ex.Bundle.Outputs {
			if output.Chain != nil {
				require.Equal(t, selected, output.Ordinal, "only the selected output carries its chain")
				require.Nil(t, output.Prefix)
				layers += len(output.Chain.Layers)
				continue
			}
			require.NotNil(t, output.Prefix, "a prefix names its chain")
			require.Equal(t, selected, output.Prefix.Ordinal)
			require.Equal(t, fs, output.Prefix.Address)
			prefixes = append(prefixes, output.Prefix.Layers)
		}
		require.Equal(t, 10, layers, "the bundle carries each layer once")
		slices.Sort(prefixes)
		require.Equal(t, []int{1, 2, 3, 4, 5, 6, 7, 8, 9}, prefixes)
		return nil
	}))
}

// A root whose fs is its receiver's snapshot, such as a withWorkdir, is the
// selected chain's tip: the receiver gets the whole chain as its prefix
// output. A delegating child whose receiver's part the bundle offers gets no
// prefix output of its own; delegation serves it.
func TestValueExportPrefixesAndDelegation(t *testing.T) {
	store := testutil.NewStore(t)
	ctx, cache, srv := transferCache(t, store, "", "a")
	platform := Platform{OS: "linux", Architecture: "amd64"}
	s0, _ := store.Build(t, nil, "base.txt", "base bytes")
	base := NewContainer(platform)
	base.FS.setValue(partTestDirectory(s0, "/"))
	receiver := attachTransferObject(t, ctx, cache, srv, "a", "prefixReceiver", base)
	child := NewContainer(platform)
	child.FS, _ = CloneContainerDirectoryAccessor(ctx, base.FS)
	child.Config.WorkingDir = "/child"
	workdir := attachDelegationChild(t, ctx, cache, srv, "a", "withWorkdir", receiver, child)
	uncompressed := config.RefConfig{Compression: compression.New(compression.Uncompressed)}

	t.Run("the receiver of the root", func(t *testing.T) {
		selection := dagql.ValueSelection{Roots: []dagql.AnyResult{workdir}, Outputs: []dagql.SelectedValueOutput{{Result: workdir, Address: dagql.PersistedPartAddress{Part: "fs"}}}}
		require.NoError(t, cache.WithExportedValues(ctx, selection, uncompressed, func(_ context.Context, ex *dagql.ExportedValues) error {
			require.Equal(t, map[dagql.TransferOrdinal]int{
				transferOrdinalOf(t, cache, ex.Bundle, workdir):  1,
				transferOrdinalOf(t, cache, ex.Bundle, receiver): 1,
			}, transferOutputOrdinals(ex.Bundle), "the selected part, and its receiver's whole chain")
			return nil
		}))
	})
	t.Run("a delegating child", func(t *testing.T) {
		s1, _ := store.Build(t, s0, "leaf.txt", "leaf bytes")
		next := NewContainer(platform)
		next.FS.setValue(partTestDirectory(s1, "/"))
		leaf := attachDelegationChild(t, ctx, cache, srv, "a", "prefixLeaf", workdir, next)
		selection := dagql.ValueSelection{Roots: []dagql.AnyResult{leaf}, Outputs: []dagql.SelectedValueOutput{{Result: leaf, Address: dagql.PersistedPartAddress{Part: "fs"}}}}
		require.NoError(t, cache.WithExportedValues(ctx, selection, uncompressed, func(_ context.Context, ex *dagql.ExportedValues) error {
			require.Equal(t, map[dagql.TransferOrdinal]int{
				transferOrdinalOf(t, cache, ex.Bundle, leaf):     2,
				transferOrdinalOf(t, cache, ex.Bundle, receiver): 1,
			}, transferOutputOrdinals(ex.Bundle), "the withWorkdir delegates to its receiver's prefix")
			return nil
		}))
	})
}

// A part the stored record maps as absent, such as the exec metadata of a
// container built without an exec, is absent on the Cloud and never stored,
// and it stays absent when the record has expired: absence is part of the
// value's structure. The expired case sets the container's record expiry in
// the export, as the clock would, under a live root that depends on it.
func TestAvailablePartAbsentFromAStoredRecord(t *testing.T) {
	store := testutil.NewStore(t)
	ctx, a, srv := transferCache(t, store, "", "a")
	s0, _ := store.Build(t, nil, "base.txt", "base bytes")
	base := NewContainer(Platform{OS: "linux", Architecture: "amd64"})
	base.FS.setValue(partTestDirectory(s0, "/"))
	ctr := attachTransferObject(t, ctx, a, srv, "a", "noExec", base)
	child := NewContainer(base.Platform)
	child.FS, _ = CloneContainerDirectoryAccessor(ctx, base.FS)
	child.Config.WorkingDir = "/child"
	root := attachDelegationChild(t, ctx, a, srv, "a", "withWorkdir", ctr, child)
	var bundle dagql.ValueBundle
	require.NoError(t, a.WithExportedValues(ctx, dagql.ValueSelection{Roots: []dagql.AnyResult{root}}, config.RefConfig{}, func(_ context.Context, ex *dagql.ExportedValues) error {
		bundle = ex.Bundle
		return nil
	}))
	ctrOrdinal := transferOrdinalOf(t, a, bundle, ctr)

	for _, expired := range []bool{false, true} {
		t.Run(map[bool]string{false: "unexpired", true: "expired"}[expired], func(t *testing.T) {
			sent := bundle
			sent.Values = append([]dagql.TransferredValue(nil), bundle.Values...)
			if expired {
				for i := range sent.Values {
					if sent.Values[i].Ordinal == ctrOrdinal {
						sent.Values[i].ExpiresAtUnix = time.Now().Add(-time.Hour).Unix()
					}
				}
			}
			cloud, err := dagql.NewCache(ctx, "", nil, nil, dagql.WithBlobStore())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, cloud.CloseDiscardingPersistence()) })
			reply, err := cloud.MergeValues(ctx, "cache-a", sent)
			require.NoError(t, err)
			var number uint64
			for _, value := range reply.Values {
				if value.Ordinal == ctrOrdinal {
					number = value.Number
					if expired {
						require.Positive(t, value.ExpiresAtUnix)
						require.Less(t, value.ExpiresAtUnix, time.Now().Unix(), "the stored record has expired")
					}
				}
			}
			require.NotZero(t, number)
			got, err := cloud.AvailablePart(number, dagql.PersistedPartAddress{Part: ContainerPartExecMeta}, time.Now().Unix())
			require.NoError(t, err)
			require.Equal(t, dagql.PartAbsent, got.State)
			require.Equal(t, number, got.Donor)
			fs, err := cloud.AvailablePart(number, dagql.PersistedPartAddress{Part: ContainerPartFS}, time.Now().Unix())
			require.NoError(t, err)
			require.Equal(t, dagql.PartUnavailable, fs.State, "the fs has bytes, and none are stored")
		})
	}
}
