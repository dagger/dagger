package macexec

import (
	"context"
	"encoding/binary"
	"time"

	rc "github.com/bazelbuild/remote-apis-sdks/go/pkg/client"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/command"
)

type workerPhases struct {
	queue, fetch, exec, upload *command.TimeInterval
}

// placeWorkerPhases keeps worker spans inside the engine's Execute RPC.
// Buildbarn's timestamps share the VM clock, which can differ from the
// engine clock. Shift the phases together, preferring the live clock offset.
func placeWorkerPhases(request *command.TimeInterval, phases workerPhases, shift time.Duration) workerPhases {
	if !validInterval(request) {
		return workerPhases{}
	}
	requestDuration := request.To.Sub(request.From)
	intervals := []**command.TimeInterval{&phases.queue, &phases.fetch, &phases.exec, &phases.upload}
	var first, last time.Time
	for _, slot := range intervals {
		interval := *slot
		if !validInterval(interval) || interval.To.Sub(interval.From) > requestDuration {
			*slot = nil
			continue
		}
		if first.IsZero() || interval.From.Before(first) {
			first = interval.From
		}
		if last.IsZero() || interval.To.After(last) {
			last = interval.To
		}
	}
	if first.IsZero() {
		return workerPhases{}
	}
	if last.Sub(first) > requestDuration {
		// Inconsistent timestamps cannot fit together. Preserve the command
		// interval (and attached resource samples) over auxiliary phases.
		anchor := phases.exec
		if anchor == nil {
			for _, slot := range intervals {
				if *slot != nil {
					anchor = *slot
					break
				}
			}
		}
		first, last = anchor.From, anchor.To
	}

	shift = min(max(shift, request.From.Sub(first)), request.To.Sub(last))
	for _, slot := range intervals {
		if interval := *slot; interval != nil {
			from, to := interval.From.Add(shift), interval.To.Add(shift)
			if from.Before(request.From) || to.After(request.To) {
				*slot = nil
			} else if shift != 0 {
				*slot = &command.TimeInterval{From: from, To: to}
			}
		}
	}
	return phases
}

const (
	commandTimingFile = "command-timing"
	commandTimingSize = 24
)

func parseCommandTiming(data []byte) command.TimeInterval {
	if len(data) != commandTimingSize || string(data[:8]) != "DMacTime" {
		return command.TimeInterval{}
	}
	start := int64(binary.BigEndian.Uint64(data[8:16]))
	end := int64(binary.BigEndian.Uint64(data[16:24]))
	if start <= 0 || end < start {
		return command.TimeInterval{}
	}
	return command.TimeInterval{From: time.Unix(0, start), To: time.Unix(0, end)}
}

func readFailedCommandTiming(ctx context.Context, c *rc.Client, md *command.Metadata) command.TimeInterval {
	dg, ok := md.OutputFileDigests[commandTimingFile]
	if !ok || dg.Size != commandTimingSize {
		return command.TimeInterval{}
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	data, _, err := c.ReadBlob(ctx, dg)
	if err != nil {
		return command.TimeInterval{}
	}
	return parseCommandTiming(data)
}
