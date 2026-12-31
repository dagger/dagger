package core

import (
	"context"
	"fmt"

	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
)

// WorkspaceLookupLock is the lock that the lookups made under a context are pinned by.
type WorkspaceLookupLock struct {
	ctx   context.Context
	query *Query
	// Lock is nil if the workspace has none.
	Lock    *workspace.Lock
	Refresh bool
	// ReadOnly marks a lock with nowhere to write back to, such as the
	// committed lock of a remote Git workspace: its pins apply, but a lookup
	// it has no entry for resolves live without recording one.
	ReadOnly bool
	// Override marks a lock that the caller gave its lookups in place of that of the
	// client's workspace, so that they read nothing of the client's.
	Override bool
}

// Note notes on the work under ctx that it looked up what the client's lock can pin, and
// found value, or "" for nothing yet.
func (l *WorkspaceLookupLock) Note(ctx context.Context, operation string, inputs []any, value string) {
	if l == nil || l.Override || l.Refresh {
		return
	}
	NoteWorkspaceLookup(ctx, l.Lock, operation, inputs, value)
}

func (l *WorkspaceLookupLock) SetLookup(namespace, operation string, inputs []any, value string) error {
	if l == nil {
		return fmt.Errorf("workspace lock is required")
	}
	if l.ReadOnly {
		return fmt.Errorf("workspace lock is read-only")
	}
	if l.query != nil {
		if err := l.query.SetCurrentWorkspaceLookup(l.ctx, namespace, operation, inputs, value); err != nil {
			return err
		}
	}
	if err := l.Lock.SetLookup(namespace, operation, inputs, value); err != nil {
		return err
	}
	return nil
}

// GetOrSetLookup is the value that the lock has for a lookup by now, or value, recorded there,
// if it has none. Two lookups of the same that ran at once both get the value of the first.
func (l *WorkspaceLookupLock) GetOrSetLookup(namespace, operation string, inputs []any, value string) (string, error) {
	if l == nil {
		return "", fmt.Errorf("workspace lock is required")
	}
	if l.ReadOnly {
		return "", fmt.Errorf("workspace lock is read-only")
	}
	if l.query == nil {
		return l.Lock.GetOrSetLookup(namespace, operation, inputs, value)
	}
	value, err := l.query.GetOrSetCurrentWorkspaceLookup(l.ctx, namespace, operation, inputs, value)
	if err != nil {
		return "", err
	}
	// Lock is a copy of the lock that the session holds.
	return value, l.Lock.SetLookup(namespace, operation, inputs, value)
}

type workspaceLookupLockOverrideKey struct{}
type workspaceLookupLockDisabledKey struct{}
type workspaceLookupLockRefreshKey struct{}

// WithoutWorkspaceLookupLock resolves lookups made with ctx live: without
// reading or writing the workspace lock, and without reusing the session's
// listing of a git remote.
func WithoutWorkspaceLookupLock(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, workspaceLookupLockDisabledKey{}, true)
	ctx = ContextWithLiveGitRemote(ctx)
	return dagql.WithPerClientCacheScope(ctx)
}

// WorkspaceLookupLockDisabled reports whether ctx is of WithoutWorkspaceLookupLock.
func WorkspaceLookupLockDisabled(ctx context.Context) bool {
	disabled, _ := ctx.Value(workspaceLookupLockDisabledKey{}).(bool)
	return disabled
}

// WithWorkspaceLookupLockRefresh has the lookups made with ctx ignore the pins of the lock,
// and record none: the caller writes the lock itself.
func WithWorkspaceLookupLockRefresh(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, workspaceLookupLockRefreshKey{}, true)
	return dagql.WithPerClientCacheScope(ctx)
}

func workspaceLookupLockRefresh(ctx context.Context) bool {
	refresh, _ := ctx.Value(workspaceLookupLockRefreshKey{}).(bool)
	return refresh
}

// WithWorkspaceLookupLockOverride has the lookups made with ctx read lock, and record in it,
// in place of the lock of the client's workspace.
func WithWorkspaceLookupLockOverride(ctx context.Context, lock *workspace.Lock) context.Context {
	ctx = context.WithValue(ctx, workspaceLookupLockOverrideKey{}, lock)
	ctx = ContextWithVanityURLLookupLock(ctx, lock)
	return dagql.WithPerClientCacheScope(ctx)
}

// LoadWorkspaceLookupLock is the lock that the lookups made with ctx are pinned by.
func LoadWorkspaceLookupLock(ctx context.Context, query *Query) (*WorkspaceLookupLock, error) {
	if lock, ok := ctx.Value(workspaceLookupLockOverrideKey{}).(*workspace.Lock); ok && lock != nil {
		return &WorkspaceLookupLock{
			Lock:     lock,
			Refresh:  workspaceLookupLockRefresh(ctx),
			Override: true,
		}, nil
	}

	lock, ok, err := query.CurrentWorkspaceLock(ctx, true)
	if err != nil {
		return nil, err
	}
	if ok {
		return &WorkspaceLookupLock{
			ctx:     ctx,
			query:   query,
			Lock:    lock,
			Refresh: workspaceLookupLockRefresh(ctx),
		}, nil
	}

	// Without a writable binding, a remote workspace's committed lock still
	// pins its lookups.
	lock, ok, err = query.CurrentWorkspaceLock(ctx, false)
	if err != nil {
		return nil, err
	}
	if !ok {
		lock = nil
	}
	return &WorkspaceLookupLock{
		Lock:     lock,
		Refresh:  workspaceLookupLockRefresh(ctx),
		ReadOnly: true,
	}, nil
}
