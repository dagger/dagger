package core

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"syscall"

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
// checkout, or when patches can't express the edits exactly: binary or large
// content, and owners or modes Git doesn't record.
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
	if err := checkPatchKeepsMetadata(ctx, changes, rendered); err != nil {
		return none, err
	}
	if rendered.IsEmpty() {
		return prev, nil
	}
	// Leave markers, as for a changeset (see MCP.applyChangesetPatch): the
	// patch fits now, and a replay of what comes before it may differ.
	patched, err := ApplyPatchOnto(ctx, srv, prev, rendered, "workspace.patch", PatchConflictLeaveMarkers)
	if err != nil {
		return none, err
	}
	// Applying is lazy: fail here, where there is a way out.
	root, ok := patched.Self().SourceDirectory()
	if !ok {
		return none, errors.New("the patched workspace has no root")
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return none, err
	}
	if err := cache.Evaluate(ctx, root); err != nil {
		return none, fmt.Errorf("apply patch: %w", err)
	}
	return patched, nil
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

// checkPatchKeepsMetadata fails if rendered, a rendering of changes against
// their own Before, would leave another owner or mode than After has.
func checkPatchKeepsMetadata(ctx context.Context, changes dagql.ObjectResult[*Changeset], rendered *PatchOnto) error {
	return changes.Self().withMountedDirs(ctx, func(ctx context.Context, beforeDir, afterDir string, layers *fsdiff.LayerDelta) error {
		delta, err := collectChangesetDelta(ctx, beforeDir, afterDir, layers)
		if err != nil {
			return err
		}
		check := func(p string, onBothSides bool) error {
			p = strings.TrimSuffix(p, "/")
			after, err := lstatInRoot(afterDir, p)
			if err != nil {
				return err
			}
			var before fs.FileInfo
			if onBothSides {
				if before, err = lstatInRoot(beforeDir, p); err != nil {
					return err
				}
			}
			created := slices.ContainsFunc(rendered.NewDirectories, func(dir PatchOntoDirectory) bool { return dir.Path == p })
			if !patchKeepsMetadata(before, after, created) {
				return fmt.Errorf("a patch does not keep the mode or owner of %q", p)
			}
			return nil
		}
		for _, p := range slices.Concat(delta.addedFiles, delta.addedDirs) {
			if err := check(p, false); err != nil {
				return err
			}
		}
		for _, p := range slices.Concat(delta.modifiedCandidates, delta.attributeDirs) {
			if err := check(p, true); err != nil {
				return err
			}
		}
		return nil
	})
}

// patchKeepsMetadata reports whether applying a patch leaves a path with the
// owner and mode in after. before is what the path was, or nil for one the
// patch creates. created is set for a directory that is created with its own
// mode (PatchOnto.NewDirectories).
func patchKeepsMetadata(before, after fs.FileInfo, created bool) bool {
	if before == nil {
		return patchCreatesMetadata(after, created)
	}
	if after.IsDir() {
		// A patch leaves a directory that exists as it is.
		return before.Mode() == after.Mode() && sameOwner(before, after)
	}
	// Git sees no change from one mode or owner it doesn't record to one it
	// does, so the patch would leave it out.
	return patchCreatesMetadata(before, false) && patchCreatesMetadata(after, false)
}

// patchCreatesMetadata reports whether a file or directory that a patch
// creates gets the owner and mode in info.
func patchCreatesMetadata(info fs.FileInfo, created bool) bool {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && (stat.Uid != 0 || stat.Gid != 0) {
		return false
	}
	switch mode := info.Mode(); mode.Type() {
	case fs.ModeSymlink:
		return true
	case fs.ModeDir:
		return mode&^fs.ModeDir == 0o755 || created && mode&^(fs.ModeDir|fs.ModePerm) == 0
	case 0:
		return mode == 0o644 || mode == 0o755
	default:
		return false
	}
}

func sameOwner(a, b fs.FileInfo) bool {
	aStat, aOK := a.Sys().(*syscall.Stat_t)
	bStat, bOK := b.Sys().(*syscall.Stat_t)
	return aOK && bOK && aStat.Uid == bStat.Uid && aStat.Gid == bStat.Gid
}
