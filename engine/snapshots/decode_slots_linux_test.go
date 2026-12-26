package snapshots_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
	"github.com/moby/sys/userns"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

// decodeStores are the two ways a chain import applies a layer, each on a
// store whose manager decodes slots layers at once and applies with the
// engine's own applier: in order, each layer onto its parent, and apart,
// each layer into a snapshot of its own as the engine's overlay snapshotter
// allows.
var decodeStores = []struct {
	name  string
	apart bool
}{{"in order", false}, {"apart", true}}

func newDecodeStore(t *testing.T, apart bool, slots int) *testutil.Store {
	t.Helper()
	var store *testutil.Store
	if apart {
		if userns.RunningInUserNS() {
			t.Skip("layers apply apart only outside a user namespace")
		}
		store = testutil.NewOverlayStore(t)
	} else {
		store = testutil.NewStore(t)
	}
	store.DecodeSlots = slots
	store.UseEngineApplier(t)
	return store
}

// decodeBody is the bytes of one of a layer's two large files: each has a
// content blob of its own in a chain exported as listings.
func decodeBody(name string, layer, file int) string {
	return listingBody(fmt.Sprintf("%s layer %d file %d", name, layer, file), bkcache.ListingInlineMax+(16+file)<<10)
}

// decodeChain is a chain of layers listings exported with zstd, each with two
// large files, so that each layer's apply decodes its listing and reads two
// content blobs through decoders of their own. name makes the layers differ
// from every other chain's.
func decodeChain(t *testing.T, producer *testutil.Store, name string, layers int) (*bkcache.ExportChain, map[string]string) {
	t.Helper()
	var top bkcache.ImmutableRef
	files := map[string]string{}
	for layer := range layers {
		top, _ = producer.BuildWith(t, top, func(root string) {
			for file := range 2 {
				path := fmt.Sprintf("%s/layer-%d-file-%d.bin", name, layer, file)
				body := decodeBody(name, layer, file)
				writeExportFile(t, root, path, body)
				files[path] = body
			}
		})
	}
	chain := exportChains(t, []bkcache.ImmutableRef{top}, listingsConfig(compression.New(compression.Zstd)))[0]
	var want []string
	for range layers {
		want = append(want, "content", "content", "listing")
	}
	require.Equal(t, want, chainKinds(chain))
	return chain, files
}

func requireDecodeTree(t *testing.T, apart bool, ref bkcache.ImmutableRef, files map[string]string) {
	t.Helper()
	var tree map[string]string
	if apart {
		tree = testutil.OverlayTree(t, ref)
	}
	for path, body := range files {
		if apart {
			require.Equal(t, "file 640 "+body, tree[path], path)
		} else {
			testutil.CheckFile(t, ref, path, body)
		}
	}
}

// The layers of chain imports decode under the manager's decode slots: with
// more imports applying listing layers at once than slots, only as many as
// the slots are inside their applies, whichever imports they belong to, each
// with its listing's decoder open and its content blobs to read. Held in
// their applies, the others wait for a slot: the import's timing counts that
// wait. All finish once the applies do, each with its files' bytes.
func TestImportChainsDecodeNoMoreLayersThanTheSlots(t *testing.T) {
	t.Parallel()
	const slots, imports = 3, 8
	for _, mode := range decodeStores {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			producer := testutil.NewStore(t)
			chains := make([]*bkcache.ExportChain, imports)
			files := make([]map[string]string, imports)
			for i := range chains {
				chains[i], files[i] = decodeChain(t, producer, fmt.Sprintf("bound-%d", i), 1)
			}
			consumer := newDecodeStore(t, mode.apart, slots)

			gauge := &getGauge{}
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseApplies := func() { releaseOnce.Do(func() { close(release) }) }
			consumer.BeforeApply = func(ctx context.Context, _ ocispecs.Descriptor) error {
				gauge.enter()
				select {
				case <-release:
					return nil
				case <-time.After(60 * time.Second):
					return errors.New("the applies were not released")
				case <-ctx.Done():
					return context.Cause(ctx)
				}
			}
			consumer.AfterApply = func(context.Context, ocispecs.Descriptor) { gauge.inflight.Add(-1) }

			timings := make([]bkcache.ImportTiming, imports)
			refs := make([]bkcache.ImmutableRef, imports)
			errs := make([]error, imports)
			var wg sync.WaitGroup
			t.Cleanup(func() {
				releaseApplies()
				wg.Wait()
			})
			for i := range chains {
				wg.Go(func() {
					refs[i], errs[i] = consumer.Manager.ImportChain(context.Background(), &bkcache.ExportChain{
						Layers: chains[i].Layers, Provider: chains[i].Provider, Timing: &timings[i],
					})
				})
			}
			require.Eventually(t, func() bool { return gauge.inflight.Load() >= slots }, 30*time.Second, 5*time.Millisecond,
				"%d slots, and no layer's apply started", slots)
			// the layers that would apply past the slots have had time to
			time.Sleep(300 * time.Millisecond)
			require.EqualValues(t, slots, gauge.inflight.Load(), "layers inside their applies, of the %d imports, with %d slots", imports, slots)

			releaseApplies()
			wg.Wait()
			var waited time.Duration
			for i := range chains {
				require.NoError(t, errs[i])
				t.Cleanup(func() { require.NoError(t, refs[i].Release(context.Background())) })
				requireDecodeTree(t, mode.apart, refs[i], files[i])
				waited += timings[i].SlotWait
			}
			require.LessOrEqual(t, gauge.most.Load(), int64(slots), "the most layers inside their applies at once")
			require.EqualValues(t, imports, consumer.Applies.Load())
			require.Greater(t, waited, 200*time.Millisecond, "the wait for a slot, counted by the imports' timing: %d layers waited for 300 ms", imports-slots)
		})
	}
}

// With one decode slot, imports of listing layers with content blobs all
// finish: a layer holding the slot waits for no other, its content blobs'
// decoders and its listing's are covered by the one slot, and the layers
// that wait for it hold nothing the holder needs. A layer of an import that
// applies its layers at once, and one imported in order, are both there.
func TestImportChainsFinishWithOneDecodeSlot(t *testing.T) {
	t.Parallel()
	for _, mode := range decodeStores {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			producer := testutil.NewStore(t)
			const imports, layers = 3, 3
			chains := make([]*bkcache.ExportChain, imports)
			files := make([]map[string]string, imports)
			for i := range chains {
				chains[i], files[i] = decodeChain(t, producer, fmt.Sprintf("one-slot-%d", i), layers)
			}
			consumer := newDecodeStore(t, mode.apart, 1)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			refs := make([]bkcache.ImmutableRef, imports)
			errs := make([]error, imports)
			var wg sync.WaitGroup
			for i := range chains {
				wg.Go(func() {
					refs[i], errs[i] = consumer.Manager.ImportChain(ctx, &bkcache.ExportChain{Layers: chains[i].Layers, Provider: chains[i].Provider})
				})
			}
			wg.Wait()
			for i := range chains {
				require.NoError(t, errs[i], "import %d", i)
				t.Cleanup(func() { require.NoError(t, refs[i].Release(context.Background())) })
				requireDecodeTree(t, mode.apart, refs[i], files[i])
			}
			require.EqualValues(t, imports*layers, consumer.Applies.Load())
		})
	}
}

// A listing layer read for the contents its listing names takes a decode slot
// for that, and gives it back before it waits for any of them, and another for
// its apply: two waits for a slot, one after the other, which the profile
// records. A layer applied apart whose blobs the import already has in is not
// read for them, and takes one, for its apply, as a layer that is no listing
// does.
func TestImportChainTakesASlotToReadAListingAndOneToApplyIt(t *testing.T) {
	t.Parallel()
	for _, mode := range decodeStores {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			producer := testutil.NewStore(t)
			listing, files := decodeChain(t, producer, "two-slots", 1)
			plain, _ := producer.Build(t, nil, "plain.txt", "no listing")
			tar := exportChain(t, plain)
			require.Equal(t, []string{"tar"}, chainKinds(tar))
			consumer := newDecodeStore(t, mode.apart, 1)
			listingSlots := 2
			if mode.apart {
				listingSlots = 1
			}
			for _, test := range []struct {
				name  string
				chain *bkcache.ExportChain
				slots int
			}{{"listing", listing, listingSlots}, {"tar", tar, 1}} {
				ctx, root := profiledOp(context.Background(), "test.import")
				ref, err := consumer.Manager.ImportChain(ctx, supplied(test.chain, test.chain.Provider))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, ref.Release(context.Background())) })
				root.End(wcprof.OutcomeOK)
				_, _, _, slotWaits := importPhases(t, root.ID())
				require.Equal(t, test.slots, slotWaits, "waits for a decode slot in the import of a %s layer", test.name)
				if test.name == "listing" {
					requireDecodeTree(t, mode.apart, ref, files)
				}
			}
		})
	}
}
