package dagql

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/dagger/dagger/engine/remotecache/pack"
	"github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// packBurstImports is how many imports of one engine need a member of the
	// same pack at once: a burst of about 500 range reads of one hot pack
	// within a few hundred milliseconds.
	packBurstImports = 500
	// packBurstMaxRequests bounds the requests the pack gets however many
	// imports need it: its header, its body or spans, and a resume for each
	// early end, with room for an import whose arrival the read's first plan
	// missed.
	packBurstMaxRequests = 12
)

// packBurstGate holds the pack's first answer until every import has asked
// for the pack of its blob, so that the imports are all waiting when it
// arrives, and the number of requests does not depend on when each goroutine
// ran. It opens by itself after a while, so that an import that never asks
// shows as a failed assertion instead of a hang.
type packBurstGate struct {
	mu      sync.Mutex
	asked   map[digest.Digest]struct{}
	want    int
	release chan struct{}
	once    sync.Once
}

func (g *packBurstGate) open() { g.once.Do(func() { close(g.release) }) }

func (g *packBurstGate) ask(blob digest.Digest) {
	g.mu.Lock()
	g.asked[blob] = struct{}{}
	all := len(g.asked) >= g.want
	g.mu.Unlock()
	if all {
		g.open()
	}
}

// packBurstProvider is one import's provider: the offer's own, which tells the
// gate when the import asks for the pack of a blob.
type packBurstProvider struct {
	content.InfoReaderProvider
	ranges snapshots.PackRangeProvider
	gate   *packBurstGate
}

func (p *packBurstProvider) PackOf(blob digest.Digest) (digest.Digest, bool) {
	p.gate.ask(blob)
	return p.ranges.PackOf(blob)
}

func (p *packBurstProvider) OpenPack(ctx context.Context, blob digest.Digest) (io.ReadCloser, error) {
	return p.ranges.OpenPack(ctx, blob)
}

func (p *packBurstProvider) OpenPackRange(ctx context.Context, blob digest.Digest, off, size int64) (io.ReadCloser, error) {
	return p.ranges.OpenPackRange(ctx, blob, off, size)
}

// packBurstOffer offers the chain with every layer in the pack id, at url.
func packBurstOffer(chain *snapshots.ExportChain, id digest.Digest, url string) PersistedPartOffer {
	offer := PersistedPartOffer{
		Address: PersistedPartAddress{Part: "snapshot"},
		Value:   SnapshotValue{Kind: "directory", Path: "/"},
		Chain:   OfferedChain{Layers: chain.Layers, Addresses: map[digest.Digest]BlobAddress{}, Packs: map[digest.Digest]digest.Digest{}},
	}
	for _, layer := range chain.Layers {
		offer.Chain.Addresses[layer.Descriptor.Digest] = BlobAddress{URL: url}
		offer.Chain.Packs[layer.Descriptor.Digest] = id
	}
	return offer
}

// An engine that has about 500 imports waiting for members of one pack, while
// the store ends some of the responses early, part-way through, reads the
// pack through a handful of requests, and every import gets its bytes. Each
// import has a provider of its own, as each install has. Each early end
// resumes from the byte where it broke, once.
func TestPackBurstSharesReadsAndResumes(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	producer := testutil.NewStore(t)
	type burstChain struct {
		chain *snapshots.ExportChain
		name  string
		value string
		blob  []byte
	}
	built := time.Now()
	chains := make([]burstChain, packBurstImports)
	for i := range chains {
		name, value := fmt.Sprintf("burst-%03d.txt", i), fmt.Sprintf("burst file %d", i)
		ref, _ := producer.Build(t, nil, name, value)
		chain, err := ref.ExportChain(ctx, config.RefConfig{Compression: compression.New(compression.Uncompressed)})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, chain.Release(context.Background())) })
		require.Len(t, chain.Layers, 1)
		blob, err := content.ReadBlob(ctx, chain.Provider, chain.Layers[0].Descriptor)
		require.NoError(t, err)
		chains[i] = burstChain{chain: chain, name: name, value: value, blob: blob}
	}
	t.Logf("built %d chains in %s", len(chains), time.Since(built))

	for _, tc := range []struct {
		name string
		// padding is the size of each blob of another chain put in the pack
		// between its halves and after them, so that the members the imports
		// need are a small share of the pack, apart by more than a span's gap.
		padding int
	}{
		{name: "the whole pack", padding: 0},
		{name: "spans of the pack", padding: 2 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var members []pack.Member
			var blobs [][]byte
			add := func(blob []byte) {
				members = append(members, pack.Member{Digest: digest.FromBytes(blob), Size: int64(len(blob))})
				blobs = append(blobs, blob)
			}
			for i, c := range chains {
				if tc.padding > 0 && i == len(chains)/2 {
					add(bytes.Repeat([]byte("a"), tc.padding))
				}
				add(c.blob)
			}
			if tc.padding > 0 {
				add(bytes.Repeat([]byte("b"), tc.padding))
			}
			header, err := pack.Header(members)
			require.NoError(t, err)
			id, err := pack.ID(members)
			require.NoError(t, err)
			data := append([]byte{}, header...)
			for _, blob := range blobs {
				data = append(data, blob...)
			}

			const url = "https://fixed.invalid/burst/pack"
			transport := newContentTestTransport()
			transport.serve(url, data)
			// The pack's second and third responses end at half their bytes,
			// and a request that starts where an earlier one ended is its
			// resume.
			var (
				mu      sync.Mutex
				ends    = map[int64]struct{}{}
				cuts    int
				resumes int
			)
			transport.fault(url, contentTestFault{stallAfter: -1, earlyEnd: func(n int, start, length int64) (int64, bool) {
				mu.Lock()
				defer mu.Unlock()
				if _, ok := ends[start]; ok {
					delete(ends, start)
					resumes++
				}
				if (n != 2 && n != 3) || length < 2 {
					return 0, false
				}
				ends[start+length/2] = struct{}{}
				cuts++
				return length / 2, true
			}})
			gate := &packBurstGate{asked: map[digest.Digest]struct{}{}, want: len(chains), release: make(chan struct{})}
			transport.holdRange("bytes=0-65535", gate.release)
			timer := time.AfterFunc(time.Minute, gate.open)
			defer timer.Stop()

			source := NewPartContentSource(transport)
			consumer := testutil.NewStore(t)
			refs := make([]snapshots.ImmutableRef, len(chains))
			errs := make([]error, len(chains))
			var imports sync.WaitGroup
			started := time.Now()
			for i, c := range chains {
				provider := source.Provider(ctx, packBurstOffer(c.chain, id, url), &PartDemandState{target: PersistedPartAddress{Part: "snapshot"}})
				ranges, ok := provider.(snapshots.PackRangeProvider)
				require.True(t, ok)
				wrapped := &packBurstProvider{InfoReaderProvider: provider, ranges: ranges, gate: gate}
				imports.Go(func() {
					refs[i], errs[i] = consumer.Manager.ImportChain(ctx, &snapshots.ExportChain{Layers: c.chain.Layers, Provider: wrapped})
				})
			}
			imports.Wait()
			t.Logf("%d imports ended in %s", len(chains), time.Since(started))

			var failed []error
			for _, err := range errs {
				if err != nil {
					failed = append(failed, err)
				}
			}
			assert.Empty(t, failed[:min(len(failed), 3)], "every import gets its bytes: %d of %d failed", len(failed), len(chains))
			for i := 0; i < len(chains); i += len(chains) / 10 {
				if refs[i] != nil {
					testutil.CheckFile(t, refs[i], chains[i].name, chains[i].value)
				}
			}
			for _, ref := range refs {
				if ref != nil {
					require.NoError(t, ref.Release(context.Background()))
				}
			}
			mu.Lock()
			gotCuts, gotResumes := cuts, resumes
			mu.Unlock()
			assert.Positive(t, gotCuts, "the store ended responses early")
			assert.Equal(t, gotCuts, gotResumes, "each early end resumed once, from the byte where it broke")
			assert.LessOrEqual(t, transport.count(url), packBurstMaxRequests+gotResumes, "the pack's requests don't grow with the imports")
			t.Logf("%d imports: %d requests to the pack, %d of them resumes; %d bytes served of %d", len(chains), transport.count(url), gotResumes, transport.served.Load(), len(data))
			if tc.padding > 0 {
				assert.Less(t, transport.served.Load(), int64(len(data)-tc.padding), "the padding between the imports' members stays unread")
			}
			require.Eventually(t, func() bool { return transport.open.Load() == 0 }, 10*time.Second, 10*time.Millisecond, "every response is closed")
		})
	}
}
