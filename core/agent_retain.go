package core

import (
	"context"
	"sync"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/slog"
)

// agentLeafRetainer keeps an agent's latest committed conversation in the
// engine cache past the session that made it.
//
// A committed conversation is a dagql result, and resuming an agent loads its
// recipe: the loader asks the cache for the recipe's digest first, and a hit
// returns the value as it was committed, without loading any input. Session
// ownership ends with the session, so on its own the value would be collected
// then and every resume would replay the recipe. The retainer gives the latest
// commit the retention edge a persistable field's result has
// (dagql.Cache.RetainResult): an ordinary cache entry, pruned by the ordinary
// policies, and saved with the store when the engine stops. A miss, after a
// prune or on another engine, replays the recipe exactly as before.
//
// Only the latest commit holds the edge. It moves on every commit, so a
// superseded conversation is not pinned on its own; it stays while the leaf
// that descends from it does.
//
// It is write-behind, like the control publisher: commitLast only notes the
// commit, under the runtime's mutex, and a goroutine moves the edge and then
// finishes what the value refers to lazily (the workspace's tree, the skill
// directories), so that a later hit needs nothing evaluated that this session
// could still evaluate. Only the newest pending commit is handled. Session
// teardown drains it (close) before the session's cache ownership is released.
type agentLeafRetainer struct {
	ctx context.Context

	mu      sync.Mutex
	pending dagql.ObjectResult[*LLM]

	wake chan struct{}
	// quit is closed once to stop the worker; cancel ends an evaluation in
	// flight then, so teardown waits only for the edge.
	quit     chan struct{}
	quitOnce sync.Once
	cancel   context.CancelFunc
	done     chan struct{}

	// Worker state: the result the edge is on, and whether this retainer
	// created that edge. An edge that was already there belongs to whoever
	// made it (the session a resumed conversation came from, say) and is
	// left alone.
	held      dagql.ObjectResult[*LLM]
	heldID    uint64
	heldOwned bool
}

// newAgentLeafRetainer starts a retainer whose work runs under ctx, which
// must already be detached from the request that created the agent.
func newAgentLeafRetainer(ctx context.Context) *agentLeafRetainer {
	evalCtx, cancel := context.WithCancel(ctx)
	r := &agentLeafRetainer{
		ctx:    evalCtx,
		wake:   make(chan struct{}, 1),
		quit:   make(chan struct{}),
		cancel: cancel,
		done:   make(chan struct{}),
	}
	go r.run()
	return r
}

// enqueue notes the latest committed conversation. It never blocks: it is
// called with the runtime's mutex held.
func (r *agentLeafRetainer) enqueue(leaf dagql.ObjectResult[*LLM]) {
	if r == nil || leaf.Self() == nil {
		return
	}
	r.mu.Lock()
	r.pending = leaf
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *agentLeafRetainer) take() (dagql.ObjectResult[*LLM], bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	leaf := r.pending
	r.pending = dagql.ObjectResult[*LLM]{}
	return leaf, leaf.Self() != nil
}

func (r *agentLeafRetainer) run() {
	defer close(r.done)
	for {
		select {
		case <-r.wake:
			for {
				leaf, ok := r.take()
				if !ok {
					break
				}
				r.retain(leaf)
				r.materialize(leaf)
				r.save()
			}
		case <-r.quit:
			// The final commit's edge must be in place before the session
			// lets go of the value; what it refers to lazily is left as it
			// is, since nothing may hold teardown up.
			if leaf, ok := r.take(); ok {
				r.retain(leaf)
				r.save()
			}
			return
		}
	}
}

// retain moves the edge to leaf. Failures only cost the later hit.
func (r *agentLeafRetainer) retain(leaf dagql.ObjectResult[*LLM]) {
	// The edge outlives cancellation of whatever is being evaluated.
	ctx := context.WithoutCancel(r.ctx)
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return
	}
	release := func() {
		if r.held.Self() != nil && r.heldOwned {
			if _, err := cache.ReleaseRetention(ctx, r.held); err != nil {
				slog.Debug("agent: cannot release the superseded conversation", "error", err)
			}
		}
		r.held, r.heldID, r.heldOwned = dagql.ObjectResult[*LLM]{}, 0, false
	}
	id, err := cache.PersistedResultID(leaf)
	if err != nil || id == 0 || !conversationOutlivesItsClient(leaf.Self()) {
		// Not a cache-backed result, or one that is of no use to a later
		// session: there is nothing to keep, and resuming replays.
		release()
		return
	}
	if r.held.Self() != nil && r.heldID == id {
		return
	}
	created, err := cache.RetainResult(ctx, leaf)
	if err != nil {
		slog.Debug("agent: cannot retain the committed conversation", "error", err)
		return
	}
	release()
	r.held, r.heldID, r.heldOwned = leaf, id, created
}

// save asks the cache to save what it retains while the engine runs, where
// the engine does that (dagql.Cache.SaveRetained): a conversation kept that
// way is still found after the engine process dies. The cache saves behind
// this call, and again later if something the conversation refers to is
// still being evaluated.
func (r *agentLeafRetainer) save() {
	if r.held.Self() == nil {
		return
	}
	if cache, err := dagql.EngineCache(r.ctx); err == nil {
		cache.SaveRetained()
	}
}

// conversationOutlivesItsClient reports whether a later session can use the
// conversation as it is. One bound to a workspace that reads its content from
// the host of the client that loaded it cannot: the value names that client,
// which is gone with its session, while replaying the conversation's recipe
// in another session resolves that session's own workspace. Such a
// conversation is not kept, so resuming it replays, as it always did. A
// workspace that holds its own content, a Git ref or an in-engine directory
// with whatever was edited on top, is what a session's snapshot binds.
func conversationOutlivesItsClient(llm *LLM) bool {
	if llm == nil || llm.mcp == nil {
		return true
	}
	ws := llm.mcp.workspace.Self()
	return ws == nil || contentIdentifiableSource(ws.Source())
}

// materialize evaluates what the committed conversation refers to that this
// session can cheaply finish: the bound workspace's tree and the installed
// skill directories. Left lazy, a later session's hit on the conversation
// would evaluate them from their recipes, which may need what only this
// session has.
func (r *agentLeafRetainer) materialize(leaf dagql.ObjectResult[*LLM]) {
	llm := leaf.Self()
	if llm == nil || llm.mcp == nil || r.held.Self() == nil {
		// Nothing was kept: there is no later hit to prepare.
		return
	}
	var lazy []dagql.AnyResult
	if ws := llm.mcp.workspace.Self(); ws != nil {
		if root, ok := ws.SourceDirectory(); ok && root.Self() != nil {
			lazy = append(lazy, root)
		}
		if mounts, ok := ws.MountsDir(); ok && mounts.Self() != nil {
			lazy = append(lazy, mounts)
		}
	}
	for _, skills := range llm.mcp.skillDirs {
		if skills.Directory.Self() != nil {
			lazy = append(lazy, skills.Directory)
		}
	}
	if len(lazy) == 0 {
		return
	}
	cache, err := dagql.EngineCache(r.ctx)
	if err != nil {
		return
	}
	for _, res := range lazy {
		if r.ctx.Err() != nil {
			return
		}
		// One at a time: one that cannot be evaluated must not keep the
		// others lazy.
		if err := cache.Evaluate(r.ctx, res); err != nil && r.ctx.Err() == nil {
			slog.Debug("agent: cannot finish a value the committed conversation refers to", "error", err)
		}
	}
}

// agentRetainCloseGrace is how long close waits for the edge once its own
// context is done. Moving the edge is one short hold of the cache's graph
// lock, and whatever was being evaluated is cancelled, so a teardown that has
// already run out of time still leaves the conversation in the cache.
const agentRetainCloseGrace = 2 * time.Second

// close stops the worker after it has moved the edge to the last commit, and
// waits for that, bounded by ctx and then a short grace. Safe to call more
// than once.
func (r *agentLeafRetainer) close(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.quitOnce.Do(func() {
		close(r.quit)
		r.cancel()
	})
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
	}
	grace := time.NewTimer(agentRetainCloseGrace)
	defer grace.Stop()
	select {
	case <-r.done:
		return nil
	case <-grace.C:
		return context.Cause(ctx)
	}
}
