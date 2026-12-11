package engineutil

import (
	"context"
	"slices"
	"sync"

	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/internal/buildkit/executor"
)

// observeMount starts recording what is read of the mount at target, which has
// just been made at dstPath, if its executor mount asks for it. It comes
// before anything reads the mount, the engine's own setup included. Without a
// recording, the mount's observation stays incomplete and the exec runs all
// the same.
func (c *Client) observeMount(ctx context.Context, state *execState, target, dstPath string) {
	i := slices.IndexFunc(state.mounts, func(m executor.Mount) bool {
		return m.Dest == target && m.Observation != nil
	})
	if i < 0 || c.Observer == nil {
		return
	}
	into := state.mounts[i].Observation
	recording, err := c.Observer.Observe(dstPath)
	if err != nil {
		slog.DebugContext(ctx, "reads of the mount are not recorded", "mount", target, "error", err)
		return
	}
	end := sync.OnceFunc(func() {
		reads, err := recording.Stop(ctx)
		if err != nil {
			slog.WarnContext(ctx, "reads of the mount were not all recorded", "mount", target, "error", err)
			return
		}
		into.Complete, into.Looked, into.Listed = true, reads.Looked, reads.Listed
	})
	state.endObservations = append(state.endObservations, end)
	// For an exec that fails before its process ran. It comes before the
	// unmount, which is added just before it.
	state.cleanups.Add("end observation "+target, func() error {
		end()
		return nil
	})
}

// endObservations ends the recordings once the process has exited, before the
// engine does anything else with the mounts.
func endObservations(state *execState) {
	for _, end := range state.endObservations {
		end()
	}
}
