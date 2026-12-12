package dagql

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dagger/dagger/engine/snapshots"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"
)

// rangeTestBlob is size bytes that don't repeat with any short period, so a
// chunk placed at the wrong offset shows.
func rangeTestBlob(size int) string {
	rng := rand.New(rand.NewPCG(1, 2))
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(rng.Uint32())
	}
	return string(data)
}

// A blob of at least the parallel threshold is read through several ranged
// requests, one per chunk, and its bytes arrive in order.
func TestPartRangeReadsLargeBlob(t *testing.T) {
	const size = 40 << 20
	data := rangeTestBlob(size)
	transport, source, offer, descriptor := contentReaderFixture(t, data)
	reader, err := source.Provider(t.Context(), offer, nil).ReaderAt(t.Context(), descriptor)
	require.NoError(t, err)
	got, err := io.ReadAll(io.NewSectionReader(reader, 0, size))
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.True(t, string(got) == data, "the blob's bytes arrive whole and in order")
	require.Equal(t, 5, transport.total(), "one request per 8 MiB chunk")
	transport.mu.Lock()
	ranges := slices.Clone(transport.ranges)
	transport.mu.Unlock()
	slices.Sort(ranges)
	require.Equal(t, []string{
		"bytes=0-8388607",
		"bytes=16777216-25165823",
		"bytes=25165824-33554431",
		"bytes=33554432-41943039",
		"bytes=8388608-16777215",
	}, ranges)
}

// rangeTestReader opens a reader for a size-byte blob with the given parallel
// config changes, counting its requests on stats.
func rangeTestReader(t *testing.T, size int, configure func(*partRangeConfig)) (*contentTestTransport, *PartContentSource, PersistedPartOffer, string, *partInstallStats) {
	t.Helper()
	data := rangeTestBlob(size)
	transport, source, offer, _ := contentReaderFixture(t, data)
	if configure != nil {
		configure(&source.ranges)
	}
	return transport, source, offer, data, &partInstallStats{}
}

// rangeTestSource is a size-byte blob's source and offer with the given
// parallel config changes, for tests that open their own readers.
func rangeTestSource(t *testing.T, size int, configure func(*partRangeConfig)) (*PartContentSource, PersistedPartOffer) {
	t.Helper()
	_, source, offer, _ := contentReaderFixture(t, rangeTestBlob(size))
	if configure != nil {
		configure(&source.ranges)
	}
	return source, offer
}

func openRangeTest(t *testing.T, source *PartContentSource, offer PersistedPartOffer, demand *PartDemandState, stats *partInstallStats) (contentReader, int64) {
	t.Helper()
	provider := source.Provider(t.Context(), offer, demand).(*partContentProvider)
	provider.stats = stats
	desc := offer.Chain.Layers[0].Descriptor
	reader, err := provider.ReaderAt(t.Context(), desc)
	require.NoError(t, err)
	return reader.(contentReader), desc.Size
}

type contentReader interface {
	io.ReaderAt
	io.Closer
	Size() int64
}

func readRangeTest(t *testing.T, reader contentReader, size int64) (string, error) {
	t.Helper()
	got, err := io.ReadAll(io.NewSectionReader(reader, 0, size))
	return string(got), err
}

// A store that answers a range with the whole object moves the rest of the
// blob onto one stream; the bytes still arrive whole, and the install counts
// the 200.
func TestPartRangeReadsWholeObjectFallback(t *testing.T) {
	transport, source, offer, data, stats := rangeTestReader(t, 40<<20, nil)
	transport.fault("https://blobs.invalid/blob", contentTestFault{ignoreRange: true, stallAfter: -1})
	reader, size := openRangeTest(t, source, offer, nil, stats)
	got, err := readRangeTest(t, reader, size)
	require.NoError(t, err)
	require.True(t, got == data)
	require.NoError(t, reader.Close())
	mode, statuses := stats.httpStatuses()
	require.Equal(t, "200", mode)
	require.True(t, strings.HasPrefix(statuses, "200="), statuses)
	require.Zero(t, transport.open.Load(), "every response is closed")
}

// A chunk whose response breaks off fails the read at once, as a content
// failure: no chunk is requested again.
func TestPartRangeReadsChunkFailureFailsRead(t *testing.T) {
	transport, source, offer, _, stats := rangeTestReader(t, 40<<20, nil)
	transport.fault("https://blobs.invalid/blob", contentTestFault{truncateFirst: 1, stallAfter: -1})
	reader, size := openRangeTest(t, source, offer, nil, stats)
	_, err := readRangeTest(t, reader, size)
	var contentErr *snapshots.ChainContentError
	require.ErrorAs(t, err, &contentErr)
	require.Equal(t, "copy", contentErr.Stage)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.NoError(t, reader.Close())
	require.Zero(t, transport.open.Load(), "every response is closed")
	transport.mu.Lock()
	ranges := slices.Clone(transport.ranges)
	transport.mu.Unlock()
	slices.Sort(ranges)
	require.Equal(t, slices.Compact(slices.Clone(ranges)), ranges, "no range is requested twice")
}

// Chunks refused with a retry status renew the address once for the demand,
// however many chunks were refused, and read on from the renewed address.
func TestPartRangeReadsRenewOnce(t *testing.T) {
	transport, source, offer, data, stats := rangeTestReader(t, 40<<20, nil)
	transport.fault("https://blobs.invalid/blob", contentTestFault{status: http.StatusForbidden})
	transport.serve("https://renewed.invalid/blob", []byte(data))
	desc := offer.Chain.Layers[0].Descriptor
	offer.Chain.RenewalKey = "key"
	bridge := attachTestBridge(t, source)
	taken := renewalConsumer(t, bridge, func(request *RenewalRequest) RenewalReply {
		return RenewalReply{ID: request.ID, Chain: request.Chain, Addresses: map[digest.Digest]BlobAddress{desc.Digest: {URL: "https://renewed.invalid/blob"}}}
	})
	reader, size := openRangeTest(t, source, offer, &PartDemandState{target: PersistedPartAddress{Part: "snapshot"}}, stats)
	got, err := readRangeTest(t, reader, size)
	require.NoError(t, err)
	require.True(t, got == data)
	require.NoError(t, reader.Close())
	require.Len(t, taken(), 1, "one renewal for the demand")
	require.Positive(t, transport.count("https://blobs.invalid/blob"))
	require.Equal(t, 5, transport.count("https://renewed.invalid/blob"))
}

// Closing a reader mid-blob closes every request and returns its streams to
// the engine's budget.
func TestPartRangeReadsCloseCancels(t *testing.T) {
	transport, source, offer, _, stats := rangeTestReader(t, 40<<20, nil)
	transport.opened = make(chan struct{}, 8)
	transport.fault("https://blobs.invalid/blob", contentTestFault{stallAfter: 1})
	reader, _ := openRangeTest(t, source, offer, nil, stats)
	read := make(chan error, 1)
	go func() {
		_, err := reader.ReadAt(make([]byte, 1<<20), 0)
		read <- err
	}()
	// Every stream of the reader has a request open when it closes.
	for range reader.(*partRangeReader).workers {
		within(t, transport.opened)
	}
	require.NoError(t, reader.Close())
	require.Error(t, <-read)
	require.Zero(t, transport.open.Load(), "every response is closed")
	require.True(t, source.ranges.extra.TryAcquire(maxPartExtraStreams), "every extra stream is returned")
	require.True(t, source.ranges.held.TryAcquire(maxPartHeldChunks), "every held chunk's slot is returned")
}

// While one chunk's response is held, the other streams keep fetching the
// chunks after it, up to the reader's window of 24 chunks, rather than
// stopping once one chunk per stream is held; the blob still arrives whole
// and in order once the held chunk lands.
func TestPartRangeReadsPastAHeldChunk(t *testing.T) {
	const size = 40 << 20
	transport, source, offer, data, stats := rangeTestReader(t, size, func(cfg *partRangeConfig) {
		cfg.chunk = 1 << 20
	})
	hold := make(chan struct{})
	transport.holdRange("bytes=0-1048575", hold)
	reader, _ := openRangeTest(t, source, offer, nil, stats)
	read := make(chan string, 1)
	go func() {
		got, _ := readRangeTest(t, reader, size)
		read <- got
	}()
	require.Eventually(t, func() bool { return transport.total() == 24 }, 10*time.Second, 10*time.Millisecond, "the chunks after the held one are fetched up to the window")
	require.Never(t, func() bool { return transport.total() > 24 }, 200*time.Millisecond, 10*time.Millisecond, "no chunk past the window is fetched")
	close(hold)
	require.True(t, within(t, read) == data, "the blob's bytes arrive whole and in order")
	require.NoError(t, reader.Close())
	require.Equal(t, 40, transport.total(), "one request per chunk")
	require.Zero(t, transport.open.Load(), "every response is closed")
}

// The engine-wide bound on chunks held caps a reader's window: with the
// bound taken, its streams wait, and every chunk's slot goes back once the
// blob is read.
func TestPartRangeReadsHeldChunkBound(t *testing.T) {
	const size = 40 << 20
	transport, source, offer, data, stats := rangeTestReader(t, size, func(cfg *partRangeConfig) {
		cfg.chunk = 1 << 20
		cfg.window = 12
		cfg.held = semaphore.NewWeighted(6)
	})
	hold := make(chan struct{})
	transport.holdRange("bytes=0-1048575", hold)
	reader, _ := openRangeTest(t, source, offer, nil, stats)
	require.IsType(t, &partRangeReader{}, reader, "the blob is read in ranges")
	read := make(chan string, 1)
	go func() {
		got, _ := readRangeTest(t, reader, size)
		read <- got
	}()
	require.Eventually(t, func() bool { return transport.total() == 6 }, 10*time.Second, 10*time.Millisecond, "the bound's chunks are fetched")
	require.Never(t, func() bool { return transport.total() > 6 }, 200*time.Millisecond, 10*time.Millisecond, "no chunk past the bound is fetched")
	close(hold)
	require.True(t, within(t, read) == data, "the blob's bytes arrive whole and in order")
	require.NoError(t, reader.Close())
	require.True(t, source.ranges.held.TryAcquire(6), "every chunk's slot is returned")
}

// A reader closed while a read is reading a fetched chunk through returns
// each chunk's slot once: the engine's slots are whole again, and no more.
func TestPartRangeReadsCloseDuringRead(t *testing.T) {
	const size = 4 << 20
	_, source, offer, data, stats := rangeTestReader(t, size, func(cfg *partRangeConfig) {
		cfg.chunk = 1 << 20
		cfg.minBlob = 1 << 20
	})
	reader, _ := openRangeTest(t, source, offer, nil, stats)
	ranged, ok := reader.(*partRangeReader)
	require.True(t, ok, "the blob is read in ranges")
	entered, proceed := make(chan struct{}), make(chan struct{})
	var once sync.Once
	ranged.testBeforeReadThrough = func() {
		once.Do(func() {
			close(entered)
			<-proceed
		})
	}
	read := make(chan string, 1)
	go func() {
		got := make([]byte, 1<<20)
		n, _ := reader.ReadAt(got, 0)
		read <- string(got[:n])
	}()
	within(t, entered)
	closed := make(chan error, 1)
	go func() { closed <- reader.Close() }()
	// Close returns, or waits for the read, before the read finishes its chunk.
	select {
	case <-closed:
		closed <- nil
	case <-time.After(200 * time.Millisecond):
	}
	close(proceed)
	require.True(t, within(t, read) == data[:1<<20])
	require.NoError(t, within(t, closed))
	require.True(t, source.ranges.held.TryAcquire(maxPartHeldChunks), "every held chunk's slot is returned")
	require.False(t, source.ranges.held.TryAcquire(1), "no slot is returned twice")
}

// A first read past the read offset, at a chunk no worker has claimed, reads
// on one stream from there: waiting for its chunk could leave the engine's
// held-chunk slots with the chunks before it, which no read reads through.
func TestPartRangeReadsForwardRead(t *testing.T) {
	const size = 40 << 20
	_, source, offer, data, stats := rangeTestReader(t, size, func(cfg *partRangeConfig) {
		cfg.chunk = 1 << 20
		cfg.held = semaphore.NewWeighted(4)
	})
	reader, _ := openRangeTest(t, source, offer, nil, stats)
	read := make(chan string, 1)
	go func() {
		got := make([]byte, 1<<20)
		n, _ := reader.ReadAt(got, 8<<20)
		read <- string(got[:n])
	}()
	require.True(t, within(t, read) == data[8<<20:9<<20], "the read past the offset returns its bytes")
	require.NoError(t, reader.Close())
}

// A provider's bound on requests in flight caps its blobs' ranged reads: with
// room for two and every response held, two chunks are requested and no
// third; every place comes back once the blob is read, and the blob arrives
// whole.
func TestPartRangeReadsProviderRequestBound(t *testing.T) {
	const size = 40 << 20
	transport, source, offer, data, _ := rangeTestReader(t, size, func(cfg *partRangeConfig) {
		cfg.chunk = 1 << 20
	})
	hold := make(chan struct{})
	transport.fault("https://blobs.invalid/blob", contentTestFault{stallAfter: -1, hold: hold})
	provider := source.Provider(t.Context(), offer, nil).(*partContentProvider)
	provider.requests = semaphore.NewWeighted(2)
	opened, err := provider.ReaderAt(t.Context(), offer.Chain.Layers[0].Descriptor)
	require.NoError(t, err)
	reader := opened.(contentReader)
	require.IsType(t, &partRangeReader{}, reader, "the blob is read in ranges")
	read := make(chan string, 1)
	go func() {
		got, _ := readRangeTest(t, reader, size)
		read <- got
	}()
	require.Eventually(t, func() bool { return transport.total() == 2 }, 10*time.Second, 10*time.Millisecond, "the bound's requests are made")
	require.Never(t, func() bool { return transport.total() > 2 }, 200*time.Millisecond, 10*time.Millisecond, "no request past the bound is made")
	close(hold)
	require.True(t, within(t, read) == data, "the blob's bytes arrive whole and in order")
	require.NoError(t, reader.Close())
	require.True(t, provider.requests.TryAcquire(2), "every request's place is returned")
}

// The engine-wide budget bounds the extra streams: a reader that finds none
// left reads its blob on one stream, and a closed reader's streams go back.
func TestPartRangeReadsStreamBudget(t *testing.T) {
	source, offer := rangeTestSource(t, 40<<20, func(cfg *partRangeConfig) {
		cfg.extra = semaphore.NewWeighted(2)
	})
	first, _ := openRangeTest(t, source, offer, nil, nil)
	require.IsType(t, &partRangeReader{}, first)
	require.Equal(t, 3, first.(*partRangeReader).workers, "the first stream and the two in the budget")
	second, _ := openRangeTest(t, source, offer, nil, nil)
	require.IsType(t, &partHTTPReader{}, second, "no stream left: one stream")
	require.NoError(t, second.Close())
	require.NoError(t, first.Close())
	third, _ := openRangeTest(t, source, offer, nil, nil)
	require.IsType(t, &partRangeReader{}, third)
	require.NoError(t, third.Close())
}

// A blob takes no more streams than it has chunks, however many the source
// allows: a stream with no chunk to read would hold one of the engine's spare
// streams for nothing.
func TestPartRangeReadsStreamsAtMostChunks(t *testing.T) {
	t.Parallel()
	const spare = 10
	for _, tc := range []struct {
		name    string
		chunks  int
		workers int
	}{{"fewer chunks than streams", 3, 3}, {"more chunks than streams", 12, 8}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stats := &partInstallStats{}
			source, offer := rangeTestSource(t, tc.chunks<<20, func(cfg *partRangeConfig) {
				cfg.streams, cfg.chunk, cfg.minBlob = 8, 1<<20, 1<<20
				cfg.extra = semaphore.NewWeighted(spare)
			})
			reader, _ := openRangeTest(t, source, offer, nil, stats)
			require.IsType(t, &partRangeReader{}, reader)
			require.Equal(t, tc.workers, reader.(*partRangeReader).workers)
			require.EqualValues(t, tc.workers, stats.streams.Load(), "the install reports the streams the blob had")
			require.True(t, source.ranges.extra.TryAcquire(int64(spare-(tc.workers-1))), "the spare streams the blob didn't take are free")
			require.False(t, source.ranges.extra.TryAcquire(1), "and no more")
			source.ranges.extra.Release(int64(spare - (tc.workers - 1)))
			require.NoError(t, reader.Close())
			require.True(t, source.ranges.extra.TryAcquire(spare), "every spare stream is returned")
		})
	}
}

// Readers sharing the budget at once each read their blob whole.
func TestPartRangeReadsConcurrent(t *testing.T) {
	transport, source, offer, data, _ := rangeTestReader(t, 40<<20, func(cfg *partRangeConfig) {
		cfg.extra = semaphore.NewWeighted(3)
	})
	var wg sync.WaitGroup
	results := make(chan error, 3)
	for range 3 {
		reader, size := openRangeTest(t, source, offer, nil, &partInstallStats{})
		wg.Go(func() {
			got, err := io.ReadAll(io.NewSectionReader(reader, 0, size))
			if err == nil && string(got) != data {
				err = errors.New("the blob's bytes differ")
			}
			results <- errors.Join(err, reader.Close())
		})
	}
	wg.Wait()
	close(results)
	for err := range results {
		require.NoError(t, err)
	}
	require.Zero(t, transport.open.Load())
	require.True(t, source.ranges.extra.TryAcquire(3))
}

// A read behind the window of fetched chunks reads on one stream from there.
func TestPartRangeReadsOutsideWindow(t *testing.T) {
	_, source, offer, data, _ := rangeTestReader(t, 40<<20, nil)
	reader, _ := openRangeTest(t, source, offer, nil, nil)
	first := make([]byte, 9<<20)
	_, err := reader.ReadAt(first, 0)
	require.NoError(t, err)
	again := make([]byte, 1<<20)
	_, err = reader.ReadAt(again, 0)
	require.NoError(t, err)
	require.True(t, string(again) == data[:1<<20])
	require.NotNil(t, reader.(*partRangeReader).single)
	require.NoError(t, reader.Close())
}

// Small blobs, and a source with parallel reads off, read on one stream.
func TestPartRangeReadsThresholds(t *testing.T) {
	source, offer := rangeTestSource(t, 1<<20, nil)
	small, _ := openRangeTest(t, source, offer, nil, nil)
	require.IsType(t, &partHTTPReader{}, small)
	require.NoError(t, small.Close())
	source, offer = rangeTestSource(t, 40<<20, func(cfg *partRangeConfig) { cfg.streams = 1 })
	off, _ := openRangeTest(t, source, offer, nil, nil)
	require.IsType(t, &partHTTPReader{}, off)
	require.NoError(t, off.Close())
}

// The install line says how the part's blobs were read: the most requests
// at once, whether the store answered ranges, and each status's count.
func TestOfferInstallLogsRanges(t *testing.T) {
	for _, tc := range []struct {
		name     string
		held     bool
		streams  int64
		mode     string
		statuses string
		// ahead counts the upper layer, fetched while the lower applied.
		ahead int64
	}{
		{name: "downloaded", streams: 1, mode: "206", statuses: "206=2", ahead: 1},
		{name: "already held", held: true, mode: "off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain := newChainFixture(t, "install-ranges")
			f := newExhaustionFixture(t, chain)
			f.attach(t, f.receiver, exhaustionOffer(chain, "", true))
			if tc.held {
				held, err := f.cache.snapshotManager.ImportChain(f.ctx, &snapshots.ExportChain{Layers: chain.chain.Layers, Provider: chain.chain.Provider})
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, held.Release(context.Background())) })
			}
			require.NoError(t, f.run())
			installs := f.logs.lines(t, "remote cache part installed")
			require.Len(t, installs, 1)
			line := installs[0]
			require.Equal(t, tc.streams, line.int(t, "streams"))
			require.Equal(t, tc.mode, line.fields["range"])
			require.Equal(t, tc.statuses, line.fields["statuses"])
			require.Equal(t, tc.ahead, line.int(t, "ahead"))
			require.Zero(t, line.int(t, "joined"), "the import joined only its own download")
			requireFieldOrder(t, line.raw, []string{"import", "streams", "range", "statuses", "ahead", "joined", "commit"})
		})
	}
}

// A chunk whose request fails with a network error fails the install: the
// source is dropped for the demand and, with no other source, the engine
// runs the part's operation itself. The failed chunk isn't requested again.
func TestPartRangeChunkFailureRunsTheWork(t *testing.T) {
	chain := newChainFixture(t, "range-chunk-failure")
	f := newExhaustionFixture(t, chain)
	f.cache.partContentSource.ranges.minBlob = 1
	f.cache.partContentSource.ranges.chunk = 256
	url := "https://fixed.invalid/range-chunk-failure/1"
	require.Greater(t, len(chain.blobs[1]), 2*256, "the upper layer is read in several chunks")
	f.transport.fault(url, contentTestFault{truncateFirst: 1, stallAfter: -1})
	f.attach(t, f.receiver, exhaustionOffer(chain, "", true))

	require.ErrorIs(t, f.run(), errRenewalFallbackRan)
	require.EqualValues(t, 1, f.operation.runs.Load(), "the engine runs the work itself")
	require.False(t, f.installed())
	f.requireOneLinePerAttempt(t)
	lines := f.logs.lines(t, "remote cache part without a source")
	require.Len(t, lines, 1)
	require.Equal(t, "download_failed", lines[0].fields["reason"])

	f.transport.mu.Lock()
	var ranges []string
	for i, u := range f.transport.urls {
		if u == url {
			ranges = append(ranges, f.transport.ranges[i])
		}
	}
	f.transport.mu.Unlock()
	require.NotEmpty(t, ranges)
	for _, spec := range ranges {
		var start, end int
		_, err := fmt.Sscanf(spec, "bytes=%d-%d", &start, &end)
		require.NoError(t, err)
		require.LessOrEqual(t, end-start+1, 256, "the layer is read in chunks")
	}
	slices.Sort(ranges)
	require.Equal(t, slices.Compact(slices.Clone(ranges)), ranges, "no chunk is requested twice")
}
