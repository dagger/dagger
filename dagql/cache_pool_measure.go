package dagql

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/opencontainers/go-digest"
)

// A blob-backed cache's pool, kept.
//
// The pool is every value in the closure of the stored roots
// (storedPoolLocked): what a prune can free, and what persistence saves. A
// prune's two stages measure it, the memory stage by its values' bytes and
// the disk stage by the distinct layer blobs its values' stored parts name
// (cache_stored_prune.go). The cache keeps both measures as it changes, as
// an engine's cache keeps the estimate its own memory stage reads
// (cacheMetadataEstimateLocked), so that reading them walks nothing.
//
// An entry is in the pool when it has a value of its own and its poolRefs
// is above 0: one for its retention edge, and one for each entry in the pool
// that depends on it. Every write of what that reads keeps it current:
// retention edges (poolRootLocked), dependency edges
// (rememberDependencyEdgeLocked, forgetDependencyEdgeLocked), an entry
// gaining or losing its value or leaving the cache (poolSettleLocked), its
// record's size (setStoredRecordBytesLocked) and its stored parts
// (changeStoredPartsLocked). A restore counts it once from the walk
// (poolRecountLocked). The counts rely on the dependency graph having no
// cycle, as the cache's collection, a reference count over the same edges,
// already does. VerifyPoolMeasure checks the kept measure against the walk.
//
// The measure also tells what stops being named. A blob or a pack that the
// last entry of the pool naming it stops naming is one the write left named by
// no entry of the pool, and the write's change reports it
// (RemoteChange.UnnamedBlobs, UnnamedPacks): an entry leaving the pool, a
// stored part dropped, or one replaced, each ends in the same count going
// to zero, which is where the cache sees it. An entry outside the pool is
// not counted, so one that still names the object is no reason for the
// cache to keep it from the report.

// testCacheClosing, nil but in tests, runs as a cache closes: the package's
// tests check there that a blob-backed cache's kept measure of its pool
// equals a walk (VerifyPoolMeasure).
var testCacheClosing func(*Cache)

// poolMeasure is a blob-backed cache's kept measure of its pool. Guarded by
// egraphMu.
type poolMeasure struct {
	// values and bytes are the pool's values and their bytes, each counted
	// as storedValueBytes counts it.
	values int
	bytes  int64
	// blobs counts, for each distinct layer blob the pool's stored parts
	// name, the entries of the pool whose parts name it; blobBytes is the
	// sum of the blobs' sizes.
	blobs     map[digest.Digest]*poolBlob
	blobBytes int64
	// packs counts, for each distinct pack the pool's stored parts name, the
	// entries of the pool whose parts name it.
	packs map[digest.Digest]int32
}

// poolBlob is one blob of the pool's kept measure: how many of the pool's
// entries name it at each size their parts give it (storedBlobsLocked), and
// the largest of those sizes, which the measure counts. Engines can describe
// one blob at different sizes, and the cache holds such layers apart
// (storedLayers), but the store holds the blob once: the pool counts it
// once, at the largest size an entry of the pool gives it, as the disk
// stage's snapshot does (storedBlobUsageLocked).
type poolBlob struct {
	sizes []poolBlobSize
	size  int64
}

// poolBlobSize is how many of the pool's entries name a blob at one size.
type poolBlobSize struct {
	size int64
	refs int32
}

// add counts an entry naming the blob at size into the measure, and reports
// whether the blob is new to it: no entry of the pool named it before.
func (m *poolMeasure) add(blob digest.Digest, size int64) (entered bool) {
	b := m.blobs[blob]
	if b == nil {
		if m.blobs == nil {
			m.blobs = map[digest.Digest]*poolBlob{}
		}
		m.blobs[blob] = &poolBlob{sizes: []poolBlobSize{{size: size, refs: 1}}, size: size}
		m.blobBytes += size
		return true
	}
	i := slices.IndexFunc(b.sizes, func(s poolBlobSize) bool { return s.size == size })
	if i < 0 {
		b.sizes = append(b.sizes, poolBlobSize{size: size})
		i = len(b.sizes) - 1
	}
	b.sizes[i].refs++
	if size > b.size {
		m.blobBytes += size - b.size
		b.size = size
	}
	return false
}

// remove counts an entry naming the blob at size out of the measure, and
// reports whether the blob is gone from it: no entry of the pool names it
// now. A blob or size the measure doesn't count can't be taken out of it: the
// kept measure has drifted, which VerifyPoolMeasure reports.
func (m *poolMeasure) remove(blob digest.Digest, size int64) (left bool) {
	b := m.blobs[blob]
	if b == nil {
		return false
	}
	i := slices.IndexFunc(b.sizes, func(s poolBlobSize) bool { return s.size == size })
	if i < 0 {
		return false
	}
	if b.sizes[i].refs--; b.sizes[i].refs > 0 {
		return false
	}
	b.sizes = slices.Delete(b.sizes, i, i+1)
	if len(b.sizes) == 0 {
		m.blobBytes -= b.size
		delete(m.blobs, blob)
		return true
	}
	if size == b.size {
		largest := slices.MaxFunc(b.sizes, func(a, c poolBlobSize) int { return cmp.Compare(a.size, c.size) }).size
		m.blobBytes -= b.size - largest
		b.size = largest
	}
	return false
}

// addPack counts an entry naming the pack into the measure, and reports
// whether the pack is new to it.
func (m *poolMeasure) addPack(pack digest.Digest) (entered bool) {
	if m.packs == nil {
		m.packs = map[digest.Digest]int32{}
	}
	m.packs[pack]++
	return m.packs[pack] == 1
}

// removePack counts an entry naming the pack out of the measure, and reports
// whether the pack is gone from it. A pack the measure doesn't count can't be
// taken out of it, as a blob (remove).
func (m *poolMeasure) removePack(pack digest.Digest) (left bool) {
	refs := m.packs[pack]
	if refs == 0 {
		return false
	}
	if refs > 1 {
		m.packs[pack] = refs - 1
		return false
	}
	delete(m.packs, pack)
	return true
}

// poolSettleLocked brings res's membership of the pool up to date, and that
// of every entry a change of it reaches through dependencies: an entry
// entering the pool counts its bytes and blobs and holds each of its
// dependencies, and one leaving undoes it. Requires egraphMu for writing.
func (c *Cache) poolSettleLocked(res *sharedResult) {
	if !c.blobBacked || res == nil {
		return
	}
	queue := []*sharedResult{res}
	for len(queue) > 0 {
		res := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		in := res.poolRefs > 0 && c.resultsByID[res.id] == res && res.hasOwnValueLocked()
		if in == res.inPool {
			continue
		}
		res.inPool = in
		sign := int64(1)
		if !in {
			sign = -1
		}
		c.pool.values += int(sign)
		c.pool.bytes += sign * res.storedValueBytes()
		c.poolNamesLocked(res, sign)
		for _, depID := range res.deps {
			if dep := c.resultsByID[depID]; dep != nil {
				dep.poolRefs += int32(sign)
				queue = append(queue, dep)
			}
		}
	}
}

// poolNamesLocked counts the distinct blobs and packs res's stored parts name
// into the pool's (sign 1) or out of them (sign -1), and marks the ones that
// leave as named by no entry of the pool (unnamedLocked), or take back the
// ones that return before the marks are handed back. Requires egraphMu for
// writing.
func (c *Cache) poolNamesLocked(res *sharedResult, sign int64) {
	for _, blob := range res.storedBlobsLocked(nil) {
		if sign > 0 {
			if c.pool.add(blob.digest, blob.size) {
				c.namedAgainLocked(false, blob.digest)
			}
		} else if c.pool.remove(blob.digest, blob.size) {
			c.unnamedLocked(false, blob.digest)
		}
	}
	for _, pack := range res.storedPacksLocked(nil) {
		if sign > 0 {
			if c.pool.addPack(pack) {
				c.namedAgainLocked(true, pack)
			}
		} else if c.pool.removePack(pack) {
			c.unnamedLocked(true, pack)
		}
	}
}

// poolRootLocked counts a retention edge of res added (sign 1) or removed
// (sign -1) toward its place in the pool. Requires egraphMu for writing.
func (c *Cache) poolRootLocked(res *sharedResult, sign int32) {
	if !c.blobBacked || res == nil {
		return
	}
	res.poolRefs += sign
	c.poolSettleLocked(res)
}

// poolDependencyLocked counts a dependency edge from parent to dep added
// (sign 1) or removed (sign -1): an entry of the pool holds each of its
// dependencies there. Requires egraphMu for writing.
func (c *Cache) poolDependencyLocked(parent, dep *sharedResult, sign int32) {
	if !c.blobBacked || parent == nil || dep == nil || !parent.inPool {
		return
	}
	dep.poolRefs += sign
	c.poolSettleLocked(dep)
}

// setStoredRecordBytesLocked sets the size of res's stored record, keeping
// the pool's bytes. Requires egraphMu for writing.
func (c *Cache) setStoredRecordBytesLocked(res *sharedResult, n int64) {
	if res.inPool {
		c.pool.bytes += n - res.storedRecordBytes
	}
	res.storedRecordBytes = n
}

// changeStoredPartsLocked runs change, a write of res's stored parts, keeping
// the pool's blobs, and counts it as a write to res's saved record, which
// holds them (recordLock). Requires egraphMu for writing.
func (c *Cache) changeStoredPartsLocked(res *sharedResult, change func()) {
	defer res.payloadMu.noteWrite()
	if !res.inPool {
		change()
		return
	}
	c.poolNamesLocked(res, -1)
	change()
	c.poolNamesLocked(res, 1)
}

// poolRecountLocked counts the pool's kept measure afresh from the walk, as
// a restore, which writes every entry at once, leaves it. Requires egraphMu
// for writing.
func (c *Cache) poolRecountLocked() {
	if !c.blobBacked {
		return
	}
	walked := c.walkPoolLocked()
	c.pool = walked.measure
	for id, res := range c.resultsByID {
		_, res.inPool = walked.members[id]
		res.poolRefs = walked.refs[id]
	}
}

// walkedPool is the pool as a walk finds it: its measure, its members, and
// what holds each entry there.
type walkedPool struct {
	measure poolMeasure
	members map[sharedResultID]*sharedResult
	refs    map[sharedResultID]int32
}

// walkPoolLocked measures the pool by walking it from the stored roots
// (storedPoolLocked), and counts what holds each entry there. It is what
// the kept measure must equal. Requires egraphMu.
func (c *Cache) walkPoolLocked() walkedPool {
	w := walkedPool{members: c.storedPoolLocked(), refs: map[sharedResultID]int32{}}
	for id := range c.persistedEdgesByResult {
		if c.resultsByID[id] != nil {
			w.refs[id]++
		}
	}
	var blobs []storedBlob
	var packs []digest.Digest
	for _, res := range w.members {
		w.measure.values++
		w.measure.bytes += res.storedValueBytes()
		blobs = res.storedBlobsLocked(blobs)
		for _, blob := range blobs {
			w.measure.add(blob.digest, blob.size)
		}
		packs = res.storedPacksLocked(packs)
		for _, pack := range packs {
			w.measure.addPack(pack)
		}
		for _, depID := range res.deps {
			if c.resultsByID[depID] != nil {
				w.refs[depID]++
			}
		}
	}
	return w
}

// VerifyPoolMeasure checks a blob-backed cache's kept measure of its pool
// against a walk of it, under one hold of the graph lock for reading: the
// pool's values, bytes and blobs, and each entry's membership and what
// holds it there. It returns nil when they agree, and otherwise what
// differs, the first few entries named. The walk is what the kept measure
// replaces, so it costs what one did: tests call it, nothing else.
func (c *Cache) VerifyPoolMeasure() error {
	if !c.blobBacked {
		return nil
	}
	read := c.readGraphAs(workUpkeep)
	defer read.Unlock()
	walked := c.walkPoolLocked()
	var errs []error
	kept := c.pool
	if kept.values != walked.measure.values || kept.bytes != walked.measure.bytes {
		errs = append(errs, fmt.Errorf("pool: kept %d values, %d bytes; walked %d values, %d bytes",
			kept.values, kept.bytes, walked.measure.values, walked.measure.bytes))
	}
	if kept.blobBytes != walked.measure.blobBytes || len(kept.blobs) != len(walked.measure.blobs) {
		errs = append(errs, fmt.Errorf("pool blobs: kept %d blobs, %d bytes; walked %d blobs, %d bytes",
			len(kept.blobs), kept.blobBytes, len(walked.measure.blobs), walked.measure.blobBytes))
	}
	bySize := func(a, b poolBlobSize) int { return cmp.Compare(a.size, b.size) }
	for blob, b := range walked.measure.blobs {
		k := kept.blobs[blob]
		if k == nil || k.size != b.size || !slices.Equal(slices.SortedFunc(slices.Values(k.sizes), bySize), slices.SortedFunc(slices.Values(b.sizes), bySize)) {
			errs = append(errs, fmt.Errorf("pool blob %s: kept %+v, walked %+v", blob, k, *b))
			break
		}
	}
	if !maps.Equal(kept.packs, walked.measure.packs) {
		errs = append(errs, fmt.Errorf("pool packs: kept %d packs; walked %d packs, counted differently", len(kept.packs), len(walked.measure.packs)))
	}
	var named int
	for _, id := range slices.Sorted(maps.Keys(c.resultsByID)) {
		res := c.resultsByID[id]
		_, member := walked.members[id]
		if res.inPool == member && res.poolRefs == walked.refs[id] {
			continue
		}
		errs = append(errs, fmt.Errorf("entry %d: kept in pool %t held by %d; walked in pool %t held by %d",
			id, res.inPool, res.poolRefs, member, walked.refs[id]))
		if named++; named == 5 {
			break
		}
	}
	return errors.Join(errs...)
}
