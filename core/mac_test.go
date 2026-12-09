//go:build linux

package core

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/macexec"
	"github.com/dagger/dagger/engine/session/mac"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/pkg/xattr"
	"github.com/stretchr/testify/require"
)

func TestMacOutputReplacements(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	write := func(root, path, body string, mode os.FileMode) {
		name := filepath.Join(root, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(name), 0755))
		require.NoError(t, os.WriteFile(name, []byte(body), mode))
	}

	write(dst, "out/old", "old", 0644)
	write(dst, "deleted", "old", 0644)
	write(dst, "dir-to-file/old", "old", 0644)
	write(dst, "file-to-dir", "old", 0644)
	write(dst, "kept", "same", 0644)
	write(dst, "parent/unlisted", "same", 0644)
	require.NoError(t, os.Chmod(filepath.Join(dst, "parent"), 0700))
	mtime := time.Unix(978307200, 5678)
	require.NoError(t, os.Chtimes(filepath.Join(dst, "parent"), mtime, mtime))
	require.NoError(t, os.Symlink("kept", filepath.Join(dst, "link")))
	write(src, "out/tool", "new", 0710)
	require.NoError(t, os.Link(filepath.Join(src, "out/tool"), filepath.Join(src, "hardlink")))
	require.NoError(t, os.Chmod(filepath.Join(src, "out"), 0750))
	require.NoError(t, os.Chtimes(filepath.Join(src, "out"), mtime, mtime))
	require.NoError(t, os.Chtimes(filepath.Join(src, "out/tool"), mtime, mtime))
	require.NoError(t, xattr.Set(filepath.Join(src, "out/tool"), "user.com.dagger.test", []byte("metadata")))
	write(src, "dir-to-file", "new", 0644)
	write(src, "file-to-dir/new", "new", 0644)
	write(src, "parent/output", "new", 0644)
	require.NoError(t, os.Symlink("out/tool", filepath.Join(src, "link")))

	require.NoError(t, replaceMacOutputs(t.Context(), src, dst, []string{"out", "deleted", "dir-to-file", "file-to-dir", "parent/output", "link", "hardlink"}))
	for path, want := range map[string]string{
		"kept": "same", "out/tool": "new", "dir-to-file": "new", "file-to-dir/new": "new",
		"parent/unlisted": "same", "parent/output": "new",
	} {
		data, err := os.ReadFile(filepath.Join(dst, path))
		require.NoError(t, err)
		require.Equal(t, want, string(data))
	}
	for _, path := range []string{"out/old", "deleted"} {
		_, err := os.Lstat(filepath.Join(dst, path))
		require.ErrorIs(t, err, os.ErrNotExist)
	}
	tool, err := os.Stat(filepath.Join(dst, "out/tool"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0710), tool.Mode().Perm())
	require.Equal(t, mtime.UnixNano(), tool.ModTime().UnixNano())
	bundle, err := os.Stat(filepath.Join(dst, "out"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0750), bundle.Mode().Perm())
	require.Equal(t, mtime.UnixNano(), bundle.ModTime().UnixNano())
	hardlink, err := os.Stat(filepath.Join(dst, "hardlink"))
	require.NoError(t, err)
	require.True(t, os.SameFile(tool, hardlink))
	attr, err := xattr.Get(filepath.Join(dst, "out/tool"), "user.com.dagger.test")
	require.NoError(t, err)
	require.Equal(t, []byte("metadata"), attr)
	parent, err := os.Stat(filepath.Join(dst, "parent"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0700), parent.Mode().Perm())
	require.Equal(t, mtime.UnixNano(), parent.ModTime().UnixNano())
	target, err := os.Readlink(filepath.Join(dst, "link"))
	require.NoError(t, err)
	require.Equal(t, "out/tool", target)
}

func TestMacOutputsRejectSymlinkAncestor(t *testing.T) {
	src, dst, outside := t.TempDir(), t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "file"), []byte("keep"), 0644))
	require.NoError(t, os.Symlink(outside, filepath.Join(dst, "parent")))
	err := replaceMacOutputs(t.Context(), src, dst, []string{"parent/file"})
	require.ErrorContains(t, err, "non-directory workspace ancestor")
	got, err := os.ReadFile(filepath.Join(outside, "file"))
	require.NoError(t, err)
	require.Equal(t, "keep", string(got))
}

func TestMacActionCacheUsesWorkspaceContent(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "cache.db")
	var runs atomic.Int32
	open := func() (context.Context, *dagql.Cache, *dagql.Server) {
		cache, err := dagql.NewCache(ctx, path, nil, nil)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cache.CloseDiscardingPersistence()) })
		root := &Query{}
		srv, err := dagql.NewServer(ctx, root)
		require.NoError(t, err)
		dagql.Fields[*Directory]{}.Install(srv)
		dagql.Fields[*Query]{
			dagql.Func("workspace", func(context.Context, *Query, struct{}) (*Directory, error) {
				return macTestDirectory(), nil
			}).WithInput(dagql.PerClientInput),
			dagql.FuncWithDynamicInputs("__macAction", func(ctx context.Context, _ *Query, args MacActionArgs) (dagql.ObjectResult[*Directory], error) {
				runs.Add(1)
				_, spec, err := cachedMacActionInput(ctx, args)
				if err != nil {
					return dagql.ObjectResult[*Directory]{}, err
				}
				// The VM is outside this cache fixture. Model its query observation.
				queried := spec.NestedSession && spec.Action.Args[0] == "nested-query-test"
				ctx = context.WithValue(ctx, macObservationRecorderKey{}, &functionCallMacObservations{})
				return cachedMacActionResult(ctx, macTestDirectory(), queried, nil)
			}, ValidateMacActionInput).IsPersistable(),
		}.Install(srv)
		scoped := dagql.ContextWithServer(dagql.ContextWithCache(ctx, cache), srv)
		return ContextWithQuery(scoped, root), cache, srv
	}
	client := func(ctx context.Context, session, name string) context.Context {
		var newLease func(engine.ClientLeaseKind, string) *engine.ClientLifecycleLease
		newLease = func(kind engine.ClientLeaseKind, owner string) *engine.ClientLifecycleLease {
			return engine.NewClientLifecycleLease(kind, owner, nil, func(kind engine.ClientLeaseKind, owner string) (*engine.ClientLifecycleLease, error) {
				return newLease(kind, owner), nil
			})
		}
		lease := newLease(engine.ClientLeaseRequest, name)
		t.Cleanup(lease.Release)
		scope, err := engine.NewClientScope(&engine.ClientMetadata{ClientID: name, SessionID: session}, lease)
		require.NoError(t, err)
		ctx, err = engine.ContextWithClientScope(ctx, scope)
		require.NoError(t, err)
		return ctx
	}
	workspace := func(ctx context.Context, srv *dagql.Server) dagql.ObjectResult[*Directory] {
		var dir dagql.ObjectResult[*Directory]
		require.NoError(t, srv.Select(ctx, srv.Root(), &dir, dagql.Selector{Field: "workspace"}))
		return dir
	}
	selectAction := func(ctx context.Context, dir dagql.ObjectResult[*Directory], spec MacActionSpec) uint64 {
		lease := &mac.LeaseRequest{Environment: spec.Environment, State: spec.State, PrivateMachine: spec.PrivateMachine}
		for _, key := range spec.CopyReplay {
			lease.Replay = append(lease.Replay, &mac.Command{FileDigest: key.Digest, FileHome: key.Home})
		}
		output, err := selectMacAction(ctx, dir, nil, &resolvedMacState{lease: lease}, spec)
		require.NoError(t, err)
		id, err := output.ID()
		require.NoError(t, err)
		return id.EngineResultID()
	}

	base, cache, srv := open()
	first, second := client(base, "first", "first"), client(base, "second", "second")
	firstInput, secondInput := workspace(first, srv), workspace(second, srv)
	firstID, err := firstInput.ID()
	require.NoError(t, err)
	secondID, err := secondInput.ID()
	require.NoError(t, err)
	require.NotEqual(t, firstID.EngineResultID(), secondID.EngineResultID())

	spec := MacActionSpec{Action: macexec.Action{Args: []string{"true"}, Workdir: "."}, Environment: "darwin-arm64-base", Workspace: "sha256:original", Persist: true}
	output := selectAction(first, firstInput, spec)
	require.Equal(t, output, selectAction(second, secondInput, spec))
	require.EqualValues(t, 1, runs.Load())

	config, err := json.Marshal(spec)
	require.NoError(t, err)
	var direct dagql.ObjectResult[*Directory]
	err = srv.Select(second, srv.Root(), &direct, dagql.Selector{Field: "__macAction", Args: []dagql.NamedInput{{Name: "spec", Value: dagql.String(config)}}})
	require.ErrorContains(t, err, "requires a materialized workspace")

	changed := spec
	changed.Workspace = "sha256:changed"
	require.NotEqual(t, output, selectAction(second, secondInput, changed))
	changed = spec
	changed.Environment = "darwin-arm64-upgraded"
	require.NotEqual(t, output, selectAction(second, secondInput, changed))
	changed = spec
	changed.State = "prepared-original"
	prepared := selectAction(first, firstInput, changed)
	require.NotEqual(t, output, prepared)
	require.Equal(t, prepared, selectAction(second, secondInput, changed))
	changed.State = "prepared-rebuilt"
	require.NotEqual(t, prepared, selectAction(second, secondInput, changed))
	changed = spec
	firstFile := macCopyReplayKey{Digest: strings.Repeat("a", 64), Home: true}
	secondFile := macCopyReplayKey{Digest: strings.Repeat("b", 64)}
	changed.CopyReplay = []macCopyReplayKey{firstFile, secondFile}
	copied := selectAction(first, firstInput, changed)
	require.NotEqual(t, output, copied)
	require.Equal(t, copied, selectAction(second, secondInput, changed))
	changed.CopyReplay = []macCopyReplayKey{secondFile, firstFile}
	require.NotEqual(t, copied, selectAction(second, secondInput, changed))
	firstFile.Home = false
	changed.CopyReplay = []macCopyReplayKey{firstFile, secondFile}
	require.NotEqual(t, copied, selectAction(second, secondInput, changed))
	require.EqualValues(t, 8, runs.Load())

	containerSpec := spec
	containerSpec.PrivateMachine = true
	containerSpec.Action.FullWorkspace = true
	containerSpec.Action.Root = "/private/tmp/dagger-mac-container-0123456789abcdef0123456789abcdef/container"
	containerOutput := selectAction(first, firstInput, containerSpec)
	require.NotEqual(t, output, containerOutput)
	require.Equal(t, containerOutput, selectAction(second, secondInput, containerSpec))

	selectedSpec := containerSpec
	selectedSpec.Action.FullWorkspace = false
	selectedSpec.Action.Outputs = []string{"build"}
	selectedOutput := selectAction(first, firstInput, selectedSpec)
	require.NotEqual(t, containerOutput, selectedOutput)
	require.Equal(t, selectedOutput, selectAction(second, secondInput, selectedSpec))
	noOutputsSpec := selectedSpec
	noOutputsSpec.Action.Outputs = []string{}
	noOutputs := selectAction(first, firstInput, noOutputsSpec)
	require.NotEqual(t, containerOutput, noOutputs)
	require.NotEqual(t, selectedOutput, noOutputs)
	require.Equal(t, noOutputs, selectAction(second, secondInput, noOutputsSpec))

	sharedSpec := containerSpec
	sharedSpec.AllowSharedMachine = true
	sharedOutput := selectAction(first, firstInput, sharedSpec)
	require.NotEqual(t, containerOutput, sharedOutput)
	require.Equal(t, sharedOutput, selectAction(second, secondInput, sharedSpec))

	nestedSpec := containerSpec
	nestedSpec.NestedSession = true
	nestedOutput := selectAction(first, firstInput, nestedSpec)
	require.NotEqual(t, containerOutput, nestedOutput)
	require.Equal(t, nestedOutput, selectAction(second, secondInput, nestedSpec))

	queriedSpec := nestedSpec
	queriedSpec.Action.Args = []string{"nested-query-test"}
	queriedOutput := selectAction(first, firstInput, queriedSpec)
	sibling := client(base, "first", "sibling")
	// Workspace routing may use the same effective client while each operation
	// holds a different parent scope for its VM's nested API.
	sibling = engine.ContextWithClientMetadata(sibling, &engine.ClientMetadata{SessionID: "first", ClientID: "first"})
	siblingInput := workspace(sibling, srv)
	firstParent, err := MacExecutionParentInput.Resolver(first, nil)
	require.NoError(t, err)
	siblingParent, err := MacExecutionParentInput.Resolver(sibling, nil)
	require.NoError(t, err)
	require.NotEqual(t, firstParent, siblingParent)
	require.Equal(t, nestedOutput, selectAction(sibling, siblingInput, nestedSpec))
	require.NotEqual(t, queriedOutput, selectAction(sibling, siblingInput, queriedSpec))
	require.NotEqual(t, queriedOutput, selectAction(first, firstInput, queriedSpec))
	require.NotEqual(t, queriedOutput, selectAction(second, secondInput, queriedSpec))
	require.EqualValues(t, 17, runs.Load())

	require.NoError(t, cache.ReleaseSession(first, "first"))
	require.NoError(t, cache.ReleaseSession(second, "second"))
	require.NoError(t, cache.Close(base))
	base, _, srv = open()
	third := client(base, "third", "third")
	thirdInput := workspace(third, srv)
	require.Equal(t, output, selectAction(third, thirdInput, spec))
	firstFile.Home = true
	changed.CopyReplay = []macCopyReplayKey{firstFile, secondFile}
	require.Equal(t, copied, selectAction(third, thirdInput, changed))
	require.Equal(t, containerOutput, selectAction(third, thirdInput, containerSpec))
	require.Equal(t, selectedOutput, selectAction(third, thirdInput, selectedSpec))
	require.Equal(t, noOutputs, selectAction(third, thirdInput, noOutputsSpec))
	require.Equal(t, sharedOutput, selectAction(third, thirdInput, sharedSpec))
	require.Equal(t, nestedOutput, selectAction(third, thirdInput, nestedSpec))
	require.NotEqual(t, queriedOutput, selectAction(third, thirdInput, queriedSpec))
	require.EqualValues(t, 18, runs.Load())
}

func TestMacCopyCacheRejectsSystemReplay(t *testing.T) {
	digest := strings.Repeat("a", 64)
	for _, cmd := range []*mac.Command{
		nil,
		{Args: []string{"true"}},
		{FileDigest: digest, Args: []string{"true"}},
		{FileDigest: digest, Root: true},
		{FileDigest: digest, CacheKey: "other-input"},
		{FileDigest: "not-a-digest"},
	} {
		_, err := macCopyReplayKeys([]*mac.Command{cmd})
		require.ErrorContains(t, err, "requires filesystem-only replay")
	}
}

func TestMacCapturedActionCacheRevalidatesCheckpoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.db")
	provider := &macCacheTestProvider{
		revision: "one", privateMachine: true, scope: "first-store", root: true,
		states: make(map[string]bool),
	}
	var runs atomic.Int32
	open := func() (*dagql.Cache, *dagql.Server) {
		cache, err := dagql.NewCache(t.Context(), path, nil, nil)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cache.CloseDiscardingPersistence()) })
		srv, err := dagql.NewServer(t.Context(), &Query{})
		require.NoError(t, err)
		dagql.Fields[*Directory]{}.Install(srv)
		dagql.Fields[*Query]{
			dagql.Func("workspace", func(context.Context, *Query, struct{}) (*Directory, error) {
				return macTestDirectory(), nil
			}).WithInput(dagql.PerClientInput),
			dagql.FuncWithDynamicInputs("__macAction", func(ctx context.Context, _ *Query, args MacActionArgs) (res dagql.ObjectResult[*Directory], _ error) {
				request, spec, err := cachedMacActionInput(ctx, args)
				if err != nil {
					return res, err
				}
				id := fmt.Sprintf("test-state-%d", runs.Add(1))
				provider.states[id] = true
				if err := request.state.recordActionState(ctx, spec, &mac.State{Id: id, Persistent: true}); err != nil {
					return res, err
				}
				return cachedMacActionResult(ctx, macTestDirectory(), false, nil)
			}, ValidateMacActionInput).IsPersistable(),
		}.Install(srv)
		return cache, srv
	}
	selectAction := func(cache *dagql.Cache, srv *dagql.Server, provider *macCacheTestProvider, session string) (uint64, error) {
		t.Helper()
		ctx, _ := macCacheTestContext(t, provider)
		ctx = dagql.ContextWithServer(dagql.ContextWithCache(ctx, cache), srv)
		ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{SessionID: session, ClientID: session})
		var input dagql.ObjectResult[*Directory]
		require.NoError(t, srv.Select(ctx, srv.Root(), &input, dagql.Selector{Field: "workspace"}))
		client, err := macClientForMethod(ctx, "/dagger.mac.Machines/PinActionState")
		require.NoError(t, err)
		requirements := mac.Requirements{Flavor: "stable", PrivateMachine: true}
		env, err := client.ResolveCache(ctx, &requirements)
		require.NoError(t, err)
		state := &resolvedMacState{
			client: client, environment: env, requirements: requirements, recipe: &Mac{Requirements: requirements},
			lease: &mac.LeaseRequest{Environment: env.GetId(), PrivateMachine: true, CaptureMachine: true, Root: true},
		}
		spec := MacActionSpec{
			Action: macexec.Action{Args: []string{"true"}, Workdir: "."}, Workspace: "sha256:workspace",
			Environment: env.GetId(), StateScope: env.GetActionStateScope(), Persist: true,
			PrivateMachine: true, Root: true, CaptureMachine: true,
		}
		out, err := selectMacAction(ctx, input, nil, state, spec)
		if err != nil {
			return 0, err
		}
		id, err := out.ID()
		require.NoError(t, err)
		return id.EngineResultID(), nil
	}

	cache, srv := open()
	first, err := selectAction(cache, srv, provider, "first")
	require.NoError(t, err)
	second, err := selectAction(cache, srv, provider, "second")
	require.NoError(t, err)
	require.Equal(t, first, second)
	require.EqualValues(t, 1, runs.Load())

	require.NoError(t, cache.Close(t.Context()))
	cache, srv = open()
	restarted, err := selectAction(cache, srv, provider, "after-restart")
	require.NoError(t, err)
	require.Equal(t, first, restarted)
	require.EqualValues(t, 1, runs.Load())

	delete(provider.states, "test-state-1")
	replacement, err := selectAction(cache, srv, provider, "after-eviction")
	require.NoError(t, err)
	require.NotEqual(t, first, replacement)
	require.EqualValues(t, 2, runs.Load())
	reusedReplacement, err := selectAction(cache, srv, provider, "after-replacement")
	require.NoError(t, err)
	require.Equal(t, replacement, reusedReplacement)

	provider.root = false
	_, err = selectAction(cache, srv, provider, "root-denied")
	require.ErrorContains(t, err, "enable allowRoot")
	require.EqualValues(t, 2, runs.Load())

	provider.root = true
	provider.scope = "other-store"
	other, err := selectAction(cache, srv, provider, "other-host")
	require.NoError(t, err)
	require.NotEqual(t, replacement, other)
	require.EqualValues(t, 3, runs.Load())
}

func TestMacFallbackScopesExistingWorkspaceDescendants(t *testing.T) {
	ctx := t.Context()
	cache, err := dagql.NewCache(ctx, filepath.Join(t.TempDir(), "cache.db"), nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.CloseDiscardingPersistence()) })
	root := &Query{}
	srv, err := dagql.NewServer(ctx, root)
	require.NoError(t, err)
	dagql.Fields[*Directory]{}.Install(srv)
	dagql.Fields[*Query]{
		dagql.Func("workspace", func(context.Context, *Query, struct{ Part string }) (*Directory, error) {
			return macTestDirectory(), nil
		}).WithInput(dagql.PerClientInput),
		dagql.NodeFunc("__macPrivateWorkspace", MacPrivateWorkspaceMarker).WithInput(dagql.PerClientInput),
	}.Install(srv)
	ctx = dagql.ContextWithServer(dagql.ContextWithCache(ctx, cache), srv)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: "client", SessionID: "session"})
	selectDir := func(part string) (dir dagql.ObjectResult[*Directory]) {
		t.Helper()
		require.NoError(t, srv.Select(ctx, srv.Root(), &dir, dagql.Selector{Field: "workspace", Args: []dagql.NamedInput{{Name: "part", Value: dagql.String(part)}}}))
		return
	}
	parent, child := selectDir("parent"), selectDir("child")
	require.NoError(t, cache.AddExplicitDependency(ctx, child, parent, "workspace test dependency"))
	handle := macWorkspaceHandle("session", false)
	require.False(t, cache.RequiresSessionResourcesExcept(child, handle))
	require.NoError(t, parent.Self().requirePrivateMacWorkspace(ctx))
	require.True(t, cache.RequiresSessionResourcesExcept(child, handle))
}

func macTestDirectory() *Directory {
	dir := &Directory{
		Platform: Platform{OS: "linux", Architecture: "arm64"},
		Dir:      new(LazyAccessor[string, *Directory]),
		Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
		Lazy:     &DirectoryScratchLazy{LazyState: NewLazyState()},
	}
	dir.SetPath("/")
	return dir
}
