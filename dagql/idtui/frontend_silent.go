package idtui

import (
	"io"
	"os"

	"github.com/dagger/dagger/dagql/dagui"
)

// NewSilent builds the plain frontend of a --silent run. It prints nothing
// but the primary span's output and what the command's error says, and
// decides the exit status; so it keeps nothing of the spans it receives to
// print, and its DB folds them (see dagui.Fold), reading none back: all it
// reads at exit is the primary span's output (DB.PrimaryLogs), and whether
// the primary span failed or caused a failure (normalizeFrontendExit).
//
// A span a failure reaches the primary span through is one with cause links
// (dagui.Span.PropagateStatusToParentsAndLinks): failure travels along them
// alone, and a span that is folded can't be read back, so those are
// retained as they arrive, with the spans they link to. The primary span, its
// ancestors and the children of the trace's roots and of the primary are
// retained as in any folding DB. Every other span is a stub of ~60 bytes.
//
// NoFoldEnv keeps every span, as for the pretty frontends.
//
// A run that draws the spans (--dot-output) needs them all: it takes NewPlain.
//
// The engine pushes this frontend the display text of every span, as it does
// for every frontend but the pretty one (LiveLogsFrontend): the DB keeps the
// primary span's, and drops the rest as it arrives.
func NewSilent(w io.Writer) Frontend {
	fe := newPlain(w, newSilentDB())
	fe.silent = true
	return fe
}

// newSilentDB builds the DB of a silent frontend.
func newSilentDB() *dagui.DB {
	var opts []dagui.DBOption
	if os.Getenv(NoFoldEnv) == "" {
		opts = append(opts, dagui.WithFold(dagui.FoldOptions{
			Retain: silentRetain,
			// no row renders a call
			NoFoldedCalls: true,
		}))
	}
	db := dagui.NewDB(opts...)
	db.PrimaryLogsOnly = true
	return db
}

// silentRetain is the fold policy of a silent frontend: the spans that may
// carry a failure to the primary span.
func silentRetain(span dagui.FoldSpan) bool {
	return span.CauseLinks()
}
