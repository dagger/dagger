package snapshots_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/dagger/dagger/engine/remotecache/pack"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sharedPack is one pack of several chains' blobs, which each import reads
// through a provider of its own, as the chains of different installs do. It
// counts the requests made to it, whichever provider makes them.
type sharedPack struct {
	id      digest.Digest
	data    []byte
	members map[digest.Digest]bool
	// ranges is the request that reads exactly each member.
	ranges map[digest.Digest]packRequest

	mu       sync.Mutex
	requests []packRequest
	// serve, when set, runs as each request starts, with the requests so far
	// including it, and fails the request with its error.
	serve func(ctx context.Context, request packRequest, n int) error
}

// packRequest is one request for a pack's bytes: a range, or the whole pack.
type packRequest struct {
	off, size int64
	whole     bool
}

// randomContent is n bytes of text that does not compress away.
func randomContent(n int) string {
	b := make([]byte, n/2)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// newSharedPack packs, in order, each part: the blob of a chain's first layer
// (a *bkcache.ExportChain), or other bytes ([]byte), another chain's blob.
func newSharedPack(t *testing.T, parts ...any) *sharedPack {
	t.Helper()
	p := &sharedPack{members: map[digest.Digest]bool{}, ranges: map[digest.Digest]packRequest{}}
	var members []pack.Member
	var body []byte
	for _, part := range parts {
		var data []byte
		switch v := part.(type) {
		case *bkcache.ExportChain:
			var err error
			data, err = content.ReadBlob(t.Context(), v.Provider, v.Layers[0].Descriptor)
			require.NoError(t, err)
		case []byte:
			data = v
		default:
			t.Fatalf("a part of a pack is a chain or bytes, not %T", part)
		}
		dgst := digest.FromBytes(data)
		members = append(members, pack.Member{Digest: dgst, Size: int64(len(data))})
		body = append(body, data...)
		p.members[dgst] = true
	}
	header, err := pack.Header(members)
	require.NoError(t, err)
	p.id, err = pack.ID(members)
	require.NoError(t, err)
	p.data = slices.Concat(header, body)
	off := int64(len(header))
	for _, m := range members {
		p.ranges[m.Digest] = packRequest{off: off, size: m.Size}
		off += m.Size
	}
	return p
}

// rangeOf is the request that reads exactly the first layer's blob of chain.
func (p *sharedPack) rangeOf(chain *bkcache.ExportChain) packRequest {
	return p.ranges[chain.Layers[0].Descriptor.Digest]
}

// sharedProvider is an import's provider of a sharedPack: a member is read only
// through the pack, by range.
type sharedProvider struct {
	content.InfoReaderProvider
	pack *sharedPack
	// requests counts the requests this provider made.
	requests atomic.Int64
	// failRanges, when set, fails every request for a range past the pack's
	// header.
	failRanges error
	// noRanges makes the provider one that reads no pack ranges, whose packs are
	// read whole.
	noRanges bool
	// failRequests, when set, fails every request.
	failRequests error
}

func (p *sharedPack) provider(chain *bkcache.ExportChain) *sharedProvider {
	return &sharedProvider{InfoReaderProvider: chain.Provider, pack: p}
}

func (p *sharedProvider) ReaderAt(ctx context.Context, desc ocispecs.Descriptor) (content.ReaderAt, error) {
	if p.pack.members[desc.Digest] {
		return nil, errors.New("a packed blob read alone")
	}
	return p.InfoReaderProvider.ReaderAt(ctx, desc)
}

func (p *sharedProvider) PackOf(blob digest.Digest) (digest.Digest, bool) {
	return p.pack.id, p.pack.members[blob]
}

func (p *sharedProvider) OpenPack(ctx context.Context, _ digest.Digest) (io.ReadCloser, error) {
	return p.open(ctx, packRequest{whole: true})
}

func (p *sharedProvider) OpenPackRange(ctx context.Context, _ digest.Digest, off, size int64) (io.ReadCloser, error) {
	if p.noRanges {
		return nil, bkcache.ErrNoPackRanges
	}
	return p.open(ctx, packRequest{off: off, size: size})
}

func (p *sharedProvider) open(ctx context.Context, request packRequest) (io.ReadCloser, error) {
	p.requests.Add(1)
	if p.failRequests != nil {
		return nil, p.failRequests
	}
	p.pack.mu.Lock()
	p.pack.requests = append(p.pack.requests, request)
	n, serve := len(p.pack.requests), p.pack.serve
	p.pack.mu.Unlock()
	if serve != nil {
		if err := serve(ctx, request, n); err != nil {
			return nil, err
		}
	}
	if p.failRanges != nil && !request.whole && request.off > 0 {
		return nil, p.failRanges
	}
	data := p.pack.data
	if !request.whole {
		data = data[request.off:min(request.off+request.size, int64(len(data)))]
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

// setServe changes what runs as each request starts.
func (p *sharedPack) setServe(serve func(ctx context.Context, request packRequest, n int) error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.serve = serve
}

// made returns the requests made to the pack so far.
func (p *sharedPack) made() []packRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]packRequest(nil), p.requests...)
}

// prefetcher is the snapshot manager's download of a blob before any import
// needs it, which has no chain.
type prefetcher interface {
	PrefetchContent(ctx context.Context, desc ocispecs.Descriptor, provider content.Provider, ttl time.Duration) (func(context.Context) error, bool, error)
}

func prefetcherOf(t *testing.T, store *testutil.Store) prefetcher {
	t.Helper()
	p, ok := store.Manager.(prefetcher)
	require.True(t, ok)
	return p
}

// prefetchInBackground prefetches desc through provider from store. Its hold of
// the blob is released when the test ends.
func prefetchInBackground(ctx context.Context, t *testing.T, store *testutil.Store, desc ocispecs.Descriptor, provider content.Provider) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	prefetch := prefetcherOf(t, store)
	go func() {
		release, _, err := prefetch.PrefetchContent(ctx, desc, provider, time.Minute)
		if release != nil {
			t.Cleanup(func() { assert.NoError(t, release(context.Background())) })
		}
		done <- err
	}()
	return done
}

// backgroundImport is how an import of a chain ended.
type backgroundImport struct {
	ref bkcache.ImmutableRef
	err error
}

// importInBackground imports chain, through provider, from consumer. Its ref
// is released when the test ends.
func importInBackground(ctx context.Context, t *testing.T, consumer *testutil.Store, chain *bkcache.ExportChain, provider content.InfoReaderProvider) <-chan backgroundImport {
	t.Helper()
	done := make(chan backgroundImport, 1)
	go func() {
		ref, err := consumer.Manager.ImportChain(ctx, supplied(chain, provider))
		done <- backgroundImport{ref, err}
	}()
	return done
}

// awaitImport waits for an import started with importInBackground, and releases
// what it imported when the test ends.
func awaitImport(t *testing.T, done <-chan backgroundImport) backgroundImport {
	t.Helper()
	select {
	case r := <-done:
		if r.err == nil {
			t.Cleanup(func() { require.NoError(t, r.ref.Release(context.Background())) })
		}
		return r
	case <-time.After(60 * time.Second):
		t.Fatal("the import never ended")
		return backgroundImport{}
	}
}

// waitForWaiters returns once n imports wait on the reads of the pack id.
func waitForWaiters(ctx context.Context, m bkcache.SnapshotManager, id digest.Digest, n int) error {
	for {
		if bkcache.PackWaiters(m, id) == n {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%d imports wait on the pack, not %d: %w", bkcache.PackWaiters(m, id), n, context.Cause(ctx))
		case <-time.After(time.Millisecond):
		}
	}
}

// chainsOfFiles builds n chains of one layer each, in producer, of files of
// size bytes of text that does not compress away.
func chainsOfFiles(t *testing.T, producer *testutil.Store, n, size int) (chains []*bkcache.ExportChain, contents []string) {
	t.Helper()
	for i := range n {
		value := randomContent(size)
		ref, _ := producer.Build(t, nil, fmt.Sprintf("chain-%03d.txt", i), value)
		chains = append(chains, exportChain(t, ref))
		contents = append(contents, value)
	}
	return chains, contents
}

// blobsSize is the bytes of the chains' first layers' blobs.
func blobsSize(chains []*bkcache.ExportChain) (n int) {
	for _, chain := range chains {
		n += int(chain.Layers[0].Descriptor.Size)
	}
	return n
}

// Chains that need blobs of one pack at once read the pack once between them,
// not once each: the engine reads the header once and then the union of their
// members, as one span when they lie together and the whole pack when they
// are most of it.
func TestImportChainsShareOneReadOfAPack(t *testing.T) {
	const chainCount = 24
	for name, tc := range map[string]struct {
		// other is how many bytes another chain's blob in the pack has, given
		// the bytes the chains' blobs have.
		other func(blobs int) int
		// whole is whether the pack is read whole.
		whole bool
	}{
		"most of the pack":   {other: func(blobs int) int { return blobs / 2 }, whole: true},
		"a span of the pack": {other: func(int) int { return 4 << 20 }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			producer, consumer := testutil.NewStore(t), testutil.NewStore(t)
			chains, contents := chainsOfFiles(t, producer, chainCount, 8<<10)
			parts := make([]any, 0, chainCount+1)
			for _, chain := range chains {
				parts = append(parts, chain)
			}
			parts = append(parts, otherChainBlob("other", tc.other(blobsSize(chains))))
			shared := newSharedPack(t, parts...)
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			// The first request, for the header, is held until every import
			// waits on the pack.
			shared.serve = func(ctx context.Context, _ packRequest, n int) error {
				if n == 1 {
					return waitForWaiters(ctx, consumer.Manager, shared.id, chainCount)
				}
				return nil
			}
			providers := make([]*sharedProvider, chainCount)
			results := make([]<-chan backgroundImport, chainCount)
			for i, chain := range chains {
				providers[i] = shared.provider(chain)
				results[i] = importInBackground(ctx, t, consumer, chain, providers[i])
			}
			for i := range chains {
				r := awaitImport(t, results[i])
				require.NoError(t, r.err, "chain %d", i)
				testutil.CheckFile(t, r.ref, fmt.Sprintf("chain-%03d.txt", i), contents[i])
			}
			requests := shared.made()
			require.Len(t, requests, 2, "the header, then one read of what the chains need, not a read for each of %d chains", chainCount)
			require.Equal(t, packRequest{off: 0, size: 64 << 10}, requests[0], "the header")
			require.Equal(t, tc.whole, requests[1].whole, "the pack is read whole only when the chains need most of it")
			var made int64
			for _, p := range providers {
				made += p.requests.Load()
			}
			require.EqualValues(t, 2, made)
		})
	}
}

// Imports that need members of a pack that is read by spans join the round
// that reads it only when its read covers their blobs, and the others wait for
// the next round, which reads what all of them need at once: however many
// come late, they cost one more round, not one each.
func TestImportChainsThatNeedAPackLateAreOneMoreRound(t *testing.T) {
	t.Parallel()
	const late = 16
	producer, consumer := testutil.NewStore(t), testutil.NewStore(t)
	chains, contents := chainsOfFiles(t, producer, 1+late, 4<<10)
	first, lateChains := chains[0], chains[1:]
	parts := []any{first, otherChainBlob("other one", 2<<20)}
	for _, chain := range lateChains {
		parts = append(parts, chain)
	}
	parts = append(parts, otherChainBlob("other two", 2<<20))
	shared := newSharedPack(t, parts...)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	// The first round's span is held until every late import waits on the
	// pack, for the round after it.
	spanHeld := make(chan struct{})
	shared.serve = func(ctx context.Context, request packRequest, n int) error {
		if n != 2 {
			return nil
		}
		close(spanHeld)
		return waitForWaiters(ctx, consumer.Manager, shared.id, 1+late)
	}
	results := []<-chan backgroundImport{importInBackground(ctx, t, consumer, first, shared.provider(first))}
	select {
	case <-spanHeld:
	case <-ctx.Done():
		t.Fatal("the first round never read its span")
	}
	for _, chain := range lateChains {
		results = append(results, importInBackground(ctx, t, consumer, chain, shared.provider(chain)))
	}
	for i := range chains {
		r := awaitImport(t, results[i])
		require.NoError(t, r.err, "chain %d", i)
		testutil.CheckFile(t, r.ref, fmt.Sprintf("chain-%03d.txt", i), contents[i])
	}
	requests := shared.made()
	require.Len(t, requests, 3, "the header, the first round's span, and one span of the late chains' blobs, which lie together")
	require.False(t, requests[2].whole, "a range, not the whole pack")
}

// A round that fails fails every import that joined it, however each one's
// own provider would have fared, and no more: an import whose blob the round
// did not cover waits for the next round, and reads the pack itself.
func TestFailedPackRoundFailsOnlyItsImports(t *testing.T) {
	t.Parallel()
	producer, consumer := testutil.NewStore(t), testutil.NewStore(t)
	chains, contents := chainsOfFiles(t, producer, 3, 4<<10)
	a, b, c := chains[0], chains[1], chains[2]
	// Each chain's blob has another's between it and the next: a span each.
	shared := newSharedPack(t,
		a, otherChainBlob("other one", 2<<20),
		b, otherChainBlob("other two", 2<<20),
		c, otherChainBlob("other three", 2<<20))
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	providerA, providerB, providerC := shared.provider(a), shared.provider(b), shared.provider(c)
	// The real provider names, in the failure it returns, the layer it was
	// asked to read the pack for.
	providerA.failRanges = &bkcache.ChainContentError{Layer: a.Layers[0].Descriptor.Digest, Stage: "provider", Err: errors.New("expired address")}
	// The header is held until the first two imports wait on the pack, and a's
	// span until the third does too.
	spanHeld := make(chan struct{})
	shared.serve = func(ctx context.Context, request packRequest, n int) error {
		switch n {
		case 1:
			return waitForWaiters(ctx, consumer.Manager, shared.id, 2)
		case 2:
			close(spanHeld)
			return waitForWaiters(ctx, consumer.Manager, shared.id, 3)
		}
		return nil
	}
	// a starts the round, so its provider reads for it.
	resultA := importInBackground(ctx, t, consumer, a, providerA)
	require.NoError(t, waitForWaiters(ctx, consumer.Manager, shared.id, 1))
	resultB := importInBackground(ctx, t, consumer, b, providerB)
	select {
	case <-spanHeld:
	case <-ctx.Done():
		t.Fatal("the first round never read its span")
	}
	resultC := importInBackground(ctx, t, consumer, c, providerC)

	var contentErr *bkcache.ChainContentError
	errA, errB := awaitImport(t, resultA).err, awaitImport(t, resultB).err
	require.ErrorAs(t, errA, &contentErr, "a's own provider failed")
	require.Equal(t, a.Layers[0].Descriptor.Digest, contentErr.Layer)
	require.ErrorAs(t, errB, &contentErr, "b joined the round that failed")
	require.Equal(t, b.Layers[0].Descriptor.Digest, contentErr.Layer, "the failure names b's layer, not a's")
	require.Equal(t, "provider", contentErr.Stage)
	require.ErrorContains(t, errB, "expired address")
	require.Zero(t, providerB.requests.Load(), "b's provider was never asked: the round was a's")
	rc := awaitImport(t, resultC)
	require.NoError(t, rc.err, "c's blob was not in the round that failed")
	testutil.CheckFile(t, rc.ref, "chain-002.txt", contents[2])
	require.Positive(t, providerC.requests.Load(), "c read the pack itself, in the round after")
}

// A round that every import has left is canceled, and the pack's next import
// reads it afresh.
func TestPackRoundEndsWhenEveryImportLeaves(t *testing.T) {
	t.Parallel()
	producer, consumer := testutil.NewStore(t), testutil.NewStore(t)
	chains, contents := chainsOfFiles(t, producer, 2, 4<<10)
	shared := newSharedPack(t, chains[0], chains[1], otherChainBlob("other", 2<<20))
	started := make(chan struct{})
	cause := make(chan error, 1)
	shared.serve = func(ctx context.Context, _ packRequest, n int) error {
		if n != 1 {
			return nil
		}
		close(started)
		<-ctx.Done()
		cause <- context.Cause(ctx)
		return context.Cause(ctx)
	}
	left, leave := context.WithCancel(t.Context())
	result := importInBackground(left, t, consumer, chains[0], shared.provider(chains[0]))
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("the round never read")
	}
	leave()
	require.Error(t, awaitImport(t, result).err)
	select {
	case got := <-cause:
		require.ErrorIs(t, got, bkcache.ErrFetchAbandoned, "the provider's read was canceled because no import waits for it")
	case <-time.After(30 * time.Second):
		t.Fatal("the round's read was never canceled")
	}
	require.Eventually(t, func() bool { return bkcache.PackWaiters(consumer.Manager, shared.id) == 0 }, 10*time.Second, time.Millisecond)

	shared.setServe(nil)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	r := awaitImport(t, importInBackground(ctx, t, consumer, chains[1], shared.provider(chains[1])))
	require.NoError(t, r.err)
	testutil.CheckFile(t, r.ref, "chain-001.txt", contents[1])
}

// blockedPackReads is one import of each of several packs, each pack of the
// import's chain's blob and a larger blob of another chain, started together,
// with the requests that block held until the test lets them go.
type blockedPackReads struct {
	packs    []*sharedPack
	contents []string
	results  []<-chan backgroundImport
	// inflight counts the requests held now, and most the most held at once.
	inflight, most atomic.Int64
	release        chan struct{}
	released       sync.Once
}

// startBlockedPackReads starts the imports into consumer of n packs, each with
// another blob of otherSize bytes, whose providers read no ranges when noRanges
// is set. A request for which blocks is true is held until let, or letOne.
func startBlockedPackReads(ctx context.Context, t *testing.T, producer, consumer *testutil.Store, n, otherSize int, noRanges bool, blocks func(packRequest) bool) *blockedPackReads {
	t.Helper()
	chains, contents := chainsOfFiles(t, producer, n, 2<<10)
	b := &blockedPackReads{contents: contents, release: make(chan struct{})}
	t.Cleanup(b.let)
	for i, chain := range chains {
		shared := newSharedPack(t, chain, otherChainBlob(fmt.Sprintf("other %d", i), otherSize))
		shared.serve = func(ctx context.Context, request packRequest, _ int) error {
			if !blocks(request) {
				return nil
			}
			held := b.inflight.Add(1)
			defer b.inflight.Add(-1)
			for {
				m := b.most.Load()
				if held <= m || b.most.CompareAndSwap(m, held) {
					break
				}
			}
			select {
			case <-b.release:
				return nil
			case <-ctx.Done():
				return context.Cause(ctx)
			}
		}
		provider := shared.provider(chain)
		provider.noRanges = noRanges
		b.packs = append(b.packs, shared)
		b.results = append(b.results, importInBackground(ctx, t, consumer, chain, provider))
	}
	return b
}

// let releases the requests held, and those to come.
func (b *blockedPackReads) let() {
	b.released.Do(func() { close(b.release) })
}

// letOne releases one request held, once there is one.
func (b *blockedPackReads) letOne(ctx context.Context) {
	select {
	case b.release <- struct{}{}:
	case <-ctx.Done():
	}
}

// await returns once every import ended, and checks what each imported.
func (b *blockedPackReads) await(t *testing.T) {
	t.Helper()
	for i, result := range b.results {
		r := awaitImport(t, result)
		require.NoError(t, r.err, "chain %d", i)
		testutil.CheckFile(t, r.ref, fmt.Sprintf("chain-%03d.txt", i), b.contents[i])
	}
}

// The engine reads no more than packReads packs whole at once: the rest of the
// reads wait for a slot, and go on as the packs are stored.
func TestPackReadsOfWholePacksAreAtMostPackReadsAtOnce(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	reads := startBlockedPackReads(ctx, t, testutil.NewStore(t), testutil.NewStore(t), bkcache.PackReads+4, 2<<10, true, func(packRequest) bool { return true })
	require.Eventually(t, func() bool { return reads.inflight.Load() == int64(bkcache.PackReads) }, 30*time.Second, time.Millisecond, "the slots fill")
	time.Sleep(200 * time.Millisecond)
	require.EqualValues(t, bkcache.PackReads, reads.inflight.Load(), "and no more packs are read")
	reads.let()
	reads.await(t)
	require.EqualValues(t, bkcache.PackReads, reads.most.Load())
	for i, shared := range reads.packs {
		require.Equal(t, []packRequest{{whole: true}}, shared.made(), "pack %d is read whole once", i)
	}
}

// Sharing changes how many requests a pack gets, not how many packs the engine
// reads at once: packs each read by range, a header and a span, are read at
// once past packReads, as many as the imports that need them.
func TestPackReadsByRangeAreNotBoundedAcrossPacks(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	packs := bkcache.PackReads + 4
	// Every pack is read by a span, its other blob far larger than the chain's.
	reads := startBlockedPackReads(ctx, t, testutil.NewStore(t), testutil.NewStore(t), packs, 256<<10, false, func(request packRequest) bool { return !request.whole && request.off > 0 })
	require.Eventually(t, func() bool { return reads.inflight.Load() == int64(packs) }, 30*time.Second, time.Millisecond, "every pack's span is read at once")
	reads.let()
	reads.await(t)
	require.Greater(t, reads.most.Load(), int64(bkcache.PackReads))
	for i, shared := range reads.packs {
		made := shared.made()
		require.Len(t, made, 2, "pack %d is read by its header and one span", i)
		require.False(t, made[0].whole || made[1].whole, "pack %d is not read whole", i)
	}
}

// A round that waits for a slot to read a pack whole reads it through an import
// that still waits when it gets the slot, one that joined after the round began
// to wait included, and not through one that left meanwhile, whose address may
// have expired.
func TestPackRoundWaitingForASlotReadsThroughTheImportsThatStayed(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	producer, consumer := testutil.NewStore(t), testutil.NewStore(t)
	chains, contents := chainsOfFiles(t, producer, 2, 4<<10)
	a, b := chains[0], chains[1]
	shared := newSharedPack(t, a, b, otherChainBlob("other", 64<<10))
	providerA, providerB := shared.provider(a), shared.provider(b)
	providerA.failRequests = &bkcache.ChainContentError{Layer: a.Layers[0].Descriptor.Digest, Stage: "provider", Err: errors.New("expired address")}

	// Every slot is held by a pack whose read answers once the test lets it.
	reads := startBlockedPackReads(ctx, t, producer, consumer, bkcache.PackReads, 2<<10, true, func(packRequest) bool { return true })
	require.Eventually(t, func() bool { return reads.inflight.Load() == int64(bkcache.PackReads) }, 30*time.Second, time.Millisecond, "the slots fill")

	// A prefetch of a needs the pack whole, so its round waits for a slot. b's
	// import joins that round while it waits, and the prefetch leaves.
	leftCtx, leave := context.WithCancel(ctx)
	defer leave()
	prefetched := prefetchInBackground(leftCtx, t, consumer, a.Layers[0].Descriptor, providerA)
	require.Eventually(t, func() bool { return bkcache.PackRoundReadsWhole(consumer.Manager, shared.id) }, 30*time.Second, time.Millisecond, "the round waits for a slot")
	resultB := importInBackground(ctx, t, consumer, b, providerB)
	require.NoError(t, waitForWaiters(ctx, consumer.Manager, shared.id, 2))
	leave()
	require.Error(t, <-prefetched, "the prefetch stopped")
	require.NoError(t, waitForWaiters(ctx, consumer.Manager, shared.id, 1))

	// A slot opens: the round reads the pack through b's provider.
	reads.letOne(ctx)
	rb := awaitImport(t, resultB)
	require.NoError(t, rb.err, "b's import was not failed by the address of the prefetch that left")
	testutil.CheckFile(t, rb.ref, "chain-001.txt", contents[1])
	require.Zero(t, providerA.requests.Load(), "the prefetch's provider was never asked")
	require.EqualValues(t, 1, providerB.requests.Load())
	require.Equal(t, []packRequest{{whole: true}}, shared.made())
	reads.let()
	reads.await(t)
}

// A round reads what the imports still waiting need, through the provider of
// the oldest of them, when it begins: not through an import that left while it
// queued, whose address may have expired, nor for what the one that left needed.
// The import that stayed isn't failed by the address of the one that left, and
// reads neither its separate span nor, if the one that left was a prefetch,
// the whole pack.
func TestQueuedPackRoundReadsOnlyForTheImportsThatStayed(t *testing.T) {
	t.Parallel()
	for name, prefetch := range map[string]bool{"an import that left": false, "a prefetch that left": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			producer, consumer := testutil.NewStore(t), testutil.NewStore(t)
			chains, contents := chainsOfFiles(t, producer, 3, 4<<10)
			x, a, b := chains[0], chains[1], chains[2]
			shared := newSharedPack(t,
				x, otherChainBlob("other one", 2<<20),
				a, otherChainBlob("other two", 2<<20),
				b, otherChainBlob("other three", 2<<20))
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()

			// x's round holds its span while a and b queue for the round after it.
			spanHeld, release := make(chan struct{}), make(chan struct{})
			var released sync.Once
			t.Cleanup(func() { released.Do(func() { close(release) }) })
			shared.serve = func(ctx context.Context, _ packRequest, n int) error {
				if n != 2 {
					return nil
				}
				close(spanHeld)
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return context.Cause(ctx)
				}
			}
			providerA, providerB := shared.provider(a), shared.provider(b)
			providerA.failRanges = &bkcache.ChainContentError{Layer: a.Layers[0].Descriptor.Digest, Stage: "provider", Err: errors.New("expired address")}
			resultX := importInBackground(ctx, t, consumer, x, shared.provider(x))
			select {
			case <-spanHeld:
			case <-ctx.Done():
				t.Fatal("the first round never read its span")
			}
			leftCtx, leave := context.WithCancel(ctx)
			defer leave()
			// left is how the import, or the prefetch, that leaves ended.
			var left func() error
			if prefetch {
				prefetched := prefetchInBackground(leftCtx, t, consumer, a.Layers[0].Descriptor, providerA)
				left = func() error { return <-prefetched }
			} else {
				imported := importInBackground(leftCtx, t, consumer, a, providerA)
				left = func() error { return (<-imported).err }
			}
			require.NoError(t, waitForWaiters(ctx, consumer.Manager, shared.id, 2))
			resultB := importInBackground(ctx, t, consumer, b, providerB)
			require.NoError(t, waitForWaiters(ctx, consumer.Manager, shared.id, 3))
			leave()
			require.Error(t, left(), "the one that left stopped")
			require.NoError(t, waitForWaiters(ctx, consumer.Manager, shared.id, 2))
			released.Do(func() { close(release) })

			rx, rb := awaitImport(t, resultX), awaitImport(t, resultB)
			require.NoError(t, rx.err)
			require.NoError(t, rb.err, "b's round did not read through a's expired address")
			testutil.CheckFile(t, rb.ref, "chain-002.txt", contents[2])
			require.Zero(t, providerA.requests.Load(), "a's provider was never asked")
			require.Equal(t, []packRequest{{off: 0, size: 64 << 10}, shared.rangeOf(x), shared.rangeOf(b)}, shared.made(),
				"the header, x's span, and b's span: not a's, nor the whole pack")
		})
	}
}

// A prefetch that joins while a pack's header is read, when that read holds the
// whole pack, is served by it: the engine doesn't ask for the pack again, so
// that a refusal of a second request can't fail what it already has.
func TestPrefetchJoiningAHeaderReadUsesTheCompletePack(t *testing.T) {
	t.Parallel()
	producer, consumer := testutil.NewStore(t), testutil.NewStore(t)
	chains, contents := chainsOfFiles(t, producer, 1, 4<<10)
	other := otherChainBlob("other", 8<<10)
	otherDesc := ocispecs.Descriptor{Digest: digest.FromBytes(other), Size: int64(len(other))}
	shared := newSharedPack(t, chains[0], other)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	// The header's request is held until the prefetch waits too, and no other
	// request is answered.
	asked := make(chan struct{})
	shared.serve = func(ctx context.Context, _ packRequest, n int) error {
		if n > 1 {
			return errors.New("the pack was asked for again")
		}
		close(asked)
		return waitForWaiters(ctx, consumer.Manager, shared.id, 2)
	}
	result := importInBackground(ctx, t, consumer, chains[0], shared.provider(chains[0]))
	// The prefetch joins once the round has begun to read the header, not while
	// it waits for its slot.
	select {
	case <-asked:
	case <-ctx.Done():
		t.Fatal("the header was never asked for")
	}
	prefetched := prefetchInBackground(ctx, t, consumer, otherDesc, shared.provider(chains[0]))

	r := awaitImport(t, result)
	require.NoError(t, r.err)
	testutil.CheckFile(t, r.ref, "chain-000.txt", contents[0])
	require.NoError(t, <-prefetched)
	require.Equal(t, []packRequest{{off: 0, size: 64 << 10}}, shared.made(), "one request: the header's read held the pack")
	_, err := consumer.Content.Info(ctx, otherDesc.Digest)
	require.NoError(t, err)
}

// A download with no chain, as a prefetch makes, needs its pack whole: the
// engine reads it with one request, with no header read and no ranges, however
// many of its blobs the job has downloading at once and however many the pack
// holds.
func TestPrefetchOfAPackReadsItWholeOnce(t *testing.T) {
	t.Parallel()
	const members, streams = 64, 8
	producer, consumer := testutil.NewStore(t), testutil.NewStore(t)
	chains, _ := chainsOfFiles(t, producer, 1, 1<<10)
	parts := make([]any, members)
	descs := make([]ocispecs.Descriptor, members)
	for i := range parts {
		blob := otherChainBlob(fmt.Sprintf("member %d ", i), 16<<10)
		parts[i] = blob
		descs[i] = ocispecs.Descriptor{Digest: digest.FromBytes(blob), Size: int64(len(blob))}
	}
	shared := newSharedPack(t, parts...)
	provider := shared.provider(chains[0])
	prefetch := prefetcherOf(t, consumer)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	var mu sync.Mutex
	var releases []func(context.Context) error
	t.Cleanup(func() {
		for _, release := range releases {
			require.NoError(t, release(context.Background()))
		}
	})
	// The pack's blobs are prefetched by a few at a time, as a job admits them.
	for start := 0; start < members; start += streams {
		var wg sync.WaitGroup
		for _, desc := range descs[start : start+streams] {
			wg.Go(func() {
				release, _, err := prefetch.PrefetchContent(ctx, desc, provider, time.Minute)
				assert.NoError(t, err)
				if release != nil {
					mu.Lock()
					releases = append(releases, release)
					mu.Unlock()
				}
			})
		}
		wg.Wait()
	}
	require.Equal(t, []packRequest{{whole: true}}, shared.made(), "one request, for the whole pack")
	for _, desc := range descs {
		_, err := consumer.Content.Info(ctx, desc.Digest)
		require.NoError(t, err)
	}
}

// A chain's blobs in one pack are downloaded together, and each download needs
// the chain's other blobs of the pack: the chain is scanned for them once, not
// once for each of its blobs.
func TestChainsBlobsOfAPackAreFoundOnce(t *testing.T) {
	t.Parallel()
	const layers = 40
	producer, consumer := testutil.NewStore(t), testutil.NewStore(t)
	chain := layeredChain(t, producer, "scanned", layers)
	group := make([]ocispecs.Descriptor, layers)
	for i, layer := range chain.Layers {
		group[i] = layer.Descriptor
	}
	inner := newMultiPackProvider(t, chain.Provider, 0, group)
	inner.ranged = func(context.Context, digest.Digest, int64, int64) error { return nil }
	provider := &countingPackOf{multiPackProvider: inner}
	ref := importChain(t, consumer, supplied(chain, provider))
	testutil.CheckFile(t, ref, "scanned-00.txt", "scanned 0")
	testutil.CheckFile(t, ref, "scanned-39.txt", "scanned 39")
	// Each blob's download and the import ask once, and the chain is scanned
	// once: a scan for each blob would be layers*layers asks.
	require.Less(t, provider.asked.Load(), int64(8*layers), "the chain's %d blobs are found once", layers)
}

// countingPackOf counts the packs it is asked for.
type countingPackOf struct {
	*multiPackProvider
	asked atomic.Int64
}

func (p *countingPackOf) PackOf(blob digest.Digest) (digest.Digest, bool) {
	p.asked.Add(1)
	return p.multiPackProvider.PackOf(blob)
}
