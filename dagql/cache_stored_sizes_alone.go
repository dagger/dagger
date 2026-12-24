package dagql

import (
	"context"
	"fmt"

	"github.com/dagger/dagger/engine/wcprof"
	"github.com/opencontainers/go-digest"
)

// StoredSizesAloneMax is how many roots StoredSizesAlone answers for at
// once.
const StoredSizesAloneMax = 64

// StoredSizesAlone answers, for each root, what StoredSizes answers for that
// root alone, StoredSizes(ctx, []uint64{root}, nowUnix, held)[0]: what a
// bundle of the root and nothing else carries, judging held's holdings at
// nowUnix. It answers for at most StoredSizesAloneMax roots, and reads the
// entries their closures share once, where asking StoredSizes root by root
// reads each shared entry once a root: roots that share most of their
// closures, as the outputs of one build do, cost about one walk of the
// cache, not one each.
//
// It walks the roots' closures together, as walkStoredRoot walks one root's,
// in pieces (readInPieces), and keeps a copy of what it reads of each entry
// it reaches: whether it goes as a held row or with its record, the entries
// it reaches, its size and its parts' layers.
//
// Each root's size is then added up on the copy, outside the lock, in the
// order its own walk would reach the entries: a blob's addresses depend on
// which of its packs the walk reaches first (storedOutputsSeen).
//
// A walk in pieces that a write lands in reads each entry as the write left
// it if it reaches it after, as StoredSizes does: with no write during it,
// it answers what StoredSizes answers root by root.
func (c *Cache) StoredSizesAlone(ctx context.Context, roots []uint64, nowUnix int64, held *HeldBy) ([]StoredSize, error) {
	if !c.blobBacked {
		return nil, fmt.Errorf("stored sizes alone: the cache has no blob store")
	}
	if len(roots) > StoredSizesAloneMax {
		return nil, fmt.Errorf("stored sizes alone: %d roots, more than %d", len(roots), StoredSizesAloneMax)
	}
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	w := &aloneWalk{c: c, kind: c.graphReader(ctx, workExport), held: held, now: nowUnix, index: map[sharedResultID]int32{},
		layerAt: map[*storedLayer]int32{}, blobAt: map[digest.Digest]int32{}, packAt: map[digest.Digest]int32{}}
	starts := w.walk(roots)
	measured := make([]storedSizeMeasure, 0, len(w.misses))
	missBytes := make([]int64, len(w.misses))
	for i, miss := range w.misses {
		m, err := c.measureStoredValue(miss)
		if err != nil {
			return nil, fmt.Errorf("stored sizes alone: entry %d: %w", miss.res.id, err)
		}
		missBytes[i] = m.size.bytes + senderStampBytes(miss.changedAt)
		measured = append(measured, m)
	}
	c.publishStoredSizes(w.kind, measured)
	sizes := make([]StoredSize, len(roots))
	sum := &aloneSum{w: w, visited: make([]int32, len(w.nodes)), missBytes: missBytes,
		layerSeen: make([]int32, len(w.layers)), blobSeen: make([]int32, len(w.blobAt)), blobPack: make([]int32, len(w.blobAt))}
	for i, start := range starts {
		if start >= 0 {
			sizes[i] = sum.root(i, start)
		}
	}
	return sizes, nil
}

// aloneWalk is StoredSizesAlone's walk: the entries it reached, each once,
// by their place in nodes (index), and the values it couldn't size, which
// are measured after it.
type aloneWalk struct {
	c *Cache
	// kind is the kind of work the walk's reads are for.
	kind   wcprof.LockHolder
	held   *HeldBy
	now    int64
	hold   *readPieces
	index  map[sharedResultID]int32
	nodes  []aloneNode
	misses []storedSizeMiss
	// layers are the layers the entries' parts name, each once, by their
	// place in it (layerAt); a layer names its blob and its pack by their
	// places in blobAt and packAt.
	layers  []aloneLayer
	layerAt map[*storedLayer]int32
	blobAt  map[digest.Digest]int32
	packAt  map[digest.Digest]int32
}

// aloneLayer is a layer of a part's chain as the walk read it
// (storedLayer): what its entry adds to the message, and its blob and pack.
type aloneLayer struct {
	wire       int64
	blob, pack int32
}

// aloneNode is an entry StoredSizesAlone reached, as the walk read it.
type aloneNode struct {
	// held marks an entry that goes as a held row, and counted one that goes
	// with its record; an entry that is neither, with no value or none
	// stored, is in the closure and carries nothing.
	held, counted bool
	// children are the entries the walk reached through it, in the order it
	// reached them.
	children []int32
	// bytes is its held row's size or its record's measured one; a record
	// not yet measured is miss, measured after the walk, -1 for none.
	bytes int64
	miss  int32
	// reads is what the records the Cloud keeps of what its calls read add to
	// the message (storedReadsSize), which its record's size doesn't have.
	reads int64
	// calls is what its kept calls add to the message
	// (StoredSize.CallBytes).
	calls int64
	// parts are its parts, in key order: what each adds to the message but
	// its layers, and its layers.
	parts []aloneNodePart
}

// aloneNodePart is what an entry's stored part adds to the message
// (storedSizeWalk.addOutputs): its own, and its layers, by their places in
// the walk's layers.
type aloneNodePart struct {
	wire   int64
	layers []int32
}

// walk reads the roots' closures, each entry once, in pieces
// (readInPieces). It returns where in nodes each root is, -1 for a root the
// cache has no value for, which adds nothing, as walkStoredRoot answers it.
func (w *aloneWalk) walk(roots []uint64) []int32 {
	starts := make([]int32, len(roots))
	w.hold = w.c.readInPieces(w.kind)
	w.hold.report = w.c.testStoredSizesHold
	defer w.hold.done()
	for i, number := range roots {
		starts[i] = -1
		res := w.c.resultsByID[sharedResultID(number)]
		if res == nil || res.noValueLocked() {
			continue
		}
		starts[i] = w.reach(res)
	}
	return starts
}

// reach reads res and what it reaches, as storedSizeWalk.visit does, once
// for every root: an entry the walk has reached already is where it was. It
// returns its place in nodes, or -1 for an entry the cache no longer has.
// Requires egraphMu, by the walk's hold.
func (w *aloneWalk) reach(res *sharedResult) int32 {
	if at, ok := w.index[res.id]; ok {
		return at
	}
	w.hold.step()
	if res = w.c.resultsByID[res.id]; res == nil {
		return -1
	}
	at := int32(len(w.nodes))
	w.index[res.id] = at
	w.nodes = append(w.nodes, aloneNode{miss: -1})
	if w.held.heldLocked(res, w.now) {
		w.nodes[at].held = true
		w.nodes[at].bytes = heldRowSizeLocked(res)
		if _, sent := w.held.sentLocked(res, w.now); sent {
			w.nodes[at].bytes -= storedReturnedReadsSize(res)
		} else {
			w.nodes[at].calls = res.callsPriceLocked()
		}
		return at
	}
	if res.noValueLocked() || res.persistedEnvelope == nil {
		return at
	}
	yields := w.hold.yields()
	var children []int32
	for _, id := range storedClosureChildrenLocked(res) {
		if child := w.c.resultsByID[id]; child != nil {
			if to := w.reach(child); to >= 0 {
				children = append(children, to)
			}
		}
	}
	w.nodes[at].children = children
	// The entry's own reading, after its dependencies, is a step of its own.
	w.hold.step()
	if w.hold.yields() != yields {
		if res = w.c.resultsByID[res.id]; res == nil || res.noValueLocked() || res.persistedEnvelope == nil {
			return at
		}
	}
	node := &w.nodes[at]
	node.counted = true
	node.calls = res.callsPriceLocked()
	node.reads = storedReadsSize(w.c.keptReads[res.id]) + storedReturnedReadsSize(res)
	if bytes, ok := storedValueMeasuredLocked(res); ok {
		node.bytes = bytes
	} else {
		node.miss = int32(len(w.misses))
		w.misses = append(w.misses, storedSizeMissLocked(res))
	}
	for _, part := range res.storedParts {
		layers := make([]int32, len(part.layers))
		for i, layer := range part.layers {
			layers[i] = w.layer(layer)
		}
		node.parts = append(node.parts, aloneNodePart{wire: part.wire, layers: layers})
	}
	return at
}

// layer returns layer's place in the walk's layers, and adds it the first
// time. Requires egraphMu.
func (w *aloneWalk) layer(layer *storedLayer) int32 {
	if at, ok := w.layerAt[layer]; ok {
		return at
	}
	place := func(places map[digest.Digest]int32, dig digest.Digest) int32 {
		at, ok := places[dig]
		if !ok {
			at = int32(len(places))
			places[dig] = at
		}
		return at
	}
	at := int32(len(w.layers))
	w.layerAt[layer] = at
	w.layers = append(w.layers, aloneLayer{wire: layer.wire, blob: place(w.blobAt, layer.layer.Descriptor.Digest), pack: place(w.packAt, layer.pack)})
	return at
}

// aloneSum adds up each root's size on the walk's copy of the entries, in
// the order a walk of the root alone reaches them (walkStoredRoot), outside
// egraphMu. visited holds, for each entry, 1 more than the last root that
// reached it, and layerSeen and blobSeen the same for each layer and blob
// its parts name, a root's storedOutputsSeen: blobPack is the pack of the
// first layer of each blob it reached.
type aloneSum struct {
	w         *aloneWalk
	visited   []int32
	missBytes []int64
	layerSeen []int32
	blobSeen  []int32
	blobPack  []int32
	size      StoredSize
	stack     []aloneVisit
}

// aloneVisit is a step of aloneSum's walk: an entry, and how many of its
// children it has visited.
type aloneVisit struct {
	at       int32
	children int
}

// root adds up the size of the i-th root, which is start in nodes.
func (s *aloneSum) root(i int, start int32) StoredSize {
	s.size = StoredSize{}
	s.visit(start, int32(i+1))
	return s.size
}

// visit adds what at reaches that the root's walk hasn't, as
// storedSizeWalk.visit does: dependencies first, and an entry after them.
func (s *aloneSum) visit(at int32, mark int32) {
	if s.visited[at] == mark {
		return
	}
	s.visited[at] = mark
	s.stack = append(s.stack[:0], aloneVisit{at: at})
	for len(s.stack) > 0 {
		top := &s.stack[len(s.stack)-1]
		node := &s.w.nodes[top.at]
		if node.held {
			s.size.Records++
			s.size.Bytes += node.bytes
			s.size.CallBytes += node.calls
			s.stack = s.stack[:len(s.stack)-1]
			continue
		}
		if top.children < len(node.children) {
			child := node.children[top.children]
			top.children++
			if s.visited[child] != mark {
				s.visited[child] = mark
				s.stack = append(s.stack, aloneVisit{at: child})
			}
			continue
		}
		s.stack = s.stack[:len(s.stack)-1]
		if !node.counted {
			continue
		}
		s.size.Records++
		s.size.Bytes += node.reads
		s.size.CallBytes += node.calls
		if node.miss >= 0 {
			s.size.Bytes += s.missBytes[node.miss]
		} else {
			s.size.Bytes += node.bytes
		}
		s.addOutputs(node.parts, mark)
	}
}

// addOutputs counts what an entry's parts add to the root's message, marked
// mark, as storedSizeWalk.addOutputs does: each layer once, and an address
// for each blob, and for each layer of it in another pack than the first.
func (s *aloneSum) addOutputs(parts []aloneNodePart, mark int32) {
	for _, part := range parts {
		s.size.OutputBytes += part.wire
		for _, at := range part.layers {
			layer := &s.w.layers[at]
			if s.layerSeen[at] != mark {
				s.layerSeen[at] = mark
				s.size.OutputBytes += layer.wire
			}
			if s.blobSeen[layer.blob] != mark {
				s.blobSeen[layer.blob] = mark
				s.blobPack[layer.blob] = layer.pack
				s.size.OutputBytes += storedBlobAddressAllowance
			} else if s.blobPack[layer.blob] != layer.pack {
				s.size.OutputBytes += storedBlobAddressAllowance
			}
		}
	}
}
