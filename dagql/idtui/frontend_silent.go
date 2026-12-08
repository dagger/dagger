package idtui

import (
	"context"
	"io"
	"os"

	"github.com/dagger/dagger/dagql/dagui"
)

// NewSilent builds the plain frontend of a --silent run. It prints nothing
// but the primary span's output and what the command's error says, and
// decides the exit status; so it keeps nothing of the spans it receives to
// print. The engine pushes it the display text of every span, as it does
// every frontend but the pretty one (LiveLogsFrontend).
//
// Like the pretty frontends it is a FoldFrontend that folds the live
// session's trace alone (SetSpanQuery): from then on its DB folds the spans
// of that trace it receives (see dagui.Fold), reading none back, and keeps
// the text of the primary span's logs alone (DB.PrimaryLogsOnly), which is
// all it reads at exit, with whether the primary span failed or caused a
// failure (normalizeFrontendExit). The primary span of a live session is a
// span the CLI started itself, never the creator of a digest. Until then,
// and for any other trace (one replayed by `dagger trace`, whose primary
// span may be one), it keeps every span and every line.
//
// Failure reaches a span only through its cause links
// (dagui.Span.PropagateStatusToParentsAndLinks), and a folded span can't be
// read back, so the spans with cause links are retained as they arrive, with
// the spans they link to. So are those the DB links by output
// (dagui.FoldOptions.RetainOutputLinks): a span that resumes an output is
// linked as to a cause to the creator of it that started last of those the
// DB holds, which must be all of them. The primary span, its ancestors and the children of the trace's
// roots and of the primary are retained as in any folding DB. Every other
// span is a stub of ~60 bytes. NoFoldEnv keeps every span, as for the pretty
// frontends.
//
// A run that draws the spans (--dot-output) needs them all: it gives no fold.
func NewSilent(w io.Writer, fold bool) Frontend {
	fe := &frontendSilent{}
	var opts []dagui.DBOption
	if fold && os.Getenv(NoFoldEnv) == "" {
		fe.folding = true
		opts = append(opts, dagui.WithFold(dagui.FoldOptions{
			Retain:            fe.retain,
			Foldable:          fe.foldable,
			RetainOutputLinks: true,
			// no row renders a call
			NoFoldedCalls: true,
		}))
	}
	fe.frontendPlain = newPlain(w, dagui.NewDB(opts...))
	fe.silent = true
	return fe
}

// frontendSilent is the frontend of a --silent run: a plain frontend that
// folds the live session's trace.
type frontendSilent struct {
	*frontendPlain

	// folding is set when its DB folds (once it's told the live trace).
	folding bool
	// live and trace are the live session's trace, once SetSpanQuery says it.
	// The DB reads them, under frontendPlain.mu as everything of its.
	live  bool
	trace dagui.TraceID
}

// SetSpanQuery is told the live session's trace. This frontend reads no
// span back, so it takes no query: it's told only that the session serves
// them, which says its trace is a live one, whose primary span the CLI
// started itself.
func (fe *frontendSilent) SetSpanQuery(trace dagui.TraceID, _ SpanQueryFunc) {
	fe.mu.Lock()
	defer fe.mu.Unlock()
	fe.live, fe.trace = true, trace
	fe.db.PrimaryLogsOnly = true
}

// SettleFold has nothing to read back.
func (fe *frontendSilent) SettleFold(context.Context) {}

// retain is the fold policy: everything until the live trace is known, then
// the spans that may carry a failure to the primary span.
func (fe *frontendSilent) retain(span dagui.FoldSpan) bool {
	return !fe.live || span.CauseLinks()
}

// foldable folds only the live session's trace.
func (fe *frontendSilent) foldable(trace dagui.TraceID) bool {
	return fe.live && trace == fe.trace
}
