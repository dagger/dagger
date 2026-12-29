package core

import (
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/util/hashutil"
)

// workspaceReadInput says how a call that is given a workspace is keyed.
type workspaceReadInput int

const (
	// workspaceNotKeyable is a workspace that no plan can key a call by: its
	// files are on a client's host, where they change between calls whatever
	// the workspace is, so a read of them is no read of a commit.
	workspaceNotKeyable workspaceReadInput = iota
	// workspaceSlot is a workspace of a Git tree, or edits on one: the
	// commit itself. A plan makes its calls on what the workspace is at the
	// commit of the call, as it does on the receiver (ReadPlanCall.Slots).
	workspaceSlot
	// workspaceByContent is any other workspace identified by its content, as
	// a directory of the engine is: an input that is the same at two commits
	// when its content is, compared as a result argument is
	// (ReadPlanCall.NonRevInputs).
	workspaceByContent
)

// readInputOf is how a call that is given ws is keyed.
func readInputOf(ws *Workspace) workspaceReadInput {
	switch {
	case !ws.HasContentIdentity():
		return workspaceNotKeyable
	case isGitBackedWorkspace(ws):
		return workspaceSlot
	default:
		return workspaceByContent
	}
}

// isGitBackedWorkspace is whether ws reads a Git tree, with or without edits.
func isGitBackedWorkspace(ws *Workspace) bool {
	if ws == nil {
		return false
	}
	_, ok := ws.BaseSource().(*WorkspaceSourceGitRef)
	return ok
}

// keyWorkspaceArg adds an argument of a call that is the workspace ws, which
// res is, to what keys the call: the base, the inputs and the slots of a call
// that is made at its commit. It reports false when the call cannot be keyed.
//
// slots are the places the call has so far: what its receiver holds, and the
// workspaces of the arguments before this one. A workspace that is held and
// given, or given twice, is one slot, and each argument that is given it
// hashes the slot's number, as the content that holds it does, so that a record
// made with one workspace in two places is not given a call that has two
// workspaces: what the function reads through one is read through the other.
func keyWorkspaceArg(
	base *hashutil.Hasher,
	inputs []dagql.ReadPlanInput,
	slots []dagql.AnyResult,
	res dagql.AnyResult,
	ws *Workspace,
) ([]dagql.ReadPlanInput, []dagql.AnyResult, bool) {
	switch readInputOf(ws) {
	case workspaceSlot:
		at := -1
		for i, slot := range slots {
			if sameAttachedResult(slot, res) {
				at = i
				break
			}
		}
		if at < 0 {
			at = len(slots)
			slots = append(slots, res)
		}
		base.WithString("slot").WithInt64(int64(at))
		return inputs, slots, true
	case workspaceByContent:
		base.WithString("result")
		return append(inputs, dagql.ReadPlanInput{Result: res}), slots, true
	default:
		return inputs, slots, false
	}
}
