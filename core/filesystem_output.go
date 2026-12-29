package core

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/dagger/dagger/dagql"
	bkcache "github.com/dagger/dagger/engine/snapshots"
)

// filesystemOutput guards typed publication. Publication writes under
// outputMu's write lock; reads share its read lock, so one reader does not
// refuse another on outputMu: a span reading its call's complete parts can
// overlap another reader of the same value. An unevaluated body's
// latch still admits one reader at a time. The body latch is retained after
// acquisition replaces Lazy so direct callers are excluded until their body
// returns; readers record it too, so it is atomic. OutputRev is process-local
// and is read only through PersistedOutputRevision.
type filesystemOutput struct {
	partHost        atomic.Pointer[dagql.PartHost]
	outputMu        sync.RWMutex
	acquiredOpen    sync.Mutex
	OutputRev       dagql.OutputRevision
	persistenceBody atomic.Pointer[LazyState]
}

// lazyEvalBody is a value's unevaluated lazy body as seen by lazyEvalFunc.
type lazyEvalBody struct {
	evaluated func() bool
	evaluate  func(context.Context) error
	// opens marks a body that opens the value's saved snapshot, which runs
	// none of the value's step.
	opens bool
}

// lazyEvalFunc is the LazyEvalFunc shared by Directory and File. kind names
// the type in errors. lazyLocked runs under outputMu and reports whether a
// transfer is pending and the value's lazy body, nil when it has none.
func (out *filesystemOutput) lazyEvalFunc(kind string, lazyLocked func() (pending bool, body *lazyEvalBody)) dagql.LazyEvalFunc {
	if host := out.partHost.Load(); host != nil && host.Managed() {
		return func(ctx context.Context) error { return host.Evaluate(ctx, "snapshot") }
	}
	out.outputMu.RLock()
	pending, body := lazyLocked()
	out.outputMu.RUnlock()
	if pending {
		return func(ctx context.Context) error {
			if host := out.partHost.Load(); host != nil {
				return host.Evaluate(ctx, "snapshot")
			}
			return fmt.Errorf("%w: %s.snapshot", dagql.ErrUnavailablePart, kind)
		}
	}
	if body == nil || body.evaluated() {
		return nil
	}
	return func(ctx context.Context) error {
		if host := out.partHost.Load(); host != nil {
			run := host.RunNative
			if body.opens {
				run = host.RunCopy
			}
			return run(ctx, dagql.LazyGroupWhole, []dagql.PartKey{"snapshot"}, body.evaluate)
		}
		return body.evaluate(ctx)
	}
}

// evaluateLazy validates output and reports completion under the winning body
// latch. Repeated or concurrent calls do not advance the output revision.
// published runs under outputMu and reports an unset accessor as an error.
// services are the value's bindings once evaluated: a body can take them from
// its source, as one reading a container's mount does, after publication, and
// the value's record names them, so they become dependencies of its result
// before the body's latch lets a persistence reader see the output.
func (out *filesystemOutput) evaluateLazy(ctx context.Context, state *LazyState, name string, run func(context.Context) error, published func() error, services func() ServiceBindings) error {
	return state.Evaluate(ctx, name, func(ctx context.Context) error {
		if run != nil {
			if err := run(ctx); err != nil {
				return err
			}
		}
		if err := func() error {
			out.outputMu.Lock()
			defer out.outputMu.Unlock()
			if err := published(); err != nil {
				return err
			}
			out.persistenceBody.Store(state)
			out.OutputRev++
			return nil
		}(); err != nil {
			return err
		}
		var deps []dagql.AnyResult
		for _, binding := range services() {
			deps = append(deps, binding.Service)
		}
		return out.partHost.Load().AddDependencies(ctx, deps)
	})
}

func (out *filesystemOutput) rememberBodyLocked(lazy any) {
	if provider, ok := lazy.(interface{ ContainerLazyState() *LazyState }); ok {
		out.persistenceBody.Store(provider.ContainerLazyState())
	}
}

// tryPersistenceLocked never waits for a body while holding a cache lock or
// outputMu: bodies may need both. The caller holds outputMu on entry, and
// unlock releases it.
func (out *filesystemOutput) tryPersistenceLocked(lazy any, unlock func()) (func(), error) {
	out.rememberBodyLocked(lazy)
	state := out.persistenceBody.Load()
	if lazy != nil && (state == nil || state.LazyMu == nil) {
		unlock()
		return nil, fmt.Errorf("encode filesystem output: missing lazy state for %T", lazy)
	}
	lockBody := state != nil && state.LazyMu != nil && !state.IsEvaluated()
	if lockBody {
		if !state.LazyMu.TryLock() {
			unlock()
			return nil, fmt.Errorf("%w: filesystem body in use", dagql.ErrPersistStateNotReady)
		}
	}
	return func() {
		if lockBody {
			state.LazyMu.Unlock()
		}
		unlock()
	}, nil
}

// Only ownership reads outside graph locks may wait. A body can publish through
// outputMu, so release it before waiting on that body's latch and read anew.
func (out *filesystemOutput) lockSnapshotOwnerRead(ctx context.Context, lazy func() any) (func(), error) {
	for {
		out.outputMu.RLock()
		op := lazy()
		out.rememberBodyLocked(op)
		state := out.persistenceBody.Load()
		if op != nil && (state == nil || state.LazyMu == nil) {
			out.outputMu.RUnlock()
			return nil, fmt.Errorf("filesystem ownership read: missing lazy state for %T", op)
		}
		if state == nil || state.LazyMu == nil || state.IsEvaluated() {
			return out.outputMu.RUnlock, nil
		}
		if state.LazyMu.TryLock() {
			return func() { state.LazyMu.Unlock(); out.outputMu.RUnlock() }, nil
		}
		out.outputMu.RUnlock()
		state.awaitUnlocked(ctx)
	}
}

func (file *File) ReadSnapshotOwner(ctx context.Context) (dagql.OutputRevision, []dagql.PersistedSnapshotRefLink, error) {
	unlock, err := file.lockSnapshotOwnerRead(ctx, func() any { return file.Lazy })
	if err != nil {
		return 0, nil, err
	}
	defer unlock()
	var links []dagql.PersistedSnapshotRefLink
	if id, ok := file.snapshotIdentityLocked(); ok {
		links = []dagql.PersistedSnapshotRefLink{{RefKey: id, Role: "snapshot"}}
	}
	return file.OutputRev, links, nil
}

func (dir *Directory) ReadSnapshotOwner(ctx context.Context) (dagql.OutputRevision, []dagql.PersistedSnapshotRefLink, error) {
	unlock, err := dir.lockSnapshotOwnerRead(ctx, func() any { return dir.Lazy })
	if err != nil {
		return 0, nil, err
	}
	defer unlock()
	var links []dagql.PersistedSnapshotRefLink
	if id, ok := dir.snapshotIdentityLocked(); ok {
		links = []dagql.PersistedSnapshotRefLink{{RefKey: id, Role: "snapshot"}}
	}
	return dir.OutputRev, links, nil
}

func (file *File) lockForPersistence() (func(), error) {
	if !file.outputMu.TryRLock() {
		return nil, fmt.Errorf("%w: File publication in use", dagql.ErrPersistStateNotReady)
	}
	return file.tryPersistenceLocked(file.Lazy, file.outputMu.RUnlock)
}

// lockForPublication is lockForPersistence for a part store, which writes the
// value: it excludes readers as well as writers.
func (file *File) lockForPublication() (func(), error) {
	if !file.outputMu.TryLock() {
		return nil, fmt.Errorf("%w: File publication in use", dagql.ErrPersistStateNotReady)
	}
	return file.tryPersistenceLocked(file.Lazy, file.outputMu.Unlock)
}

func (file *File) PersistedOutputRevision() (dagql.OutputRevision, error) {
	unlock, err := file.lockForPersistence()
	if err != nil {
		return 0, err
	}
	defer unlock()
	return file.OutputRev, nil
}

// SetPath publishes the path under the same guard used by persistence.
func (file *File) SetPath(value string) {
	file.outputMu.Lock()
	defer file.outputMu.Unlock()
	file.rememberBodyLocked(file.Lazy)
	file.File.setValue(value)
	file.OutputRev++
}

// SetSnapshot publishes an already owned reference; it performs no storage work.
func (file *File) SetSnapshot(value bkcache.ImmutableRef) {
	file.outputMu.Lock()
	defer file.outputMu.Unlock()
	file.rememberBodyLocked(file.Lazy)
	file.Snapshot.setValue(value)
	file.OutputRev++
}

// evaluateLazy validates output and reports completion under the winning body
// latch. Repeated or concurrent calls do not advance the output revision.
func (file *File) evaluateLazy(ctx context.Context, state *LazyState, name string, run func(context.Context) error) error {
	return file.filesystemOutput.evaluateLazy(ctx, state, name, run, func() error {
		if file.File == nil || file.Snapshot == nil {
			return fmt.Errorf("evaluate %s: missing File accessors", name)
		}
		if _, ok := file.File.Peek(); !ok {
			return fmt.Errorf("evaluate %s: File path is unset", name)
		}
		if _, ok := file.Snapshot.Peek(); !ok {
			return fmt.Errorf("evaluate %s: File snapshot is unset", name)
		}
		return nil
	}, func() ServiceBindings { return file.Services })
}

func (dir *Directory) lockForPersistence() (func(), error) {
	if !dir.outputMu.TryRLock() {
		return nil, fmt.Errorf("%w: Directory publication in use", dagql.ErrPersistStateNotReady)
	}
	return dir.tryPersistenceLocked(dir.Lazy, dir.outputMu.RUnlock)
}

// lockForPublication is lockForPersistence for a part store, which writes the
// value: it excludes readers as well as writers.
func (dir *Directory) lockForPublication() (func(), error) {
	if !dir.outputMu.TryLock() {
		return nil, fmt.Errorf("%w: Directory publication in use", dagql.ErrPersistStateNotReady)
	}
	return dir.tryPersistenceLocked(dir.Lazy, dir.outputMu.Unlock)
}

func (dir *Directory) PersistedOutputRevision() (dagql.OutputRevision, error) {
	unlock, err := dir.lockForPersistence()
	if err != nil {
		return 0, err
	}
	defer unlock()
	return dir.OutputRev, nil
}

// SetPath publishes the path under the same guard used by persistence.
func (dir *Directory) SetPath(value string) {
	dir.outputMu.Lock()
	defer dir.outputMu.Unlock()
	dir.rememberBodyLocked(dir.Lazy)
	dir.Dir.setValue(value)
	dir.OutputRev++
}

// SetSnapshot publishes an already owned reference; it performs no storage work.
func (dir *Directory) SetSnapshot(value bkcache.ImmutableRef) {
	dir.outputMu.Lock()
	defer dir.outputMu.Unlock()
	dir.rememberBodyLocked(dir.Lazy)
	dir.Snapshot.setValue(value)
	dir.OutputRev++
}

// evaluateLazy validates output and reports completion under the winning body
// latch. Repeated or concurrent calls do not advance the output revision.
func (dir *Directory) evaluateLazy(ctx context.Context, state *LazyState, name string, run func(context.Context) error) error {
	return dir.filesystemOutput.evaluateLazy(ctx, state, name, run, func() error {
		if dir.Dir == nil || dir.Snapshot == nil {
			return fmt.Errorf("evaluate %s: missing Directory accessors", name)
		}
		if _, ok := dir.Dir.Peek(); !ok {
			return fmt.Errorf("evaluate %s: Directory path is unset", name)
		}
		if _, ok := dir.Snapshot.Peek(); !ok {
			return fmt.Errorf("evaluate %s: Directory snapshot is unset", name)
		}
		return nil
	}, func() ServiceBindings { return dir.Services })
}

func (out *filesystemOutput) BindPartHost(host *dagql.PartHost) {
	out.partHost.CompareAndSwap(nil, host)
}

func (out *filesystemOutput) PartHostBinding() *dagql.PartHost { return out.partHost.Load() }

func (file *File) PersistedSnapshotRefLinksChecked() ([]dagql.PersistedSnapshotRefLink, error) {
	unlock, err := file.lockForPersistence()
	if err != nil {
		return nil, err
	}
	defer unlock()
	if id, ok := file.snapshotIdentityLocked(); ok {
		return []dagql.PersistedSnapshotRefLink{{RefKey: id, Role: "snapshot"}}, nil
	}
	return nil, nil
}
func (dir *Directory) PersistedSnapshotRefLinksChecked() ([]dagql.PersistedSnapshotRefLink, error) {
	unlock, err := dir.lockForPersistence()
	if err != nil {
		return nil, err
	}
	defer unlock()
	if id, ok := dir.snapshotIdentityLocked(); ok {
		return []dagql.PersistedSnapshotRefLink{{RefKey: id, Role: "snapshot"}}, nil
	}
	return nil, nil
}
