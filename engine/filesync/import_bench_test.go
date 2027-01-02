package filesync

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dagger/dagger/engine/client"
	"github.com/stretchr/testify/require"
)

type countingRemote struct {
	ReadFS
	requests atomic.Int64
}

func (r *countingRemote) ReadFile(ctx context.Context, path string) (io.ReadCloser, error) {
	r.requests.Add(1)
	return r.ReadFS.ReadFile(ctx, path)
}

// BenchmarkMirrorImport measures the client walk, gRPC transfer, diff and
// mirror writes. Stop before snapshot creation to isolate the cost of sync.
func BenchmarkMirrorImport(b *testing.B) {
	const files = 1024
	const size = 16 << 10
	for _, mode := range []string{"unchanged", "edit", "restored-mtime", "cold"} {
		b.Run(mode, func(b *testing.B) {
			root, dst := b.TempDir(), b.TempDir()
			conn := serveFilesync(b, client.FilesyncSource{})
			buf := make([]byte, size)
			for i := range files {
				require.NoError(b, os.WriteFile(filepath.Join(root, fmt.Sprintf("%04d", i)), buf, 0o644))
			}
			path := filepath.Join(root, "0000")
			stamp := time.Unix(1700000000, 0)
			require.NoError(b, os.Chtimes(path, stamp, stamp))
			// Start from a settled tree, including on coarse kernel clocks.
			time.Sleep(50 * time.Millisecond)
			local, err := newLocalFS(NewMirrorSharedState(dst), "", nil, nil, nil, "")
			require.NoError(b, err)
			sync := func() int64 {
				ctx, cancel := context.WithCancel(b.Context())
				defer cancel()
				remote := &countingRemote{ReadFS: newRemoteFS(conn, root, nil, nil, nil, false)}
				_, _, err := local.Sync(ctx, remote, nil, true)
				require.NoError(b, err)
				return remote.requests.Load()
			}
			require.Equal(b, int64(files), sync())
			var requests int64
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				b.StopTimer()
				switch mode {
				case "edit", "restored-mtime":
					buf[0] ^= 1
					require.NoError(b, os.WriteFile(path, buf, 0o644))
					if mode == "edit" {
						stamp = stamp.Add(time.Second)
					}
					require.NoError(b, os.Chtimes(path, stamp, stamp))
				case "cold":
					require.NoError(b, os.RemoveAll(dst))
					require.NoError(b, os.Mkdir(dst, 0o755))
				}
				b.StartTimer()
				requests += sync()
			}
			b.StopTimer()
			b.ReportMetric(float64(requests)/float64(b.N), "files/op")
			b.ReportMetric(float64(requests*size)/float64(b.N), "payload-B/op")
		})
	}
}
