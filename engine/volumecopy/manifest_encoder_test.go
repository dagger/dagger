package volumecopy

import (
	"fmt"
	"math/rand/v2"
	"runtime"
	"sync"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/util/compressutil"
)

// rawManifest is bytes of a size a volume's manifest has, compressible as its
// paths are: several blocks of a zstd frame, so that the encoder keeps a
// history of what it encoded.
func rawManifest(seed uint64, size int) []byte {
	r := rand.New(rand.NewPCG(seed, seed+1))
	b := make([]byte, 0, size+64)
	for len(b) < size {
		b = fmt.Appendf(b, "node_modules/pkg-%d/lib/file-%d.js\x00%d\x00", r.IntN(500), r.IntN(1<<20), r.Uint64())
	}
	return b
}

// A manifest compressed with the idle encoder, a new one or one that has
// compressed others, is the bytes the encoder of default options writes, which
// is what manifests were compressed with before.
func TestCompressManifestWritesWhatTheDefaultEncoderWrites(t *testing.T) {
	t.Parallel()
	old, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderCRC(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = old.Close() })

	encoders := compressutil.NewKept[zstd.Encoder](1)
	// Smaller than a block, and larger than the window of 8 MiB, where an
	// encoder moves its history.
	for i, size := range []int{100, 1 << 20, 3 << 20, 9 << 20, 100, 1 << 20} {
		raw := rawManifest(uint64(i), size)
		got := compressManifest(encoders, raw)
		require.Equal(t, old.EncodeAll(raw, nil), got, "a manifest of %d bytes, the %d-th compressed", size, i)
		back, err := manifestDecoder().DecodeAll(got, nil)
		require.NoError(t, err)
		require.Equal(t, raw, back)
	}
}

// A call takes the encoder the keep has idle and gives it back: a burst of
// calls makes one encoder, not one each.
func TestCompressManifestReusesTheIdleEncoder(t *testing.T) {
	t.Parallel()
	encoders := compressutil.NewKept[zstd.Encoder](1)
	idle := newManifestEncoder()
	encoders.Put(idle)
	for range 3 {
		compressManifest(encoders, rawManifest(1, 300<<10))
	}
	require.Same(t, idle, encoders.Get(), "the encoder that was idle is idle again")
	require.Nil(t, encoders.Get(), "and it is the only one")
	runtime.KeepAlive(idle)
}

// The encoder is idle between calls, and the keep holds an idle encoder
// weakly: once a call has compressed a manifest of several blocks, no
// reference holds the encoder's history of 16 MiB past a collection, as the
// encoders of the default options were held by the package.
func TestCompressManifestHoldsNoEncoderOnceItIsIdle(t *testing.T) {
	t.Parallel()
	encoders := compressutil.NewKept[zstd.Encoder](1)
	compressManifest(encoders, rawManifest(2, 3<<20))
	runtime.GC()
	require.Nil(t, encoders.Get(), "an encoder is held by the keep after a collection")
}

// Calls at once use an encoder each, and the one the keep holds is not shared
// by two.
func TestCompressManifestAtOnce(t *testing.T) {
	t.Parallel()
	encoders := compressutil.NewKept[zstd.Encoder](1)
	const calls = 8
	raws := make([][]byte, calls)
	got := make([][]byte, calls)
	var wg sync.WaitGroup
	for i := range calls {
		raws[i] = rawManifest(uint64(10+i), (1+i)<<19)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 3 {
				got[i] = compressManifest(encoders, raws[i])
			}
		}()
	}
	wg.Wait()
	for i := range calls {
		back, err := manifestDecoder().DecodeAll(got[i], nil)
		require.NoError(t, err)
		require.Equal(t, raws[i], back, "the manifest of call %d", i)
	}
}
