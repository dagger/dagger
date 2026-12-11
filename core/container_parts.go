package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	bkcache "github.com/dagger/dagger/engine/snapshots"
	"golang.org/x/sync/errgroup"

	"github.com/dagger/dagger/dagql"
)

// Container part keys: one separately evaluable piece of a container.
// The metadata part covers every plain field (Config, Platform, the
// mount list shape, Ports, Annotations, Secrets, Sockets, Services,
// VolatileEnv, EnabledGPUs, ImageRef, DefaultTerminalCmd,
// SystemEnvNames, DefaultArgs); the snapshot parts are the accessors.
const (
	ContainerPartMetadata dagql.PartKey = "metadata"
	ContainerPartFS       dagql.PartKey = "fs"
	ContainerPartExecMeta dagql.PartKey = "execMeta"
)

const containerPartMountPrefix = "mount:"

// ContainerPartMount is the part of the mount source at the given target
// path. Mount parts are keyed by target, not index: targets are unique
// within a mount list (ContainerMounts.With) and survive add, remove,
// and replace.
func ContainerPartMount(target string) dagql.PartKey {
	return dagql.PartKey(containerPartMountPrefix + target)
}

// Container evaluation-group keys. Delegation groups are named by the
// part they fill, so demanding one part never forces another; the keys
// below name the remaining group shapes.
const (
	// ContainerLazyGroupMetadata fills the metadata part.
	ContainerLazyGroupMetadata dagql.LazyGroupKey = "metadata"
	// ContainerLazyGroupExecOutputs is the exec's joint group: running
	// the process fills fs, execMeta, and every writable mount part at
	// once.
	ContainerLazyGroupExecOutputs dagql.LazyGroupKey = "execOutputs"
	// ContainerLazyGroupWrite fills the snapshot parts produced by a
	// non-exec writer; which parts it covers is decided by the op's
	// ContainerLazyGroups from settled metadata.
	ContainerLazyGroupWrite dagql.LazyGroupKey = "write"
)

// containerDelegationGroup names the delegation group that fills one
// snapshot part by copying it from the parent.
func containerDelegationGroup(part dagql.PartKey) dagql.LazyGroupKey {
	return dagql.LazyGroupKey(part)
}

// containerGroupCopies reports whether group only copies what the container
// has from elsewhere: a delegation group, named by the snapshot part it fills,
// copies the parent's, and an opening group loads a saved one. Neither runs
// any of the op's step, and neither writes more than its own part.
func containerGroupCopies(group dagql.LazyGroupKey) bool {
	switch group {
	case containerDelegationGroup(ContainerPartFS), containerDelegationGroup(ContainerPartExecMeta):
		return true
	default:
		return strings.HasPrefix(string(group), containerPartMountPrefix) || strings.HasPrefix(string(group), containerStoredOpenPrefix)
	}
}

// containerSnapshotWriter marks the refined ops whose step writes snapshot
// parts (template B). The metadata group of one follows from the parent's
// metadata and the op, so it runs none of the step. The step of any other
// refined op is its metadata group: its snapshot parts are all the parent's.
type containerSnapshotWriter interface{ writesSnapshotParts() }

var (
	_ containerSnapshotWriter = (*ContainerExecLazy)(nil)
	_ containerSnapshotWriter = (*ContainerWithRootFSLazy)(nil)
	_ containerSnapshotWriter = (*ContainerFromImageRefLazy)(nil)
	_ containerSnapshotWriter = (*ContainerWithMountedDirectoryLazy)(nil)
	_ containerSnapshotWriter = (*ContainerWithMountedFileLazy)(nil)
	_ containerSnapshotWriter = (*ContainerWithMountedPathDockerfileCompatLazy)(nil)
	_ containerSnapshotWriter = (*ContainerWithDirectoryLazy)(nil)
	_ containerSnapshotWriter = (*ContainerWithFileLazy)(nil)
	_ containerSnapshotWriter = (*ContainerWithoutPathLazy)(nil)
	_ containerSnapshotWriter = (*ContainerWithSymlinkLazy)(nil)
)

func (*ContainerExecLazy) writesSnapshotParts()                            {}
func (*ContainerWithRootFSLazy) writesSnapshotParts()                      {}
func (*ContainerFromImageRefLazy) writesSnapshotParts()                    {}
func (*ContainerWithMountedDirectoryLazy) writesSnapshotParts()            {}
func (*ContainerWithMountedFileLazy) writesSnapshotParts()                 {}
func (*ContainerWithMountedPathDockerfileCompatLazy) writesSnapshotParts() {}
func (*ContainerWithDirectoryLazy) writesSnapshotParts()                   {}
func (*ContainerWithFileLazy) writesSnapshotParts()                        {}
func (*ContainerWithoutPathLazy) writesSnapshotParts()                     {}
func (*ContainerWithSymlinkLazy) writesSnapshotParts()                     {}

// containerGroupRunsStep reports whether group runs any of an op's step, given
// whether that step writes snapshot parts.
func containerGroupRunsStep(writes bool, group dagql.LazyGroupKey) bool {
	if group == ContainerLazyGroupMetadata {
		return !writes
	}
	return !containerGroupCopies(group)
}

// LazyContainerParts is implemented by refined container lazy ops.
// Unrefined ops implement only Lazy[*Container] and keep whole-result
// behavior byte-for-byte.
type LazyContainerParts interface {
	Lazy[*Container]

	// ContainerLazyParent returns the result whose snapshot parts are
	// copied by this op's delegation groups.
	ContainerLazyParent() dagql.ObjectResult[*Container]

	// ContainerLazyGroups maps parts to the groups that fill them, in
	// evaluation order; nil parts means every group of the op, metadata
	// first. The owning result's metadata part is already settled when
	// this is called with nil or positional (mount) parts.
	ContainerLazyGroups(ctx context.Context, ctr *Container, parts []dagql.PartKey) ([]dagql.LazyGroupKey, error)

	// EvaluateContainerGroup runs one group's body against ctr. It must
	// write only the parts of that group and is idempotent per group
	// (LazyState.EvaluateGroup's per-group run-once latch).
	EvaluateContainerGroup(ctx context.Context, ctr *Container, group dagql.LazyGroupKey) error

	// ContainerLazyState exposes the op's per-group latch state for
	// consumption checks. Provided by the embedded LazyState.
	ContainerLazyState() *LazyState
}

var _ dagql.HasLazyEvaluationParts = (*Container)(nil)

// The refined (template A) container ops. An op missing from this list
// is unrefined and keeps whole-result evaluation.
var (
	_ LazyContainerParts = (*ContainerWithEntrypointLazy)(nil)
	_ LazyContainerParts = (*ContainerWithoutEntrypointLazy)(nil)
	_ LazyContainerParts = (*ContainerWithDefaultArgsLazy)(nil)
	_ LazyContainerParts = (*ContainerWithoutDefaultArgsLazy)(nil)
	_ LazyContainerParts = (*ContainerWithUserLazy)(nil)
	_ LazyContainerParts = (*ContainerWithoutUserLazy)(nil)
	_ LazyContainerParts = (*ContainerWithWorkdirLazy)(nil)
	_ LazyContainerParts = (*ContainerWithoutWorkdirLazy)(nil)
	_ LazyContainerParts = (*ContainerWithEnvVariableLazy)(nil)
	_ LazyContainerParts = (*ContainerWithEnvFileVariablesLazy)(nil)
	_ LazyContainerParts = (*ContainerWithSystemEnvVariableLazy)(nil)
	_ LazyContainerParts = (*ContainerWithVolatileVariableLazy)(nil)
	_ LazyContainerParts = (*ContainerWithoutEnvVariableLazy)(nil)
	_ LazyContainerParts = (*ContainerWithoutVolatileVariableLazy)(nil)
	_ LazyContainerParts = (*ContainerWithLabelLazy)(nil)
	_ LazyContainerParts = (*ContainerWithoutLabelLazy)(nil)
	_ LazyContainerParts = (*ContainerWithImageConfigMetadataLazy)(nil)
	_ LazyContainerParts = (*ContainerWithHealthcheckLazy)(nil)
	_ LazyContainerParts = (*ContainerWithoutHealthcheckLazy)(nil)
	_ LazyContainerParts = (*ContainerSetGPUsLazy)(nil)
	_ LazyContainerParts = (*ContainerWithAnnotationLazy)(nil)
	_ LazyContainerParts = (*ContainerWithoutAnnotationLazy)(nil)
	_ LazyContainerParts = (*ContainerWithSecretVariableLazy)(nil)
	_ LazyContainerParts = (*ContainerWithoutSecretVariableLazy)(nil)
	_ LazyContainerParts = (*ContainerWithServiceBindingLazy)(nil)
	_ LazyContainerParts = (*ContainerWithExposedPortLazy)(nil)
	_ LazyContainerParts = (*ContainerWithoutExposedPortLazy)(nil)
	_ LazyContainerParts = (*ContainerWithExposedUnixSocketLazy)(nil)
	_ LazyContainerParts = (*ContainerWithDefaultTerminalCmdLazy)(nil)
	_ LazyContainerParts = (*ContainerVolatileExecCacheHitLazy)(nil)
	_ LazyContainerParts = (*ContainerWithMountedCacheLazy)(nil)
	_ LazyContainerParts = (*ContainerWithMountedTempLazy)(nil)
	_ LazyContainerParts = (*ContainerWithMountedVolumeLazy)(nil)
	_ LazyContainerParts = (*ContainerWithMountedFilesLazy)(nil)
	_ LazyContainerParts = (*ContainerWithMountedSecretLazy)(nil)
	_ LazyContainerParts = (*ContainerWithoutMountLazy)(nil)
	_ LazyContainerParts = (*ContainerWithUnixSocketLazy)(nil)
	_ LazyContainerParts = (*ContainerWithoutUnixSocketLazy)(nil)

	// Template B (snapshot writers): the exec's joint output group and
	// the static rootfs and image writers.
	_ LazyContainerParts = (*ContainerExecLazy)(nil)
	_ LazyContainerParts = (*ContainerWithRootFSLazy)(nil)
	_ LazyContainerParts = (*ContainerFromImageRefLazy)(nil)
	_ LazyContainerParts = (*ContainerWithMountedDirectoryLazy)(nil)
	_ LazyContainerParts = (*ContainerWithMountedFileLazy)(nil)
	_ LazyContainerParts = (*ContainerWithMountedPathDockerfileCompatLazy)(nil)
	_ LazyContainerParts = (*ContainerWithDirectoryLazy)(nil)
	_ LazyContainerParts = (*ContainerWithFileLazy)(nil)
	_ LazyContainerParts = (*ContainerWithoutPathLazy)(nil)
	_ LazyContainerParts = (*ContainerWithSymlinkLazy)(nil)
)

func (lazy *ContainerWithEntrypointLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithoutEntrypointLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithDefaultArgsLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithoutDefaultArgsLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithUserLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithoutUserLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithWorkdirLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithoutWorkdirLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithEnvVariableLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithEnvFileVariablesLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithSystemEnvVariableLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithVolatileVariableLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithoutEnvVariableLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithoutVolatileVariableLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithLabelLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithoutLabelLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithImageConfigMetadataLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithHealthcheckLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithoutHealthcheckLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerSetGPUsLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithAnnotationLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithoutAnnotationLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithSecretVariableLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithoutSecretVariableLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithServiceBindingLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithExposedPortLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithoutExposedPortLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithExposedUnixSocketLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithDefaultTerminalCmdLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerVolatileExecCacheHitLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithMountedCacheLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithMountedTempLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithMountedVolumeLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithMountedFilesLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithMountedSecretLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithoutMountLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithUnixSocketLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithoutUnixSocketLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerExecLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	if lazy == nil || lazy.State == nil {
		return dagql.ObjectResult[*Container]{}
	}
	return lazy.State.Parent
}

func (lazy *ContainerWithRootFSLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerFromImageRefLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithMountedDirectoryLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithMountedFileLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithMountedPathDockerfileCompatLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithDirectoryLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithFileLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithoutPathLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

func (lazy *ContainerWithSymlinkLazy) ContainerLazyParent() dagql.ObjectResult[*Container] {
	return lazy.Parent
}

// lazyOpForRouting reads the current Lazy op under lazyOpMu. One rule
// covers every access: after construction, the op pointer is only ever
// read under lazyOpMu, each a short hold with no body ever
// under it. (Construction-time sets - schema shells, WithExec, persisted
// decode - precede publication and therefore any concurrent access.)
// A present operation can be evaluated. Completion comes from its state;
// the cache independently routes any pending bookkeeping.
func (container *Container) lazyOpForRouting() Lazy[*Container] {
	container.lazyOpMu.Lock()
	defer container.lazyOpMu.Unlock()
	return container.Lazy
}

// ResolveLazyEvalGroups implements dagql.HasLazyEvaluationParts. An
// unrefined op maps every part to the whole-result group, which is
// today's behavior byte-for-byte; a refined op settles its own metadata
// part first (the only self-demand anywhere: it runs before any
// requested group's body starts, so bodies read plain fields directly
// and never demand sibling groups) and then delegates the mapping to
// the op.
func (container *Container) ResolveLazyEvalGroups(ctx context.Context, self dagql.AnyResult, parts []dagql.PartKey) ([]dagql.LazyGroupKey, error) {
	if container != nil && container.acquiredOutput.Load() != nil {
		return container.resolveTransferParts(parts)
	}
	if container == nil {
		return nil, nil
	}
	lazy := container.lazyOpForRouting()
	if lazy == nil {
		return nil, nil
	}
	op, ok := lazy.(LazyContainerParts)
	if !ok {
		return []dagql.LazyGroupKey{dagql.LazyGroupWhole}, nil
	}

	metadataOnly := parts != nil
	for _, part := range parts {
		if part != ContainerPartMetadata {
			metadataOnly = false
			break
		}
	}
	if !metadataOnly {
		cache, err := dagql.EngineCache(ctx)
		if err != nil {
			return nil, err
		}
		if err := cache.EvaluateParts(ctx, self, ContainerPartMetadata); err != nil {
			return nil, err
		}
	}
	return op.ContainerLazyGroups(ctx, container, parts)
}

// LazyEvalFuncForGroup implements dagql.HasLazyEvaluationParts.
func (container *Container) LazyEvalFuncForGroup(group dagql.LazyGroupKey) dagql.LazyEvalFunc {
	if container == nil {
		return nil
	}
	lazy := container.lazyOpForRouting()
	if lazy == nil {
		return nil
	}
	op, ok := lazy.(LazyContainerParts)
	if !ok {
		if group == dagql.LazyGroupWhole {
			return container.LazyEvalFunc()
		}
		return nil
	}
	if group == dagql.LazyGroupWhole {
		// A refined op's work lives entirely in its named groups.
		return nil
	}
	if op.ContainerLazyState().GroupConsumed(group) {
		return nil
	}
	return func(ctx context.Context) error {
		return container.runLazyGroup(ctx, op, group)
	}
}

// runLazyGroup evaluates one group through native admission. The operation
// stays attached; body and bookkeeping completion remain separate.
func (container *Container) runLazyGroup(ctx context.Context, op LazyContainerParts, group dagql.LazyGroupKey) error {
	if host := container.partHost.Load(); host != nil {
		if !host.Admitted(ctx) {
			if group == ContainerLazyGroupMetadata {
				return host.Evaluate(ctx, ContainerPartMetadata)
			}
			if err := host.Evaluate(ctx, ContainerPartMetadata); err != nil {
				return err
			}
		}
		parts, err := container.nativeGroupParts(ctx, op, group)
		if err != nil {
			return err
		}
		container.dependOnPartServicesOf(host, op)
		recipe := op
		if restore, ok := op.(*ContainerRestoreLazy); ok {
			recipe = restore.recipe
		}
		_, writes := recipe.(containerSnapshotWriter)
		run := host.RunNative
		switch {
		case !containerGroupRunsStep(writes, group):
			run = host.RunCopy
		case host.Admitted(ctx):
			// Before the gate takes the step, so that the entry can still
			// take a run while its parent runs.
			if parent := containerStepCopiesFrom(recipe); parent != nil {
				if err := host.SettleStepInput(ctx, parent); err != nil {
					return err
				}
			}
		}
		return run(ctx, group, parts, func(ctx context.Context) error { return container.runLazyGroupAdmitted(ctx, op, group) })
	}
	return container.runLazyGroupAdmitted(ctx, op, group)
}

// containerStepCopiesFrom is the parent that op's step copies parts from
// without evaluating it, or nil. A step that can differ has that parent run, or
// take a run, before it runs (dagql.PartHost.SettleStepInput): a container
// whose step has run stands on one filesystem and one environment from then
// on. A withExec evaluates what its command runs on itself.
func containerStepCopiesFrom(op LazyContainerParts) dagql.AnyResult {
	if _, exec := op.(*ContainerExecLazy); exec {
		return nil
	}
	if parent := op.ContainerLazyParent(); parent.Self() != nil {
		return parent
	}
	return nil
}

func (container *Container) runLazyGroupAdmitted(ctx context.Context, op LazyContainerParts, group dagql.LazyGroupKey) error {
	if err := op.EvaluateContainerGroup(ctx, container, group); err != nil {
		return err
	}
	// Keep the sweep inside the attempt callback. It must finish before the
	// cache retires the attempt and decides whether its resume span is partial.
	if err := container.consumeFinalParentDelegations(ctx, op); err != nil {
		return err
	}
	_, err := container.lazyGroupsEvaluated(ctx, op)
	return err
}

// consumeFinalParentDelegations copies every remaining delegated snapshot
// part whose parent part is already final. These copies start no parent work:
// an unrefined pending parent is never final, and a refined parent is final
// for a part only after the group that fills that part has completed.
func (container *Container) consumeFinalParentDelegations(ctx context.Context, op LazyContainerParts) error {
	parent := op.ContainerLazyParent()
	parentCtr := parent.Self()
	if parentCtr == nil {
		return nil
	}

	state := op.ContainerLazyState()
	for _, part := range containerSnapshotParts(container) {
		delegation := containerDelegationGroup(part)
		// Delegation groups are exactly the snapshot groups whose key is the
		// part key. LazyOperation groups such as execOutputs and write never match.
		groups, err := op.ContainerLazyGroups(ctx, container, []dagql.PartKey{part})
		if err != nil {
			return err
		}
		if len(groups) != 1 || groups[0] != delegation || state.GroupConsumed(delegation) {
			continue
		}

		final, err := containerParentPartFinal(ctx, parentCtr, part)
		if err != nil {
			return err
		}
		if !final {
			continue
		}
		if err := op.EvaluateContainerGroup(ctx, container, delegation); err != nil {
			return err
		}
		// The part is filled by this body, not by its own group's.
		dagql.PartTaskFromContext(ctx).AlsoFilled(part)
	}
	return nil
}

func containerParentPartFinal(ctx context.Context, parent *Container, part dagql.PartKey) (bool, error) {
	if parent.acquiredOutput.Load() != nil {
		// Only captured metadata and explicitly absent parts are final. A
		// delegation sweep must never demand a pending foreign snapshot.
		_, err := parent.resolveTransferParts([]dagql.PartKey{part})
		return err == nil, nil
	}
	lazy := parent.lazyOpForRouting()
	if lazy == nil || lazy.IsEvaluated() {
		return true, nil
	}
	parentOp, ok := lazy.(LazyContainerParts)
	if !ok {
		return false, nil
	}
	// Every refined mapping reads settled metadata. Do not inspect a parent's
	// part mapping until its metadata group is final.
	if !parentOp.ContainerLazyState().GroupConsumed(ContainerLazyGroupMetadata) {
		return false, nil
	}
	groups, err := parentOp.ContainerLazyGroups(ctx, parent, []dagql.PartKey{part})
	if err != nil {
		return false, err
	}
	if len(groups) != 1 {
		return false, nil
	}
	return parentOp.ContainerLazyState().GroupConsumed(groups[0]), nil
}

// lazyGroupsEvaluated checks the complete mapping only after metadata is final.
// The operation stays attached after every group has completed.
func (container *Container) lazyGroupsEvaluated(ctx context.Context, op LazyContainerParts) (bool, error) {
	state := op.ContainerLazyState()
	if !state.GroupConsumed(ContainerLazyGroupMetadata) {
		return false, nil
	}
	groups, err := op.ContainerLazyGroups(ctx, container, nil)
	if err != nil {
		return false, err
	}
	state.LazyMu.Lock()
	defer state.LazyMu.Unlock()
	for _, group := range groups {
		if !state.groupConsumedLocked(group) {
			return false, nil
		}
	}
	return true, nil
}

// evaluatePartsDirect is the direct object-side narrow force: settle
// metadata, then run only the groups filling the given parts. For an
// unrefined op it degenerates to full evaluation, exactly like the
// cache-side EvaluateParts. Used by internal reads that hold the
// container value but not its attached result (metaFileContents).
func (container *Container) evaluatePartsDirect(ctx context.Context, parts ...dagql.PartKey) error {
	if host := container.partHost.Load(); host != nil && !host.Admitted(ctx) {
		return host.Evaluate(ctx, parts...)
	}
	if container.acquiredOutput.Load() != nil {
		_, err := container.resolveTransferParts(parts)
		return err
	}
	lazy := container.lazyOpForRouting()
	if lazy == nil {
		return nil
	}
	op, ok := lazy.(LazyContainerParts)
	if !ok {
		return container.Evaluate(ctx)
	}
	if err := container.runLazyGroup(ctx, op, ContainerLazyGroupMetadata); err != nil {
		return err
	}
	groups, err := op.ContainerLazyGroups(ctx, container, parts)
	if err != nil {
		return err
	}
	for _, group := range groups {
		if group == ContainerLazyGroupMetadata {
			continue
		}
		if err := container.runLazyGroup(ctx, op, group); err != nil {
			return err
		}
	}
	return nil
}

// evaluateAllLazyGroups is the direct object-side whole-op path for a
// refined op: run the remaining groups sequentially, metadata group
// first, each under its own per-group latch. It never holds two group
// mutexes at once.
func (container *Container) evaluateAllLazyGroups(ctx context.Context, op LazyContainerParts) error {
	if err := container.runLazyGroup(ctx, op, ContainerLazyGroupMetadata); err != nil {
		return err
	}
	groups, err := op.ContainerLazyGroups(ctx, container, nil)
	if err != nil {
		return err
	}
	for _, group := range groups {
		if group == ContainerLazyGroupMetadata {
			continue
		}
		if err := container.runLazyGroup(ctx, op, group); err != nil {
			return err
		}
	}
	return nil
}

// RunParts are the parts an exec over the container mounts, from its settled
// metadata: its rootfs and every directory or file mount. Its own exec
// metadata is not among them.
func (container *Container) RunParts() []dagql.PartKey {
	parts := []dagql.PartKey{ContainerPartFS}
	for i := range container.Mounts {
		mnt := &container.Mounts[i]
		if mnt.DirectorySource != nil || mnt.FileSource != nil {
			parts = append(parts, ContainerPartMount(mnt.Target))
		}
	}
	return parts
}

// containerSnapshotParts enumerates the snapshot parts of a container
// from its settled metadata: the rootfs, the exec metadata, and every
// directory- or file-backed mount, keyed by target. Cache, volume, and
// tmpfs mounts have no snapshot part: their state is the mount list
// shape plus dependency results.
func containerSnapshotParts(ctr *Container) []dagql.PartKey {
	parts := []dagql.PartKey{ContainerPartFS, ContainerPartExecMeta}
	for i := range ctr.Mounts {
		mnt := &ctr.Mounts[i]
		if mnt.DirectorySource != nil || mnt.FileSource != nil {
			parts = append(parts, ContainerPartMount(mnt.Target))
		}
	}
	return parts
}

// templateAContainerGroups is the group mapping shared by every
// metadata-only mutation: the metadata part maps to the metadata group
// and every snapshot part to its own delegation group.
func templateAContainerGroups(ctr *Container, parts []dagql.PartKey) ([]dagql.LazyGroupKey, error) {
	if parts == nil {
		groups := []dagql.LazyGroupKey{ContainerLazyGroupMetadata}
		for _, part := range containerSnapshotParts(ctr) {
			groups = append(groups, containerDelegationGroup(part))
		}
		return groups, nil
	}
	var groups []dagql.LazyGroupKey
	seen := make(map[dagql.LazyGroupKey]struct{}, len(parts))
	for _, part := range parts {
		group := ContainerLazyGroupMetadata
		if part != ContainerPartMetadata {
			group = containerDelegationGroup(part)
		}
		if _, dup := seen[group]; dup {
			continue
		}
		seen[group] = struct{}{}
		groups = append(groups, group)
	}
	return groups, nil
}

// containerMountWriterGroups maps one newly mounted snapshot part to a
// write group and delegates every other snapshot part. Metadata is
// already settled, so target resolution sees the final working
// directory and mount list.
func containerMountWriterGroups(ctr *Container, target string, parts []dagql.PartKey) ([]dagql.LazyGroupKey, error) {
	target = absPath(ctr.Config.WorkingDir, target)
	writtenPart := ContainerPartMount(target)
	if parts == nil {
		groups := []dagql.LazyGroupKey{ContainerLazyGroupMetadata, ContainerLazyGroupWrite}
		for _, part := range containerSnapshotParts(ctr) {
			if part == writtenPart {
				continue
			}
			groups = append(groups, containerDelegationGroup(part))
		}
		return groups, nil
	}
	var groups []dagql.LazyGroupKey
	seen := make(map[dagql.LazyGroupKey]struct{}, len(parts))
	for _, part := range parts {
		var group dagql.LazyGroupKey
		switch part {
		case ContainerPartMetadata:
			group = ContainerLazyGroupMetadata
		case writtenPart:
			group = ContainerLazyGroupWrite
		default:
			group = containerDelegationGroup(part)
		}
		if _, dup := seen[group]; dup {
			continue
		}
		seen[group] = struct{}{}
		groups = append(groups, group)
	}
	return groups, nil
}

func containerSnapshotPartsForPaths(ctr *Container, paths []string) ([]dagql.PartKey, error) {
	parts := make([]dagql.PartKey, 0, len(paths))
	seen := make(map[dagql.PartKey]struct{}, len(paths))
	for _, target := range paths {
		mnt, _, err := locatePath(ctr, target)
		if err != nil {
			return nil, err
		}
		part := ContainerPartFS
		if mnt != nil {
			part = ContainerPartMount(mnt.Target)
		}
		if _, ok := seen[part]; ok {
			continue
		}
		seen[part] = struct{}{}
		parts = append(parts, part)
	}
	return parts, nil
}

// containerPathWriterGroups maps every snapshot part containing a target
// path to one joint write group. Metadata is settled before this runs, so
// exact mount removals have already changed the target resolution.
// Targets in cache or tmpfs mounts return their unsupported-path error during
// the post-metadata nil enumeration used to check lazy consumption.
func containerPathWriterGroups(ctr *Container, paths []string, parts []dagql.PartKey) ([]dagql.LazyGroupKey, error) {
	resolveTargets := parts == nil
	for _, part := range parts {
		if part != ContainerPartMetadata && part != ContainerPartExecMeta {
			resolveTargets = true
			break
		}
	}
	var writtenParts []dagql.PartKey
	if resolveTargets {
		var err error
		writtenParts, err = containerSnapshotPartsForPaths(ctr, paths)
		if err != nil {
			return nil, err
		}
	}
	written := make(map[dagql.PartKey]struct{}, len(writtenParts))
	for _, part := range writtenParts {
		written[part] = struct{}{}
	}
	if parts == nil {
		groups := []dagql.LazyGroupKey{ContainerLazyGroupMetadata, ContainerLazyGroupWrite}
		for _, part := range containerSnapshotParts(ctr) {
			if _, ok := written[part]; ok {
				continue
			}
			groups = append(groups, containerDelegationGroup(part))
		}
		return groups, nil
	}
	groups := make([]dagql.LazyGroupKey, 0, len(parts))
	seen := make(map[dagql.LazyGroupKey]struct{}, len(parts))
	for _, part := range parts {
		group := containerDelegationGroup(part)
		_, isWritten := written[part]
		switch {
		case part == ContainerPartMetadata:
			group = ContainerLazyGroupMetadata
		case isWritten:
			group = ContainerLazyGroupWrite
		}
		if _, ok := seen[group]; ok {
			continue
		}
		seen[group] = struct{}{}
		groups = append(groups, group)
	}
	return groups, nil
}

func removableExactContainerMount(mnt *ContainerMount) bool {
	return mnt.CacheSource == nil && mnt.TmpfsSource == nil
}

func evaluateContainerPathWriterGroup(
	ctx context.Context,
	container *Container,
	state *LazyState,
	parent dagql.ObjectResult[*Container],
	group dagql.LazyGroupKey,
	opName string,
	paths []string,
	removeExactMount func(*ContainerMount) bool,
	source dagql.AnyResult,
	write func(context.Context) error,
) error {
	switch group {
	case ContainerLazyGroupMetadata:
		return state.EvaluateGroup(ctx, opName, group, func(ctx context.Context) error {
			if err := materializeContainerMetadataFromParent(ctx, container, parent); err != nil {
				return err
			}
			for _, target := range paths {
				target = absPath(container.Config.WorkingDir, target)
				mnt := container.mountAt(target)
				if mnt == nil || !removeExactMount(mnt) {
					continue
				}
				if _, err := container.WithoutMount(ctx, target); err != nil {
					return err
				}
			}
			container.ImageRef = ""
			return nil
		})
	case ContainerLazyGroupWrite:
		return state.EvaluateGroup(ctx, opName, group, func(ctx context.Context) error {
			parts, err := containerSnapshotPartsForPaths(container, paths)
			if err != nil {
				return err
			}
			eg, egCtx := errgroup.WithContext(ctx)
			for _, part := range parts {
				part := part
				eg.Go(func() error {
					return delegateContainerPart(egCtx, container, parent, part)
				})
			}
			if source != nil {
				eg.Go(func() error {
					cache, err := dagql.EngineCache(egCtx)
					if err != nil {
						return err
					}
					return cache.Evaluate(egCtx, source)
				})
			}
			if err := eg.Wait(); err != nil {
				return err
			}
			return write(ctx)
		})
	default:
		return state.EvaluateGroup(ctx, opName, group, func(ctx context.Context) error {
			return delegateContainerPart(ctx, container, parent, dagql.PartKey(group))
		})
	}
}

// materializeContainerMetadataFromParent evaluates only the parent's
// metadata part and copies the plain fields onto dst: the split-out
// metadata half of materializeContainerStateFromParent. The mount list
// shape is copied from the parent, carrying over dst's existing source
// accessor RECORD for a mount whose target and kind match - keeping the
// accessor pointer stable for the group that fills it (any pre-copied
// value it holds is stale-until-overwritten; delegation always copies
// the parent's part over it) - and giving any other mount a fresh empty
// accessor. Parent accessor values are never cloned here: filling
// snapshot parts is the delegation groups' job, not metadata's.
func materializeContainerMetadataFromParent(ctx context.Context, dst *Container, parent dagql.ObjectResult[*Container]) error {
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return err
	}
	if err := cache.EvaluateParts(ctx, parent, ContainerPartMetadata); err != nil {
		return err
	}

	parentCtr := parent.Self()
	if parentCtr == nil {
		return fmt.Errorf("materialize container metadata: nil parent container")
	}

	CopyContainerMetadata(dst, parentCtr)
	return nil
}

// CopyContainerMetadata copies plain metadata and mount shape. The caller must
// first demand the parent's metadata. Existing matching source accessors stay
// stable; newly introduced source accessors hold no snapshot refs.
func CopyContainerMetadata(dst, parentCtr *Container) {
	existingMounts := make(map[string]*ContainerMount, len(dst.Mounts))
	for i := range dst.Mounts {
		existingMounts[dst.Mounts[i].Target] = &dst.Mounts[i]
	}
	mounts := make(ContainerMounts, len(parentCtr.Mounts))
	for i, mnt := range parentCtr.Mounts {
		cp := mnt
		cp.DirectorySource = nil
		cp.FileSource = nil
		if mnt.FilesSource != nil {
			cp.filesShared = filesAllShared
		}
		existing := existingMounts[mnt.Target]
		switch {
		case mnt.DirectorySource != nil:
			if existing != nil && existing.DirectorySource != nil {
				cp.DirectorySource = existing.DirectorySource
			} else {
				cp.DirectorySource = new(LazyAccessor[*Directory, *Container])
			}
		case mnt.FileSource != nil:
			if existing != nil && existing.FileSource != nil {
				cp.FileSource = existing.FileSource
			} else {
				cp.FileSource = new(LazyAccessor[*File, *Container])
			}
		}
		mounts[i] = cp
	}

	dst.CloneConfigOf(parentCtr)
	dst.EnabledGPUs = slices.Clone(parentCtr.EnabledGPUs)
	dst.Mounts = mounts
	dst.Platform = parentCtr.Platform
	dst.Annotations = slices.Clone(parentCtr.Annotations)
	dst.Secrets = slices.Clone(parentCtr.Secrets)
	dst.VolatileEnv = slices.Clone(parentCtr.VolatileEnv)
	dst.Sockets = slices.Clone(parentCtr.Sockets)
	dst.ImageRef = parentCtr.ImageRef
	dst.Ports = slices.Clone(parentCtr.Ports)
	dst.Services = slices.Clone(parentCtr.Services)
	dst.DefaultTerminalCmd = parentCtr.DefaultTerminalCmd
	dst.SystemEnvNames = slices.Clone(parentCtr.SystemEnvNames)
	dst.DefaultArgs = parentCtr.DefaultArgs
}

// delegateContainerPart evaluates the parent's part and copies its value
// into dst's accessor for the same part: a detached clone for
// Directory/File values and a reopened handle for snapshot refs, the
// same cloning the CloneContainer* helpers do. It always evaluates the
// parent and copies, even over an already-set destination accessor: a
// construction-time pre-copy proves nothing about provenance, because
// schema shells clone whatever accessor value is currently visible
// without forcing the parent, so an unrefined writer between an
// evaluated ancestor and this op leaves the shell holding the
// ancestor's value while the parent's pending body will replace it.
// (The overwritten pre-copy's reopened ref is dropped without an
// explicit release, exactly as the whole-op parent-state copy always
// did when it replaced construction-time clones.)
func delegateContainerPart(ctx context.Context, dst *Container, parent dagql.ObjectResult[*Container], part dagql.PartKey) error {
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return err
	}

	if parent.Self() == nil {
		return fmt.Errorf("delegate container part %q: nil parent container", part)
	}
	parent = containerPartSource(ctx, parent, part)
	if err := copyContainerPart(ctx, cache, dst, parent, part); err != nil {
		return err
	}
	dst.markBorrowed(part)
	return nil
}

// copyContainerPart evaluates src's part and copies its value into dst's
// accessor for the same part.
func copyContainerPart(ctx context.Context, cache *dagql.Cache, dst *Container, src dagql.ObjectResult[*Container], part dagql.PartKey) error {
	srcCtr := src.Self()

	switch {
	case part == ContainerPartFS:
		if err := cache.EvaluateParts(ctx, src, part); err != nil {
			return err
		}
		cloned, err := CloneContainerDirectoryAccessor(ctx, srcCtr.FS)
		if err != nil {
			return err
		}
		copyContainerDirectoryAccessorValue(dst.ensureFSAccessor(), cloned)
		return nil

	case part == ContainerPartExecMeta:
		if err := cache.EvaluateParts(ctx, src, part); err != nil {
			return err
		}
		cloned, err := CloneContainerMetaSnapshot(ctx, srcCtr.MetaSnapshot)
		if err != nil {
			return err
		}
		if cloned != nil {
			if snapshot, ok := cloned.Peek(); ok && snapshot != nil {
				dst.ensureMetaSnapshotAccessor().SetValue(snapshot)
			}
		}
		return nil

	case strings.HasPrefix(string(part), containerPartMountPrefix):
		target := strings.TrimPrefix(string(part), containerPartMountPrefix)
		dstMnt := dst.mountAt(target)
		if dstMnt == nil {
			return fmt.Errorf("copy container part %q: no mount at target", part)
		}
		if dstMnt.DirectorySource == nil && dstMnt.FileSource == nil {
			return fmt.Errorf("copy container part %q: mount has no snapshot source", part)
		}
		if err := cache.EvaluateParts(ctx, src, part); err != nil {
			return err
		}
		srcMnt := srcCtr.mountAt(target)
		if srcMnt == nil {
			return fmt.Errorf("copy container part %q: no source mount at target", part)
		}
		switch {
		case dstMnt.DirectorySource != nil:
			cloned, err := CloneContainerDirectoryAccessor(ctx, srcMnt.DirectorySource)
			if err != nil {
				return err
			}
			copyContainerDirectoryAccessorValue(dstMnt.DirectorySource, cloned)
		case dstMnt.FileSource != nil:
			cloned, err := CloneContainerFileAccessor(ctx, srcMnt.FileSource)
			if err != nil {
				return err
			}
			if cloned != nil {
				if file, ok := cloned.Peek(); ok && file != nil {
					dstMnt.FileSource.SetValue(file)
				}
			}
		}
		return nil

	default:
		return fmt.Errorf("copy container part %q: unknown part", part)
	}
}

// copyContainerParts copies src's parts into dst, all of them or none: when
// one fails, what was copied before it is released and dst is left as it was.
func copyContainerParts(ctx context.Context, cache *dagql.Cache, dst *Container, src dagql.ObjectResult[*Container], parts []dagql.PartKey) (rerr error) {
	staged := &Container{Mounts: slices.Clone(dst.Mounts)}
	for i := range staged.Mounts {
		mnt := &staged.Mounts[i]
		if mnt.DirectorySource != nil {
			mnt.DirectorySource = new(LazyAccessor[*Directory, *Container])
		}
		if mnt.FileSource != nil {
			mnt.FileSource = new(LazyAccessor[*File, *Container])
		}
	}
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, staged.OnRelease(context.WithoutCancel(ctx)))
		}
	}()
	for _, part := range parts {
		if err := copyContainerPart(ctx, cache, staged, src, part); err != nil {
			return err
		}
	}

	if staged.FS != nil {
		copyContainerDirectoryAccessorValue(dst.ensureFSAccessor(), staged.FS)
	}
	if staged.MetaSnapshot != nil {
		if snapshot, ok := staged.MetaSnapshot.Peek(); ok && snapshot != nil {
			dst.ensureMetaSnapshotAccessor().SetValue(snapshot)
		}
	}
	for _, mnt := range staged.Mounts {
		dstMnt := dst.mountAt(mnt.Target)
		if mnt.DirectorySource != nil {
			copyContainerDirectoryAccessorValue(dstMnt.DirectorySource, mnt.DirectorySource)
		}
		if mnt.FileSource != nil {
			if file, ok := mnt.FileSource.Peek(); ok && file != nil {
				dstMnt.FileSource.SetValue(file)
			}
		}
	}
	return nil
}

// containerPartSource returns the result that delegation copies part
// from: parent, or the nearest result below it that does not pass the part
// through. A refined op passes a part through when it maps the part to its
// delegation group, whose body copies the same part from the op's parent,
// so every result in between would copy the same value. Copying from the
// first result that does not pass it through skips evaluating them; through
// a chain of n mounts that is one evaluation per part instead of n. The walk
// reads only settled metadata and stops at any result it cannot prove passes
// the part through. A result decoded from another engine's record passes a
// part through by the same rule, read from its recorded operation
// (transferredPartReceiver).
func containerPartSource(ctx context.Context, parent dagql.ObjectResult[*Container], part dagql.PartKey) dagql.ObjectResult[*Container] {
	group := containerDelegationGroup(part)
	for {
		ctr := parent.Self()
		if view := ctr.acquiredOutput.Load(); view != nil {
			next, ok := transferredPartReceiver(ctx, parent, view, part)
			if !ok {
				return parent
			}
			parent = next
			continue
		}
		op, ok := ctr.lazyOpForRouting().(LazyContainerParts)
		if !ok {
			return parent
		}
		// Mappings read settled metadata. A consumed delegation already holds
		// its copy.
		state := op.ContainerLazyState()
		if !state.GroupConsumed(ContainerLazyGroupMetadata) || state.GroupConsumed(group) {
			return parent
		}
		groups, err := op.ContainerLazyGroups(ctx, ctr, []dagql.PartKey{part})
		if err != nil || len(groups) != 1 || groups[0] != group {
			return parent
		}
		next := op.ContainerLazyParent()
		if next.Self() == nil {
			return parent
		}
		parent = next
	}
}

// transferredPartReceiver returns the receiver that shell, a container
// decoded from another engine's record, copies part from, when it passes the
// part through: it holds no value of the part and no offer of one, and its
// recorded operation maps the part to the part's delegation group. Through a
// chain of such results, each mount then comes from the result that mounted
// it, as it does natively, rather than through every result above it.
func transferredPartReceiver(ctx context.Context, shell dagql.ObjectResult[*Container], view *containerAcquiredOutput, part dagql.PartKey) (dagql.ObjectResult[*Container], bool) {
	var none dagql.ObjectResult[*Container]
	if descriptor, ok := view.Payload.Parts[part]; !ok || descriptor.Kind != containerPartPending {
		return none, false
	}
	srv := dagql.CurrentDagqlServer(ctx)
	cache, err := dagql.EngineCache(ctx)
	if srv == nil || err != nil || cache.HasPartOffer(shell, part) {
		return none, false
	}
	call, err := shell.ResultCall()
	if err != nil || call.Kind != dagql.ResultCallKindField || call.Module != nil || call.Nth != 0 ||
		call.Receiver == nil || call.Receiver.ResultID == 0 || call.Receiver.Call != nil {
		return none, false
	}
	if !view.passesThrough(call, part) {
		return none, false
	}
	// The exact receiver the record names, as a delegation loads its parent.
	// The shell depends on it, so it lives as long as the shell does.
	receiver, err := cache.LoadResultByResultID(ctx, "", srv, call.Receiver.ResultID)
	if err != nil {
		return none, false
	}
	next, ok := receiver.(dagql.ObjectResult[*Container])
	if !ok || next.Self() == nil {
		return none, false
	}
	return next, true
}

// evaluateTemplateAContainerGroup runs one group of a metadata-only
// mutation: the metadata group copies the parent's metadata and applies
// the op's field edit; every other group delegates its part from the
// parent.
func evaluateTemplateAContainerGroup(
	ctx context.Context,
	op LazyContainerParts,
	typeName string,
	ctr *Container,
	parent dagql.ObjectResult[*Container],
	group dagql.LazyGroupKey,
	applyMetadata func(context.Context) error,
) error {
	state := op.ContainerLazyState()
	if group == ContainerLazyGroupMetadata {
		return state.EvaluateGroup(ctx, typeName, group, func(ctx context.Context) error {
			if err := materializeContainerMetadataFromParent(ctx, ctr, parent); err != nil {
				return err
			}
			return applyMetadata(ctx)
		})
	}
	return state.EvaluateGroup(ctx, typeName, group, func(ctx context.Context) error {
		return delegateContainerPart(ctx, ctr, parent, dagql.PartKey(group))
	})
}

func (container *Container) ensureFSAccessor() *LazyAccessor[*Directory, *Container] {
	if container.FS == nil {
		container.FS = new(LazyAccessor[*Directory, *Container])
	}
	return container.FS
}

func (container *Container) ensureMetaSnapshotAccessor() *LazyAccessor[bkcache.ImmutableRef, *Container] {
	if container.MetaSnapshot == nil {
		container.MetaSnapshot = new(LazyAccessor[bkcache.ImmutableRef, *Container])
	}
	return container.MetaSnapshot
}

// mountAt returns the mount with the given target, or nil.
func (container *Container) mountAt(target string) *ContainerMount {
	for i := range container.Mounts {
		if container.Mounts[i].Target == target {
			return &container.Mounts[i]
		}
	}
	return nil
}

// copyContainerDirectoryAccessorValue moves a cloned accessor's value
// onto the destination accessor when the clone produced one.
func copyContainerDirectoryAccessorValue(dst, cloned *LazyAccessor[*Directory, *Container]) {
	if dst == nil || cloned == nil {
		return
	}
	if dir, ok := cloned.Peek(); ok && dir != nil {
		dst.SetValue(dir)
	}
}

func (container *Container) BindPartHost(host *dagql.PartHost) {
	container.partHost.CompareAndSwap(nil, host)
}

func (container *Container) nativeGroupParts(ctx context.Context, op LazyContainerParts, group dagql.LazyGroupKey) ([]dagql.PartKey, error) {
	if group == ContainerLazyGroupMetadata {
		return []dagql.PartKey{ContainerPartMetadata}, nil
	}
	var writes []dagql.PartKey
	for _, part := range containerSnapshotParts(container) {
		groups, err := op.ContainerLazyGroups(ctx, container, []dagql.PartKey{part})
		if err != nil {
			return nil, err
		}
		if slices.Contains(groups, group) {
			writes = append(writes, part)
		}
	}
	return writes, nil
}

func (container *Container) PartHostBinding() *dagql.PartHost { return container.partHost.Load() }

// dependOnPartServicesOf has each of op's bodies, as it succeeds, make the
// services its snapshot parts' values are bound to dependencies of the
// container's result. Each part's record names them
// (encodeContainerPartsLocked): a mounted File or Directory keeps its own
// service bindings. Publication covers the parts valued by then
// (AttachDependencyResultsKinds); a part evaluated after it takes its value
// from its source here, and the edges exist before the body's latch lets a
// persistence reader see the parts.
func (container *Container) dependOnPartServicesOf(host *dagql.PartHost, op Lazy[*Container]) {
	provider, ok := op.(interface{ ContainerLazyState() *LazyState })
	if !ok {
		return
	}
	provider.ContainerLazyState().OnBodyDone(func(ctx context.Context, group dagql.LazyGroupKey) error {
		// A whole-op body wrote every part; a group's body only its own,
		// which no sibling group writes.
		parts := containerSnapshotParts(container)
		if refined, ok := op.(LazyContainerParts); ok && group != dagql.LazyGroupWhole {
			var err error
			if parts, err = container.nativeGroupParts(ctx, refined, group); err != nil {
				return err
			}
		}
		var deps []dagql.AnyResult
		for _, part := range parts {
			// A part without a value yet names no service.
			value, err := container.containerPartValue(part)
			if err != nil {
				continue
			}
			for _, binding := range value.Services {
				deps = append(deps, binding.Service)
			}
		}
		return host.AddDependencies(ctx, deps)
	})
}
