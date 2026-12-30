package fsdiff

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The tar of an upper directory carries a file a process rewrote and gave its
// old size and time back, and leaves out one whose bytes are the base's too.
func TestUpperdirTarCarriesAFileRewrittenWithItsOldTime(t *testing.T) {
	t.Parallel()
	lower, upper := t.TempDir(), t.TempDir()
	// A time with a fraction of a second, as a file a process wrote has.
	at := time.Unix(1700000000, 123456789)
	for dir, rewritten := range map[string]string{lower: "base", upper: "once"} {
		for name, value := range map[string]string{"rewritten": rewritten, "opened": "same"} {
			writeFile(t, dir, name, value)
			require.NoError(t, os.Chtimes(filepath.Join(dir, name), at, at))
		}
	}

	var layer bytes.Buffer
	require.NoError(t, WriteUpperdirTar(context.Background(), &layer, upper, upper, lower))

	got := map[string]string{}
	for tr := tar.NewReader(&layer); ; {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		body, err := io.ReadAll(tr)
		require.NoError(t, err)
		got[hdr.Name] = string(body)
	}
	require.Equal(t, map[string]string{"rewritten": "once"}, got)
}
