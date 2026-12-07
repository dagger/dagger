package mac

import (
	"context"
	"strings"
)

type terminalProgressKey struct{}

func withTerminalProgress(ctx context.Context, report func(*TerminalProgress)) context.Context {
	return context.WithValue(ctx, terminalProgressKey{}, report)
}

func reportTerminalProgress(ctx context.Context, progress *TerminalProgress) {
	if report, ok := ctx.Value(terminalProgressKey{}).(func(*TerminalProgress)); ok && ctx.Err() == nil {
		report(progress)
	}
}

func terminalProvisioningStage(ctx context.Context, stage string) {
	reportTerminalProgress(ctx, &TerminalProgress{Stage: stage})
}

type terminalImageDownload struct {
	started bool
	done    uint64
	total   uint64
	step    uint64
}

func (d *terminalImageDownload) update(ctx context.Context, progress *CuaRPCProgress) {
	phase := strings.ToLower(strings.TrimSpace(progress.Phase))
	if !strings.HasPrefix(phase, "pulling") && !strings.HasPrefix(phase, "downloading") {
		return
	}
	previousTotal := d.total
	d.done = max(d.done, progress.BytesDone)
	if progress.BytesTotal > 0 {
		d.total = progress.BytesTotal
	}
	// Print each ten percent of a known total, or each GiB when the
	// runtime does not report a total. Keep the first phase visible at zero.
	step := d.done / (1 << 30)
	if d.total > 0 {
		step = uint64(10 * float64(min(d.done, d.total)) / float64(d.total))
	}
	if d.started && d.total == previousTotal && step <= d.step {
		return
	}
	d.started, d.step = true, step
	reportTerminalProgress(ctx, &TerminalProgress{
		Stage: "Downloading the macOS image", BytesDone: d.done, BytesTotal: d.total,
	})
}
