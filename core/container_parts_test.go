package core

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	bkcache "github.com/dagger/dagger/engine/snapshots"
)

// containerPartsTestBaseOp is a refined test op standing in for a
// pending base container (in real chains: an exec): a cheap metadata
// body and a separate fs body, so tests can observe which of a parent's
// groups a child demand actually forces.
type containerPartsTestBaseOp struct {
	LazyState

	metaRuns     atomic.Int32
	fsRuns       atomic.Int32
	execMetaRuns atomic.Int32

	workdir        string
	env            []string
	volatileEnv    []string
	platform       Platform
	metaSnapshot   bkcache.ImmutableRef
	mountSnapshots map[string]bkcache.ImmutableRef
	// mountTargets are read-only directory or file mounts whose sources
	// this op fills, each in its own group. mountRuns counts per target.
	mountTargets []string
	mountRunsMu  sync.Mutex
	mountRuns    map[string]int
	// mountBodyHook, when set, runs inside each mount group's body before
	// it returns (used to rendezvous concurrent group completions).
	mountBodyHook func(target string)
	// metaBodyHook and fsBodyHook, when set, run inside the metadata and
	// the fs group's body before it returns.
	metaBodyHook func()
	fsBodyHook   func()
	fsErr        error
}

type containerPartsTestDirectorySourceOp struct {
	LazyState
	runs atomic.Int32
}

func (op *containerPartsTestDirectorySourceOp) Evaluate(ctx context.Context, dir *Directory) error {
	return dir.evaluateLazy(ctx, &op.LazyState, "test.directorySource", func(context.Context) error {
		op.runs.Add(1)
		dir.Dir.SetValue("/source")
		dir.SetSnapshot(nil)
		return nil
	})
}

func (op *containerPartsTestDirectorySourceOp) AttachDependencies(context.Context, func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	return nil, nil
}

func (op *containerPartsTestDirectorySourceOp) EncodePersisted(context.Context, *dagql.PersistEncodeContext) (json.RawMessage, error) {
	return nil, nil
}

type containerPartsTestFileSourceOp struct {
	LazyState
	runs atomic.Int32
}

func (op *containerPartsTestFileSourceOp) Evaluate(ctx context.Context, file *File) error {
	return file.evaluateLazy(ctx, &op.LazyState, "test.fileSource", func(context.Context) error {
		op.runs.Add(1)
		file.File.SetValue("/source/file")
		file.SetSnapshot(nil)
		return nil
	})
}

func (op *containerPartsTestFileSourceOp) AttachDependencies(context.Context, func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	return nil, nil
}

func (op *containerPartsTestFileSourceOp) EncodePersisted(context.Context, *dagql.PersistEncodeContext) (json.RawMessage, error) {
	return nil, nil
}

func (op *containerPartsTestBaseOp) mountRunsFor(target string) int {
	op.mountRunsMu.Lock()
	defer op.mountRunsMu.Unlock()
	return op.mountRuns[target]
}

var _ LazyContainerParts = (*containerPartsTestBaseOp)(nil)

func (op *containerPartsTestBaseOp) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return dagql.ObjectResult[*Container]{}
}

func (op *containerPartsTestBaseOp) Evaluate(ctx context.Context, ctr *Container) error {
	return ctr.evaluateAllLazyGroups(ctx, op)
}

func (op *containerPartsTestBaseOp) AttachDependencies(context.Context, func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	return nil, nil
}

func (op *containerPartsTestBaseOp) EncodePersisted(context.Context, *dagql.PersistEncodeContext) (json.RawMessage, error) {
	return nil, nil
}

func (op *containerPartsTestBaseOp) ContainerLazyGroups(_ context.Context, ctr *Container, parts []dagql.PartKey) ([]dagql.LazyGroupKey, error) {
	return templateAContainerGroups(ctr, parts)
}

func (op *containerPartsTestBaseOp) EvaluateContainerGroup(ctx context.Context, ctr *Container, group dagql.LazyGroupKey) error {
	switch group {
	case ContainerLazyGroupMetadata:
		return op.LazyState.EvaluateGroup(ctx, "test.base", group, func(context.Context) error {
			op.metaRuns.Add(1)
			ctr.Config.WorkingDir = op.workdir
			ctr.Config.Env = append([]string(nil), op.env...)
			ctr.VolatileEnv = append([]string(nil), op.volatileEnv...)
			if op.platform.OS != "" {
				ctr.Platform = op.platform
			}
			if op.metaBodyHook != nil {
				op.metaBodyHook()
			}
			return nil
		})
	case containerDelegationGroup(ContainerPartFS):
		return op.LazyState.EvaluateGroup(ctx, "test.base", group, func(context.Context) error {
			op.fsRuns.Add(1)
			if op.fsErr != nil {
				return op.fsErr
			}
			dir := &Directory{
				Dir:      new(LazyAccessor[string, *Directory]),
				Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
			}
			dir.Dir.SetValue("/")
			dir.Snapshot.SetValue(nil)
			ctr.ensureFSAccessor().SetValue(dir)
			if op.fsBodyHook != nil {
				op.fsBodyHook()
			}
			return nil
		})
	case containerDelegationGroup(ContainerPartExecMeta):
		return op.LazyState.EvaluateGroup(ctx, "test.base", group, func(context.Context) error {
			op.execMetaRuns.Add(1)
			if op.metaSnapshot != nil {
				ctr.ensureMetaSnapshotAccessor().SetValue(op.metaSnapshot)
			}
			return nil
		})
	default:
		for _, target := range op.mountTargets {
			if group != containerDelegationGroup(ContainerPartMount(target)) {
				continue
			}
			return op.LazyState.EvaluateGroup(ctx, "test.base", group, func(context.Context) error {
				op.mountRunsMu.Lock()
				if op.mountRuns == nil {
					op.mountRuns = make(map[string]int)
				}
				op.mountRuns[target]++
				op.mountRunsMu.Unlock()
				mnt := ctr.mountAt(target)
				if mnt == nil {
					return fmt.Errorf("test base op: no mount at %q", target)
				}
				snapshot := op.mountSnapshots[target]
				if mnt.FileSource != nil {
					file := &File{
						File:     new(LazyAccessor[string, *File]),
						Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *File]),
					}
					file.File.SetValue(target)
					file.Snapshot.SetValue(snapshot)
					mnt.FileSource.SetValue(file)
				} else {
					dir := &Directory{
						Dir:      new(LazyAccessor[string, *Directory]),
						Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
					}
					dir.Dir.SetValue("/")
					dir.Snapshot.SetValue(snapshot)
					mnt.DirectorySource.SetValue(dir)
				}
				if op.mountBodyHook != nil {
					op.mountBodyHook(target)
				}
				return nil
			})
		}
		// execMeta: nothing ever ran, nothing to fill.
		return op.LazyState.EvaluateGroup(ctx, "test.base", group, nil)
	}
}

func newContainerPartsTestCtx(t *testing.T) (context.Context, *dagql.Cache, *dagql.Server, string) {
	return newContainerPartsTestCtxWithQueryServer(t, &mockServer{})
}

func newContainerPartsTestCtxWithQueryServer(t *testing.T, queryServer Server) (context.Context, *dagql.Cache, *dagql.Server, string) {
	t.Helper()
	ctx := engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{
		ClientID:  "container-parts-test-client",
		SessionID: "container-parts-test-session",
	})
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, cache.CloseDiscardingPersistence())
	})
	ctx = dagql.ContextWithCache(ctx, cache)
	query := &Query{Server: queryServer}
	srv := newCoreDagqlServerForTest(t, query)
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Container]{}))
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*CacheVolume]{}))
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Volume]{}))
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Secret]{}))
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Socket]{}))
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Directory]{}))
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*File]{}))
	return ctx, cache, srv, "container-parts-test-session"
}

func attachContainerPartsTestResult(
	t *testing.T,
	ctx context.Context,
	cache *dagql.Cache,
	srv *dagql.Server,
	sessionID, op string,
	ctr *Container,
) dagql.ObjectResult[*Container] {
	t.Helper()
	frame := &dagql.ResultCall{
		Kind:              dagql.ResultCallKindSynthetic,
		SyntheticOp:       op,
		Type:              dagql.NewResultCallType((&Container{}).Type()),
		FollowsFromInputs: containerPartsTestFollows(ctr.Lazy),
	}
	resAny, err := cache.GetOrInitCall(ctx, sessionID, srv, &dagql.CallRequest{ResultCall: frame}, func(context.Context) (dagql.AnyResult, error) {
		return dagql.NewObjectResultForCall(ctr, srv, frame)
	})
	require.NoError(t, err)
	return resAny.(dagql.ObjectResult[*Container])
}

// containerPartsTestFollows reports whether the schema declares that the field
// lazy stands for follows from its inputs.
func containerPartsTestFollows(lazy Lazy[*Container]) bool {
	switch lazy.(type) {
	case *ContainerExecLazy, *containerExecTestRun, *ContainerVolatileExecCacheHitLazy,
		*ContainerWithEnvFileVariablesLazy, *ContainerWithVolatileVariableLazy, *ContainerWithMountedPathDockerfileCompatLazy:
		return false
	}
	return true
}

func attachContainerPartsTestObject[T dagql.Typed](
	t *testing.T,
	ctx context.Context,
	cache *dagql.Cache,
	srv *dagql.Server,
	sessionID, op string,
	value T,
) dagql.ObjectResult[T] {
	t.Helper()
	frame := &dagql.ResultCall{
		Kind:        dagql.ResultCallKindSynthetic,
		SyntheticOp: op,
		Type:        dagql.NewResultCallType(value.Type()),
	}
	resAny, err := cache.GetOrInitCall(ctx, sessionID, srv, &dagql.CallRequest{ResultCall: frame}, func(context.Context) (dagql.AnyResult, error) {
		return dagql.NewObjectResultForCall(value, srv, frame)
	})
	require.NoError(t, err)
	return resAny.(dagql.ObjectResult[T])
}

func TestContainerFinalDelegationSweepDoesNotStartParentWork(t *testing.T) {
	t.Parallel()
	ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)

	baseOp := &containerPartsTestBaseOp{LazyState: NewLazyState()}
	base := &Container{
		FS:           new(LazyAccessor[*Directory, *Container]),
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
		Lazy:         baseOp,
	}
	baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "final-delegation-base", base)
	child := &Container{
		FS:           new(LazyAccessor[*Directory, *Container]),
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
		Lazy: &ContainerWithEnvVariableLazy{
			LazyState: NewLazyState(),
			Parent:    baseRes,
			Name:      "FOO",
			Value:     "bar",
		},
	}
	childRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "final-delegation-child", child)

	require.NoError(t, cache.EvaluateParts(ctx, childRes, ContainerPartMetadata))
	require.Equal(t, int32(0), baseOp.fsRuns.Load())
	_, fsSet := child.FS.Peek()
	require.False(t, fsSet)
	require.NotNil(t, child.lazyOpForRouting())
}

func TestContainerMetadataOnlyMountMutationParts(t *testing.T) {
	tests := []struct {
		name       string
		apply      func(*testing.T, context.Context, *dagql.Cache, *dagql.Server, string, dagql.ObjectResult[*Container], *Container) Lazy[*Container]
		assert     func(*testing.T, context.Context, *Container)
		consumeAll bool
	}{
		{
			name: "mounted cache",
			apply: func(t *testing.T, ctx context.Context, cache *dagql.Cache, srv *dagql.Server, sessionID string, parent dagql.ObjectResult[*Container], child *Container) Lazy[*Container] {
				cacheVolume := &CacheVolume{snapshot: &cacheVolumeTestMutableRef{}}
				cacheRes := attachContainerPartsTestObject(t, ctx, cache, srv, sessionID, "mount-parts-cache", cacheVolume)
				_, err := child.WithMountedCache(ctx, "/cache", cacheRes)
				require.NoError(t, err)
				return &ContainerWithMountedCacheLazy{LazyState: NewLazyState(), Parent: parent, Target: "/cache", Cache: cacheRes}
			},
			assert: func(t *testing.T, _ context.Context, child *Container) {
				mnt := child.mountAt("/cache")
				require.NotNil(t, mnt)
				require.NotNil(t, mnt.CacheSource)
			},
		},
		{
			name: "mounted temp",
			apply: func(t *testing.T, ctx context.Context, _ *dagql.Cache, _ *dagql.Server, _ string, parent dagql.ObjectResult[*Container], child *Container) Lazy[*Container] {
				_, err := child.WithMountedTemp(ctx, "/tmp", 1024, false)
				require.NoError(t, err)
				return &ContainerWithMountedTempLazy{LazyState: NewLazyState(), Parent: parent, Target: "/tmp", Size: 1024}
			},
			assert: func(t *testing.T, _ context.Context, child *Container) {
				mnt := child.mountAt("/tmp")
				require.NotNil(t, mnt)
				require.Equal(t, 1024, mnt.TmpfsSource.Size)
			},
		},
		{
			name: "mounted volume",
			apply: func(t *testing.T, ctx context.Context, cache *dagql.Cache, srv *dagql.Server, sessionID string, parent dagql.ObjectResult[*Container], child *Container) Lazy[*Container] {
				volumeRes := attachContainerPartsTestObject(t, ctx, cache, srv, sessionID, "mount-parts-volume", &Volume{})
				_, err := child.WithMountedVolume(ctx, "/volume", volumeRes, true)
				require.NoError(t, err)
				return &ContainerWithMountedVolumeLazy{LazyState: NewLazyState(), Parent: parent, Target: "/volume", Volume: volumeRes, Readonly: true}
			},
			assert: func(t *testing.T, _ context.Context, child *Container) {
				mnt := child.mountAt("/volume")
				require.NotNil(t, mnt)
				require.NotNil(t, mnt.VolumeSource)
				require.True(t, mnt.Readonly)
			},
		},
		{
			name: "mounted secret",
			apply: func(t *testing.T, ctx context.Context, cache *dagql.Cache, srv *dagql.Server, sessionID string, parent dagql.ObjectResult[*Container], child *Container) Lazy[*Container] {
				secretRes := attachContainerPartsTestObject(t, ctx, cache, srv, sessionID, "mount-parts-secret", &Secret{NameVal: "test"})
				_, err := child.WithMountedSecret(ctx, parent, "/secret", secretRes, "", 0o400)
				require.NoError(t, err)
				return &ContainerWithMountedSecretLazy{LazyState: NewLazyState(), Parent: parent, Target: "/secret", Source: secretRes, Mode: 0o400}
			},
			assert: func(t *testing.T, _ context.Context, child *Container) {
				require.NotEmpty(t, child.Secrets)
				secret := child.Secrets[len(child.Secrets)-1]
				require.Equal(t, "/secret", secret.MountPath)
				require.Equal(t, fs.FileMode(0o400), secret.Mode)
			},
		},
		{
			name: "mounted cache shadows snapshot mount",
			apply: func(t *testing.T, ctx context.Context, cache *dagql.Cache, srv *dagql.Server, sessionID string, parent dagql.ObjectResult[*Container], child *Container) Lazy[*Container] {
				cacheVolume := &CacheVolume{snapshot: &cacheVolumeTestMutableRef{}}
				cacheRes := attachContainerPartsTestObject(t, ctx, cache, srv, sessionID, "mount-parts-cache-shadow", cacheVolume)
				_, err := child.WithMountedCache(ctx, "/old", cacheRes)
				require.NoError(t, err)
				return &ContainerWithMountedCacheLazy{LazyState: NewLazyState(), Parent: parent, Target: "/old", Cache: cacheRes}
			},
			assert: func(t *testing.T, ctx context.Context, child *Container) {
				mnt := child.mountAt("/old")
				require.NotNil(t, mnt)
				require.NotNil(t, mnt.CacheSource)
				groups, err := child.lazyOpForRouting().(LazyContainerParts).ContainerLazyGroups(ctx, child, nil)
				require.NoError(t, err)
				require.NotContains(t, groups, containerDelegationGroup(ContainerPartMount("/old")))
			},
			consumeAll: true,
		},
		{
			name: "without mount",
			apply: func(t *testing.T, ctx context.Context, _ *dagql.Cache, _ *dagql.Server, _ string, parent dagql.ObjectResult[*Container], child *Container) Lazy[*Container] {
				_, err := child.WithoutMount(ctx, "/old")
				require.NoError(t, err)
				return &ContainerWithoutMountLazy{LazyState: NewLazyState(), Parent: parent, Target: "/old"}
			},
			assert: func(t *testing.T, ctx context.Context, child *Container) {
				require.Nil(t, child.mountAt("/old"))
				groups, err := child.Lazy.(LazyContainerParts).ContainerLazyGroups(ctx, child, nil)
				require.NoError(t, err)
				require.NotContains(t, groups, containerDelegationGroup(ContainerPartMount("/old")))
			},
		},
		{
			name: "with unix socket",
			apply: func(t *testing.T, ctx context.Context, cache *dagql.Cache, srv *dagql.Server, sessionID string, parent dagql.ObjectResult[*Container], child *Container) Lazy[*Container] {
				socketRes := attachContainerPartsTestObject(t, ctx, cache, srv, sessionID, "mount-parts-socket", &Socket{Kind: SocketKindUnixOpaque})
				_, err := child.WithUnixSocketFromParent(ctx, parent, "/socket", socketRes, "")
				require.NoError(t, err)
				return &ContainerWithUnixSocketLazy{LazyState: NewLazyState(), Parent: parent, Target: "/socket", Source: socketRes}
			},
			assert: func(t *testing.T, _ context.Context, child *Container) {
				require.Equal(t, "/socket", child.Sockets[len(child.Sockets)-1].ContainerPath)
			},
		},
		{
			name: "without unix socket",
			apply: func(t *testing.T, ctx context.Context, _ *dagql.Cache, _ *dagql.Server, _ string, parent dagql.ObjectResult[*Container], child *Container) Lazy[*Container] {
				_, err := child.WithoutUnixSocket(ctx, "/old.sock")
				require.NoError(t, err)
				return &ContainerWithoutUnixSocketLazy{LazyState: NewLazyState(), Parent: parent, Target: "/old.sock"}
			},
			assert: func(t *testing.T, _ context.Context, child *Container) {
				for _, socket := range child.Sockets {
					require.NotEqual(t, "/old.sock", socket.ContainerPath)
				}
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)
			baseOp := &containerPartsTestBaseOp{
				LazyState:    NewLazyState(),
				workdir:      "/",
				mountTargets: []string{"/old"},
			}
			base := &Container{
				FS:           new(LazyAccessor[*Directory, *Container]),
				MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
				Mounts: ContainerMounts{{
					Target:          "/old",
					Readonly:        true,
					DirectorySource: new(LazyAccessor[*Directory, *Container]),
				}},
				Secrets:  []ContainerSecret{{MountPath: "/old"}},
				Sockets:  []ContainerSocket{{ContainerPath: "/old.sock"}},
				ImageRef: "parent-image",
				Lazy:     baseOp,
			}
			baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "mount-parts-base-"+test.name, base)
			clonedMounts, err := CloneContainerMounts(ctx, base.Mounts)
			require.NoError(t, err)
			child := &Container{
				FS:           new(LazyAccessor[*Directory, *Container]),
				MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
				Config:       CloneContainerImageConfig(base.Config),
				Mounts:       clonedMounts,
				Secrets:      slices.Clone(base.Secrets),
				Sockets:      slices.Clone(base.Sockets),
				ImageRef:     base.ImageRef,
			}
			child.Lazy = test.apply(t, ctx, cache, srv, sessionID, baseRes, child)
			childRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "mount-parts-child-"+test.name, child)

			require.NoError(t, cache.EvaluateParts(ctx, childRes, ContainerPartMetadata))
			test.assert(t, ctx, child)
			require.Empty(t, child.ImageRef)
			require.Equal(t, int32(0), baseOp.fsRuns.Load())
			require.Equal(t, 0, baseOp.mountRunsFor("/old"))
			require.True(t, dagql.HasPendingLazyEvaluation(childRes))
			if test.consumeAll {
				require.NoError(t, cache.Evaluate(ctx, childRes))
				require.NotNil(t, child.lazyOpForRouting())
				require.Nil(t, child.LazyEvalFunc())
			}
		})
	}
}

// A sync of a container made by a metadata call makes what the container
// holds, and nothing it dropped: a mount its call removed or covered with a
// cache is never made, as an evaluation of the container never makes it, so
// a sync can't fail on it either. A mount the call keeps is made once.
func TestContainerSyncMakesNoMountItsCallDropped(t *testing.T) {
	tests := []struct {
		field string
		apply func(*testing.T, context.Context, *dagql.Cache, *dagql.Server, string, dagql.ObjectResult[*Container], *Container) Lazy[*Container]
		kept  bool
	}{
		{
			field: "withEnvVariable",
			apply: func(_ *testing.T, _ context.Context, _ *dagql.Cache, _ *dagql.Server, _ string, parent dagql.ObjectResult[*Container], _ *Container) Lazy[*Container] {
				return &ContainerWithEnvVariableLazy{LazyState: NewLazyState(), Parent: parent, Name: "FOO", Value: "bar"}
			},
			kept: true,
		},
		{
			field: "withoutMount",
			apply: func(t *testing.T, ctx context.Context, _ *dagql.Cache, _ *dagql.Server, _ string, parent dagql.ObjectResult[*Container], child *Container) Lazy[*Container] {
				_, err := child.WithoutMount(ctx, "/old")
				require.NoError(t, err)
				return &ContainerWithoutMountLazy{LazyState: NewLazyState(), Parent: parent, Target: "/old"}
			},
		},
		{
			field: "withMountedCache",
			apply: func(t *testing.T, ctx context.Context, cache *dagql.Cache, srv *dagql.Server, sessionID string, parent dagql.ObjectResult[*Container], child *Container) Lazy[*Container] {
				cacheRes := attachContainerPartsTestObject(t, ctx, cache, srv, sessionID, "sync-dropped-mount-cache", &CacheVolume{snapshot: &cacheVolumeTestMutableRef{}})
				_, err := child.WithMountedCache(ctx, "/old", cacheRes)
				require.NoError(t, err)
				return &ContainerWithMountedCacheLazy{LazyState: NewLazyState(), Parent: parent, Target: "/old", Cache: cacheRes}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.field, func(t *testing.T) {
			t.Parallel()
			ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)
			// A sync is a call's, made with the server serving it.
			ctx = dagql.ContextWithServer(ctx, srv)
			baseOp := &containerPartsTestBaseOp{LazyState: NewLazyState(), workdir: "/", mountTargets: []string{"/old"}}
			base := &Container{
				FS:           new(LazyAccessor[*Directory, *Container]),
				MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
				Mounts:       ContainerMounts{{Target: "/old", Readonly: true, DirectorySource: new(LazyAccessor[*Directory, *Container])}},
				Lazy:         baseOp,
			}
			baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "sync-dropped-mount-base", base)
			mounts, err := CloneContainerMounts(ctx, base.Mounts)
			require.NoError(t, err)
			child := &Container{
				FS:           new(LazyAccessor[*Directory, *Container]),
				MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
				Config:       CloneContainerImageConfig(base.Config),
				Mounts:       mounts,
			}
			child.Lazy = test.apply(t, ctx, cache, srv, sessionID, baseRes, child)
			childRes := attachDelegationChild(t, ctx, cache, srv, sessionID, test.field, baseRes, child)

			require.NoError(t, cache.Sync(ctx, childRes))
			require.Equal(t, int32(1), baseOp.fsRuns.Load(), "the rootfs it keeps")
			if test.kept {
				require.Equal(t, 1, baseOp.mountRunsFor("/old"), "the mount it keeps")
			} else {
				require.Equal(t, 0, baseOp.mountRunsFor("/old"), "the mount it dropped")
			}
		})
	}
}

func TestContainerMetadataMountNamedOwnerReadsParentRootFS(t *testing.T) {
	tests := []struct {
		name  string
		apply func(*testing.T, context.Context, *dagql.Cache, *dagql.Server, string, dagql.ObjectResult[*Container]) Lazy[*Container]
	}{
		{
			name: "mounted secret",
			apply: func(t *testing.T, ctx context.Context, cache *dagql.Cache, srv *dagql.Server, sessionID string, parent dagql.ObjectResult[*Container]) Lazy[*Container] {
				secret := attachContainerPartsTestObject(t, ctx, cache, srv, sessionID, "named-owner-secret", &Secret{})
				return &ContainerWithMountedSecretLazy{
					LazyState: NewLazyState(), Parent: parent, Target: "/secret", Source: secret, Owner: "nonroot",
				}
			},
		},
		{
			name: "unix socket",
			apply: func(t *testing.T, ctx context.Context, cache *dagql.Cache, srv *dagql.Server, sessionID string, parent dagql.ObjectResult[*Container]) Lazy[*Container] {
				socket := attachContainerPartsTestObject(t, ctx, cache, srv, sessionID, "named-owner-socket", &Socket{Kind: SocketKindUnixOpaque})
				return &ContainerWithUnixSocketLazy{
					LazyState: NewLazyState(), Parent: parent, Target: "/socket", Source: socket, Owner: "nonroot",
				}
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)
			baseOp := &containerPartsTestBaseOp{LazyState: NewLazyState(), workdir: "/"}
			base := &Container{
				FS:           new(LazyAccessor[*Directory, *Container]),
				MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
				Lazy:         baseOp,
			}
			baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "named-owner-base-"+test.name, base)
			child := &Container{
				FS:           new(LazyAccessor[*Directory, *Container]),
				MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
				Lazy:         test.apply(t, ctx, cache, srv, sessionID, baseRes),
			}
			childRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "named-owner-child-"+test.name, child)

			// This stripped-down class has no file selector, so evaluation stops
			// immediately before production would demand the parent's rootfs.
			require.Error(t, cache.EvaluateParts(ctx, childRes, ContainerPartMetadata))
			require.Equal(t, int32(1), baseOp.metaRuns.Load())
			require.Equal(t, int32(0), baseOp.fsRuns.Load())
			require.True(t, dagql.HasPendingLazyEvaluation(childRes))
		})
	}
}

func TestContainerMountedSourceWriterParts(t *testing.T) {
	tests := []struct {
		name  string
		apply func(*testing.T, context.Context, *dagql.Cache, *dagql.Server, string, dagql.ObjectResult[*Container], *Container) (Lazy[*Container], *atomic.Int32, any)
		value func(*Container) any
	}{
		{
			name: "directory",
			apply: func(t *testing.T, ctx context.Context, cache *dagql.Cache, srv *dagql.Server, sessionID string, parent dagql.ObjectResult[*Container], child *Container) (Lazy[*Container], *atomic.Int32, any) {
				sourceOp := &containerPartsTestDirectorySourceOp{LazyState: NewLazyState()}
				source := &Directory{
					Dir:      new(LazyAccessor[string, *Directory]),
					Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
					Lazy:     sourceOp,
				}
				sourceRes := attachContainerPartsTestObject(t, ctx, cache, srv, sessionID, "mounted-source-directory", source)
				accessor := new(LazyAccessor[*Directory, *Container])
				child.Mounts = child.Mounts.With(ContainerMount{Target: "/new", Readonly: true, DirectorySource: accessor})
				return &ContainerWithMountedDirectoryLazy{
					LazyState: NewLazyState(), Parent: parent, Target: "/new", Source: sourceRes, Readonly: true,
				}, &sourceOp.runs, accessor
			},
			value: func(child *Container) any {
				value, _ := child.mountAt("/new").DirectorySource.Peek()
				return value
			},
		},
		{
			name: "file",
			apply: func(t *testing.T, ctx context.Context, cache *dagql.Cache, srv *dagql.Server, sessionID string, parent dagql.ObjectResult[*Container], child *Container) (Lazy[*Container], *atomic.Int32, any) {
				sourceOp := &containerPartsTestFileSourceOp{LazyState: NewLazyState()}
				source := &File{
					File:     new(LazyAccessor[string, *File]),
					Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *File]),
					Lazy:     sourceOp,
				}
				sourceRes := attachContainerPartsTestObject(t, ctx, cache, srv, sessionID, "mounted-source-file", source)
				accessor := new(LazyAccessor[*File, *Container])
				child.Mounts = child.Mounts.With(ContainerMount{Target: "/new", FileSource: accessor})
				return &ContainerWithMountedFileLazy{
					LazyState: NewLazyState(), Parent: parent, Target: "/new", Source: sourceRes,
				}, &sourceOp.runs, accessor
			},
			value: func(child *Container) any {
				value, _ := child.mountAt("/new").FileSource.Peek()
				return value
			},
		},
		{
			name: "dockerfile compatible directory",
			apply: func(t *testing.T, ctx context.Context, cache *dagql.Cache, srv *dagql.Server, sessionID string, parent dagql.ObjectResult[*Container], child *Container) (Lazy[*Container], *atomic.Int32, any) {
				sourceOp := &containerPartsTestDirectorySourceOp{LazyState: NewLazyState()}
				source := &Directory{
					Dir:      new(LazyAccessor[string, *Directory]),
					Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
					Lazy:     sourceOp,
				}
				sourceRes := attachContainerPartsTestObject(t, ctx, cache, srv, sessionID, "mounted-source-dockerfile", source)
				accessor := new(LazyAccessor[*Directory, *Container])
				child.Mounts = child.Mounts.With(ContainerMount{Target: "/new", Readonly: true, DirectorySource: accessor})
				return &ContainerWithMountedPathDockerfileCompatLazy{
					LazyState: NewLazyState(), Parent: parent, Target: "/new", Source: sourceRes, SourcePath: "/", Readonly: true,
				}, &sourceOp.runs, accessor
			},
			value: func(child *Container) any {
				value, _ := child.mountAt("/new").DirectorySource.Peek()
				return value
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)
			baseOp := &containerPartsTestBaseOp{
				LazyState:    NewLazyState(),
				workdir:      "/",
				mountTargets: []string{"/existing"},
			}
			base := &Container{
				FS:           new(LazyAccessor[*Directory, *Container]),
				MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
				Mounts: ContainerMounts{{
					Target:          "/existing",
					Readonly:        true,
					DirectorySource: new(LazyAccessor[*Directory, *Container]),
				}},
				Lazy: baseOp,
			}
			baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "mounted-source-base-"+test.name, base)
			clonedMounts, err := CloneContainerMounts(ctx, base.Mounts)
			require.NoError(t, err)
			child := &Container{
				FS:           new(LazyAccessor[*Directory, *Container]),
				MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
				Config:       CloneContainerImageConfig(base.Config),
				Mounts:       clonedMounts,
			}
			var sourceRuns *atomic.Int32
			var initialAccessor any
			child.Lazy, sourceRuns, initialAccessor = test.apply(t, ctx, cache, srv, sessionID, baseRes, child)
			childRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "mounted-source-child-"+test.name, child)

			require.NoError(t, cache.EvaluateParts(ctx, childRes, ContainerPartMetadata))
			require.NotNil(t, child.mountAt("/existing"))
			require.NotNil(t, child.mountAt("/new"))
			require.Same(t, initialAccessor, func() any {
				if child.mountAt("/new").DirectorySource != nil {
					return child.mountAt("/new").DirectorySource
				}
				return child.mountAt("/new").FileSource
			}())
			require.Equal(t, int32(0), sourceRuns.Load())
			require.Equal(t, int32(0), baseOp.fsRuns.Load())
			require.Equal(t, 0, baseOp.mountRunsFor("/existing"))
			require.True(t, dagql.HasPendingLazyEvaluation(childRes))

			require.NoError(t, cache.EvaluateParts(ctx, childRes, ContainerPartMount("/new")))
			require.NotNil(t, test.value(child))
			require.Equal(t, int32(1), sourceRuns.Load())
			require.Equal(t, int32(0), baseOp.fsRuns.Load())
			require.Equal(t, 0, baseOp.mountRunsFor("/existing"))

			require.NoError(t, cache.EvaluateParts(ctx, childRes, ContainerPartMount("/existing")))
			require.Equal(t, 1, baseOp.mountRunsFor("/existing"))
			require.Equal(t, int32(1), sourceRuns.Load())
			require.Equal(t, int32(0), baseOp.fsRuns.Load())

			require.NoError(t, cache.Evaluate(ctx, childRes))
			require.NotNil(t, child.lazyOpForRouting())
			require.Nil(t, child.LazyEvalFunc())
		})
	}
}

func TestContainerMountedSourceWriterNamedOwner(t *testing.T) {
	tests := []struct {
		name  string
		apply func(*testing.T, context.Context, *dagql.Cache, *dagql.Server, string, dagql.ObjectResult[*Container], *Container) (Lazy[*Container], *atomic.Int32)
	}{
		{
			name: "directory",
			apply: func(t *testing.T, ctx context.Context, cache *dagql.Cache, srv *dagql.Server, sessionID string, parent dagql.ObjectResult[*Container], child *Container) (Lazy[*Container], *atomic.Int32) {
				sourceOp := &containerPartsTestDirectorySourceOp{LazyState: NewLazyState()}
				source := &Directory{
					Dir:      new(LazyAccessor[string, *Directory]),
					Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
					Lazy:     sourceOp,
				}
				sourceRes := attachContainerPartsTestObject(t, ctx, cache, srv, sessionID, "mounted-owner-directory", source)
				child.Mounts = child.Mounts.With(ContainerMount{Target: "/new", DirectorySource: new(LazyAccessor[*Directory, *Container])})
				return &ContainerWithMountedDirectoryLazy{
					LazyState: NewLazyState(), Parent: parent, Target: "/new", Source: sourceRes, Owner: "nonroot",
				}, &sourceOp.runs
			},
		},
		{
			name: "file",
			apply: func(t *testing.T, ctx context.Context, cache *dagql.Cache, srv *dagql.Server, sessionID string, parent dagql.ObjectResult[*Container], child *Container) (Lazy[*Container], *atomic.Int32) {
				sourceOp := &containerPartsTestFileSourceOp{LazyState: NewLazyState()}
				source := &File{
					File:     new(LazyAccessor[string, *File]),
					Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *File]),
					Lazy:     sourceOp,
				}
				sourceRes := attachContainerPartsTestObject(t, ctx, cache, srv, sessionID, "mounted-owner-file", source)
				child.Mounts = child.Mounts.With(ContainerMount{Target: "/new", FileSource: new(LazyAccessor[*File, *Container])})
				return &ContainerWithMountedFileLazy{
					LazyState: NewLazyState(), Parent: parent, Target: "/new", Source: sourceRes, Owner: "nonroot",
				}, &sourceOp.runs
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)
			baseOp := &containerPartsTestBaseOp{LazyState: NewLazyState(), workdir: "/"}
			base := &Container{
				FS:           new(LazyAccessor[*Directory, *Container]),
				MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
				Lazy:         baseOp,
			}
			baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "mounted-owner-base-"+test.name, base)
			child := &Container{
				FS:           new(LazyAccessor[*Directory, *Container]),
				MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
			}
			var sourceRuns *atomic.Int32
			child.Lazy, sourceRuns = test.apply(t, ctx, cache, srv, sessionID, baseRes, child)
			childRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "mounted-owner-child-"+test.name, child)

			require.NoError(t, cache.EvaluateParts(ctx, childRes, ContainerPartMetadata))
			require.Equal(t, int32(0), sourceRuns.Load())
			require.Equal(t, int32(0), baseOp.fsRuns.Load())
			require.Error(t, cache.EvaluateParts(ctx, childRes, ContainerPartMount("/new")))
			require.Equal(t, int32(0), sourceRuns.Load())
			require.Equal(t, int32(0), baseOp.fsRuns.Load())
		})
	}
}

func TestContainerMountedSourceWriterShadowsNestedMount(t *testing.T) {
	ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)
	baseOp := &containerPartsTestBaseOp{
		LazyState:    NewLazyState(),
		workdir:      "/",
		mountTargets: []string{"/new/sub"},
	}
	base := &Container{
		FS:           new(LazyAccessor[*Directory, *Container]),
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
		Mounts: ContainerMounts{{
			Target:          "/new/sub",
			DirectorySource: new(LazyAccessor[*Directory, *Container]),
		}},
		Lazy: baseOp,
	}
	baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "mounted-shadow-base", base)
	sourceOp := &containerPartsTestDirectorySourceOp{LazyState: NewLazyState()}
	source := &Directory{
		Dir:      new(LazyAccessor[string, *Directory]),
		Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
		Lazy:     sourceOp,
	}
	sourceRes := attachContainerPartsTestObject(t, ctx, cache, srv, sessionID, "mounted-shadow-source", source)
	clonedMounts, err := CloneContainerMounts(ctx, base.Mounts)
	require.NoError(t, err)
	child := &Container{
		FS:           new(LazyAccessor[*Directory, *Container]),
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
		Mounts:       clonedMounts.With(ContainerMount{Target: "/new", DirectorySource: new(LazyAccessor[*Directory, *Container])}),
	}
	op := &ContainerWithMountedDirectoryLazy{
		LazyState: NewLazyState(), Parent: baseRes, Target: "/new", Source: sourceRes,
	}
	child.Lazy = op
	childRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "mounted-shadow-child", child)

	require.NoError(t, cache.EvaluateParts(ctx, childRes, ContainerPartMetadata))
	groups, err := op.ContainerLazyGroups(ctx, child, nil)
	require.NoError(t, err)
	require.NotContains(t, groups, containerDelegationGroup(ContainerPartMount("/new/sub")))
	require.NoError(t, cache.Evaluate(ctx, childRes))
	require.NotNil(t, child.lazyOpForRouting())
	require.Nil(t, child.LazyEvalFunc())
	require.Equal(t, 0, baseOp.mountRunsFor("/new/sub"))
}

func TestDockerfileCompatMountSourceIsFile(t *testing.T) {
	tests := []struct {
		name         string
		sourcePath   string
		statType     FileType
		wantFile     bool
		wantStatPath string
	}{
		{name: "empty root", sourcePath: ""},
		{name: "absolute dot root", sourcePath: "/."},
		{name: "relative dot root", sourcePath: "."},
		{name: "relative directory", sourcePath: "foo", statType: FileTypeDirectory, wantStatPath: "/foo"},
		{name: "directory with trailing slash", sourcePath: "/foo/", statType: FileTypeDirectory, wantStatPath: "/foo/"},
		{name: "file with trailing slash", sourcePath: "/foo/", statType: FileTypeRegular, wantFile: true, wantStatPath: "/foo/"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var statPath string
			isFile, err := dockerfileCompatMountSourceIsFile(test.sourcePath, func(path string) (FileType, error) {
				statPath = path
				return test.statType, nil
			})
			require.NoError(t, err)
			require.Equal(t, test.wantFile, isFile)
			require.Equal(t, test.wantStatPath, statPath)
		})
	}
}

func TestContainerPathWriterRouting(t *testing.T) {
	tests := []struct {
		name        string
		path        string
		writtenPart dagql.PartKey
	}{
		{name: "rootfs", path: "/x", writtenPart: ContainerPartFS},
		{name: "mount", path: "/m/x", writtenPart: ContainerPartMount("/m")},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)
			baseOp := &containerPartsTestBaseOp{
				LazyState:    NewLazyState(),
				workdir:      "/",
				mountTargets: []string{"/m"},
			}
			base := &Container{
				FS:           new(LazyAccessor[*Directory, *Container]),
				MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
				Mounts: ContainerMounts{{
					Target:          "/m",
					Readonly:        true,
					DirectorySource: new(LazyAccessor[*Directory, *Container]),
				}},
				Lazy: baseOp,
			}
			baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "path-writer-base-"+test.name, base)

			sourceOp := &containerPartsTestDirectorySourceOp{LazyState: NewLazyState()}
			source := &Directory{
				Dir:      new(LazyAccessor[string, *Directory]),
				Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
				Lazy:     sourceOp,
			}
			sourceRes := attachContainerPartsTestObject(t, ctx, cache, srv, sessionID, "path-writer-source-"+test.name, source)
			clonedMounts, err := CloneContainerMounts(ctx, base.Mounts)
			require.NoError(t, err)
			op := &ContainerWithDirectoryLazy{
				LazyState: NewLazyState(),
				Parent:    baseRes,
				Path:      test.path,
				Source:    sourceRes,
			}
			child := &Container{
				FS:           new(LazyAccessor[*Directory, *Container]),
				MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
				Mounts:       clonedMounts,
				Lazy:         op,
			}
			childRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "path-writer-child-"+test.name, child)

			require.NoError(t, cache.EvaluateParts(ctx, childRes, ContainerPartMetadata))
			groups, err := op.ContainerLazyGroups(ctx, child, []dagql.PartKey{test.writtenPart})
			require.NoError(t, err)
			require.Equal(t, []dagql.LazyGroupKey{ContainerLazyGroupWrite}, groups)
			require.Equal(t, int32(0), sourceOp.runs.Load())
			require.Equal(t, int32(0), baseOp.fsRuns.Load())
			require.Equal(t, 0, baseOp.mountRunsFor("/m"))

			require.Error(t, cache.EvaluateParts(ctx, childRes, test.writtenPart))
			require.Equal(t, int32(1), sourceOp.runs.Load())
			if test.writtenPart == ContainerPartFS {
				require.Equal(t, int32(1), baseOp.fsRuns.Load())
				require.Equal(t, 0, baseOp.mountRunsFor("/m"))
			} else {
				require.Equal(t, int32(0), baseOp.fsRuns.Load())
				require.Equal(t, 1, baseOp.mountRunsFor("/m"))
			}
		})
	}
}

func TestContainerPathWriterExactMountRemoval(t *testing.T) {
	t.Run("with directory removes file mount", func(t *testing.T) {
		ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)
		baseOp := &containerPartsTestBaseOp{LazyState: NewLazyState(), workdir: "/", mountTargets: []string{"/file"}}
		base := &Container{
			FS:           new(LazyAccessor[*Directory, *Container]),
			MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
			Mounts: ContainerMounts{{
				Target:     "/file",
				FileSource: new(LazyAccessor[*File, *Container]),
			}},
			Lazy: baseOp,
		}
		baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "path-writer-removal-base", base)
		sourceOp := &containerPartsTestDirectorySourceOp{LazyState: NewLazyState()}
		source := &Directory{
			Dir:      new(LazyAccessor[string, *Directory]),
			Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
			Lazy:     sourceOp,
		}
		sourceRes := attachContainerPartsTestObject(t, ctx, cache, srv, sessionID, "path-writer-removal-source", source)
		clonedMounts, err := CloneContainerMounts(ctx, base.Mounts)
		require.NoError(t, err)
		op := &ContainerWithDirectoryLazy{
			LazyState: NewLazyState(),
			Parent:    baseRes,
			Path:      "/file",
			Source:    sourceRes,
		}
		child := &Container{
			FS:           new(LazyAccessor[*Directory, *Container]),
			MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
			Mounts:       clonedMounts,
			Lazy:         op,
		}
		childRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "path-writer-removal-child", child)

		require.NoError(t, cache.EvaluateParts(ctx, childRes, ContainerPartMetadata))
		require.Nil(t, child.mountAt("/file"))
		require.Equal(t, int32(0), sourceOp.runs.Load())
		require.Equal(t, int32(0), baseOp.fsRuns.Load())
		require.Equal(t, 0, baseOp.mountRunsFor("/file"))
		groups, err := op.ContainerLazyGroups(ctx, child, []dagql.PartKey{ContainerPartFS})
		require.NoError(t, err)
		require.Equal(t, []dagql.LazyGroupKey{ContainerLazyGroupWrite}, groups)
		allGroups, err := op.ContainerLazyGroups(ctx, child, nil)
		require.NoError(t, err)
		require.NotContains(t, allGroups, containerDelegationGroup(ContainerPartMount("/file")))
	})

	t.Run("with file removes directory mount", func(t *testing.T) {
		ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)
		baseOp := &containerPartsTestBaseOp{
			LazyState:    NewLazyState(),
			workdir:      "/",
			mountTargets: []string{"/outer", "/outer/file"},
		}
		base := &Container{
			FS:           new(LazyAccessor[*Directory, *Container]),
			MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
			Mounts: ContainerMounts{
				{Target: "/outer", DirectorySource: new(LazyAccessor[*Directory, *Container])},
				{Target: "/outer/file", DirectorySource: new(LazyAccessor[*Directory, *Container])},
			},
			Lazy: baseOp,
		}
		baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "path-writer-directory-removal-base", base)
		sourceOp := &containerPartsTestFileSourceOp{LazyState: NewLazyState()}
		source := &File{
			File:     new(LazyAccessor[string, *File]),
			Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *File]),
			Lazy:     sourceOp,
		}
		sourceRes := attachContainerPartsTestObject(t, ctx, cache, srv, sessionID, "path-writer-directory-removal-source", source)
		clonedMounts, err := CloneContainerMounts(ctx, base.Mounts)
		require.NoError(t, err)
		op := &ContainerWithFileLazy{
			LazyState: NewLazyState(),
			Parent:    baseRes,
			Path:      "/outer/file",
			Source:    sourceRes,
		}
		child := &Container{
			FS:           new(LazyAccessor[*Directory, *Container]),
			MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
			Mounts:       clonedMounts,
			Lazy:         op,
		}
		childRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "path-writer-directory-removal-child", child)

		require.NoError(t, cache.EvaluateParts(ctx, childRes, ContainerPartMetadata))
		require.Nil(t, child.mountAt("/outer/file"))
		require.NotNil(t, child.mountAt("/outer"))
		require.Equal(t, int32(0), sourceOp.runs.Load())
		require.Equal(t, int32(0), baseOp.fsRuns.Load())
		require.Equal(t, 0, baseOp.mountRunsFor("/outer"))
		require.Equal(t, 0, baseOp.mountRunsFor("/outer/file"))
		groups, err := op.ContainerLazyGroups(ctx, child, []dagql.PartKey{ContainerPartMount("/outer")})
		require.NoError(t, err)
		require.Equal(t, []dagql.LazyGroupKey{ContainerLazyGroupWrite}, groups)
		allGroups, err := op.ContainerLazyGroups(ctx, child, nil)
		require.NoError(t, err)
		require.NotContains(t, allGroups, containerDelegationGroup(ContainerPartMount("/outer/file")))
	})
}

func TestContainerWithoutPathFullEvaluationWithEmptyRootFS(t *testing.T) {
	ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)
	parent := NewContainer(Platform{})
	parentRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "without-path-empty-parent", parent)
	op := &ContainerWithoutPathLazy{
		LazyState: NewLazyState(),
		Parent:    parentRes,
		Path:      "/missing",
	}
	child := NewContainer(Platform{})
	child.Lazy = op
	childRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "without-path-empty-child", child)

	require.NoError(t, cache.Evaluate(ctx, childRes))
	require.NotNil(t, child.lazyOpForRouting())
	require.Nil(t, child.LazyEvalFunc())
	require.False(t, dagql.HasPendingLazyEvaluation(childRes))
	_, fsSet := child.FS.Peek()
	require.False(t, fsSet)
}

func TestContainerWithoutPathsJointWriteGroup(t *testing.T) {
	ctr := &Container{
		Mounts: ContainerMounts{{
			Target:          "/m",
			DirectorySource: new(LazyAccessor[*Directory, *Container]),
		}},
	}
	ctr.Config.WorkingDir = "/"
	groups, err := containerPathWriterGroups(
		ctr,
		[]string{"/x", "/m/x"},
		[]dagql.PartKey{ContainerPartFS, ContainerPartMount("/m")},
	)
	require.NoError(t, err)
	require.Equal(t, []dagql.LazyGroupKey{ContainerLazyGroupWrite}, groups)
}

func TestContainerGetVariantRefsEvaluatesImageParts(t *testing.T) {
	//nolint:dogsled // the shared setup installs the cache and server in the returned context
	ctx, _, _, _ := newContainerPartsTestCtx(t)
	op := &containerPartsTestBaseOp{
		LazyState:    NewLazyState(),
		workdir:      "/",
		platform:     Platform{OS: "linux", Architecture: "amd64"},
		mountTargets: []string{"/unused"},
	}
	variant := &Container{
		FS:           new(LazyAccessor[*Directory, *Container]),
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
		Mounts: ContainerMounts{{
			Target:          "/unused",
			DirectorySource: new(LazyAccessor[*Directory, *Container]),
		}},
		Lazy: op,
	}

	_, err := getVariantRefs(ctx, []*Container{variant})
	require.ErrorContains(t, err, "platform linux/amd64: unset snapshot")
	require.Equal(t, int32(1), op.metaRuns.Load())
	require.Equal(t, int32(1), op.fsRuns.Load())
	require.Equal(t, int32(0), op.execMetaRuns.Load())
	require.Equal(t, 0, op.mountRunsFor("/unused"))
	require.NotNil(t, variant.lazyOpForRouting())
}

// A metadata read on a pending template-A chain settles metadata through
// the chain and leaves every snapshot group pending: the commit-6
// headline at the core layer.
func TestContainerMetadataChainLeavesSnapshotGroupsPending(t *testing.T) {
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
	baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "parts-test-base", base)

	child := &Container{
		FS:           new(LazyAccessor[*Directory, *Container]),
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
	}
	child.Lazy = &ContainerWithWorkdirLazy{
		LazyState: NewLazyState(),
		Parent:    baseRes,
		Path:      "/child",
	}
	childRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "parts-test-child", child)

	require.NoError(t, cache.EvaluateParts(ctx, childRes, ContainerPartMetadata))

	// Metadata settled through the chain; the child's edit applied on the
	// base's settled fields.
	require.Equal(t, "/child", child.Config.WorkingDir)
	require.Equal(t, []string{"FOO=bar"}, child.Config.Env)
	require.Equal(t, int32(1), baseOp.metaRuns.Load())

	// No snapshot work anywhere: the base's fs body never ran, the
	// child's fs accessor is untouched, and both results stay pending.
	require.Equal(t, int32(0), baseOp.fsRuns.Load())
	_, childFSSet := child.FS.Peek()
	require.False(t, childFSSet)
	require.True(t, dagql.HasPendingLazyEvaluation(childRes))
	require.True(t, dagql.HasPendingLazyEvaluation(baseRes))

	// A repeated metadata read re-runs nothing.
	require.NoError(t, cache.EvaluateParts(ctx, childRes, ContainerPartMetadata))
	require.Equal(t, int32(1), baseOp.metaRuns.Load())

	// Demanding the child's fs part forces exactly the base's fs group
	// and fills the child's accessor by delegation.
	require.NoError(t, cache.EvaluateParts(ctx, childRes, ContainerPartFS))
	require.Equal(t, int32(1), baseOp.fsRuns.Load())
	childFS, childFSSet := child.FS.Peek()
	require.True(t, childFSSet)
	require.NotNil(t, childFS)
	childFSDir, ok := childFS.Dir.Peek()
	require.True(t, ok)
	require.Equal(t, "/", childFSDir)

	// Full evaluation consumes the remaining exec-meta delegation and
	// completes the ops while retaining them.
	require.NoError(t, cache.Evaluate(ctx, childRes))
	require.False(t, dagql.HasPendingLazyEvaluation(childRes))
	require.NotNil(t, child.Lazy)
	require.Nil(t, child.LazyEvalFunc())
	require.Equal(t, int32(1), baseOp.metaRuns.Load())
	require.Equal(t, int32(1), baseOp.fsRuns.Load())
}

// Direct object-side evaluation (Container.Evaluate, the path
// metaFileContents uses) runs a refined op's remaining groups and
// coexists with cache-side per-group state.
func TestContainerDirectEvaluateRunsRefinedGroups(t *testing.T) {
	t.Parallel()
	ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)

	baseOp := &containerPartsTestBaseOp{
		LazyState: NewLazyState(),
		workdir:   "/base",
	}
	base := &Container{
		FS:           new(LazyAccessor[*Directory, *Container]),
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
		Lazy:         baseOp,
	}
	baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "parts-test-direct-base", base)

	child := &Container{
		FS:           new(LazyAccessor[*Directory, *Container]),
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
	}
	child.Lazy = &ContainerWithUserLazy{
		LazyState: NewLazyState(),
		Parent:    baseRes,
		Name:      "guest",
	}
	attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "parts-test-direct-child", child)

	require.NoError(t, child.Evaluate(ctx))
	require.Equal(t, "guest", child.Config.User)
	require.Equal(t, "/base", child.Config.WorkingDir)
	require.NotNil(t, child.Lazy)
	require.Nil(t, child.LazyEvalFunc())
	require.Equal(t, int32(1), baseOp.metaRuns.Load())
	require.Equal(t, int32(1), baseOp.fsRuns.Load())
}

// containerPartsTestUnrefinedWriterOp stands in for an unrefined
// snapshot writer (the withDirectory family): the schema shell keeps the
// cloned pre-copy fs accessor from construction time, and the
// whole-result body later replaces fs with the op's output. It
// implements only Lazy[*Container], never LazyContainerParts.
type containerPartsTestUnrefinedWriterOp struct {
	LazyState
	parent dagql.ObjectResult[*Container]
	newDir string
	runs   atomic.Int32
	// beforeCompletion, when set, runs inside the body right before the op
	// completes (used to rendezvous readers with the body).
	beforeCompletion func()
}

func (op *containerPartsTestUnrefinedWriterOp) Evaluate(ctx context.Context, ctr *Container) error {
	return op.LazyState.Evaluate(ctx, "test.unrefinedWriter", func(context.Context) error {
		op.runs.Add(1)
		dir := &Directory{
			Dir:      new(LazyAccessor[string, *Directory]),
			Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
		}
		dir.Dir.SetValue(op.newDir)
		dir.Snapshot.SetValue(nil)
		ctr.ensureFSAccessor().SetValue(dir)
		if op.beforeCompletion != nil {
			op.beforeCompletion()
		}
		return nil
	})
}

func (op *containerPartsTestUnrefinedWriterOp) AttachDependencies(_ context.Context, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	if op.parent.Self() == nil {
		return nil, nil
	}
	parent, err := attach(op.parent)
	if err != nil {
		return nil, err
	}
	op.parent = parent.(dagql.ObjectResult[*Container])
	return []dagql.AnyResult{parent}, nil
}

func (op *containerPartsTestUnrefinedWriterOp) EncodePersisted(context.Context, *dagql.PersistEncodeContext) (json.RawMessage, error) {
	return nil, nil
}

// A construction-time cloned accessor is NOT the parent part's final
// value when an unrefined writer sits between: A (fs set to /old) ->
// P = unrefined writer replacing fs with /new (shell keeps the cloned
// /old pre-copy) -> C = refined metadata op (shell clones P's /old
// pre-copy). Demanding C's fs must serve the writer's output, so
// delegation must always evaluate the parent part and copy - a set
// destination accessor proves nothing about provenance.
func TestContainerDelegationOverwritesStalePreCopiedAccessor(t *testing.T) {
	t.Parallel()
	ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)

	oldDir := &Directory{
		Dir:      new(LazyAccessor[string, *Directory]),
		Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
	}
	oldDir.Dir.SetValue("/old")
	oldDir.Snapshot.SetValue(nil)
	base := &Container{
		FS:           new(LazyAccessor[*Directory, *Container]),
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
	}
	base.FS.SetValue(oldDir)
	baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "stale-precopy-base", base)

	writerFS, err := CloneContainerDirectoryAccessor(ctx, base.FS)
	require.NoError(t, err)
	writer := &Container{
		FS:           writerFS,
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
	}
	writerOp := &containerPartsTestUnrefinedWriterOp{
		LazyState: NewLazyState(),
		parent:    baseRes,
		newDir:    "/new",
	}
	writer.Lazy = writerOp
	writerRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "stale-precopy-writer", writer)

	childFS, err := CloneContainerDirectoryAccessor(ctx, writer.FS)
	require.NoError(t, err)
	child := &Container{
		FS:           childFS,
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
	}
	child.Lazy = &ContainerWithEnvVariableLazy{
		LazyState: NewLazyState(),
		Parent:    writerRes,
		Name:      "K",
		Value:     "v",
	}
	childRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "stale-precopy-child", child)

	// Sanity: the child's shell really does carry the stale pre-copy.
	preFS, preSet := child.FS.Peek()
	require.True(t, preSet)
	preDir, _ := preFS.Dir.Peek()
	require.Equal(t, "/old", preDir)

	require.NoError(t, cache.EvaluateParts(ctx, childRes, ContainerPartFS))
	require.Equal(t, int32(1), writerOp.runs.Load())
	gotFS, gotSet := child.FS.Peek()
	require.True(t, gotSet)
	gotDir, ok := gotFS.Dir.Peek()
	require.True(t, ok)
	require.Equal(t, "/new", gotDir)
}

// Sibling groups can finish concurrently while routing and capture continue
// to read the same operation and its independently synchronized group states.
func TestContainerConcurrentGroupCompletionRetainsLazy(t *testing.T) {
	t.Parallel()
	ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)

	var rendezvous sync.WaitGroup
	rendezvous.Add(2)
	baseOp := &containerPartsTestBaseOp{
		LazyState:    NewLazyState(),
		workdir:      "/base",
		mountTargets: []string{"/a", "/b"},
		mountBodyHook: func(string) {
			rendezvous.Done()
			rendezvous.Wait()
		},
	}
	base := &Container{
		FS:           new(LazyAccessor[*Directory, *Container]),
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
		Mounts: ContainerMounts{
			{Target: "/a", Readonly: true, DirectorySource: new(LazyAccessor[*Directory, *Container])},
			{Target: "/b", Readonly: true, DirectorySource: new(LazyAccessor[*Directory, *Container])},
		},
		Lazy: baseOp,
	}
	baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "concurrent-completion-base", base)

	// Consume every group except the two mounts.
	require.NoError(t, cache.EvaluateParts(ctx, baseRes, ContainerPartMetadata))
	require.NoError(t, cache.EvaluateParts(ctx, baseRes, ContainerPartFS))
	require.NoError(t, cache.EvaluateParts(ctx, baseRes, ContainerPartExecMeta))

	// The last two groups finish together: their bodies rendezvous, so
	// both completions race the all-groups completion check.
	errA := make(chan error, 1)
	errB := make(chan error, 1)
	go func() { errA <- cache.EvaluateParts(ctx, baseRes, ContainerPartMount("/a")) }()
	go func() { errB <- cache.EvaluateParts(ctx, baseRes, ContainerPartMount("/b")) }()
	require.NoError(t, <-errA)
	require.NoError(t, <-errB)

	require.NotNil(t, base.Lazy)
	require.Nil(t, base.LazyEvalFunc())
	require.False(t, dagql.HasPendingLazyEvaluation(baseRes))
}

// The resolution-phase read (ResolveLazyEvalGroups) and the direct
// narrow force (evaluatePartsDirect) read the op pointer before any
// group state is consulted, so no attempt-retirement ordering covers
// them; they must share a synchronization point with the refined
// completion. Two readers exercise both paths while the final group
// completes; the operation pointer stays attached throughout.
func TestContainerRoutingReadsRaceRefinedCompletion(t *testing.T) {
	t.Parallel()
	ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)

	completionImminent := make(chan struct{})
	baseOp := &containerPartsTestBaseOp{
		LazyState: NewLazyState(),
		workdir:   "/base",
		fsBodyHook: func() {
			close(completionImminent)
			// Hold the body open briefly so the readers below overlap
			// the window between body return and attempt retirement.
			for range 2000 {
				runtime.Gosched()
			}
		},
	}
	base := &Container{
		FS:           new(LazyAccessor[*Directory, *Container]),
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
		Lazy:         baseOp,
	}
	baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "routing-race-base", base)

	// Complete everything except fs, leaving one final group in flight.
	require.NoError(t, cache.EvaluateParts(ctx, baseRes, ContainerPartMetadata))
	require.NoError(t, cache.EvaluateParts(ctx, baseRes, ContainerPartExecMeta))

	done := make(chan struct{})
	finalErr := make(chan error, 1)
	go func() {
		defer close(done)
		finalErr <- cache.EvaluateParts(ctx, baseRes, ContainerPartFS)
	}()

	<-completionImminent
	resolveErr := make(chan error, 1)
	go func() {
		// The cache resolver path: ResolveLazyEvalGroups' pointer read.
		for {
			select {
			case <-done:
				resolveErr <- nil
				return
			default:
			}
			if err := cache.EvaluateParts(ctx, baseRes, ContainerPartMetadata); err != nil {
				resolveErr <- err
				return
			}
		}
	}()
	directErr := make(chan error, 1)
	go func() {
		// The direct narrow-force path: evaluatePartsDirect's pointer read.
		for {
			select {
			case <-done:
				directErr <- nil
				return
			default:
			}
			if err := base.evaluatePartsDirect(ctx, ContainerPartMetadata); err != nil {
				directErr <- err
				return
			}
		}
	}()

	require.NoError(t, <-finalErr)
	require.NoError(t, <-resolveErr)
	require.NoError(t, <-directErr)
	require.NotNil(t, base.Lazy)
	require.Nil(t, base.LazyEvalFunc())
}

// Routing reads must also remain safe while whole operations complete -
// the dominant everyday writer (every from(image) body ends with one).
// Two clients reading metadata of the same pending unrefined container
// while its whole-result body finishes is routine.
func TestContainerRoutingReadsRaceUnrefinedCompletion(t *testing.T) {
	t.Parallel()
	ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)

	completionImminent := make(chan struct{})
	op := &containerPartsTestUnrefinedWriterOp{
		LazyState: NewLazyState(),
		newDir:    "/made",
		beforeCompletion: func() {
			close(completionImminent)
			for range 2000 {
				runtime.Gosched()
			}
		},
	}
	base := &Container{
		FS:           new(LazyAccessor[*Directory, *Container]),
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
		Lazy:         op,
	}
	baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "unrefined-completion-race-base", base)

	done := make(chan struct{})
	finalErr := make(chan error, 1)
	go func() {
		defer close(done)
		finalErr <- cache.Evaluate(ctx, baseRes)
	}()

	<-completionImminent
	resolveErr := make(chan error, 1)
	go func() {
		// The cache resolver path's routing read.
		for {
			select {
			case <-done:
				resolveErr <- nil
				return
			default:
			}
			if err := cache.EvaluateParts(ctx, baseRes, ContainerPartMetadata); err != nil {
				resolveErr <- err
				return
			}
		}
	}()
	directErr := make(chan error, 1)
	go func() {
		// The direct narrow-force path's routing read.
		for {
			select {
			case <-done:
				directErr <- nil
				return
			default:
			}
			if err := base.evaluatePartsDirect(ctx, ContainerPartMetadata); err != nil {
				directErr <- err
				return
			}
		}
	}()

	require.NoError(t, <-finalErr)
	require.NoError(t, <-resolveErr)
	require.NoError(t, <-directErr)
	require.NotNil(t, base.Lazy)
	require.Nil(t, base.LazyEvalFunc())
	require.Equal(t, int32(1), op.runs.Load())
}

// HasPendingLazyEvaluation's fallback (LazyEvalFunc's op-pointer read)
// must reflect direct completion: when every group was
// consumed through the direct narrow force, the shared result carries no
// cache-side lazy state, so the fallback read is reached on every call
// (the cloneContainerForSchemaChild path) while evaluatePartsDirect's
// final group completes with the same operation still attached.
func TestContainerHasPendingFallbackRacesDirectCompletion(t *testing.T) {
	t.Parallel()
	ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)
	_ = cache

	completionImminent := make(chan struct{})
	baseOp := &containerPartsTestBaseOp{
		LazyState: NewLazyState(),
		workdir:   "/base",
		fsBodyHook: func() {
			close(completionImminent)
			for range 2000 {
				runtime.Gosched()
			}
		},
	}
	base := &Container{
		FS:           new(LazyAccessor[*Directory, *Container]),
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
		Lazy:         baseOp,
	}
	baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "haspending-direct-race-base", base)

	// Consume everything except fs strictly through the direct path, so
	// no cache-side group state exists and HasPendingLazyEvaluation
	// always reaches the value fallback.
	require.NoError(t, base.evaluatePartsDirect(ctx, ContainerPartMetadata))
	require.NoError(t, base.evaluatePartsDirect(ctx, ContainerPartExecMeta))

	done := make(chan struct{})
	finalErr := make(chan error, 1)
	go func() {
		defer close(done)
		finalErr <- base.evaluatePartsDirect(ctx, ContainerPartFS)
	}()

	<-completionImminent
	pendingDone := make(chan struct{})
	go func() {
		defer close(pendingDone)
		for {
			select {
			case <-done:
				return
			default:
			}
			dagql.HasPendingLazyEvaluation(baseRes)
		}
	}()

	require.NoError(t, <-finalErr)
	<-pendingDone
	require.NotNil(t, base.Lazy)
	require.Nil(t, base.LazyEvalFunc())
	require.False(t, dagql.HasPendingLazyEvaluation(baseRes))
}

type containerPartsTestPathFileSourceOp struct {
	LazyState
	path string
}

func (op *containerPartsTestPathFileSourceOp) Evaluate(ctx context.Context, file *File) error {
	return file.evaluateLazy(ctx, &op.LazyState, "test.pathFileSource", func(context.Context) error {
		file.File.SetValue(op.path)
		file.SetSnapshot(nil)
		return nil
	})
}

func (op *containerPartsTestPathFileSourceOp) AttachDependencies(context.Context, func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	return nil, nil
}

func (op *containerPartsTestPathFileSourceOp) EncodePersisted(context.Context, *dagql.PersistEncodeContext) (json.RawMessage, error) {
	return nil, nil
}

// containerPartsTestMountedFileChain attaches a base followed by one
// withMountedFile layer per target, the shape of n chained
// withMountedFile calls. The source file of the i-th layer has path
// "/source/i".
func containerPartsTestMountedFileChain(
	t *testing.T,
	ctx context.Context,
	cache *dagql.Cache,
	srv *dagql.Server,
	sessionID, name string,
	targets []string,
) []dagql.ObjectResult[*Container] {
	t.Helper()
	baseOp := &containerPartsTestBaseOp{LazyState: NewLazyState(), workdir: "/"}
	base := &Container{
		FS:           new(LazyAccessor[*Directory, *Container]),
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
		Lazy:         baseOp,
	}
	layers := []dagql.ObjectResult[*Container]{
		attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, name+"-base", base),
	}
	var mounts ContainerMounts
	for i, target := range targets {
		source := &File{
			File:     new(LazyAccessor[string, *File]),
			Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *File]),
			Lazy:     &containerPartsTestPathFileSourceOp{LazyState: NewLazyState(), path: fmt.Sprintf("/source/%d", i)},
		}
		sourceRes := attachContainerPartsTestObject(t, ctx, cache, srv, sessionID, fmt.Sprintf("%s-source-%d", name, i), source)
		shell := make(ContainerMounts, 0, len(mounts)+1)
		for _, mnt := range mounts {
			shell = append(shell, ContainerMount{Target: mnt.Target, FileSource: new(LazyAccessor[*File, *Container])})
		}
		mounts = shell.With(ContainerMount{Target: target, FileSource: new(LazyAccessor[*File, *Container])})
		layer := &Container{
			FS:           new(LazyAccessor[*Directory, *Container]),
			MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
			Mounts:       mounts,
			Lazy: &ContainerWithMountedFileLazy{
				LazyState: NewLazyState(),
				Parent:    layers[len(layers)-1],
				Source:    sourceRes,
				Target:    target,
			},
		}
		layers = append(layers, attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, fmt.Sprintf("%s-layer-%d", name, i), layer))
	}
	return layers
}

func containerPartsTestMountedFilePath(t *testing.T, ctr dagql.ObjectResult[*Container], target string) string {
	t.Helper()
	mnt := ctr.Self().mountAt(target)
	require.NotNil(t, mnt, target)
	file, ok := mnt.FileSource.Peek()
	require.True(t, ok, target)
	path, ok := file.File.Peek()
	require.True(t, ok, target)
	return path
}

// containerPartsTestPassThroughCopies counts the delegation groups that
// ran on the layers below the top: each is one copy of a part through a
// layer that does not write it.
func containerPartsTestPassThroughCopies(t *testing.T, layers []dagql.ObjectResult[*Container]) int {
	t.Helper()
	copies := 0
	for _, layer := range layers[1 : len(layers)-1] {
		ctr := layer.Self()
		op := ctr.lazyOpForRouting().(LazyContainerParts)
		for _, part := range containerSnapshotParts(ctr) {
			if group := containerDelegationGroup(part); op.ContainerLazyState().GroupConsumed(group) {
				groups, err := op.ContainerLazyGroups(t.Context(), ctr, []dagql.PartKey{part})
				require.NoError(t, err)
				if slices.Equal(groups, []dagql.LazyGroupKey{group}) {
					copies++
				}
			}
		}
	}
	return copies
}

// A chain of n withMountedFile layers must copy each mount into the top
// from the layer that wrote it, not through every layer in between: the
// layers below the top used to run one pass-through copy per mount below
// them, n²/2 in all. Parts are demanded one at a time from the top mount
// down, so no final-delegation sweep finds a written part below it to copy
// and the count is deterministic.
func TestContainerMountedFileChainCopiesFromWriter(t *testing.T) {
	t.Parallel()
	ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)

	const n = 64
	targets := make([]string, n)
	for i := range targets {
		targets[i] = fmt.Sprintf("/m/%d", i)
	}
	layers := containerPartsTestMountedFileChain(t, ctx, cache, srv, sessionID, "mounted-file-chain", targets)
	top := layers[len(layers)-1]

	require.NoError(t, cache.EvaluateParts(ctx, top, ContainerPartFS))
	for i := n - 1; i >= 0; i-- {
		require.NoError(t, cache.EvaluateParts(ctx, top, ContainerPartMount(targets[i])))
	}
	for i, target := range targets {
		require.Equal(t, fmt.Sprintf("/source/%d", i), containerPartsTestMountedFilePath(t, top, target))
	}
	copies := containerPartsTestPassThroughCopies(t, layers)
	t.Logf("pass-through copies below the top for n=%d: %d", n, copies)
	require.Less(t, copies, n)
}

// An exec demands every part of its parent at once; each mount still gets
// the value of the layer that wrote it.
func TestContainerMountedFileChainConcurrentDemand(t *testing.T) {
	t.Parallel()
	ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)

	const n = 64
	targets := make([]string, n)
	for i := range targets {
		targets[i] = fmt.Sprintf("/m/%d", i)
	}
	layers := containerPartsTestMountedFileChain(t, ctx, cache, srv, sessionID, "mounted-file-chain-concurrent", targets)
	top := layers[len(layers)-1]

	parts := []dagql.PartKey{ContainerPartFS}
	for _, target := range targets {
		parts = append(parts, ContainerPartMount(target))
	}
	require.NoError(t, cache.EvaluateParts(ctx, top, parts...))
	for i, target := range targets {
		require.Equal(t, fmt.Sprintf("/source/%d", i), containerPartsTestMountedFilePath(t, top, target))
	}
	for i, layer := range layers[1:] {
		require.NoError(t, cache.EvaluateParts(ctx, layer, ContainerPartMount(targets[0])))
		require.Equal(t, "/source/0", containerPartsTestMountedFilePath(t, layer, targets[0]), "layer %d", i)
	}
}

// Copying a part from the layer that wrote it must stop at the nearest
// writer: a later mount at the same target replaces the earlier one for
// every layer above it, and a layer in between still sees the earlier one.
func TestContainerMountedFileChainCopiesFromNearestWriter(t *testing.T) {
	t.Parallel()
	ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)

	layers := containerPartsTestMountedFileChain(t, ctx, cache, srv, sessionID, "mounted-file-rewrite", []string{"/a", "/b", "/a"})
	top := &Container{
		FS:           new(LazyAccessor[*Directory, *Container]),
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
		Mounts: ContainerMounts{
			{Target: "/b", FileSource: new(LazyAccessor[*File, *Container])},
			{Target: "/a", FileSource: new(LazyAccessor[*File, *Container])},
		},
		Lazy: &ContainerWithEnvVariableLazy{
			LazyState: NewLazyState(),
			Parent:    layers[len(layers)-1],
			Name:      "K",
			Value:     "v",
		},
	}
	topRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "mounted-file-rewrite-top", top)

	require.NoError(t, cache.EvaluateParts(ctx, topRes, ContainerPartMount("/a"), ContainerPartMount("/b")))
	require.Equal(t, "/source/2", containerPartsTestMountedFilePath(t, topRes, "/a"))
	require.Equal(t, "/source/1", containerPartsTestMountedFilePath(t, topRes, "/b"))

	middle := layers[2]
	require.NoError(t, cache.EvaluateParts(ctx, middle, ContainerPartMount("/a")))
	require.Equal(t, "/source/0", containerPartsTestMountedFilePath(t, middle, "/a"))
}

// A copy of several parts that fails partway leaves the destination as it was,
// holding nothing of the source: the exec that wanted them runs instead.
func TestCopyContainerPartsAllOrNone(t *testing.T) {
	var released int
	snapshotManager := &cacheVolumeTestSnapshotManager{
		// The exec metadata's snapshot opens again; the mount's doesn't.
		immutableBySnapshotID: map[string]bkcache.ImmutableRef{
			"meta": &cacheVolumeTestImmutableRef{id: "meta-copy", snapshotID: "meta", release: func(context.Context) error {
				released++
				return nil
			}},
		},
	}
	queryServer := &cacheVolumeTestQueryServer{mockServer: &mockServer{}, cacheManager: snapshotManager}
	ctx, cache, srv, sessionID := newContainerPartsTestCtxWithQueryServer(t, queryServer)
	ctx = ContextWithQuery(ctx, &Query{Server: queryServer})

	newContainer := func() *Container {
		return &Container{
			FS:           new(LazyAccessor[*Directory, *Container]),
			MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
			Mounts: ContainerMounts{{
				Target:          "/out",
				DirectorySource: new(LazyAccessor[*Directory, *Container]),
			}},
		}
	}
	src := newContainer()
	src.Lazy = &containerPartsTestBaseOp{
		LazyState:      NewLazyState(),
		workdir:        "/",
		mountTargets:   []string{"/out"},
		metaSnapshot:   &cacheVolumeTestImmutableRef{id: "meta", snapshotID: "meta"},
		mountSnapshots: map[string]bkcache.ImmutableRef{"/out": &cacheVolumeTestImmutableRef{id: "out", snapshotID: "gone"}},
	}
	srcRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "copy-parts-source", src)

	dst := newContainer()
	err := copyContainerParts(ctx, cache, dst, srcRes, []dagql.PartKey{ContainerPartExecMeta, ContainerPartMount("/out")})
	require.Error(t, err)
	require.Equal(t, 1, released)
	_, metaSet := dst.MetaSnapshot.Peek()
	require.False(t, metaSet)
	_, mountSet := dst.Mounts[0].DirectorySource.Peek()
	require.False(t, mountSet)
}
