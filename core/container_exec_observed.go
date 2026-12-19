package core

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"

	ctrdmount "github.com/containerd/containerd/v2/core/mount"
	containerdfs "github.com/containerd/continuity/fs"
	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/contenthash"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/dagger/dagger/engine/observer"
	"github.com/dagger/dagger/engine/slog"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/internal/buildkit/executor"
)

// An exec that mounts observed directories keeps with its result what it read
// of them (dagql's observed records). A later exec that differs only in those
// directories takes that result, without running, when what was read holds in
// its own.

// execObservation is what one exec observes. A nil one observes nothing.
type execObservation struct {
	// key is the exec's identity without the directories it observes, or ""
	// when no other exec can differ from it in only those.
	key    digest.Digest
	mounts []*observedExecMount
}

// observedExecMount is one observed mount of an exec.
type observedExecMount struct {
	target string
	source digest.Digest
	// observedTree is the mounted directory, which the run leaves as it is.
	observedTree
	// reads takes what the run reads of the mount.
	reads executor.Observation
}

// observedTree is the filesystem of an observed directory: the one at selector
// in ref.
type observedTree struct {
	ref      bkcache.ImmutableRef
	selector string
}

// execNotRun reports whether res is a container whose exec has yet to run.
func execNotRun(res dagql.AnyResult) bool {
	container, ok := dagql.UnwrapAs[*Container](res)
	if !ok || container.acquiredOutput.Load() != nil {
		return false
	}
	lazy := container.lazyOpForRouting()
	return lazy != nil && !container.containerPartComputed(context.Background(), lazy, ContainerPartExecMeta)
}

// observeExec returns what the exec running in ctx observes of its mounts, or
// nil if none of them is observed.
func observeExec(ctx context.Context, cache *dagql.Cache, inputMounts ContainerMounts) (*execObservation, error) {
	var o *execObservation
	for _, mnt := range inputMounts {
		if !mnt.observed() {
			continue
		}
		dir, ok := mnt.DirectorySource.Peek()
		if !ok || dir == nil {
			return nil, fmt.Errorf("observed mount %s has no directory", mnt.Target)
		}
		ref, ok := dir.Snapshot.Peek()
		if !ok {
			return nil, fmt.Errorf("observed mount %s has no snapshot", mnt.Target)
		}
		selector, _ := dir.Dir.Peek()
		if o == nil {
			o = &execObservation{}
		}
		o.mounts = append(o.mounts, &observedExecMount{
			target:       mnt.Target,
			source:       mnt.ObservedSource,
			observedTree: observedTree{ref: ref, selector: selector},
		})
	}
	if o == nil {
		return nil, nil
	}
	if call := dagql.CurrentCall(ctx); call != nil {
		key, err := cache.ObservedKey(call, observedChainLink, observedChainArg)
		if err != nil {
			slog.WarnContext(ctx, "exec has no observed key, so it reuses nothing and nothing reuses it", "error", err)
		}
		o.key = key
	}
	return o, nil
}

// observedChainLink reports whether an exec's observed key goes through call,
// one of the container operations made since the exec before it.
func observedChainLink(call *dagql.ResultCall) bool {
	return call.Kind == dagql.ResultCallKindField && call.Module == nil && call.Field != "withExec" &&
		call.Type != nil && call.Type.NamedType == "Container"
}

// observedChainArg names the argument of call that takes an observed directory.
func observedChainArg(call *dagql.ResultCall) string {
	if call.Field == "withMountedObservedDirectory" {
		return "source"
	}
	return ""
}

// readsOf is where the run records what it reads of the observed mount at
// target.
func (o *execObservation) readsOf(target string) *executor.Observation {
	if o == nil {
		return nil
	}
	for _, mnt := range o.mounts {
		if mnt.target == target {
			return &mnt.reads
		}
	}
	return nil
}

// reuse gives container the outputs of an earlier run whose record holds in
// the observed directories, if one does, and reports that. Whatever goes wrong
// leaves the exec to run.
func (o *execObservation) reuse(ctx context.Context, cache *dagql.Cache, container *Container) bool {
	if o == nil || o.key == "" {
		return false
	}
	for _, candidate := range cache.ObservedCandidates(ctx, o.key) {
		taken, err := o.take(ctx, cache, container, candidate)
		if err != nil {
			slog.WarnContext(ctx, "exec can't reuse an observed result", "result", candidate.ResultID, "error", err)
			continue
		}
		if taken {
			slog.DebugContext(ctx, "exec reuses an observed result", "result", candidate.ResultID)
			return true
		}
	}
	return false
}

// take gives container the candidate's outputs, if its record holds.
func (o *execObservation) take(ctx context.Context, cache *dagql.Cache, container *Container, candidate dagql.ObservedCandidate) (bool, error) {
	record, holds, err := o.check(ctx, candidate.Record)
	if err != nil || !holds {
		return false, err
	}
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return false, err
	}
	srv, err := CurrentDagqlServer(ctx)
	if err != nil {
		return false, err
	}
	res, ok, err := cache.LoadObserved(ctx, clientMetadata.SessionID, srv, candidate)
	if err != nil || !ok {
		return false, err
	}
	prior, ok := res.(dagql.ObjectResult[*Container])
	if !ok {
		return false, fmt.Errorf("observed result is a %T", res)
	}
	parts := []dagql.PartKey{ContainerPartFS, ContainerPartExecMeta}
	for _, mnt := range container.Mounts {
		if !mnt.unchangedByExec() && (mnt.DirectorySource != nil || mnt.FileSource != nil) {
			parts = append(parts, ContainerPartMount(mnt.Target))
		}
	}
	if err := copyContainerParts(ctx, cache, container, prior, parts); err != nil {
		return false, err
	}
	dagql.SetObservedRecord(ctx, record)
	return true, nil
}

// check reports whether what record's run read holds in this exec's observed
// directories, and returns the record as it is of them.
func (o *execObservation) check(ctx context.Context, record *dagql.ObservedRecord) (*dagql.ObservedRecord, bool, error) {
	if len(record.Reads) != len(o.mounts) {
		return nil, false, nil
	}
	out := &dagql.ObservedRecord{Key: o.key, Reads: slices.Clone(record.Reads)}
	for _, mnt := range o.mounts {
		i := slices.IndexFunc(out.Reads, func(reads dagql.ObservedReads) bool { return reads.Mount == mnt.target })
		if i < 0 || !out.Reads[i].Complete {
			return nil, false, nil
		}
		reads := &out.Reads[i]
		if reads.Source == mnt.source {
			continue
		}
		held, err := mnt.digest(ctx, observedPaths(*reads))
		if err != nil || held != reads.Digest {
			return nil, false, err
		}
		reads.Source = mnt.source
	}
	return out, true, nil
}

// observedPaths are the paths of reads.
func observedPaths(reads dagql.ObservedReads) observer.Paths {
	return observer.Paths{Looked: reads.Looked, Listed: reads.Listed, Absent: reads.Absent}
}

// record gives the exec's result what its run read of the observed
// directories, and nested, what a Dagger client in it read of those it was
// handed. unknown says that the run may have learned more than its record can
// hold. A run that failed, whose reads weren't all seen, that may have learned
// more, or with such a client that was handed a directory leaves a record that
// no lookup finds.
func (o *execObservation) record(ctx context.Context, container *Container, nested []dagql.ObservedReads, unknown bool) {
	if o == nil {
		if len(nested) > 0 || unknown {
			dagql.SetObservedRecord(ctx, &dagql.ObservedRecord{Also: nested, ReadsUnknown: unknown})
		}
		return
	}
	succeeded, err := execSucceeded(ctx, container)
	if err != nil {
		slog.WarnContext(ctx, "exec's reads are not recorded: no exit status", "error", err)
	}
	record := &dagql.ObservedRecord{Key: o.key}
	for _, mnt := range o.mounts {
		reads := dagql.ObservedReads{Mount: mnt.target, Source: mnt.source}
		if succeeded && mnt.reads.Complete {
			if err := mnt.fill(ctx, &reads); err != nil {
				slog.WarnContext(ctx, "exec's reads are not recorded", "mount", mnt.target, "error", err)
			}
		}
		if !reads.Complete {
			record.Key = ""
		}
		record.Reads = append(record.Reads, reads)
	}
	if len(nested) > 0 {
		record.Also, record.Key = nested, ""
	}
	if unknown {
		record.ReadsUnknown, record.Key = true, ""
	}
	dagql.SetObservedRecord(ctx, record)
}

// execSucceeded reports whether the process of container's exec exited with
// status 0, which an exec that expects any status doesn't say by succeeding.
func execSucceeded(ctx context.Context, container *Container) (bool, error) {
	if container.MetaSnapshot == nil {
		return false, ErrNoCommand
	}
	snapshot, ok := container.MetaSnapshot.Peek()
	if !ok || snapshot == nil {
		return false, ErrNoCommand
	}
	status, err := readMetaFile(ctx, snapshot, engineutil.MetaMountExitCodePath)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(status) == "0", nil
}

// fill completes reads with what the run read of the mount.
func (mnt *observedExecMount) fill(ctx context.Context, reads *dagql.ObservedReads) error {
	return mnt.onDisk(ctx, func(root, at string) error {
		paths, err := observer.Classify(root, at, observer.Reads{Looked: mnt.reads.Looked, Listed: mnt.reads.Listed})
		if err != nil {
			return err
		}
		held, err := mnt.digestIn(ctx, root, at, paths)
		if err != nil {
			return err
		}
		reads.Complete = true
		reads.Looked, reads.Listed, reads.Absent, reads.Digest = paths.Looked, paths.Listed, paths.Absent, held
		return nil
	})
}

// onDisk calls fn with the mounted directory as the run was given it: on disk
// at root, which is at the path at in its filesystem. A mount follows the
// symlinks on the way to the selected directory, and what is read of it is
// named by where they lead, so at is that and not the selector.
func (tree observedTree) onDisk(ctx context.Context, fn func(root, at string) error) error {
	return MountRef(ctx, tree.ref, func(dir string, _ *ctrdmount.Mount) error {
		root, err := containerdfs.RootPath(dir, tree.selector)
		if err != nil {
			return err
		}
		at, err := filepath.Rel(dir, root)
		if err != nil {
			return err
		}
		return fn(root, at)
	})
}

// digestIn is what paths hold in the directory (see onDisk).
func (tree observedTree) digestIn(ctx context.Context, root, at string, paths observer.Paths) (digest.Digest, error) {
	return observer.Digest(root, func(p string) (digest.Digest, error) {
		return contenthash.Checksum(ctx, tree.ref, path.Join("/", at, p), contenthash.ChecksumOpts{})
	}, paths)
}

// digest is what paths hold in the directory. The checks of a module ask the
// same of the same directories, so an answer is kept (see treeDigests).
func (tree observedTree) digest(ctx context.Context, paths observer.Paths) (digest.Digest, error) {
	if tree.ref == nil {
		return tree.digestOnDisk(ctx, paths)
	}
	held, ran, err := treeDigests.remembered(treeDigestKey(tree.ref.ID(), tree.selector, paths), func() (digest.Digest, error) {
		return tree.digestOnDisk(ctx, paths)
	})
	treeDigestCountFrom(ctx).note(ran)
	return held, err
}

// digestOnDisk is digest, read from the directory.
func (tree observedTree) digestOnDisk(ctx context.Context, paths observer.Paths) (held digest.Digest, err error) {
	err = tree.onDisk(ctx, func(root, at string) (err error) {
		held, err = tree.digestIn(ctx, root, at, paths)
		return err
	})
	return held, err
}
