package core

import (
	"context"
	"sync/atomic"

	"github.com/dagger/dagger/engine/slog"
	bkcache "github.com/dagger/dagger/engine/snapshots"
)

// execOutputKind is the kind of mount an exec gives an output for. Only a mount
// with an input snapshot has a kind, because only such a mount's output can be
// its input.
type execOutputKind uint8

const (
	execOutputNone execOutputKind = iota
	execOutputRootfs
	execOutputDirectory
	execOutputFile
	execOutputKinds = iota - 1
)

// ExecOutputKindNames name the kinds of ExecOutputStats' counts, in order.
var ExecOutputKindNames = [execOutputKinds]string{"rootfs", "directory", "file"}

// ExecOutputStats counts, for every writable mount of the execs that ran in
// this process and had an input snapshot, what became of the mount's output,
// by the kind of mount (ExecOutputKindNames):
//   - Kept: the process left the mount unchanged, so the output is its input.
//   - Written: the process wrote to the mount, so the output is a new snapshot.
//   - RootDiffers: the process wrote nothing, but the mount's prepared root has
//     other attributes than its input's (containerd gives it the mode 0755
//     whatever its parent's is), so the output is a new snapshot.
//   - Unknown: the engine couldn't tell, so the output is a new snapshot too.
type ExecOutputStats struct {
	Kept        [execOutputKinds]uint64
	Written     [execOutputKinds]uint64
	RootDiffers [execOutputKinds]uint64
	Unknown     [execOutputKinds]uint64
}

var execOutputCounts struct {
	kept, written, rootDiffers, unknown [execOutputKinds]atomic.Uint64
}

// ReadExecOutputStats returns the counts so far.
func ReadExecOutputStats() ExecOutputStats {
	var stats ExecOutputStats
	for i := range execOutputKinds {
		stats.Kept[i] = execOutputCounts.kept[i].Load()
		stats.Written[i] = execOutputCounts.written[i].Load()
		stats.RootDiffers[i] = execOutputCounts.rootDiffers[i].Load()
		stats.Unknown[i] = execOutputCounts.unknown[i].Load()
	}
	return stats
}

// stampUnchangedOutputs records, before the process starts, the state of each
// output mutable that keepUnchangedOutput may later find unchanged.
func stampUnchangedOutputs(ctx context.Context, states []*execMountState) {
	for _, state := range states {
		if state.OutputKind == execOutputNone || state.OutputMutable == nil {
			continue
		}
		if input, ok := state.SourceRef.(bkcache.ImmutableRef); !ok || input == nil {
			continue
		}
		if err := state.OutputMutable.StampUpper(ctx); err != nil {
			slog.Warn("could not stamp an exec mount's writable directory; its output is committed",
				"mount", state.Dest, "error", err)
		}
	}
}

// keepUnchangedOutput returns a new ref to the input snapshot of state's
// output, when the process left the output's mutable unchanged: the output
// then equals its input, so it is its input, and the mutable can be released
// unused. It returns nil, and the mutable is committed as usual, when the
// process wrote to it, or when that can't be told.
//
// Without it, every exec commits a new child snapshot for each writable mount
// and gives it as the mount's output, whether the process changed the mount
// or not. A chain of execs on one mounted file then holds as many snapshots
// of the file as it has execs.
func keepUnchangedOutput(ctx context.Context, cache bkcache.SnapshotManager, state *execMountState) bkcache.ImmutableRef {
	if state.OutputKind == execOutputNone || state.OutputMutable == nil {
		return nil
	}
	input, ok := state.SourceRef.(bkcache.ImmutableRef)
	if !ok || input == nil {
		return nil
	}
	kind := state.OutputKind - 1
	status, err := state.OutputMutable.UpperStatus(ctx)
	if err != nil {
		slog.Warn("could not tell whether an exec wrote to a mount; its output is committed",
			"mount", state.Dest, "error", err)
		status = bkcache.UpperUnknown
	}
	switch status {
	case bkcache.UpperWritten:
		execOutputCounts.written[kind].Add(1)
		return nil
	case bkcache.UpperRootDiffers:
		execOutputCounts.rootDiffers[kind].Add(1)
		return nil
	case bkcache.UpperUntouched:
		kept, err := cache.GetBySnapshotID(ctx, input.SnapshotID(), bkcache.NoUpdateLastUsed)
		if err != nil {
			slog.Warn("could not reopen the input of an unchanged exec mount; its output is committed",
				"mount", state.Dest, "error", err)
			execOutputCounts.unknown[kind].Add(1)
			return nil
		}
		execOutputCounts.kept[kind].Add(1)
		return kept
	default:
		execOutputCounts.unknown[kind].Add(1)
		return nil
	}
}
