package snapshots

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/log"
	"github.com/dagger/dagger/engine/wcprof"
	digest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/identity"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
)

// ImportChain imports one immutable chain from an in-process provider. Snapshot
// reuse precedes byte access. The returned ref owns its resources until Release,
// giving an ordinary caller time to attach its own snapshot lease.
//
// The blobs of the layers after the one importing are downloaded ahead, up to
// chainAheadWindow downloads of them, from the first layer the engine doesn't
// already have imported, unless the chain's blobs arrive by chain.Await: the
// layers whose blobs one pack holds are one download, its read. Layers apply
// strictly in order, unless the snapshotter can rebase (cm.applyLayersApart):
// the layers from that first one then apply at once, up to chainAheadWindow
// of them past the one committing, and are committed onto their parents in
// order.
//
// A content blob in the chain is no layer: it is fetched in its turn, as a
// layer's blob is, and a listing after it reads it when it applies. The
// layers the engine already has need none of theirs.
func (cm *snapshotManager) ImportChain(ctx context.Context, chain *ExportChain) (_ ImmutableRef, rerr error) {
	if chain == nil {
		return nil, fmt.Errorf("import snapshot chain: nil chain")
	}
	if len(chain.Layers) == 0 {
		return cm.Scratch(ctx)
	}
	if chain.packNeeds == nil {
		chain.packNeeds = &chainPackNeeds{}
	}
	ctx = cm.withLeaseNamespace(ctx)
	pin, ctx, err := cm.newResourcePin(ctx)
	if err != nil {
		return nil, err
	}
	var current ImmutableRef
	ahead := newChainAhead(cm, chain)
	defer func() {
		if rerr != nil {
			ahead.drop(ctx)
			if current != nil {
				_ = current.Release(context.WithoutCancel(ctx))
			}
			_ = pin.release(ctx)
		}
	}()
	first, top, topParent := cm.chainLocalTop(ctx, chain)
	// The layers the engine already has are taken as one: their top
	// snapshot, attached to the import's lease with all its parents, which
	// is what reusing each in turn ends with. A top snapshot gone since
	// leaves the layers to import in order, which reuses what remains.
	start := 0
	if first > 0 {
		ref, err := cm.reuseLocalChain(ctx, chain, first, top, topParent)
		if err != nil {
			return nil, err
		}
		if ref != nil {
			current, start = ref, first
		}
	}
	// importInOrder imports layer i onto current, as the next in order. A
	// content blob is fetched, unless the engine has the layers after it.
	importInOrder := func(i int) error {
		if i >= first {
			ahead.fill(ctx, i)
		}
		held := ahead.take(i)
		if desc := chain.Layers[i].Descriptor; IsContent(desc) {
			var err error
			if i >= first {
				err = cm.fetchLayerContent(ctx, desc, chain.Provider, true, &chainLayer{owner: chain, ahead: held}, importClock{timing: chain.Timing, prof: wcprof.Enabled(ctx)})
			}
			cm.dropFetch(ctx, held)
			return err
		}
		// A layer that needed its bytes after all, as when its snapshot is
		// gone, starts the downloads after it too.
		layerImport := &chainLayer{owner: chain, ahead: held, fetched: func() { ahead.fill(ctx, i) }}
		next, err := cm.importLayer(ctx, chain.Layers[i].Descriptor, current, chain.Provider, ImportImageOpts{}, true, chain.Timing, layerImport)
		cm.dropFetch(ctx, held)
		if err != nil {
			return err
		}
		if current != nil {
			_ = current.Release(context.WithoutCancel(ctx))
		}
		current = next
		return nil
	}
	apartFrom := len(chain.Layers)
	if cm.applyLayersApart {
		apartFrom = first
	}
	for i := start; i < apartFrom; i++ {
		if i >= first {
			if err := cm.awaitLayer(ctx, chain, i); err != nil {
				return nil, err
			}
		}
		if err := importInOrder(i); err != nil {
			return nil, err
		}
	}
	if apartFrom < len(chain.Layers) {
		if err := cm.importChainApart(ctx, chain, apartFrom, ahead, &current, importInOrder); err != nil {
			return nil, err
		}
	}
	current.(*immutableRef).pin = pin
	return current, nil
}

// appliedLayer is a chain layer applied apart: its snapshot, prepared with no
// parent, or nil when another import already had the layer, and the import
// lock of the layer's chain, held until the layer is committed in order.
type appliedLayer struct {
	mut MutableRef
	// contents are the content blobs the layer's listing named, when it is
	// one.
	contents []ocispecs.Descriptor
	// implicit are the directories the layer's extraction made for entries it
	// has no header for, which its commit checks against its parent.
	implicit []implicitDir
	unlock   func()
	timing   ImportTiming
	err      error
}

func (a appliedLayer) release(ctx context.Context) {
	if a.mut != nil {
		_ = a.mut.Release(context.WithoutCancel(ctx))
	}
	if a.unlock != nil {
		a.unlock()
	}
}

// chainFetchPlaces is how many entries of a chain imported apart download at
// once.
const chainFetchPlaces = chainAheadWindow + 1

// importChainApart imports chain's layers from first onto *current: each
// applies into a snapshot of its own as soon as its blob is in, and is
// committed onto its parent in order. A layer another import already has is
// imported in order instead, which reuses it.
//
// The entries start in chain order, up to chainAheadWindow layers past the
// one committing. Content blobs don't count against that, so that a layer
// whose listing names many doesn't wait for the layers before it to commit.
// What bounds the blobs fetched at once is that each entry starts with one of
// chainFetchPlaces places, which it gives back once it has what it downloads. A
// layer that starts more than chainAheadWindow entries ahead is a farLayer,
// which holds no decode slot the layers near commit need.
func (cm *snapshotManager) importChainApart(ctx context.Context, chain *ExportChain, first int, ahead *chainAhead, current *ImmutableRef, importInOrder func(int) error) (rerr error) {
	chainIDs, err := chainIDsFrom(chain)
	if err != nil {
		return err
	}
	applyCtx, cancel := context.WithCancelCause(ctx)
	results := make([]chan appliedLayer, len(chain.Layers))
	carried := make([]carriedBlob, len(chain.Layers))
	places := make(chan struct{}, chainFetchPlaces)
	far := make([]*farLayer, len(chain.Layers))
	// next is the first entry not started, near the first one not yet within
	// chainAheadWindow entries of the one committing, and layers how many of
	// the layers started are past that one.
	next, near, layers := first, first, 0
	// start starts entry next while i commits, with a place taken for it.
	start := func(i int) {
		j := next
		next++
		ahead.fill(ctx, j)
		ch := make(chan appliedLayer, 1)
		results[j] = ch
		layerCtx := applyCtx
		if IsContent(chain.Layers[j].Descriptor) {
			carried[j].done = make(chan struct{})
		} else {
			if j > i {
				layers++
			}
			if j > i+chainAheadWindow {
				far[j] = newFarLayer(cm.farDecodeSlots)
				layerCtx = withFarLayer(applyCtx, far[j])
			}
		}
		go func(held *contentFetch) {
			fetched := sync.OnceFunc(func() { <-places })
			defer fetched()
			ch <- cm.applyChainLayer(layerCtx, chain, j, chainIDs[j], held, carried[:j+1], fetched)
		}(ahead.take(j))
	}
	defer func() {
		cancel(nil)
		for _, ch := range results {
			if ch != nil {
				(<-ch).release(ctx)
			}
		}
	}()
	for i := first; i < len(chain.Layers); i++ {
		if i < next && !IsContent(chain.Layers[i].Descriptor) {
			layers--
		}
		for ; near < next && near <= i+chainAheadWindow; near++ {
			far[near].reach()
		}
		var applied appliedLayer
		for waiting := true; waiting; {
			// The next entry starts, if the window holds it, once there is a
			// place for its fetch. Entry i itself always finds one: the
			// entries before it have all fetched.
			var place chan<- struct{}
			if next < len(chain.Layers) && (next == i || layers < chainAheadWindow || IsContent(chain.Layers[next].Descriptor)) {
				place = places
			}
			select {
			case place <- struct{}{}:
				start(i)
			case applied = <-results[i]:
				waiting = false
			}
		}
		results[i] = nil
		if chain.Timing != nil {
			chain.Timing.add(applied.timing)
		}
		if applied.err != nil {
			applied.release(ctx)
			return applied.err
		}
		if applied.mut == nil {
			err = importInOrder(i)
		} else {
			var ref ImmutableRef
			ref, err = cm.commitAppliedLayer(ctx, applied.mut, chain.Layers[i].Descriptor, applied.contents, applied.implicit, *current, chain)
			applied.mut = nil
			if errors.Is(err, errApplyInOrder) {
				// commitAppliedLayer has released the layer's snapshot
				// and its lock on the layer on this parent, which the
				// import in order takes again.
				err = importInOrder(i)
			} else if err == nil {
				if *current != nil {
					_ = (*current).Release(context.WithoutCancel(ctx))
				}
				*current = ref
			}
		}
		applied.release(ctx)
		if err != nil {
			return err
		}
	}
	return nil
}

// chainIDsFrom returns the chain ID of each of chain's layers: the identity
// of the layers up to and including it.
//
// A content blob is no layer, and has none.
func chainIDsFrom(chain *ExportChain) ([]digest.Digest, error) {
	diffIDs := make([]digest.Digest, 0, len(chain.Layers))
	chainIDs := make([]digest.Digest, len(chain.Layers))
	for i, layer := range chain.Layers {
		if IsContent(layer.Descriptor) {
			continue
		}
		diffID, err := diffIDFromDescriptor(layer.Descriptor)
		if err != nil {
			return nil, err
		}
		diffIDs = append(diffIDs, diffID)
		chainIDs[i] = identity.ChainID(diffIDs)
	}
	return chainIDs, nil
}

// applyChainLayer applies chain's layer i into a snapshot of its own,
// prepared with no parent, under the import lock of the layer's chain. Another
// import of the same layers holds that lock until it has committed the
// layer, which this import then reuses: it applies nothing. held is the
// layer's download started ahead, if any, which it lets go of. A chain whose
// blobs arrive by chain.Await waits for the layer's before taking the lock.
//
// carried is the chain's content blobs as far as entry i. A listing whose
// blobs may not all be in (carriedIn) is read for the ones it names, which
// are fetched before its apply; otherwise its apply reads it once and finds
// them there. fetched is called once what the entry downloads is in.
func (cm *snapshotManager) applyChainLayer(ctx context.Context, chain *ExportChain, i int, chainID digest.Digest, held *contentFetch, carried []carriedBlob, fetched func()) (applied appliedLayer) {
	desc := chain.Layers[i].Descriptor
	clock := importClock{timing: &applied.timing, prof: wcprof.Enabled(ctx)}
	defer cm.dropFetch(ctx, held)
	if IsContent(desc) {
		defer close(carried[i].done)
	}
	if applied.err = cm.awaitLayer(ctx, chain, i); applied.err != nil {
		return applied
	}
	// A content blob is fetched here, and imported in order, which then
	// finds it in the store.
	if IsContent(desc) {
		if cm.chainLocalPrefix(ctx, chain) <= i {
			applied.err = cm.fetchLayerContent(ctx, desc, chain.Provider, true, &chainLayer{owner: chain, ahead: held}, clock)
			carried[i].fetched = applied.err == nil
		}
		return applied
	}
	applied.unlock, applied.err = cm.acquireImportLock(ctx, "chain/"+chainID.String(), clock)
	if applied.err != nil {
		return applied
	}
	if cm.chainLocalPrefix(ctx, chain) > i {
		return applied
	}
	if applied.err = cm.fetchLayerContent(ctx, desc, chain.Provider, true, &chainLayer{owner: chain, ahead: held}, clock); applied.err != nil {
		return applied
	}
	fetchNamed := IsListing(desc) && !carriedIn(ctx, chain, carried, i)
	if fetchNamed {
		if applied.contents, applied.err = cm.fetchListingContents(ctx, desc, chain.Provider, true, &chainLayer{owner: chain}, clock); applied.err != nil {
			return applied
		}
	}
	fetched()
	mut, err := cm.New(ctx, nil, nil, WithDescription(fmt.Sprintf("import snapshot layer %s", desc.Digest)))
	if err != nil {
		applied.err = err
		return applied
	}
	applyCtx, implicit := withImplicitDirs(ctx)
	named, err := cm.applyLayer(applyCtx, mut, desc, true, clock, true)
	if err != nil {
		_ = mut.Release(context.WithoutCancel(ctx))
		applied.err = err
		return applied
	}
	if !fetchNamed {
		applied.contents = named
		cm.contentMemo.noteAll(named)
	}
	applied.mut = mut
	applied.implicit = implicit.dirs
	return applied
}

// carriedBlob is what a chain imported apart knows of one of its content
// blobs, at the blob's own entry. done, nil for an entry that isn't imported
// apart, closes once the import is through with the entry. fetched, set
// before that, says the blob is in the content store, pinned to the import's
// lease.
type carriedBlob struct {
	done    chan struct{}
	fetched bool
}

// carriedIn reports whether every content blob chain carries before layer i
// has been fetched by this import. It waits for those directly before the
// layer, which its listing is the first to name, and for no earlier one: a
// listing must not wait for the download of a blob it may not name.
func carriedIn(ctx context.Context, chain *ExportChain, carried []carriedBlob, i int) bool {
	directly := true
	for k := i - 1; k >= 0; k-- {
		if !IsContent(chain.Layers[k].Descriptor) {
			directly = false
			continue
		}
		blob := &carried[k]
		if blob.done == nil {
			return false
		}
		select {
		case <-blob.done:
		default:
			if !directly {
				return false
			}
			var wait *wcprof.Wait
			if wcprof.Enabled(ctx) {
				wait = wcprof.BeginWaitIdent(ctx, "snapshots.carriedBlob", wcprof.WaitReasonIO)
			}
			select {
			case <-blob.done:
			case <-ctx.Done():
				wait.End()
				return false
			}
			wait.End()
		}
		if !blob.fetched {
			return false
		}
	}
	return true
}

// farLayer is a layer a chain imported apart starts more than
// chainAheadWindow entries past the one committing, as content blobs let it.
// While it stays that far, it takes a decode slot only with one of the places
// the engine keeps for such layers, half the slots, so that the layers next
// to commit, of this import or another, find the other half.
type farLayer struct {
	places chan struct{}
	// near closes once the layer is no longer far.
	near chan struct{}

	mu sync.Mutex
	// holding says the layer has one of places.
	holding bool
}

func newFarLayer(places chan struct{}) *farLayer {
	return &farLayer{places: places, near: make(chan struct{})}
}

// enter takes the place a far layer needs before it takes a decode slot,
// waiting for one or for the layer to come near, whichever is first, and
// returns what gives the place back. A layer that isn't far, nil or reached,
// needs none.
func (f *farLayer) enter(ctx context.Context) (leave func(), _ error) {
	if f == nil {
		return func() {}, nil
	}
	select {
	case <-f.near:
	case f.places <- struct{}{}:
		f.mu.Lock()
		defer f.mu.Unlock()
		f.holding = true
		select {
		case <-f.near:
			f.leaveLocked()
		default:
		}
	case <-ctx.Done():
		return func() {}, context.Cause(ctx)
	}
	return f.leave, nil
}

func (f *farLayer) leave() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.leaveLocked()
}

func (f *farLayer) leaveLocked() {
	if f.holding {
		f.holding = false
		<-f.places
	}
}

// reach says the layer is near its commit: it needs no place from now on.
func (f *farLayer) reach() {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	close(f.near)
	f.leaveLocked()
}

type farLayerKey struct{}

// withFarLayer marks ctx as that of f's apply, for the decode slots it takes.
func withFarLayer(ctx context.Context, f *farLayer) context.Context {
	return context.WithValue(ctx, farLayerKey{}, f)
}

func farLayerFrom(ctx context.Context) *farLayer {
	f, _ := ctx.Value(farLayerKey{}).(*farLayer)
	return f
}

// errApplyInOrder is what commitAppliedLayer returns for a layer whose
// snapshot, applied apart, isn't the one the layer makes applied onto its
// parent: the caller imports the layer in order instead.
var errApplyInOrder = errors.New("the layer applied apart differs from the layer applied onto its parent")

// commitAppliedLayer commits mut, desc's layer of chain applied apart, onto
// parent, unless the engine has imported the layer on parent meanwhile: it
// then reuses that and releases mut. A layer whose extraction made directories
// for entries it has no header for (implicit) is committed only when they are
// what the layer applied onto parent makes (appliedApartMatches); otherwise it
// returns errApplyInOrder and releases mut. It takes ownership of mut.
func (cm *snapshotManager) commitAppliedLayer(ctx context.Context, mut MutableRef, desc ocispecs.Descriptor, contents []ocispecs.Descriptor, implicit []implicitDir, parent ImmutableRef, chain *ExportChain) (_ ImmutableRef, rerr error) {
	timing := chain.Timing
	defer func() {
		if mut != nil {
			_ = mut.Release(context.WithoutCancel(ctx))
		}
	}()
	diffID, err := diffIDFromDescriptor(desc)
	if err != nil {
		return nil, err
	}
	parentSnapshotID := ""
	if parent != nil {
		parentSnapshotID = parent.SnapshotID()
	}
	clock := importClock{timing: timing, prof: wcprof.Enabled(ctx)}
	unlock, err := cm.acquireImportLock(ctx, importedLayerDiffLockKey(parentSnapshotID, diffID), clock)
	if err != nil {
		return nil, err
	}
	defer unlock()
	blobKey := ImportedLayerBlobKey{ParentSnapshotID: parentSnapshotID, BlobDigest: desc.Digest}
	diffKey := ImportedLayerDiffKey{ParentSnapshotID: parentSnapshotID, DiffID: diffID}
	if ref, err := cm.reuseImportedLayer(ctx, blobKey, diffKey, ImportImageOpts{}); err != nil || ref != nil {
		return ref, err
	}
	var ref ImmutableRef
	if parent != nil && len(implicit) > 0 {
		matches, err := cm.appliedApartMatches(ctx, parent, implicit)
		if err != nil {
			// The layer applied onto its parent is right whatever the
			// failure was: it only costs a second apply.
			log.G(ctx).WithError(err).Warnf("check layer %s applied apart against its parent: apply it in order", desc.Digest)
		}
		if err != nil || !matches {
			if timing != nil {
				timing.Reapplied++
			}
			return nil, errApplyInOrder
		}
	}
	if parent == nil {
		ref, err = mut.Commit(ctx)
	} else {
		leaseID, _ := leases.FromContext(ctx)
		if err := cm.AttachLease(ctx, leaseID, parentSnapshotID); err != nil {
			return nil, err
		}
		ref, err = mut.(*mutableRef).commitOnto(ctx, parent)
	}
	if err != nil {
		return nil, err
	}
	mut = nil
	ref, err = cm.recordImportedLayer(ctx, ref, desc, contents, diffID, ImportImageOpts{}, blobKey, diffKey)
	if err == nil && chain.Applied != nil {
		chain.Applied(ctx, desc, ref.SnapshotID())
	}
	return ref, err
}

// awaitLayer waits for chain.Await, when set, to bring layer i's blob in,
// unless the engine has imported the layer by then. Once another import has
// imported it, the wait ends: that import supplied the layer, and it may be
// waiting for a later one this import applied and holds until its ordered
// commit.
func (cm *snapshotManager) awaitLayer(ctx context.Context, chain *ExportChain, i int) error {
	if chain.Await == nil {
		return nil
	}
	imported := cm.layerImportedSignal(ctx)
	if cm.chainLocalPrefix(ctx, chain) > i {
		return nil
	}
	// The wait for the blob, when profiled, is an io wait named for the
	// layer: one per layer an import awaits.
	var wait *wcprof.Wait
	if wcprof.Enabled(ctx) {
		wait = wcprof.BeginWaitIdent(ctx, "snapshots.awaitLayer:"+chain.Layers[i].Descriptor.Digest.String(), wcprof.WaitReasonIO)
	}
	defer wait.End()
	awaitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	awaited := make(chan error, 1)
	go func() {
		awaited <- chain.Await(awaitCtx, chain.Layers[i].Descriptor)
	}()
	for {
		select {
		case err := <-awaited:
			return err
		case <-imported:
		}
		imported = cm.layerImportedSignal(ctx)
		if cm.chainLocalPrefix(ctx, chain) > i {
			cancel()
			<-awaited
			return nil
		}
	}
}

// layerImportedSignal is closed once a layer is next added to the import
// indexes.
func (cm *snapshotManager) layerImportedSignal(ctx context.Context) <-chan struct{} {
	wcprof.Lock(ctx, &cm.mu, managerMuProfIdent)
	defer cm.mu.Unlock()
	return cm.layerImported
}

// layerImportedLocked tells the chain imports waiting for a layer's blob
// that a layer was added to the import indexes. Requires cm.mu.
func (cm *snapshotManager) layerImportedLocked() {
	close(cm.layerImported)
	cm.layerImported = make(chan struct{})
}

// chainLocalPrefix is how many of chain's first layers the engine has
// imported already, on the same parents, by the import indexes alone. Those
// need no bytes. An index entry whose snapshot has gone since only means its
// layer downloads when it imports.
func (cm *snapshotManager) chainLocalPrefix(ctx context.Context, chain *ExportChain) int {
	n, _, _ := cm.chainLocalTop(ctx, chain)
	return n
}

// chainLocalTop is chainLocalPrefix with the snapshot of the last of those
// layers and that snapshot's parent, or "" when there are none. The prefix
// ends after the last of those layers: the content blobs after it are the
// next layer's.
func (cm *snapshotManager) chainLocalTop(ctx context.Context, chain *ExportChain) (int, string, string) {
	wcprof.Lock(ctx, &cm.mu, managerMuProfIdent)
	defer cm.mu.Unlock()
	parent, grandparent := "", ""
	local := 0
	for i, layer := range chain.Layers {
		if IsContent(layer.Descriptor) {
			continue
		}
		snapshotID := cm.importedLayerByBlob[ImportedLayerBlobKey{ParentSnapshotID: parent, BlobDigest: layer.Descriptor.Digest}]
		if snapshotID == "" {
			if diffID, err := diffIDFromDescriptor(layer.Descriptor); err == nil {
				snapshotID = cm.importedLayerByDiff[ImportedLayerDiffKey{ParentSnapshotID: parent, DiffID: diffID}]
			}
		}
		if snapshotID == "" {
			return local, parent, grandparent
		}
		parent, grandparent = snapshotID, parent
		local = i + 1
	}
	return len(chain.Layers), parent, grandparent
}

// reuseLocalChain returns snapshotID, the snapshot of chain's first local
// layers on parentID, attached to ctx's lease with all its parents and
// their blobs, or nil when it is gone. It applies nothing, so it holds no
// import lock. It first waits for the top layer's: the import that applied
// that layer holds it until the chain's Applied has been told, as the
// imports of the layers under it did before it could apply onto them.
func (cm *snapshotManager) reuseLocalChain(ctx context.Context, chain *ExportChain, local int, snapshotID, parentID string) (ImmutableRef, error) {
	diffID, err := diffIDFromDescriptor(chain.Layers[local-1].Descriptor)
	if err != nil {
		return nil, err
	}
	unlock, err := cm.acquireImportLock(ctx, importedLayerDiffLockKey(parentID, diffID), importClock{timing: chain.Timing, prof: wcprof.Enabled(ctx)})
	if err != nil {
		return nil, err
	}
	unlock()
	leaseID, _ := leases.FromContext(ctx)
	if err := cm.AttachLease(ctx, leaseID, snapshotID); err != nil {
		if IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return cm.GetBySnapshotID(ctx, snapshotID, NoUpdateLastUsed)
}

// chainAhead is one chain import's downloads of the blobs of the layers after
// the one it imports, by layer. It is used by the importing goroutine only.
type chainAhead struct {
	cm    *snapshotManager
	chain *ExportChain
	held  map[int]*contentFetch
	// reads names, by layer held, the read of the blob store that brings its
	// blob: its pack's, or its own (aheadRead). holding counts, by read, the
	// layers held whose blob it brings, so that the reads held are its
	// keys; slots is the engine slot of each read the chain started ahead,
	// which the other layers it brings share.
	reads   map[int]digest.Digest
	holding map[digest.Digest]int
	slots   map[digest.Digest]*aheadSlot
	// next is the first layer fill hasn't considered yet.
	next int
}

func newChainAhead(cm *snapshotManager, chain *ExportChain) *chainAhead {
	return &chainAhead{
		cm:      cm,
		chain:   chain,
		held:    map[int]*contentFetch{},
		reads:   map[int]digest.Digest{},
		holding: map[digest.Digest]int{},
		slots:   map[digest.Digest]*aheadSlot{},
	}
}

// aheadRead names the read of the blob store that brings desc's blob: its
// pack's, when the chain's provider stores it in one, or its own.
func (a *chainAhead) aheadRead(desc ocispecs.Descriptor) digest.Digest {
	if packs, ok := a.chain.Provider.(PackProvider); ok {
		if id, ok := packs.PackOf(desc.Digest); ok {
			return id
		}
	}
	return desc.Digest
}

// fill starts the downloads of the layers after layer i, in layer order,
// while the chain holds fewer than chainAheadWindow reads ahead: a layer
// whose blob comes with a read the chain holds already joins it. It stops at
// the first that would start another read past the window, or finds no free
// slot; a later fill, once the layers before it are imported, tries that
// layer again.
func (a *chainAhead) fill(ctx context.Context, i int) {
	if a.chain.Provider == nil {
		return
	}
	a.next = max(a.next, i+1)
	for ; a.next < len(a.chain.Layers); a.next++ {
		desc := a.chain.Layers[a.next].Descriptor
		read := a.aheadRead(desc)
		if a.holding[read] == 0 && len(a.holding) >= chainAheadWindow {
			return
		}
		f, slot, started, full := a.cm.fetchAhead(ctx, desc, a.chain.Provider, a.chain, a.slots[read])
		if full {
			return
		}
		if slot != nil {
			a.slots[read] = slot
		}
		if f != nil {
			a.held[a.next] = f
			a.reads[a.next] = read
			a.holding[read]++
		}
		if started && a.chain.Timing != nil {
			a.chain.Timing.Ahead++
		}
	}
}

// take hands layer i's download, if any, to its import.
func (a *chainAhead) take(i int) *contentFetch {
	f, ok := a.held[i]
	if !ok {
		return nil
	}
	delete(a.held, i)
	read := a.reads[i]
	delete(a.reads, i)
	if a.holding[read]--; a.holding[read] == 0 {
		delete(a.holding, read)
	}
	return f
}

// drop lets go of every download still held, waiting for those it abandons
// to stop and release their leases.
func (a *chainAhead) drop(ctx context.Context) {
	for i := range a.held {
		a.cm.dropFetch(ctx, a.take(i))
	}
}
