package daggercmd

import (
	"context"
	"sync"
)

// startGate lets jobs run at most limit at once, starting in rank order: a
// job takes a slot only once every lower rank has taken one or given up its
// turn. Jobs are free to call acquire in any order and at any time.
//
// Every rank must eventually call acquire or skip, or higher ranks wait
// forever. A job whose context is done gives up its turn, so jobs sharing a
// context, as one parallel run's jobs do, can't stall each other when that
// context is cancelled before some of them are called.
type startGate struct {
	mu      sync.Mutex
	limit   int
	running int
	// next is the lowest rank that hasn't taken or given up its turn.
	next int
	done []bool
	// waiters holds, for each rank waiting in acquire, the channel that
	// wakes it. Only the next rank is woken, and only when a slot is free,
	// so each change wakes at most one job.
	waiters []chan struct{}
}

func newStartGate(limit, ranks int) *startGate {
	return &startGate{limit: limit, done: make([]bool, ranks), waiters: make([]chan struct{}, ranks)}
}

// acquire waits for rank's turn and a free slot, and takes the slot. If ctx
// is done first, it gives up rank's turn and returns ctx's error.
func (g *startGate) acquire(ctx context.Context, rank int) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	for {
		if err := ctx.Err(); err != nil {
			g.finishTurn(rank)
			return err
		}
		if rank == g.next && g.running < g.limit {
			g.running++
			g.finishTurn(rank)
			return nil
		}
		wake := make(chan struct{})
		g.waiters[rank] = wake
		g.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-wake:
		}
		g.mu.Lock()
		g.waiters[rank] = nil
	}
}

// release gives back a slot taken by acquire.
func (g *startGate) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.running--
	g.wakeNext()
}

// skip gives up rank's turn without taking a slot.
func (g *startGate) skip(rank int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.finishTurn(rank)
}

func (g *startGate) finishTurn(rank int) {
	if g.done[rank] {
		return
	}
	g.done[rank] = true
	for g.next < len(g.done) && g.done[g.next] {
		g.next++
	}
	g.wakeNext()
}

// wakeNext wakes the next rank if it is waiting and a slot is free. A rank
// that isn't waiting yet checks for itself when it calls acquire.
func (g *startGate) wakeNext() {
	if g.running >= g.limit || g.next >= len(g.waiters) {
		return
	}
	if wake := g.waiters[g.next]; wake != nil {
		close(wake)
		g.waiters[g.next] = nil
	}
}
