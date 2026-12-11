package core

// These tests cover observed directories: ones a container can only mount, so
// that what an exec reads of them can be recorded.

import (
	"context"
	"testing"

	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"

	sdkcore "dagger.io/dagger/core"
)

type ObservedSuite struct{}

func TestObserved(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(ObservedSuite{})
}

// A read of an observed mount by anything but an exec's processes would be in
// no record, so it fails, before and after an exec.
func (ObservedSuite) TestOnlyAnExecReadsTheMount(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	query := sdkcore.NewQuery(c)
	src := query.Directory().
		WithNewFile("go.mod", "module m\n").
		WithNewFile("sub/file", "")
	mounted := query.Container().From(alpineImage).
		WithSymlink("/src/go.mod", "/link/go.mod").
		WithMountedObservedDirectory("/src/", src.Observed())
	executed := mounted.WithExec([]string{"sh", "-c", "cat /src/go.mod; echo written > /src/new"})

	out, err := executed.Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "module m\n", out)
	// What the exec wrote there is discarded.
	out, err = executed.WithExec([]string{"ls", "/src"}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "go.mod\nsub\n", out)

	// A mount nested in an observed one is read as usual, however the path to
	// it is spelled.
	nested := mounted.WithMountedDirectory("/src/sub", query.Directory().WithNewFile("file", "nested"))
	out, err = nested.File("/src/./sub/file").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "nested", out)

	_, err = query.Container().From(alpineImage).WithMountedObservedDirectory("/", src.Observed()).Sync(ctx)
	requireErrOut(t, err, "cannot mount an observed directory at the container's root")

	const refused = "cannot retrieve path from an observed directory mount"
	for _, ctr := range []*sdkcore.Container{mounted, executed} {
		_, err := ctr.File("/src/go.mod").Contents(ctx)
		requireErrOut(t, err, refused)
		_, err = ctr.File("/etc/../src/go.mod").Contents(ctx)
		requireErrOut(t, err, refused)
		_, err = ctr.Directory("/src").Entries(ctx)
		requireErrOut(t, err, refused)
		_, err = ctr.Directory("/src/sub").Entries(ctx)
		requireErrOut(t, err, refused)
		_, err = ctr.Exists(ctx, "/src/go.mod")
		requireErrOut(t, err, refused)
		_, err = ctr.Stat(ctx, "/src/go.mod")
		requireErrOut(t, err, refused)
		_, err = ctr.WithNewFile("/src/other", "").Sync(ctx)
		requireErrOut(t, err, refused)
		_, err = ctr.WithoutFile("/src/go.mod").Sync(ctx)
		requireErrOut(t, err, refused)
		// Copying a link from outside the mount follows it into the mount.
		_, err = ctr.Directory("/link", sdkcore.ContainerDirectoryOpts{ResolveBrokenSymlinks: true}).Entries(ctx)
		requireErrOut(t, err, refused)
		// A service would hand what it reads to its clients.
		_, err = ctr.AsService(sdkcore.ContainerAsServiceOpts{Args: []string{"sleep", "60"}}).Start(ctx)
		requireErrOut(t, err, "a service cannot run with an observed directory mount")
	}
}
