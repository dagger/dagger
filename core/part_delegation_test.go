package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
	"github.com/dagger/dagger/internal/testutil/cachetest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

// A Container's own parts and the receiver it holds the rest of, by its
// call alone, are what its routes delegate once a record is captured: the
// same metadata calls, on an exact receiver, hold every part but metadata as
// the receiver's. Those that drop or cover a mount don't hold every part.
func TestPartDelegatedPartsByTheCallAlone(t *testing.T) {
	t.Parallel()
	codec := foreignFamilyCodec("Container")
	fields := map[string]bool{"withMountedCache": false, "withoutMount": false}
	for _, field := range []string{"withWorkdir", "withEnvVariable", "withoutDefaultArgs", "__withSystemEnvVariable", "withEntrypoint", "withUnixSocket", "withoutUnixSocket", "withoutEnvVariable"} {
		fields[field] = true
	}
	for field, wantEvery := range fields {
		frame := &dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: field, Type: dagql.NewResultCallType((&Container{}).Type()), Receiver: &dagql.ResultCallRef{ResultID: 42}}
		receiver, own, every, ok := codec.DelegatedParts(frame)
		require.True(t, ok, field)
		require.EqualValues(t, 42, receiver, field)
		require.Equal(t, []dagql.PartKey{ContainerPartMetadata}, own, field)
		require.Equal(t, wantEvery, every, field)
	}
	for name, frame := range map[string]*dagql.ResultCall{
		"another field":       {Kind: dagql.ResultCallKindField, Field: "withExec", Type: dagql.NewResultCallType((&Container{}).Type()), Receiver: &dagql.ResultCallRef{ResultID: 42}},
		"a module's field":    {Kind: dagql.ResultCallKindField, Field: "withEnvVariable", Type: dagql.NewResultCallType((&Container{}).Type()), Receiver: &dagql.ResultCallRef{ResultID: 42}, Module: &dagql.ResultCallModule{Name: "user-defined"}},
		"an nth item":         {Kind: dagql.ResultCallKindField, Field: "withEnvVariable", Type: dagql.NewResultCallType((&Container{}).Type()), Receiver: &dagql.ResultCallRef{ResultID: 42}, Nth: 1},
		"no receiver":         {Kind: dagql.ResultCallKindField, Field: "withEnvVariable", Type: dagql.NewResultCallType((&Container{}).Type())},
		"an inexact receiver": {Kind: dagql.ResultCallKindField, Field: "withEnvVariable", Type: dagql.NewResultCallType((&Container{}).Type()), Receiver: &dagql.ResultCallRef{Call: &dagql.ResultCall{Field: "container"}}},
	} {
		_, _, _, ok := codec.DelegatedParts(frame)
		require.False(t, ok, name)
	}
	receiver, _, _, ok := foreignFamilyCodec("Directory").DelegatedParts(&dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: "withEnvVariable", Receiver: &dagql.ResultCallRef{ResultID: 42}})
	require.False(t, ok, "only a Container's parts")
	require.Zero(t, receiver)
}

// A sync of a container whose call dropped or covered a mount, over a
// receiver that completed elsewhere, completes the call's metadata and
// fetches nothing of the receiver's content. A read gets a part then.
func TestPartDelegationSyncOverAReceiverCompletedElsewhere(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"withoutMount", "withMountedCache"} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			aStore, bStore := testutil.NewStore(t), testutil.NewStore(t)
			actx, a, asrv := transferCache(t, aStore, "", "a")
			bctx, b, bsrv := transferCache(t, bStore, "", "b")
			for _, srv := range []*dagql.Server{asrv, bsrv} {
				srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*CacheVolume]{}))
			}
			platform := Platform{OS: "linux", Architecture: "amd64"}
			fsRef, _ := aStore.Build(t, nil, "payload", "rootfs bytes")
			mountRef, _ := aStore.Build(t, nil, "mounted", "mount bytes")
			base := NewContainer(platform)
			base.FS.setValue(partTestDirectory(fsRef, "/"))
			mounted := new(LazyAccessor[*Directory, *Container])
			mounted.setValue(partTestDirectory(mountRef, "/"))
			base.Mounts = ContainerMounts{{Target: "/mnt", DirectorySource: mounted}}
			root := attachTransferObject(t, actx, a, asrv, "a", "delegationBase", base)

			// child is a result of field on parent, holding mounts.
			child := func(parent dagql.ObjectResult[*Container], field string, mounts ContainerMounts, lazy Lazy[*Container]) dagql.ObjectResult[*Container] {
				value := &Container{
					FS:           new(LazyAccessor[*Directory, *Container]),
					MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
					Platform:     platform,
					Mounts:       mounts,
					Lazy:         lazy,
				}
				return attachDelegationChild(t, actx, a, asrv, "a", field, parent, value)
			}
			mountedDirectory := func() ContainerMounts {
				return ContainerMounts{{Target: "/mnt", DirectorySource: new(LazyAccessor[*Directory, *Container])}}
			}
			// The receiver's operation completes on A, so its record tells B so.
			receiver := child(root, "withEnvVariable", mountedDirectory(), &ContainerWithEnvVariableLazy{LazyState: NewLazyState(), Parent: root, Name: "FOO", Value: "bar"})
			require.NoError(t, a.Evaluate(actx, receiver))

			// The result's own operation is pending in its record.
			var result dagql.ObjectResult[*Container]
			switch field {
			case "withoutMount":
				result = child(receiver, field, nil, &ContainerWithoutMountLazy{LazyState: NewLazyState(), Parent: receiver, Target: "/mnt"})
			case "withMountedCache":
				volume := attachContainerPartsTestObject(t, actx, a, asrv, "a", "delegationVolume", NewCache("delegation", "ns", dagql.Null[dagql.ObjectResult[*Directory]](), CacheSharingModeShared, ""))
				mounts := ContainerMounts{{Target: "/mnt", CacheSource: &CacheMountSource{Volume: volume}}}
				result = child(receiver, field, mounts, &ContainerWithMountedCacheLazy{LazyState: NewLazyState(), Parent: receiver, Target: "/mnt", Cache: volume})
			}

			selection := dagql.ValueSelection{Roots: []dagql.AnyResult{result}, Outputs: []dagql.SelectedValueOutput{{Result: root, Address: dagql.PersistedPartAddress{Part: "fs"}}}}
			require.NoError(t, a.WithExportedValues(actx, selection, config.RefConfig{Compression: compression.New(compression.Uncompressed)}, func(_ context.Context, exported *dagql.ExportedValues) error {
				provider := &testutil.Provider{InfoReaderProvider: exported.Chains.Entries[0].Provider}
				b.SetPartContentSource(partTestContentSource{provider})
				reply, err := b.MergeValues(bctx, dagql.CloudCacheID, protocoltest.Download(exported.Bundle))
				require.NoError(t, err)
				loaded, err := b.LoadResultByResultID(bctx, "", bsrv, reply.Imported()[0].ResultID)
				require.NoError(t, err)
				got := loaded.(dagql.ObjectResult[*Container])

				require.NoError(t, b.Sync(bctx, got))
				require.Zero(t, provider.Reads.Load(), "a sync fetches nothing")
				require.False(t, dagql.CompletedElsewhere(got), "the result's own operation was not on record as completed")

				require.NoError(t, b.EvaluateParts(bctx, got, ContainerPartFS))
				require.Positive(t, provider.Reads.Load(), "a read fetches the part")
				dir, ok := got.Self().FS.Peek()
				require.True(t, ok)
				snapshot, ok := dir.Snapshot.Peek()
				require.True(t, ok)
				testutil.CheckFile(t, snapshot, "payload", "rootfs bytes")
				return nil
			}))
		})
	}
}

func TestPartDelegationPureRoutes(t *testing.T) {
	fields := []string{"withWorkdir", "withEnvVariable", "withoutDefaultArgs", "__withSystemEnvVariable", "withEntrypoint", "withMountedCache", "withoutMount", "withUnixSocket", "withoutUnixSocket", "withoutEnvVariable"}
	for _, field := range fields {
		t.Run(field, func(t *testing.T) {
			payload := persistedContainerPayload{Metadata: persistedContainerMetadata{Consumed: true, Value: persistedContainerMetadataValue{Platform: Platform{OS: "linux", Architecture: "amd64"}, Mounts: []persistedContainerMountPayload{{Target: "/cache", Kind: persistedContainerMountKindCache, CacheSourceResultID: 9}, {Target: "/kept", Kind: persistedContainerMountKindFile}}}}, Parts: map[dagql.PartKey]persistedContainerPart{
				"fs": {Kind: containerPartPending}, "execMeta": {Kind: containerPartPending}, "mount:/kept": {Kind: containerPartPending, ValueKind: containerPartFile, Role: "mount_file:1"},
			}}
			raw, err := json.Marshal(payload)
			require.NoError(t, err)
			frame := &dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: field, Type: dagql.NewResultCallType((&Container{}).Type()), Receiver: &dagql.ResultCallRef{ResultID: 42}}
			visit := dagql.PersistedPayloadVisit{Call: frame, Payload: raw, Path: dagql.PersistedRefPath{}.Field("items").Index(3)}
			for _, part := range []dagql.PartKey{"fs", "execMeta", "mount:/kept"} {
				route, err := foreignFamilyCodec("Container").RouteParts(visit, part)
				require.NoError(t, err)
				require.False(t, route.HasLazyOperation)
				require.Empty(t, route.WriteSet)
				require.Equal(t, visit.Path, route.Group.OutputPath)
				require.Equal(t, &dagql.PartDelegation{ParentResultID: 42, Address: dagql.PersistedPartAddress{Part: part}}, route.Delegation)
			}
			route, err := foreignFamilyCodec("Container").RouteParts(visit, "metadata")
			require.NoError(t, err)
			require.Nil(t, route.Delegation)
			for _, part := range []dagql.PartKey{"mount:/cache", "mount:/removed"} {
				_, err = foreignFamilyCodec("Container").RouteParts(visit, part)
				require.Error(t, err)
			}
			frame.Receiver = nil
			_, err = foreignFamilyCodec("Container").RouteParts(visit, "fs")
			require.ErrorContains(t, err, "exact receiver")
			frame.Receiver = &dagql.ResultCallRef{Call: &dagql.ResultCall{Field: "container"}}
			_, err = foreignFamilyCodec("Container").RouteParts(visit, "fs")
			require.ErrorContains(t, err, "exact receiver")
			frame.Module = &dagql.ResultCallModule{Name: "user-defined"}
			route, err = foreignFamilyCodec("Container").RouteParts(visit, "fs")
			require.NoError(t, err)
			require.Nil(t, route.Delegation)
			frame.Module = nil
			frame.Nth = 1
			route, err = foreignFamilyCodec("Container").RouteParts(visit, "fs")
			require.NoError(t, err)
			require.Nil(t, route.Delegation)
			frame.Nth = 0
			frame.Field = "unassessedField"
			route, err = foreignFamilyCodec("Container").RouteParts(visit, "fs")
			require.NoError(t, err)
			require.Nil(t, route.Delegation)
		})
	}
}

func attachDelegationChild(t testing.TB, ctx context.Context, cache *dagql.Cache, srv *dagql.Server, session, field string, parent dagql.ObjectResult[*Container], value *Container) dagql.ObjectResult[*Container] {
	t.Helper()
	id, err := cache.PersistedResultID(parent)
	require.NoError(t, err)
	// Each field the tests delegate through follows from its receiver.
	frame := &dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: field, Receiver: &dagql.ResultCallRef{ResultID: id}, Type: dagql.NewResultCallType(value.Type()), FollowsFromInputs: true}
	result, err := cache.GetOrInitCall(ctx, session, srv, &dagql.CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (dagql.AnyResult, error) { return dagql.NewObjectResultForCall(value, srv, frame) })
	require.NoError(t, err)
	return result.(dagql.ObjectResult[*Container])
}

func TestPartDelegationRealStore(t *testing.T) {
	for _, mode := range []string{"ready-parent", "pending-parent", "borrowed-sync", "native-restart", "ready-parent-over-chain", "ordinary-ready-tie", "child-chain-first", "late-child", "child-and-parent-failure"} {
		t.Run(mode, func(t *testing.T) {
			aStore, bStore := testutil.NewStore(t), testutil.NewStore(t)
			actx, a, asrv := transferCache(t, aStore, "", "a")
			ref, _ := aStore.Build(t, nil, "payload", "delegated bytes")
			base := NewContainer(Platform{OS: "linux", Architecture: "amd64"})
			base.FS.setValue(partTestDirectory(ref, "/"))
			parent := attachTransferObject(t, actx, a, asrv, "a", "delegationBase", base)
			child := NewContainer(base.Platform)
			child.FS, _ = CloneContainerDirectoryAccessor(actx, base.FS)
			child.Config.WorkingDir = "/child"
			child.Config.Env = []string{"KEEP=child"}
			result := attachDelegationChild(t, actx, a, asrv, "a", "withWorkdir", parent, child)
			if mode == "native-restart" {
				for _, depth := range []int{1, 8, 32} {
					t.Run(fmt.Sprint(depth), func(t *testing.T) { testNativeDelegationRestart(t, aStore, ref.SnapshotID(), depth) })
				}
				return
			}
			observed := &partObservedManager{SnapshotManager: bStore.Manager}
			bStore.Manager = observed
			bctx, b, bsrv := transferCache(t, bStore, filepath.Join(t.TempDir(), "b.db"), "b")
			if mode != "pending-parent" && mode != "child-chain-first" && mode != "late-child" && mode != "child-and-parent-failure" {
				localRef, _ := bStore.Build(t, nil, "payload", "delegated bytes")
				local := NewContainer(base.Platform)
				local.FS.setValue(partTestDirectory(localRef, "/"))
				attachTransferObject(t, bctx, b, bsrv, "b", "delegationBase", local)
			}
			selection := dagql.ValueSelection{Roots: []dagql.AnyResult{result}, Outputs: []dagql.SelectedValueOutput{{Result: parent, Address: dagql.PersistedPartAddress{Part: "fs"}}}}
			if mode == "ready-parent-over-chain" || mode == "child-chain-first" || mode == "child-and-parent-failure" {
				selection.Outputs = append(selection.Outputs, dagql.SelectedValueOutput{Result: result, Address: dagql.PersistedPartAddress{Part: "fs"}})
			}
			require.NoError(t, a.WithExportedValues(actx, selection, config.RefConfig{Compression: compression.New(compression.Uncompressed)}, func(_ context.Context, exported *dagql.ExportedValues) error {
				provider := &testutil.Provider{InfoReaderProvider: exported.Chains.Entries[0].Provider}
				b.SetPartContentSource(partTestContentSource{provider})
				importedReply, err := b.MergeValues(bctx, dagql.CloudCacheID, protocoltest.Download(exported.Bundle))
				imported := importedReply.Imported()
				require.NoError(t, err)
				loaded, err := b.LoadResultByResultID(bctx, "", bsrv, imported[0].ResultID)
				require.NoError(t, err)
				got := loaded.(dagql.ObjectResult[*Container])
				frame, err := b.ResultCallByResultID(bctx, "", imported[0].ResultID)
				require.NoError(t, err)
				parentID := frame.Receiver.ResultID
				parentHolds := func() int64 {
					for _, row := range b.DebugEGraphSnapshot().Results {
						if row.SharedResultID == parentID {
							return row.IncomingOwnershipCount
						}
					}
					t.Fatal("exact parent disappeared")
					return 0
				}
				if mode == "ready-parent" || mode == "borrowed-sync" || mode == "ready-parent-over-chain" || mode == "ordinary-ready-tie" {
					exact, err := b.LoadResultByResultID(bctx, "", bsrv, parentID)
					require.NoError(t, err)
					prepareCtx := bctx
					if mode == "borrowed-sync" {
						prepareCtx = engine.ContextWithClientMetadata(bctx, &engine.ClientMetadata{ClientID: "parent-preparation", SessionID: "parent-preparation"})
					}
					require.NoError(t, b.EvaluateParts(prepareCtx, exact, ContainerPartFS))
					if mode == "borrowed-sync" {
						// Evaluation wakes its caller before the worker drops its parent
						// hold. Exclude that hold from the child-sync failure baseline.
						cachetest.ReleaseSessionAndWait(t, prepareCtx, b, "parent-preparation")
					}
				}
				addDonor := func() {
					ref, _ := bStore.Build(t, nil, "payload", "delegated bytes")
					donor := NewContainer(base.Platform)
					donor.FS.setValue(partTestDirectory(ref, "/"))
					row := attachTransferObject(t, bctx, b, bsrv, "b", "ordinaryDonor", donor)
					require.NoError(t, b.TeachCallEquivalentToResult(bctx, "b", frame, row))
				}
				if mode == "ordinary-ready-tie" {
					addDonor()
				}
				require.NoError(t, b.EvaluateParts(bctx, got, ContainerPartMetadata))
				require.Zero(t, provider.Reads.Load())
				if mode == "child-and-parent-failure" {
					testChildAndParentChainFailure(t, bctx, b, got, provider)
					return nil
				}
				switch mode {
				case "late-child":
					testLateChildDelegation(t, bctx, b, got, provider, addDonor)
				case "borrowed-sync":
					// A delegated child's snapshot is its parent's, which the
					// parent holds, so the child borrows it and its owner sync
					// writes nothing. An attach would fail loudly.
					before, pins, releases, attaches := parentHolds(), observed.pins.Load(), observed.pinReleaseAttempts.Load(), observed.ownerAttempts.Load()
					observed.failOwner.Store(true)
					require.NoError(t, b.EvaluateParts(bctx, got, ContainerPartFS))
					require.Equal(t, attaches, observed.ownerAttempts.Load(), "a delegated child attaches no owner lease")
					observed.failOwner.Store(false)
					require.Equal(t, before, parentHolds(), "temporary parent hold released")
					require.Equal(t, pins+1, observed.pins.Load())
					require.Equal(t, releases+1, observed.pinReleaseAttempts.Load(), "child pin released once its sync succeeds")
					var fsLinks []dagql.PersistedSnapshotRefLink
					for _, row := range b.DebugEGraphSnapshot().Results {
						if row.SharedResultID == imported[0].ResultID {
							fsLinks = row.SnapshotLinks
						}
					}
					require.NotEmpty(t, fsLinks)
					for _, link := range fsLinks {
						require.True(t, link.Borrowed, "child link %+v is borrowed", link)
					}
				}
				require.NoError(t, b.EvaluateParts(bctx, got, ContainerPartFS))
				require.Equal(t, "/child", got.Self().Config.WorkingDir)
				require.Equal(t, []string{"KEEP=child"}, got.Self().Config.Env)
				dir, ok := got.Self().FS.Peek()
				require.True(t, ok)
				snapshot, ok := dir.Snapshot.Peek()
				require.True(t, ok)
				testutil.CheckFile(t, snapshot, "payload", "delegated bytes")
				assertDelegationRoute(t, bctx, b, bsrv, provider, mode, parentID, snapshot.SnapshotID())
				return nil
			}))
		})
	}
}

// testLateChildDelegation starts the parent's chain download, adds an
// ordinary donor while it is blocked, installs the child's part from that
// donor, and checks the waiter still completes only with the parent.
func testLateChildDelegation(t *testing.T, bctx context.Context, b *dagql.Cache, got dagql.ObjectResult[*Container], provider *testutil.Provider, addDonor func()) {
	t.Helper()
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	provider.BeforeRead = func(ctx context.Context, _ ocispec.Descriptor) error {
		once.Do(func() { close(started) })
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
	done := make(chan error, 1)
	go func() { done <- b.EvaluateParts(bctx, got, ContainerPartFS) }()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("parent did not start")
	}
	addDonor()
	require.NoError(t, b.RunLazyTask(bctx, got, "obtain:fs", dagql.LazyTaskSpec{Body: func(ctx context.Context) error {
		address := dagql.PersistedPartAddress{Part: "fs"}
		source, err := b.AcquireEquivalentPartSource(ctx, got, address)
		if err != nil {
			return err
		}
		require.NotNil(t, source)
		permit, outcome, err := b.TryAcquire(ctx, got, address, dagql.PartTaskFromContext(ctx))
		if err != nil {
			return err
		}
		require.Equal(t, dagql.GateGranted, outcome)
		return b.InstallReadyPart(ctx, got, source, permit)
	}}))
	select {
	case err := <-done:
		t.Fatalf("waiter returned before parent completed: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	require.NoError(t, <-done)
}

// testChildAndParentChainFailure fails both chain reads and checks that the
// child's evaluation reports both causes as an unavailable part.
func testChildAndParentChainFailure(t *testing.T, bctx context.Context, b *dagql.Cache, got dagql.ObjectResult[*Container], provider *testutil.Provider) {
	t.Helper()
	childFailure, parentFailure := errors.New("child chain failed"), errors.New("parent chain failed")
	provider.BeforeRead = func(context.Context, ocispec.Descriptor) error {
		if provider.Reads.Load() == 1 {
			return childFailure
		}
		return parentFailure
	}
	err := b.EvaluateParts(bctx, got, ContainerPartFS)
	require.ErrorIs(t, err, childFailure)
	require.ErrorIs(t, err, parentFailure)
	require.ErrorIs(t, err, dagql.ErrUnavailablePart)
	require.EqualValues(t, 2, provider.Reads.Load())
	require.Equal(t, uint64(1), b.PartsWithoutSource()["call_run"], "the part had no source and no operation, so its call ran again, and is counted")
}

// assertDelegationRoute checks the route that served the child's fs for the
// mode: delegation installs the exact parent's fs snapshot, unless a donor or
// the child's own chain served the part, and chain reads happen only where the
// parent was pending.
func assertDelegationRoute(t *testing.T, bctx context.Context, b *dagql.Cache, bsrv *dagql.Server, provider *testutil.Provider, mode string, parentID uint64, childSnapshot string) {
	t.Helper()
	parent, err := b.LoadResultByResultID(bctx, "", bsrv, parentID)
	require.NoError(t, err)
	record, err := b.CapturePersistedRecord(bctx, parent)
	require.NoError(t, err)
	shared := false
	for _, link := range record.SnapshotLinks {
		shared = shared || link.RefKey == childSnapshot
	}
	if mode == "ordinary-ready-tie" || mode == "child-chain-first" || mode == "late-child" {
		require.False(t, shared, "the child's fs came from a donor or its own chain, not its parent")
	} else {
		require.True(t, shared, "the child's fs is its parent's, by delegation")
	}
	if mode == "pending-parent" || mode == "child-chain-first" || mode == "late-child" {
		require.Positive(t, provider.Reads.Load())
	} else {
		require.Zero(t, provider.Reads.Load())
	}
}

func testNativeDelegationRestart(t *testing.T, store *testutil.Store, snapshotID string, depth int) {
	path := filepath.Join(t.TempDir(), "native.db")
	ctx, cache, srv := transferCache(t, store, path, "native")
	ref, err := store.Manager.GetBySnapshotID(ctx, snapshotID)
	require.NoError(t, err)
	base := NewContainer(Platform{OS: "linux", Architecture: "amd64"})
	base.FS.setValue(partTestDirectory(ref, "/"))
	parent := attachTransferObject(t, ctx, cache, srv, "native", "nativeParent", base)
	payload := persistedContainerPayload{Metadata: persistedContainerMetadata{Consumed: true, Value: persistedContainerMetadataValue{Platform: base.Platform}}, Parts: map[dagql.PartKey]persistedContainerPart{"fs": {Kind: containerPartPending}, "execMeta": {Kind: containerPartAbsent}}}
	child := parent
	for range depth {
		value := NewContainer(base.Platform)
		value.acquiredOutput.Store(&containerAcquiredOutput{Payload: payload, Revision: 1})
		child = attachDelegationChild(t, ctx, cache, srv, "native", "withWorkdir", child, value)
		require.False(t, requireDescribedAsEncoded(t, ctx, dagql.NewPersistEncodeContext(cache, 0, nil), value), "an acquired output is described from its encoding")
	}
	id, err := cache.PersistedResultID(child)
	require.NoError(t, err)
	require.NoError(t, cache.ReleaseSession(ctx, "native"))
	require.NoError(t, cache.Close(ctx))
	store.Reload(t)
	observed := &partObservedManager{SnapshotManager: store.Manager}
	store.Manager = observed
	ctx, cache, srv = transferCache(t, store, path, "reopened")
	require.Zero(t, observed.bodies.Load())
	loaded, err := cache.LoadResultByResultID(ctx, "", srv, id)
	require.NoError(t, err)
	for row := id; ; {
		value, err := cache.LoadResultByResultID(ctx, "", srv, row)
		require.NoError(t, err)
		record, err := cache.CapturePersistedRecord(ctx, value)
		require.NoError(t, err)
		require.False(t, record.Envelope.Imported, "native row %d restored as imported", row)
		if record.Call.Receiver == nil {
			break
		}
		row = record.Call.Receiver.ResultID
	}
	started := time.Now()
	observed.ownerAttempts.Store(0)
	observed.accessorRefs.Store(0)
	require.NoError(t, cache.EvaluateParts(ctx, loaded, ContainerPartFS))
	t.Logf("native delegation depth=%d bookkeeping latency=%s pins=%d owner-syncs=%d independent-accessor-refs=%d", depth, time.Since(started), observed.pins.Load(), observed.ownerAttempts.Load(), observed.accessorRefs.Load())
	require.EqualValues(t, depth, observed.pins.Load())
	record, err := cache.CapturePersistedRecord(ctx, loaded)
	require.NoError(t, err)
	require.Equal(t, snapshotID, record.SnapshotLinks[0].RefKey)
	require.Zero(t, observed.bodies.Load())
	require.Equal(t, dagql.CachePersistenceResetNone, cache.PersistenceResetReason(), fmt.Sprint(cache.PersistenceResetReason()))
}
