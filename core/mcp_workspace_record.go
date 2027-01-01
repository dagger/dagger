package core

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"reflect"

	continuityfs "github.com/containerd/continuity/fs"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/snapshots/fsdiff"
)

// recordWorkspaceEdits returns next, a workspace a tool made from prev, as prev
// plus patches of what the tool changed in the project and outside it.
//
// It does for a returned Workspace what applyChangeset does for a returned
// Changeset. next's recipe is whatever the tool did, often a container run, and
// restoring the conversation would replay it. The patches hold only its result.
//
// next is returned as it is when it differs from prev in more than edits (its
// source, Git ref, cwd, configuration or mounts), when prev reads a client's
// checkout, when the edits are binary or too large to record, or when applying
// the patches doesn't give the files next has (see checkSameFiles).
func recordWorkspaceEdits(ctx context.Context, srv *dagql.Server, prev, next dagql.ObjectResult[*Workspace]) dagql.ObjectResult[*Workspace] {
	recorded, err := workspaceEditsAsPatches(ctx, srv, prev, next)
	if err != nil {
		slog.Debug("workspace edits not recorded as patches; keeping the returned workspace", "reason", err)
		return next
	}
	return recorded
}

var errNotJustEdits = errors.New("the workspaces differ in more than edits")

func workspaceEditsAsPatches(ctx context.Context, srv *dagql.Server, prev, next dagql.ObjectResult[*Workspace]) (none dagql.ObjectResult[*Workspace], _ error) {
	recorded, err := patchedWorkspace(ctx, srv, prev, next)
	if err != nil {
		return none, err
	}
	outside, ok := next.Self().Outside()
	if !ok {
		return recorded, nil
	}
	prevOutside, err := OutsideWorkspace(ctx, srv, prev.Self())
	if err != nil {
		return none, err
	}
	recordedOutside, err := patchedWorkspace(ctx, srv, prevOutside, outside)
	if err != nil {
		return none, fmt.Errorf("outside the project: %w", err)
	}
	if _, had := prev.Self().Outside(); had && sameResult(prevOutside, recordedOutside) {
		return recorded, nil
	}
	return WorkspaceWithOutside(ctx, srv, recorded, recordedOutside)
}

// patchedWorkspace returns next's own files as patches to prev's.
func patchedWorkspace(ctx context.Context, srv *dagql.Server, prev, next dagql.ObjectResult[*Workspace]) (none dagql.ObjectResult[*Workspace], _ error) {
	if sameResult(prev, next) {
		return prev, nil
	}
	if WorkspaceRelation(ctx, prev.Self(), next.Self()) != WorkspaceRelationSameBase || !sameWorkspaceButFiles(prev.Self(), next.Self()) {
		return none, errNotJustEdits
	}
	before, inEngine := prev.Self().SourceDirectory()
	after, afterInEngine := next.Self().SourceDirectory()
	if !inEngine || !afterInEngine || prev.Self().ClientLocalBase() {
		return none, errors.New("the workspace reads a client's checkout")
	}
	if sameResult(before, after) {
		return prev, nil
	}
	beforeID, err := before.ID()
	if err != nil {
		return none, err
	}
	var changes dagql.ObjectResult[*Changeset]
	if err := srv.Select(ctx, after, &changes, dagql.Selector{
		View: srv.View, Field: "changes",
		Args: []dagql.NamedInput{{Name: "from", Value: dagql.NewID[*Directory](beforeID)}},
	}); err != nil {
		return none, err
	}
	rendered, err := changes.Self().RenderPatchOnto(ctx, before, ".", EmbeddedPatchMaxBytes)
	if err != nil {
		return none, err
	}
	// Leave markers, as for a changeset (see MCP.applyChangesetPatch): the
	// patch fits now, and a replay of what comes before it may differ.
	patched, err := ApplyPatchOnto(ctx, srv, prev, rendered, "workspace.patch", PatchConflictLeaveMarkers)
	if err != nil {
		return none, err
	}
	root, ok := patched.Self().SourceDirectory()
	if !ok {
		return none, errors.New("the patched workspace has no root")
	}
	return patched, checkSameFiles(ctx, after, root)
}

// sameWorkspaceButFiles reports whether two workspaces can differ only in the
// files of their source, and those outside the project.
func sameWorkspaceButFiles(a, b *Workspace) bool {
	if (a.mounts.Self() == nil) != (b.mounts.Self() == nil) ||
		a.mounts.Self() != nil && !sameResult(a.mounts, b.mounts) {
		return false
	}
	// Two refs at one commit are not the same: the branch, and the
	// repository's remotes, decide where the work is pushed.
	aRef, aGit := a.SourceGitRef()
	bRef, bGit := b.SourceGitRef()
	if aGit != bGit || aGit && !sameResult(aRef, bRef) {
		return false
	}
	rest := func(ws *Workspace) *Workspace {
		cp := ws.Clone()
		cp.source, cp.projectRoot = nil, ""
		cp.rootfs, cp.mounts = dagql.ObjectResult[*Directory]{}, dagql.ObjectResult[*Directory]{}
		cp.outside = dagql.ObjectResult[*Workspace]{}
		return cp
	}
	return reflect.DeepEqual(rest(a), rest(b))
}

func sameResult(a, b dagql.IDable) bool {
	aID, err := a.ID()
	if err != nil {
		return false
	}
	bID, err := b.ID()
	if err != nil {
		return false
	}
	return stableIDDigest(aID) == stableIDDigest(bID)
}

// checkSameFiles fails if patched, rebuilt with a patch, has other files than
// after, what the tool returned: another path, content, mode or owner. A patch
// loses an owner or mode that Git doesn't record, and applying one can do more
// than it says: a `*` in a removed file's name is a pattern, and .gitattributes
// can convert line endings.
func checkSameFiles(ctx context.Context, after, patched dagql.ObjectResult[*Directory]) error {
	changes, err := NewChangeset(ctx, after, patched)
	if err != nil {
		return err
	}
	return changes.withMountedDirs(ctx, func(ctx context.Context, afterDir, patchedDir string, layers *fsdiff.LayerDelta) error {
		differs := func(kind continuityfs.ChangeKind, p string, _ fs.FileInfo, err error) error {
			if err == nil && kind != continuityfs.ChangeKindUnmodified {
				err = fmt.Errorf("a patch does not keep %q as it is", p)
			}
			return err
		}
		if layers.Empty() {
			return fsdiff.WalkChanges(ctx, afterDir, patchedDir, fsdiff.CompareIgnoringTimes, differs)
		}
		return fsdiff.WalkLayerDeltaChanges(ctx, differs, *layers, patchedDir, afterDir, fsdiff.CompareIgnoringTimes)
	})
}
