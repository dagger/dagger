package schema

import (
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	bkcache "github.com/dagger/dagger/engine/snapshots"
)

// A copy's content digest is derived from its inputs' digests without reading
// a byte, so it may say two copies are equal only where those digests do: two
// runs with different files, each copied into an equal parent, stay apart. A
// source whose only digest finds it, such as a directory declared for a
// platform, gives the copy none.
func TestWithDirectoryContentDigestFollowsItsInputs(t *testing.T) {
	t.Parallel()

	const sessionID = "copy-digest-session"
	ctx := engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{
		ClientID:  "copy-digest-client",
		SessionID: sessionID,
	})
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.CloseDiscardingPersistence()) })
	ctx = dagql.ContextWithCache(ctx, cache)
	srv, err := dagql.NewServer(ctx, &core.Query{})
	require.NoError(t, err)
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*core.Directory]{Typed: &core.Directory{}}))

	dir := func(op, files string, labels ...string) dagql.ObjectResult[*core.Directory] {
		t.Helper()
		self := &core.Directory{
			Dir:      new(core.LazyAccessor[string, *core.Directory]),
			Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]),
		}
		if files != "" {
			self.SetFilesDigest(digest.FromString(files))
		}
		res := attachContainerInternalTestObject(t, ctx, cache, srv, sessionID, op, self)
		res, err := res.WithContentDigest(ctx, digest.FromString("content of "+op), labels...)
		require.NoError(t, err)
		return res
	}
	parent := dir("parent", "")
	copyOf := func(op string, src dagql.ObjectResult[*core.Directory]) digest.Digest {
		t.Helper()
		self := &core.Directory{
			Dir:      new(core.LazyAccessor[string, *core.Directory]),
			Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]),
		}
		res := attachContainerInternalTestObject(t, ctx, cache, srv, sessionID, op, self)
		res, err := withDirectoryContentDigest(ctx, res, parent, src, WithDirectoryArgs{Path: "/in"}, "", nil)
		require.NoError(t, err)
		frame, err := res.ResultCall()
		require.NoError(t, err)
		return frame.ContentDigest()
	}

	first := copyOf("copy-first", dir("first", "files of the first run"))
	second := copyOf("copy-second", dir("second", "files of the second run"))
	same := copyOf("copy-same", dir("same", "files of the first run"))
	require.NotEmpty(t, first)
	require.NotEqual(t, first, second)
	require.Equal(t, first, same, "equal files copied into an equal parent are one result")
	require.Empty(t, copyOf("copy-declared", dir("declared", "", dagql.ExtraDigestLabelPlatform)))
}
