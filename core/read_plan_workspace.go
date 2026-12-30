package core

import (
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/util/hashutil"
)

// readAsPlace is whether a call that is given ws reads it as a place: what the
// workspace holds is no part of what keys the call, and a plan makes its reads on
// what the workspace is at the call that it is made again for, as it does on the
// receiver (ReadPlanCall.Slots). A workspace of a Git tree, or edits on one, is the
// commit itself, and one on a client's host has the files that are there now.
//
// Any other workspace is a directory of the engine, an input that is the same where
// its content is, compared as a result argument is (ReadPlanCall.NonRevInputs).
func readAsPlace(ws *Workspace) bool {
	return !ws.HasContentIdentity() || isGitBackedWorkspace(ws)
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
// that is made at its commit.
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
) ([]dagql.ReadPlanInput, []dagql.AnyResult) {
	if !readAsPlace(ws) {
		base.WithString("result")
		return append(inputs, dagql.ReadPlanInput{Result: res}), slots
	}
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
	return inputs, slots
}
