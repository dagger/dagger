package snapshots

import (
	"context"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
)

// DownloadChainContent is m's download of desc's blob from provider, as a
// chain's fetch runs it once it has found the blob missing.
func DownloadChainContent(ctx context.Context, m SnapshotManager, desc ocispecs.Descriptor, provider content.Provider) error {
	_, err := m.(*snapshotManager).downloadChainContent(ctx, desc, provider, nil)
	return err
}

// PackWaiters returns how many imports wait on m's reads of the pack id, in
// the round that reads it and the one after, or 0 when none runs.
func PackWaiters(m SnapshotManager, id digest.Digest) int {
	ps := &m.(*snapshotManager).packs
	ps.mu.Lock()
	defer ps.mu.Unlock()
	q := ps.queues[id]
	if q == nil {
		return 0
	}
	n := 0
	if q.running != nil {
		n += q.running.refs
	}
	if q.filling != nil {
		n += q.filling.refs
	}
	return n
}

// JoinsPackRoundAfterItsLast reports whether a download of blob, a member of
// the pack id, joins a round when m's queue for the pack is as the end of a
// round leaves it: there, and with no round, until the goroutine that runs it
// takes the packs' lock to delete it. No goroutine runs the queue here.
func JoinsPackRoundAfterItsLast(ctx context.Context, m SnapshotManager, id digest.Digest, provider PackProvider, blob digest.Digest) bool {
	cm := m.(*snapshotManager)
	ps := &cm.packs
	ps.mu.Lock()
	if ps.queues == nil {
		ps.queues = map[digest.Digest]*packQueue{}
		ps.slots = make(chan struct{}, packReads)
	}
	ps.queues[id] = &packQueue{}
	ps.mu.Unlock()
	w := cm.joinPackRound(ctx, id, provider, blob, nil, nil)
	ps.mu.Lock()
	delete(ps.queues, id)
	ps.mu.Unlock()
	if w == nil {
		return false
	}
	w.round.cancel(nil)
	return true
}

// PackRoundReadsWhole reports whether m's round that reads the pack id has
// begun to read it whole, which it does once it has claimed its imports, even
// if it waits for a slot to open the pack.
func PackRoundReadsWhole(m SnapshotManager, id digest.Digest) bool {
	ps := &m.(*snapshotManager).packs
	ps.mu.Lock()
	defer ps.mu.Unlock()
	q := ps.queues[id]
	return q != nil && q.running != nil && q.running.whole
}

// ErrFetchAbandoned is the cause of a download or a pack's read that no import
// waits for anymore.
var ErrFetchAbandoned = errFetchAbandoned

// PackLeaseTTL is how long a pack read's lease lasts, and PackReads how
// many packs are read whole at once.
const (
	PackLeaseTTL = packLeaseTTL
	PackReads    = packReads
)

// LockManager takes m's own lock, as another holder of it would, and
// returns the function that releases it.
func LockManager(m SnapshotManager) (unlock func()) {
	cm := m.(*snapshotManager)
	cm.mu.Lock()
	return cm.mu.Unlock
}

// SetBeforeJoinPackFetch runs hook as each download of a packed blob looks
// for a read of its pack to join, until the returned restore.
func SetBeforeJoinPackFetch(hook func()) (restore func()) {
	old := beforeJoinPackFetch
	beforeJoinPackFetch = hook
	return func() { beforeJoinPackFetch = old }
}

// SetPackReadLimit bounds pack reads to limit until the returned restore.
func SetPackReadLimit(limit time.Duration) (restore func()) {
	old := packReadLimit
	packReadLimit = limit
	return func() { packReadLimit = old }
}
