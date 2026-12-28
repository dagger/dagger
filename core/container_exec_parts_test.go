package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
)

type containerPartsTestSuccessfulExecOp struct {
	*ContainerExecLazy
}

func (op *containerPartsTestSuccessfulExecOp) EvaluateContainerGroup(ctx context.Context, ctr *Container, group dagql.LazyGroupKey) error {
	if group != ContainerLazyGroupExecOutputs {
		return op.ContainerExecLazy.EvaluateContainerGroup(ctx, ctr, group)
	}
	return op.State.LazyState.EvaluateGroup(ctx, "test.containerExec", group, func(ctx context.Context) error {
		cache, err := dagql.EngineCache(ctx)
		if err != nil {
			return err
		}
		parts := []dagql.PartKey{ContainerPartFS}
		for _, mnt := range ctr.Mounts {
			if mnt.DirectorySource != nil || mnt.FileSource != nil {
				parts = append(parts, ContainerPartMount(mnt.Target))
			}
		}
		return cache.EvaluateParts(ctx, op.State.Parent, parts...)
	})
}

func TestContainerExecSuccessConsumesFinalReadOnlyMount(t *testing.T) {
	metaParent := &cacheVolumeTestImmutableRef{id: "exec-ro-parent", snapshotID: "exec-ro"}
	metaChild := &cacheVolumeTestImmutableRef{id: "exec-ro-child", snapshotID: "exec-ro"}
	snapshotManager := &cacheVolumeTestSnapshotManager{
		immutableBySnapshotID: map[string]bkcache.ImmutableRef{"exec-ro": metaChild},
	}
	queryServer := &cacheVolumeTestQueryServer{
		mockServer:   &mockServer{},
		cacheManager: snapshotManager,
	}
	ctx, cache, srv, sessionID := newContainerPartsTestCtxWithQueryServer(t, queryServer)
	ctx = ContextWithQuery(ctx, &Query{Server: queryServer})

	baseOp := &containerPartsTestBaseOp{
		LazyState:      NewLazyState(),
		mountTargets:   []string{"/ro"},
		mountSnapshots: map[string]bkcache.ImmutableRef{"/ro": metaParent},
	}
	base := &Container{
		FS:           new(LazyAccessor[*Directory, *Container]),
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
		Mounts: ContainerMounts{{
			Target:          "/ro",
			Readonly:        true,
			DirectorySource: new(LazyAccessor[*Directory, *Container]),
		}},
		Lazy: baseOp,
	}
	baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "exec-final-base", base)
	child := newExecPartsTestChild(t, baseRes, base)
	child.Lazy = &containerPartsTestSuccessfulExecOp{ContainerExecLazy: child.Lazy.(*ContainerExecLazy)}
	childRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "exec-final-child", child)
	pendingRecipe, err := child.Lazy.EncodePersisted(ctx, dagql.NewPersistEncodeContext(cache, 0, nil))
	require.NoError(t, err)

	require.NoError(t, cache.EvaluateParts(ctx, childRes, ContainerPartExecMeta))
	require.Equal(t, 1, baseOp.mountRunsFor("/ro"))
	mountedDir, ok := child.mountAt("/ro").DirectorySource.Peek()
	require.True(t, ok)
	mountedSnapshot, ok := mountedDir.Snapshot.Peek()
	require.True(t, ok)
	require.Same(t, metaChild, mountedSnapshot)
	require.NotNil(t, child.lazyOpForRouting())
	require.Nil(t, child.LazyEvalFunc())
	require.False(t, dagql.HasPendingLazyEvaluation(childRes))

	encoded, err := child.EncodePersistedObject(ctx, dagql.NewPersistEncodeContext(cache, 0, nil))
	require.NoError(t, err)
	var persisted struct {
		Metadata struct {
			Consumed bool `json:"consumed"`
		} `json:"metadata"`
		Parts    map[dagql.PartKey]persistedContainerPart `json:"parts"`
		LazyJSON json.RawMessage                          `json:"lazyJSON"`
	}
	require.NoError(t, json.Unmarshal(encoded.JSON, &persisted))
	require.True(t, persisted.Metadata.Consumed)
	require.JSONEq(t, string(pendingRecipe), string(persisted.LazyJSON))
	require.Equal(t, containerPartDirectory, persisted.Parts[ContainerPartMount("/ro")].Kind)

	// A container the engine builds always has a platform. This one was
	// built without, and the empty platform's encoding doesn't decode.
	child.Platform = Platform{OS: "linux", Architecture: "amd64"}
	execCall := &dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: "withExec", Type: dagql.NewResultCallType(child.Type())}
	require.True(t, requireDescribedAsEncoded(t, ctx, dagql.NewPersistEncodeContext(cache, 0, execCall), child))
}

func newExecPartsTestChild(t *testing.T, baseRes dagql.ObjectResult[*Container], base *Container) *Container {
	t.Helper()
	clonedMounts, err := CloneContainerMounts(t.Context(), base.Mounts)
	require.NoError(t, err)
	child := &Container{
		Config:       CloneContainerImageConfig(base.Config),
		Mounts:       clonedMounts,
		FS:           new(LazyAccessor[*Directory, *Container]),
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
	}
	require.NoError(t, child.WithExec(t.Context(), baseRes, ContainerExecOpts{
		Args: []string{"/bin/false"},
	}, nil, dagql.ObjectResult[*Module]{}, nil))
	return child
}

// containerExecTestRun is a withExec whose command writes fs and reads none
// of its mounts.
type containerExecTestRun struct {
	*ContainerExecLazy
	fs bkcache.ImmutableRef
	// meta is the command's execMeta output, if the test reads it.
	meta bkcache.ImmutableRef
	runs atomic.Int32
}

func (op *containerExecTestRun) EvaluateContainerGroup(ctx context.Context, ctr *Container, group dagql.LazyGroupKey) error {
	if group != ContainerLazyGroupExecOutputs {
		return op.ContainerExecLazy.EvaluateContainerGroup(ctx, ctr, group)
	}
	return op.State.LazyState.EvaluateGroup(ctx, "test.containerExec", group, func(context.Context) error {
		op.runs.Add(1)
		ctr.ensureFSAccessor().SetValue(partTestDirectory(op.fs, "/"))
		if op.meta != nil {
			ctr.ensureMetaSnapshotAccessor().SetValue(op.meta)
		}
		return nil
	})
}

// containerExecPair is two withExecs that take each other's run: they differ
// only in the parent they mount read-only, and the two parents, of one mounted
// content, are taught equal. Neither parent's mount is filled, so an exec
// copies it only when it is read.
type containerExecPair struct {
	store    *testutil.Store
	ctx      context.Context
	cache    *dagql.Cache
	a, b     dagql.ObjectResult[*Container]
	aOp, bOp *containerExecTestRun
	xOp, yOp *containerPartsTestBaseOp
}

func newContainerExecPair(t *testing.T) containerExecPair {
	t.Helper()
	store := testutil.NewStore(t)
	ctx, cache, srv := transferCache(t, store, "", "s")
	parentOf := func(field string) (dagql.ObjectResult[*Container], *containerPartsTestBaseOp) {
		ref, _ := store.Build(t, nil, "mounted", "parents")
		op := &containerPartsTestBaseOp{
			LazyState:      NewLazyState(),
			mountTargets:   []string{"/ro"},
			mountSnapshots: map[string]bkcache.ImmutableRef{"/ro": ref},
		}
		ctr := NewContainer(Platform{OS: "linux", Architecture: "amd64"})
		ctr.Mounts = ContainerMounts{{Target: "/ro", Readonly: true, DirectorySource: new(LazyAccessor[*Directory, *Container])}}
		ctr.Lazy = op
		return attachTransferObject(t, ctx, cache, srv, "s", field, ctr), op
	}
	// Each parent's field is a real lazy kind, so a record of it can merge.
	x, xOp := parentOf("withoutMount")
	y, yOp := parentOf("withoutDirectory")
	execOf := func(parent dagql.ObjectResult[*Container], written string) (dagql.ObjectResult[*Container], *containerExecTestRun) {
		child := newExecPartsTestChild(t, parent, parent.Self())
		child.Platform = parent.Self().Platform
		fs, _ := store.Build(t, nil, "written", written)
		op := &containerExecTestRun{ContainerExecLazy: child.Lazy.(*ContainerExecLazy), fs: fs}
		child.Lazy = op
		id, err := cache.PersistedResultID(parent)
		require.NoError(t, err)
		frame := &dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: "withExec", Receiver: &dagql.ResultCallRef{ResultID: id}, Type: dagql.NewResultCallType(child.Type())}
		res, err := cache.GetOrInitCall(ctx, "s", srv, &dagql.CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (dagql.AnyResult, error) {
			return dagql.NewObjectResultForCall(child, srv, frame)
		})
		require.NoError(t, err)
		return res.(dagql.ObjectResult[*Container]), op
	}
	a, aOp := execOf(x, "a")
	b, bOp := execOf(y, "b")
	for _, parent := range []dagql.AnyResult{x, y} {
		require.NoError(t, cache.TeachContentDigest(ctx, parent, digest.FromString("the same parent")))
	}
	return containerExecPair{store: store, ctx: ctx, cache: cache, a: a, b: b, aOp: aOp, bOp: bOp, xOp: xOp, yOp: yOp}
}

// requireGiversRun checks that b holds what a's command wrote, its own mount,
// and that its command didn't run.
func (pair containerExecPair) requireGiversRun(t *testing.T) {
	t.Helper()
	ofA, err := dagql.ValueDigest(pair.ctx, pair.a)
	require.NoError(t, err)
	ofB, err := dagql.ValueDigest(pair.ctx, pair.b)
	require.NoError(t, err)
	require.Equal(t, ofA, ofB)

	require.NoError(t, pair.cache.EvaluateParts(pair.ctx, pair.b, ContainerPartFS, ContainerPartMount("/ro")))
	require.Equal(t, int32(1), pair.aOp.runs.Load())
	require.Equal(t, int32(0), pair.bOp.runs.Load())
	require.Equal(t, 1, pair.yOp.mountRunsFor("/ro"))
	fsDir, ok := pair.b.Self().FS.Peek()
	require.True(t, ok)
	ref, ok := fsDir.Snapshot.Peek()
	require.True(t, ok)
	testutil.CheckFile(t, ref, "written", "a")
}

// evaluate demands a part without waiting for it.
func (pair containerExecPair) evaluate(ctx context.Context, res dagql.AnyResult, part dagql.PartKey) <-chan error {
	done := make(chan error, 1)
	go func() { done <- pair.cache.EvaluateParts(ctx, res, part) }()
	return done
}

func requireDone(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the demand did not return")
	}
}

// holdMountCopy holds op's mount where it is until release, which the test's
// end does too. entered closes once it is held.
func holdMountCopy(t *testing.T, op *containerPartsTestBaseOp) (entered <-chan struct{}, release func()) {
	in, out := make(chan struct{}), make(chan struct{})
	release = sync.OnceFunc(func() { close(out) })
	t.Cleanup(release)
	op.mountBodyHook = func(string) {
		close(in)
		<-out
	}
	return in, release
}

// manageGate has res get its parts through part acquisition from here on, as
// an entry does that a source was once found for.
func manageGate(t *testing.T, ctx context.Context, cache *dagql.Cache, res dagql.AnyResult, part dagql.PartKey) {
	t.Helper()
	require.NoError(t, cache.RunLazyTask(ctx, res, "test.manageGate", dagql.LazyTaskSpec{Body: func(ctx context.Context) error {
		permit, outcome, err := cache.TryAcquire(ctx, res, dagql.PersistedPartAddress{Part: part}, dagql.PartTaskFromContext(ctx))
		if err != nil {
			return err
		}
		if outcome != dagql.GateGranted {
			return fmt.Errorf("manage the gate: outcome %v", outcome)
		}
		permit.Release()
		return nil
	}}))
}

var errNotServed = errors.New("no entry serves the call")

var sessionsAnew atomic.Int32

// callAnew makes res's call in a session of its own, which holds no entry, and
// returns what answers it, or errNotServed.
func callAnew(t *testing.T, ctx context.Context, cache *dagql.Cache, res dagql.AnyResult) (uint64, error) {
	t.Helper()
	frame, err := res.ResultCall()
	require.NoError(t, err)
	session := fmt.Sprintf("later-%d", sessionsAnew.Add(1))
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: session, SessionID: session})
	hit, err := cache.GetOrInitCall(ctx, session, dagql.CurrentDagqlServer(ctx), &dagql.CallRequest{ResultCall: frame}, func(context.Context) (dagql.AnyResult, error) {
		return nil, errNotServed
	})
	if err != nil {
		return 0, err
	}
	id, err := cache.PersistedResultID(hit)
	require.NoError(t, err)
	require.NoError(t, cache.ReleaseSession(ctx, session))
	return id, nil
}

func requireServedAnew(t *testing.T, ctx context.Context, cache *dagql.Cache, res dagql.AnyResult) {
	t.Helper()
	id, err := cache.PersistedResultID(res)
	require.NoError(t, err)
	served, err := callAnew(t, ctx, cache, res)
	require.NoError(t, err)
	require.Equal(t, id, served)
}

// Copying a read-only mount from the parent is none of a withExec's run. An
// exec whose mount was read before its command ran still takes another's run,
// and one whose command ran without copying its mount gives its run. The taker
// makes its own mount from its own parent.
func TestContainerExecRunBesideAReadOnlyMount(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ mountReadFirst, bySavedOperation bool }{
		"the taker's mount is read first":                        {mountReadFirst: true},
		"the taker's mount is read first by its saved operation": {mountReadFirst: true, bySavedOperation: true},
		"the giver ran without copying its mount":                {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pair := newContainerExecPair(t)
			if tc.bySavedOperation {
				manageGate(t, pair.ctx, pair.cache, pair.b, ContainerPartFS)
			}
			if tc.mountReadFirst {
				require.NoError(t, pair.cache.EvaluateParts(pair.ctx, pair.b, ContainerPartMount("/ro")))
				require.Equal(t, 1, pair.yOp.mountRunsFor("/ro"))
			}
			require.NoError(t, pair.cache.EvaluateParts(pair.ctx, pair.a, ContainerPartFS))
			require.Equal(t, 0, pair.xOp.mountRunsFor("/ro"))
			pair.requireGiversRun(t)
			// Its mount, copied by its saved operation or before the run,
			// closed nothing.
			requireServedAnew(t, pair.ctx, pair.cache, pair.b)
		})
	}

	// The mount the taker has yet to copy is none of its step.
	t.Run("the taker has run its step with its mount still to copy", func(t *testing.T) {
		t.Parallel()
		pair := newContainerExecPair(t)
		require.NoError(t, pair.cache.EvaluateParts(pair.ctx, pair.a, ContainerPartFS))
		require.NoError(t, pair.cache.EvaluateParts(pair.ctx, pair.b, ContainerPartFS, ContainerPartExecMeta))
		require.True(t, pair.b.Self().HasPendingLazyComputation())
		require.False(t, pair.b.Self().HasPendingOwnStep())
	})
}

// containerPartsTestSavedBaseOp is containerPartsTestBaseOp with a saved form,
// for a record to hold.
type containerPartsTestSavedBaseOp struct{ *containerPartsTestBaseOp }

func (containerPartsTestSavedBaseOp) EncodePersisted(context.Context, *dagql.PersistEncodeContext) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}

// exportExec exports res, a withExec, for a store, and returns the bundle and the
// place of its row there.
func exportExec(t *testing.T, ctx context.Context, cache *dagql.Cache, res dagql.AnyResult) (exported dagql.ValueBundle, exec int) {
	t.Helper()
	require.NoError(t, cache.WithExportedValues(ctx, dagql.ValueSelection{Roots: []dagql.AnyResult{res}, ForStore: true}, config.RefConfig{Compression: compression.New(compression.Uncompressed)}, func(_ context.Context, values *dagql.ExportedValues) error {
		exported = values.Bundle
		return nil
	}))
	exec = slices.IndexFunc(exported.Rows, func(row dagql.TransferredValue) bool { return row.About.Field == "withExec" })
	require.GreaterOrEqual(t, exec, 0)
	return exported, exec
}

// downloadWithOffers is what a store that has the offered parts of the bundle's row
// in place exec sends of the bundle.
func downloadWithOffers(bundle dagql.ValueBundle, exec int, offers ...dagql.PersistedPartOffer) dagql.ValueBundle {
	sent := protocoltest.Download(bundle)
	offerParts(&sent, exec, offers...)
	return sent
}

// offerParts has a bundle offer parts of its row in place exec.
func offerParts(sent *dagql.ValueBundle, exec int, offers ...dagql.PersistedPartOffer) {
	for _, offer := range offers {
		wire := dagql.WirePartOffer(offer)
		sent.Outputs = append(sent.Outputs, dagql.TransferredOutput{Ordinal: sent.Rows[exec].Ordinal, Address: wire.Address, State: "completed", Value: &wire.Value, Chain: &wire.Chain, Owner: &wire.Owner})
	}
}

// downloadWithExecs is what a store sends of a bundle once it has what each withExec
// in it made that has run, as an engine uploads that after the records.
func downloadWithExecs(bundle dagql.ValueBundle) dagql.ValueBundle {
	sent := protocoltest.Download(bundle)
	for i, row := range sent.Rows {
		if row.Run != nil && row.Record.Call != nil && row.Record.Call.Field == "withExec" {
			offerParts(&sent, i, containerTestOffer(ContainerPartFS, containerPartDirectory), containerTestOffer(ContainerPartExecMeta, containerPartSnapshot))
		}
	}
	return sent
}

// A mount its saved record holds because it was copied is none of the step, so
// the record names no run, and says that the mount is a copy. Nor does the record
// of an engine that gets it, and the mount's bytes with it.
func TestContainerRecordWithOnlyACopiedMountNamesNoRun(t *testing.T) {
	t.Parallel()
	pair := newContainerExecPair(t)
	// An export needs a saved form of the parent's operation.
	pair.bOp.State.Parent.Self().Lazy = containerPartsTestSavedBaseOp{pair.yOp}
	require.NoError(t, pair.cache.EvaluateParts(pair.ctx, pair.b, ContainerPartMount("/ro")))

	namesNoRun := func(bundle dagql.ValueBundle, exec int) {
		t.Helper()
		row := bundle.Rows[exec]
		require.Nil(t, row.Run, "its command hasn't run")
		require.False(t, row.Parts.Ran())
	}
	exported, exec := exportExec(t, pair.ctx, pair.cache, pair.b)
	namesNoRun(exported, exec)
	mount := dagql.PersistedPartAddress{Part: ContainerPartMount("/ro")}
	require.Contains(t, exported.Rows[exec].Parts.Copied, mount)

	store := testutil.NewStore(t)
	ctx, second, srv := transferCache(t, store, "", "second")
	sent := downloadWithOffers(exported, exec, dagql.PersistedPartOffer{
		Address: mount,
		Value:   dagql.SnapshotValue{Kind: "directory", Path: "/"},
	})
	landed, err := second.MergeValues(ctx, dagql.CloudCacheID, sent)
	require.NoError(t, err)
	for _, value := range landed.Values {
		if value.Ordinal != sent.Rows[exec].Ordinal {
			continue
		}
		res, err := second.LoadResultByResultID(ctx, "second", srv, value.Number)
		require.NoError(t, err)
		namesNoRun(exportExec(t, ctx, second, res))
		return
	}
	t.Fatal("the exec's record landed nowhere")
}

// containerTestOffer is an offer of a part of a kind, with a chain an engine
// can hold.
func containerTestOffer(part dagql.PartKey, kind string) dagql.PersistedPartOffer {
	blob := digest.FromString("offered " + string(part))
	return dagql.PersistedPartOffer{
		Address: dagql.PersistedPartAddress{Part: part},
		Value:   dagql.SnapshotValue{Kind: kind, Path: "/"},
		Chain: dagql.OfferedChain{
			Layers: []bkcache.ExportLayer{{Descriptor: ocispecs.Descriptor{
				MediaType:   ocispecs.MediaTypeImageLayerGzip,
				Digest:      blob,
				Size:        1 << 20,
				Annotations: map[string]string{"containerd.io/uncompressed": digest.FromString("uncompressed " + string(part)).String()},
			}}},
			Addresses:  map[digest.Digest]dagql.BlobAddress{blob: {URL: "https://blobs.example/" + blob.Encoded(), ExpiresAtUnix: time.Now().Add(time.Hour).Unix()}},
			RenewalKey: "renewal " + string(part),
		},
	}
}

// An exec copies its read-only mounts rather than makes them, so a record of
// its run that holds one pending gives the run once its own outputs are all
// offered, and no sooner.
func TestContainerExecRunCrossesWithAMountPending(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		offered []dagql.PersistedPartOffer
		given   bool
	}{
		"with its outputs offered": {offered: []dagql.PersistedPartOffer{containerTestOffer(ContainerPartFS, containerPartDirectory), containerTestOffer(ContainerPartExecMeta, containerPartSnapshot)}, given: true},
		"with an output missing":   {offered: []dagql.PersistedPartOffer{containerTestOffer(ContainerPartFS, containerPartDirectory)}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newContainerExecPair(t)
			a.aOp.meta, _ = a.store.Build(t, nil, "meta", "meta")
			// An export needs a saved form of the parent's operation.
			a.aOp.State.Parent.Self().Lazy = containerPartsTestSavedBaseOp{a.xOp}
			require.NoError(t, a.cache.EvaluateParts(a.ctx, a.a, ContainerPartFS))
			require.Equal(t, 0, a.xOp.mountRunsFor("/ro"))

			exported, exec := exportExec(t, a.ctx, a.cache, a.a)
			run := exported.Rows[exec].Run
			require.NotNil(t, run)

			b := newContainerExecPair(t)
			holdsRun := func() bool {
				value, err := dagql.ValueDigest(b.ctx, b.a)
				require.NoError(t, err)
				return value == run.Value()
			}
			require.False(t, holdsRun())
			_, err := b.cache.MergeValues(b.ctx, dagql.CloudCacheID, downloadWithOffers(exported, exec, tc.offered...))
			require.NoError(t, err)
			require.Equal(t, tc.given, holdsRun())
		})
	}
}

// An exec sent before its metadata ran has a record that holds its parent's
// mounts. It copies the read-only one, and the record says so, for a store names
// a run once it has all that the run made.
func TestContainerExecRecordBeforeItsMetadataNamesItsCopies(t *testing.T) {
	t.Parallel()
	pair := newContainerExecPair(t)
	// An export needs a saved form of the parent's operation.
	pair.aOp.State.Parent.Self().Lazy = containerPartsTestSavedBaseOp{pair.xOp}

	exported, exec := exportExec(t, pair.ctx, pair.cache, pair.a)
	row := exported.Rows[exec]
	var payload persistedContainerPayload
	require.NoError(t, json.Unmarshal(row.Record.Envelope.ObjectJSON, &payload))
	require.False(t, payload.Metadata.Consumed, "the exec's metadata hasn't run")
	require.ElementsMatch(t, []dagql.PersistedPartAddress{{Part: ContainerPartMetadata}, {Part: ContainerPartMount("/ro")}}, row.Parts.Copied)
	pending := map[dagql.PartKey]bool{}
	for _, part := range row.Parts.Declared {
		pending[part.Address.Part] = part.State == "pending"
	}
	for _, made := range []dagql.PartKey{ContainerPartFS, ContainerPartExecMeta} {
		require.True(t, pending[made], "%s is still to be made", made)
	}
}

// containerEnvTestOp is a withEnvVariable whose metadata, its whole step, can
// be held where it is.
type containerEnvTestOp struct {
	*ContainerWithEnvVariableLazy
	hold func()
}

func (op *containerEnvTestOp) EvaluateContainerGroup(ctx context.Context, ctr *Container, group dagql.LazyGroupKey) error {
	if group == ContainerLazyGroupMetadata && op.hold != nil {
		op.hold()
	}
	return op.ContainerWithEnvVariableLazy.EvaluateContainerGroup(ctx, ctr, group)
}

// containerEnvPair is two withEnvVariables that take each other's run: they
// differ only in their parents, which are taught equal. a's session holds
// nothing else.
type containerEnvPair struct {
	ctx, giver context.Context
	cache      *dagql.Cache
	a, b       dagql.ObjectResult[*Container]
	bOp        *containerEnvTestOp
}

func newContainerEnvPair(t *testing.T) containerEnvPair {
	t.Helper()
	store := testutil.NewStore(t)
	ctx, cache, srv := transferCache(t, store, "", "s")
	giver := engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: "giver", SessionID: "giver"})
	parentOf := func(field string) dagql.ObjectResult[*Container] {
		ctr := NewContainer(Platform{OS: "linux", Architecture: "amd64"})
		ctr.Lazy = &containerPartsTestBaseOp{LazyState: NewLazyState()}
		return attachTransferObject(t, ctx, cache, srv, "s", field, ctr)
	}
	x, y := parentOf("x"), parentOf("y")
	envOf := func(ctx context.Context, session string, parent dagql.ObjectResult[*Container], persistable bool) (dagql.ObjectResult[*Container], *containerEnvTestOp) {
		child := NewContainer(parent.Self().Platform)
		op := &containerEnvTestOp{ContainerWithEnvVariableLazy: &ContainerWithEnvVariableLazy{LazyState: NewLazyState(), Parent: parent, Name: "K", Value: "v"}}
		child.Lazy = op
		id, err := cache.PersistedResultID(parent)
		require.NoError(t, err)
		frame := &dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: "withEnvVariable", Receiver: &dagql.ResultCallRef{ResultID: id}, Type: dagql.NewResultCallType(child.Type())}
		res, err := cache.GetOrInitCall(ctx, session, srv, &dagql.CallRequest{ResultCall: frame, IsPersistable: persistable}, func(context.Context) (dagql.AnyResult, error) {
			return dagql.NewObjectResultForCall(child, srv, frame)
		})
		require.NoError(t, err)
		return res.(dagql.ObjectResult[*Container]), op
	}
	a, _ := envOf(giver, "giver", x, false)
	b, bOp := envOf(ctx, "s", y, true)
	for _, parent := range []dagql.AnyResult{x, y} {
		require.NoError(t, cache.TeachContentDigest(ctx, parent, digest.FromString("the same parent")))
	}
	return containerEnvPair{ctx: ctx, giver: giver, cache: cache, a: a, b: b, bOp: bOp}
}

func (pair containerEnvPair) valueDigests(t *testing.T) (a, b digest.Digest) {
	t.Helper()
	a, err := dagql.ValueDigest(pair.giver, pair.a)
	require.NoError(t, err)
	b, err = dagql.ValueDigest(pair.ctx, pair.b)
	require.NoError(t, err)
	return a, b
}

// An operation that only changes metadata has its whole step there: an entry
// computing its metadata takes no other's run, and one that took a run closes
// when its saved operation computes the metadata itself.
func TestContainerMetadataStepRun(t *testing.T) {
	t.Parallel()

	t.Run("taken before the taker computes it", func(t *testing.T) {
		t.Parallel()
		pair := newContainerEnvPair(t)
		require.NoError(t, pair.cache.EvaluateParts(pair.giver, pair.a, ContainerPartMetadata))
		ofA, ofB := pair.valueDigests(t)
		require.Equal(t, ofA, ofB)
		require.NoError(t, pair.cache.EvaluateParts(pair.ctx, pair.b, ContainerPartMetadata))
		requireServedAnew(t, pair.ctx, pair.cache, pair.b)
	})

	t.Run("not taken while the taker computes it", func(t *testing.T) {
		t.Parallel()
		pair := newContainerEnvPair(t)
		entered, release := make(chan struct{}), make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseOnce)
		pair.bOp.hold = func() {
			close(entered)
			<-release
		}
		computed := make(chan error, 1)
		go func() { computed <- pair.cache.EvaluateParts(pair.ctx, pair.b, ContainerPartMetadata) }()
		<-entered
		require.NoError(t, pair.cache.EvaluateParts(pair.giver, pair.a, ContainerPartMetadata))
		releaseOnce()
		requireDone(t, computed)
		ofA, ofB := pair.valueDigests(t)
		require.NotEqual(t, ofA, ofB)
	})

	// The taker keeps the entry it took the run from past that one's session.
	// Where that entry comes to depend on the taker, the taker keeps it no
	// longer, and it goes with its session.
	for name, giverGone := range map[string]bool{
		"taken from the giver's entry once its session is gone":  false,
		"computed by the saved operation once the giver is gone": true,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pair := newContainerEnvPair(t)
			require.NoError(t, pair.cache.EvaluateParts(pair.giver, pair.a, ContainerPartMetadata))
			ofA, ofB := pair.valueDigests(t)
			require.Equal(t, ofA, ofB)
			if giverGone {
				require.NoError(t, pair.cache.AddExplicitDependency(pair.ctx, pair.a, pair.b, "the giver's entry depends on the taker"))
			}
			require.NoError(t, pair.cache.ReleaseSession(pair.giver, "giver"))
			requireServedAnew(t, pair.ctx, pair.cache, pair.b)

			require.NoError(t, pair.cache.EvaluateParts(pair.ctx, pair.b, ContainerPartMetadata))
			if giverGone {
				_, err := callAnew(t, pair.ctx, pair.cache, pair.b)
				require.ErrorIs(t, err, errNotServed)
				return
			}
			requireServedAnew(t, pair.ctx, pair.cache, pair.b)
		})
	}
}

// A copy under way, which can last as long as its parent's steps, keeps
// neither entry from the other's run.
func TestContainerExecRunBesideACopyUnderWay(t *testing.T) {
	t.Parallel()

	// The taker's demand finds the giver's run while the giver copies its
	// mount, and doesn't run its own command.
	t.Run("the giver is copying", func(t *testing.T) {
		t.Parallel()
		pair := newContainerExecPair(t)
		require.NoError(t, pair.cache.EvaluateParts(pair.ctx, pair.b, ContainerPartMetadata))
		require.NoError(t, pair.cache.EvaluateParts(pair.ctx, pair.a, ContainerPartFS))
		entered, release := holdMountCopy(t, pair.xOp)
		copied := pair.evaluate(pair.ctx, pair.a, ContainerPartMount("/ro"))
		<-entered

		requireDone(t, pair.evaluate(pair.ctx, pair.b, ContainerPartFS))
		pair.requireGiversRun(t)

		release()
		requireDone(t, copied)
	})

	// The taker takes the run while it copies its own mount. What is demanded
	// of it meanwhile waits for the copy, without going round a retry loop.
	t.Run("the taker is copying", func(t *testing.T) {
		t.Parallel()
		pair := newContainerExecPair(t)
		require.NoError(t, pair.cache.EvaluateParts(pair.ctx, pair.b, ContainerPartMetadata))
		entered, release := holdMountCopy(t, pair.yOp)
		copied := pair.evaluate(pair.ctx, pair.b, ContainerPartMount("/ro"))
		<-entered
		require.NoError(t, pair.cache.EvaluateParts(pair.ctx, pair.a, ContainerPartFS))

		logs := &partSourceLogs{}
		ctx := logs.into(pair.ctx)
		again := pair.evaluate(ctx, pair.b, ContainerPartMount("/ro"))
		fs := pair.evaluate(ctx, pair.b, ContainerPartFS)
		require.Never(t, func() bool {
			return len(again) > 0 || len(fs) > 0
		}, 2*time.Second, 50*time.Millisecond, "a demand returned while the copy was held")
		require.NotContains(t, logs.text(), "not making progress")

		release()
		requireDone(t, copied)
		requireDone(t, again)
		requireDone(t, fs)
		pair.requireGiversRun(t)
	})
}

// The user-visible headline: a metadata read on an exec child settles
// metadata by delegation and runs nothing, while demanding an exec
// output attempts the run. (In a real engine the failing exec surfaces
// at the first output demand; here the run's attempt fails at the query
// lookup, which proves the same routing without an engine.)
func TestContainerExecMetadataReadRunsNothing(t *testing.T) {
	t.Parallel()
	ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)

	baseOp := &containerPartsTestBaseOp{
		LazyState: NewLazyState(),
		workdir:   "/base",
		env:       []string{"FOO=bar"},
	}
	base := &Container{
		FS:           new(LazyAccessor[*Directory, *Container]),
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
		Lazy:         baseOp,
	}
	baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "exec-parts-base", base)

	child := newExecPartsTestChild(t, baseRes, base)
	childRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "exec-parts-child", child)

	// Metadata reads run nothing: no exec, no parent snapshot work.
	require.NoError(t, cache.EvaluateParts(ctx, childRes, ContainerPartMetadata))
	require.Equal(t, "/base", child.Config.WorkingDir)
	require.Equal(t, []string{"FOO=bar"}, child.Config.Env)
	require.Equal(t, int32(0), baseOp.fsRuns.Load())
	require.True(t, dagql.HasPendingLazyEvaluation(childRes))

	// Demanding an exec output attempts the run: the parent's rootfs is
	// materialized for mounting and the body proceeds to the process
	// setup, which fails without an engine. The failure leaves the group
	// retryable and the settled metadata untouched.
	err := cache.EvaluateParts(ctx, childRes, ContainerPartExecMeta)
	require.Error(t, err)
	require.Equal(t, int32(1), baseOp.fsRuns.Load())
	require.NoError(t, cache.EvaluateParts(ctx, childRes, ContainerPartMetadata))
	err = cache.EvaluateParts(ctx, childRes, ContainerPartExecMeta)
	require.Error(t, err)

	// Whole-result evaluation (sync) fails on the same run while the
	// metadata read above succeeded: the failing exec surfaces at output
	// demands, never at metadata reads.
	require.Error(t, cache.Evaluate(ctx, childRes))
}

// A read-only mount whose source is pending stays pending across
// metadata reads, and demanding that one mount part forces exactly the
// parent's mount group - not the rootfs, not the exec.
func TestContainerExecReadOnlyMountStaysPending(t *testing.T) {
	t.Parallel()
	ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)

	baseOp := &containerPartsTestBaseOp{
		LazyState:    NewLazyState(),
		workdir:      "/base",
		mountTargets: []string{"/ro"},
	}
	base := &Container{
		FS:           new(LazyAccessor[*Directory, *Container]),
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
		Mounts: ContainerMounts{{
			Target:          "/ro",
			Readonly:        true,
			DirectorySource: new(LazyAccessor[*Directory, *Container]),
		}},
		Lazy: baseOp,
	}
	baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "exec-parts-ro-base", base)

	child := newExecPartsTestChild(t, baseRes, base)
	childRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "exec-parts-ro-child", child)

	// The metadata read settles the mount list shape and nothing else:
	// the read-only mount's source chain stays pending.
	require.NoError(t, cache.EvaluateParts(ctx, childRes, ContainerPartMetadata))
	require.Equal(t, 0, baseOp.mountRunsFor("/ro"))
	require.Equal(t, int32(0), baseOp.fsRuns.Load())
	roMnt := child.mountAt("/ro")
	require.NotNil(t, roMnt)
	_, roSet := roMnt.DirectorySource.Peek()
	require.False(t, roSet)

	// Demanding the mount part delegates exactly that part: the parent's
	// mount group runs, its fs group does not, and the exec never runs.
	require.NoError(t, cache.EvaluateParts(ctx, childRes, ContainerPartMount("/ro")))
	require.Equal(t, 1, baseOp.mountRunsFor("/ro"))
	require.Equal(t, int32(0), baseOp.fsRuns.Load())
	_, roSet = child.mountAt("/ro").DirectorySource.Peek()
	require.True(t, roSet)
	require.True(t, dagql.HasPendingLazyEvaluation(childRes))
}

// A read-only file mount is not an output of the exec: its part
// delegates to the parent's mount and the exec never runs, while a
// writable file mount's part is the exec's output.
func TestContainerExecReadOnlyFileMountIsNotOutput(t *testing.T) {
	t.Parallel()
	ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)

	baseOp := &containerPartsTestBaseOp{
		LazyState:    NewLazyState(),
		mountTargets: []string{"/ro"},
	}
	base := &Container{
		FS:           new(LazyAccessor[*Directory, *Container]),
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
		Mounts: ContainerMounts{
			{Target: "/ro", Readonly: true, FileSource: new(LazyAccessor[*File, *Container])},
			{Target: "/rw", FileSource: new(LazyAccessor[*File, *Container])},
		},
		Lazy: baseOp,
	}
	baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "exec-parts-ro-file-base", base)

	child := newExecPartsTestChild(t, baseRes, base)
	childRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "exec-parts-ro-file-child", child)

	exec := child.Lazy.(*ContainerExecLazy)
	groups, err := exec.ContainerLazyGroups(ctx, child, []dagql.PartKey{ContainerPartMount("/ro")})
	require.NoError(t, err)
	require.Equal(t, []dagql.LazyGroupKey{containerDelegationGroup(ContainerPartMount("/ro"))}, groups)
	groups, err = exec.ContainerLazyGroups(ctx, child, []dagql.PartKey{ContainerPartMount("/rw")})
	require.NoError(t, err)
	require.Equal(t, []dagql.LazyGroupKey{ContainerLazyGroupExecOutputs}, groups)

	require.NoError(t, cache.EvaluateParts(ctx, childRes, ContainerPartMount("/ro")))
	require.Equal(t, 1, baseOp.mountRunsFor("/ro"))
	require.Equal(t, int32(0), baseOp.fsRuns.Load())
	roFile, ok := child.mountAt("/ro").FileSource.Peek()
	require.True(t, ok)
	roPath, _ := roFile.File.Peek()
	require.Equal(t, "/ro", roPath)
	_, rwSet := child.mountAt("/rw").FileSource.Peek()
	require.False(t, rwSet)
	require.True(t, dagql.HasPendingLazyEvaluation(childRes))
}

func TestContainerExecEvaluatesParentMountsConcurrently(t *testing.T) {
	t.Parallel()
	ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)

	entered := make(chan string, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseBodies := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseBodies()
	baseOp := &containerPartsTestBaseOp{
		LazyState:    NewLazyState(),
		mountTargets: []string{"/one", "/two"},
		mountBodyHook: func(target string) {
			entered <- target
			<-release
		},
	}
	base := &Container{
		FS:           new(LazyAccessor[*Directory, *Container]),
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
		Mounts: ContainerMounts{
			{Target: "/one", Readonly: true, DirectorySource: new(LazyAccessor[*Directory, *Container])},
			{Target: "/two", Readonly: true, DirectorySource: new(LazyAccessor[*Directory, *Container])},
		},
		Lazy: baseOp,
	}
	baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "exec-concurrent-mounts-base", base)
	child := newExecPartsTestChild(t, baseRes, base)
	childRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "exec-concurrent-mounts-child", child)

	eval := make(chan error, 1)
	go func() {
		eval <- cache.EvaluateParts(ctx, childRes, ContainerPartExecMeta)
	}()

	seen := map[string]bool{}
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for len(seen) < 2 {
		select {
		case target := <-entered:
			seen[target] = true
		case <-timer.C:
			t.Fatal("parent mount bodies did not run concurrently")
		}
	}
	releaseBodies()
	select {
	case err := <-eval:
		require.Error(t, err)
	case <-timer.C:
		t.Fatal("exec evaluation did not return")
	}
	require.Equal(t, 1, baseOp.mountRunsFor("/one"))
	require.Equal(t, 1, baseOp.mountRunsFor("/two"))
}

// Deliberate pin of the council-ruled VolatileEnv corner: the exec's
// metadata delegates the parent's volatile names verbatim - the old
// whole-body evaluation additionally FILTERED the list to
// session-resolvable names as a side effect of resolving values, so an
// expand=true reference to a volatile name whose session binding is
// gone previously expanded to the empty string after an evaluated exec.
// It now errors explicitly. Resolved values stay local to the run (a
// snapshot body must not write metadata); consumers read names.
func TestContainerExecMetadataKeepsVolatileNamesAndExpandErrors(t *testing.T) {
	t.Parallel()
	ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)

	baseOp := &containerPartsTestBaseOp{
		LazyState:   NewLazyState(),
		workdir:     "/base",
		volatileEnv: []string{"FOO=stale"},
	}
	base := &Container{
		FS:           new(LazyAccessor[*Directory, *Container]),
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
		Lazy:         baseOp,
	}
	baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "volatile-pin-base", base)

	child := newExecPartsTestChild(t, baseRes, base)
	childRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "volatile-pin-child", child)

	require.NoError(t, cache.EvaluateParts(ctx, childRes, ContainerPartMetadata))
	// The name survives the exec's metadata settle unfiltered.
	require.Equal(t, []string{"FOO=stale"}, child.VolatileEnv)

	// Expanding a volatile name errors explicitly instead of silently
	// expanding to empty.
	_, err := ExpandContainerInput(child, "$FOO", true)
	require.Error(t, err)
	require.Contains(t, err.Error(), `expand cannot be used with volatile env variable "FOO"`)
}
