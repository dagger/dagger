package core

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"sync"
	"sync/atomic"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/engine/observer"
)

// What paths hold in an observed directory is asked again for every check
// whose run read them, and the checks of a module read the same paths of the
// same directories, so far fewer questions are different than are asked. The
// answer is a function of the directory's immutable snapshot, the selector in
// it and the paths, so it is kept.

// treeDigestMemoSize is how many answers are kept. An answer is a 32-byte
// key, a digest of 21 bytes ("xxh3:" and 16 hex characters), the list element
// and the map's slot, which is about 200 bytes by estimate, so the memo is
// under a megabyte at its size, whatever the selectors and the paths it is
// asked about.
const treeDigestMemoSize = 4096

// treeDigests holds the answers of observedTree.digest. It keeps no
// reference to a snapshot, so it never stops one from being pruned.
var treeDigests = newTreeDigestMemo(treeDigestMemoSize)

// treeDigestMemo remembers the last answers asked for, up to a size.
type treeDigestMemo struct {
	mu      sync.Mutex
	size    int
	entries map[string]*list.Element
	// recent is ordered from the answer asked for last.
	recent *list.List
}

type treeDigestAnswer struct {
	key  string
	held digest.Digest
}

func newTreeDigestMemo(size int) *treeDigestMemo {
	return &treeDigestMemo{size: size, entries: map[string]*list.Element{}, recent: list.New()}
}

func (m *treeDigestMemo) get(key string) (digest.Digest, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	el, ok := m.entries[key]
	if !ok {
		return "", false
	}
	m.recent.MoveToFront(el)
	return el.Value.(*treeDigestAnswer).held, true
}

func (m *treeDigestMemo) put(key string, held digest.Digest) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if el, ok := m.entries[key]; ok {
		el.Value.(*treeDigestAnswer).held = held
		m.recent.MoveToFront(el)
		return
	}
	m.entries[key] = m.recent.PushFront(&treeDigestAnswer{key: key, held: held})
	for m.recent.Len() > m.size {
		last := m.recent.Back()
		m.recent.Remove(last)
		delete(m.entries, last.Value.(*treeDigestAnswer).key)
	}
}

// remembered gives the answer kept under key, or makes it with compute and
// keeps it. An answer that failed is not kept. It reports whether compute ran.
func (m *treeDigestMemo) remembered(key string, compute func() (digest.Digest, error)) (_ digest.Digest, ran bool, _ error) {
	if held, ok := m.get(key); ok {
		return held, false, nil
	}
	held, err := compute()
	if err != nil {
		return "", true, err
	}
	m.put(key, held)
	return held, true, nil
}

// treeDigestKey names a question of observedTree.digest: what paths hold in
// the directory at selector in the snapshot with ID refID. A snapshot's ID is
// made when its record is (a random 128-bit string, see snapshotManager), and
// a committed snapshot never changes, so the ID names the same content for as
// long as the engine runs. The key is the SHA-256 of the ID, the selector and
// the three lists, each told by its length and each string in it by its
// length, so no two questions share an input, and it is the same size
// whatever the selector and the lists are.
func treeDigestKey(refID, selector string, paths observer.Paths) string {
	h := sha256.New()
	var n [binary.MaxVarintLen64]byte
	length := func(l int) {
		h.Write(n[:binary.PutUvarint(n[:], uint64(l))])
	}
	text := func(s string) {
		length(len(s))
		h.Write([]byte(s))
	}
	text(refID)
	text(selector)
	for _, names := range [][]string{paths.Looked, paths.Listed, paths.Absent} {
		length(len(names))
		for _, p := range names {
			text(p)
		}
	}
	return string(h.Sum(nil))
}

// treeDigestCount counts the questions of observedTree.digest that a call
// asks and those it had to answer, for its log.
type treeDigestCount struct {
	asked, ran atomic.Int64
}

type treeDigestCountKey struct{}

// CountTreeDigests returns ctx with a count of the digests of observed
// directories asked for under it, and a function that reads the count: how many
// were asked and how many of those were not already answered.
func CountTreeDigests(ctx context.Context) (context.Context, func() (asked, ran int64)) {
	count := &treeDigestCount{}
	return context.WithValue(ctx, treeDigestCountKey{}, count), func() (int64, int64) {
		return count.asked.Load(), count.ran.Load()
	}
}

func (c *treeDigestCount) note(ran bool) {
	if c == nil {
		return
	}
	c.asked.Add(1)
	if ran {
		c.ran.Add(1)
	}
}

func treeDigestCountFrom(ctx context.Context) *treeDigestCount {
	count, _ := ctx.Value(treeDigestCountKey{}).(*treeDigestCount)
	return count
}
