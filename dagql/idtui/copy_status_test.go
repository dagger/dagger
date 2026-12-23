package idtui

import (
	"testing"
	"time"

	"github.com/muesli/termenv"
	"github.com/stretchr/testify/require"
	"github.com/vito/tuist"

	"github.com/dagger/dagger/dagql/dagui"
)

// A copy of what another session's run did is shown as the run's span ended:
// a copy of a span that failed has the failure's icon and color, a copy that
// was cut off has the stopped icon and color, as a canceled span has, and any
// other ends as a span does. A span that has not ended, and one that was cached,
// keep what they show.
func TestStatusOfACopyIsHowItsSpanEnded(t *testing.T) {
	start := time.Unix(10, 0)
	ended := func(snap dagui.SpanSnapshot) dagui.SpanSnapshot {
		snap.ID = prettyTestSpanID(1)
		snap.StartTime = start
		snap.EndTime = start.Add(time.Second)
		return snap
	}
	running := func(snap dagui.SpanSnapshot) dagui.SpanSnapshot {
		snap = ended(snap)
		snap.EndTime = time.Time{}
		return snap
	}

	for _, tc := range []struct {
		name        string
		snap        dagui.SpanSnapshot
		icon        string
		color       termenv.Color
		interesting bool
	}{
		{"ended", ended(dagui.SpanSnapshot{Copy: true}), IconSuccess, termenv.ANSIGreen, false},
		{"failed", ended(dagui.SpanSnapshot{Copy: true, CopyFailed: true, CopyError: "it failed"}), IconFailure, termenv.ANSIRed, true},
		{"failed with no message", ended(dagui.SpanSnapshot{Copy: true, CopyFailed: true}), IconFailure, termenv.ANSIRed, true},
		{"cut", ended(dagui.SpanSnapshot{Copy: true, CopyCut: true}), IconSkipped, termenv.ANSIBrightBlack, false},
		{"failed and cut", ended(dagui.SpanSnapshot{Copy: true, CopyFailed: true, CopyError: "it failed", CopyCut: true}), IconFailure, termenv.ANSIRed, true},
		{"running", running(dagui.SpanSnapshot{Copy: true, CopyFailed: true, CopyError: "it failed", CopyCut: true}), DotHalf, termenv.ANSIYellow, true},
		{"cached", ended(dagui.SpanSnapshot{Copy: true, Cached: true, CopyFailed: true, CopyError: "it failed", CopyCut: true}), IconCached, termenv.ANSIBlue, false},
		{"a span that is no copy", ended(dagui.SpanSnapshot{CopyFailed: true, CopyError: "it failed", CopyCut: true}), IconSuccess, termenv.ANSIGreen, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := dagui.NewDB()
			db.ImportSnapshots([]dagui.SpanSnapshot{tc.snap})
			span := db.Spans.Map[tc.snap.ID]
			require.NotNil(t, span)

			icon, interesting := (&frontendPretty{}).statusIcon(tuist.Context{}, nil, span)
			require.Equal(t, tc.icon, icon)
			require.Equal(t, tc.interesting, interesting)
			require.Equal(t, tc.color, statusColor(span))
		})
	}
}
