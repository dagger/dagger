package macexec

import (
	"time"

	"github.com/bazelbuild/remote-apis-sdks/go/pkg/command"
)

type workerPhases struct {
	queue, fetch, exec, upload *command.TimeInterval
}

// placeWorkerPhases keeps worker spans inside the engine's Execute RPC.
// Buildbarn's timestamps share the guest clock, which can differ from the
// engine clock. Shift the phases together so their durations and gaps survive.
func placeWorkerPhases(request *command.TimeInterval, phases workerPhases) workerPhases {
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

	var shift time.Duration
	switch {
	case first.Before(request.From):
		shift = request.From.Sub(first)
	case last.After(request.To):
		shift = request.To.Sub(last)
	}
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
