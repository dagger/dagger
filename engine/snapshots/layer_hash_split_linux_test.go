package snapshots

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/dagger/dagger/engine/snapshots/fsdiff"
	digest "github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// Two layers that rewrote a file to different bytes, and gave it back its old
// size and time, have different hashes.
func TestLayerHashOfAFileRewrittenWithItsOldTime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	at := time.Unix(1700000000, 123456789)
	holding := func(value string) string {
		dir := t.TempDir()
		path := filepath.Join(dir, "file")
		require.NoError(t, os.WriteFile(path, []byte(value), 0o644))
		require.NoError(t, os.Chtimes(path, at, at))
		return dir
	}
	lower := holding("base")
	store, err := local.NewStore(t.TempDir())
	require.NoError(t, err)

	hashOf := func(value string) digest.Digest {
		upper := holding(value)
		var layer bytes.Buffer
		require.NoError(t, fsdiff.WriteUpperdirTar(ctx, &layer, upper, upper, lower))
		split, err := splitLayerTar(ctx, &layer, io.Discard, listingSink{cs: store, contentType: MediaTypeContent, ref: value})
		require.NoError(t, err)
		require.NotEmpty(t, split.hash)
		return split.hash
	}
	require.NotEqual(t, hashOf("once"), hashOf("else"))
}
