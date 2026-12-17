package core

import (
	"context"
	"os"
	"sync/atomic"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/slog"
)

// scopedResultRelease says whether the engine releases what a piece of work
// held in the dagql cache when that work is done, rather than when its
// session ends: a module function call's client when it is reclaimed, an
// agent's step when its conversation is committed. Each claims under an
// owner scope of its own (dagql.WithOwnerScope). _DAGGER_NO_SCOPED_RELEASE
// turns it off, as the engine's debug server can for work started
// afterwards, only to measure one engine both ways.
var scopedResultRelease = func() *atomic.Bool {
	enabled := &atomic.Bool{}
	enabled.Store(os.Getenv("_DAGGER_NO_SCOPED_RELEASE") == "")
	return enabled
}()

// ScopedResultRelease reports whether scoped result release is on.
func ScopedResultRelease() bool {
	return scopedResultRelease.Load()
}

// SetScopedResultRelease turns scoped result release on or off for the work
// started from now on, and returns what it was.
func SetScopedResultRelease(enabled bool) bool {
	return scopedResultRelease.Swap(enabled)
}

// conversationDetach says whether an agent's committed conversation lets go
// of the conversations it came from (AgentRuntime.holdCommitted). It needs
// scoped result release. _DAGGER_NO_CONVERSATION_DETACH turns it off, as the
// engine's debug server can for the commits made afterwards, only to measure
// one engine both ways.
var conversationDetach = func() *atomic.Bool {
	enabled := &atomic.Bool{}
	enabled.Store(os.Getenv("_DAGGER_NO_CONVERSATION_DETACH") == "")
	return enabled
}()

// ConversationDetach reports whether a committed conversation lets go of the
// conversations it came from.
func ConversationDetach() bool {
	return conversationDetach.Load()
}

// SetConversationDetach turns ConversationDetach on or off for the commits
// made from now on, and returns what it was.
func SetConversationDetach(enabled bool) bool {
	return conversationDetach.Swap(enabled)
}

// pinOwnerScope keeps the owner scope ctx claims under from being released
// while work detached from ctx runs (dagql.Cache.PinOwnerScope): a service,
// an agent's loop. The returned function unpins.
func pinOwnerScope(ctx context.Context) (unpin func()) {
	if dagql.CurrentOwnerScope(ctx) == "" {
		return func() {}
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return func() {}
	}
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return func() {}
	}
	return cache.PinOwnerScope(ctx, md.SessionID)
}

// releaseOwnerScope releases what was claimed under scope in ctx's session.
func releaseOwnerScope(ctx context.Context, scope string) {
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return
	}
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return
	}
	if err := cache.ReleaseOwnerScope(ctx, md.SessionID, scope); err != nil {
		slog.Warn("error releasing cache results", "scope", scope, "error", err)
	}
}
