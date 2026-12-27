package dagql

import (
	"github.com/opencontainers/go-digest"
)

// What the remote cache's store is told of the engines' copies of its entries, in
// batches. An engine's cache is told none of it, and has none of the store's
// answers (cache_part_answers.go).

// Observation is what one row of an engine's telemetry reports of an entry,
// for the store to learn.
type Observation struct {
	// From is the engine's copy the row reports, for the log.
	From HolderKey
	// Entry is the entry the copy is already kept on, or 0 for a copy that
	// isn't kept yet, whose entry is the one of Recipe, made if the store has
	// none, and which pins it.
	Entry uint64
	// Recipe is the recipe digest of the entry's stored call frame
	// (dag.output).
	Recipe digest.Digest
	// Request is the digest of the call that returned the entry (dag.digest),
	// taught onto the entry as an equivalence when it differs from Recipe.
	Request digest.Digest
	// Field is the name of the call's field, for description.
	Field string
	// Term is the call's structural term, when the call derived one.
	Term *RemoteTerm
	// ContentDigest is the entry's content digest, when known. A caller sends
	// the one an evaluation reports only when it isn't the copy's already: the
	// entry's frame takes the digest it was taught last.
	ContentDigest digest.Digest
	// ExpiresAtUnix is the expiry the call gave the entry in its cache (0:
	// none).
	ExpiresAtUnix int64
	// Executed reports that the call computed the entry: it executed or
	// joined the call.
	Executed bool
	// FollowsFromInputs is the call's declaration that its result follows
	// from its inputs (ResultCall.FollowsFromInputs), as its row stamps it. It
	// says so only with CallRow, which reports that the row is a call's.
	FollowsFromInputs, CallRow bool
	// NewRun reports that no copy of the entry was kept for this engine cache
	// before the row: the call ran anew. A second row of one copy,
	// as of a call that joined the one that ran, is the same run.
	NewRun bool
	// UsedAtUnixNano is when the row was recorded, a use of the entry (0:
	// unknown). The entry's last use never moves back.
	UsedAtUnixNano int64
	// Call is the call as its span encodes it (dagger.io/dag.call), when the
	// call returned the entry of another recipe, and Reads what the call read
	// (dagger.io/cache.call.reads), when it was of a module function. The
	// entry keeps both, to send with the entry.
	Call, Reads string
}

// PinRelease lets go of pins on one entry, which each copy of it that an engine
// has is one of.
type PinRelease struct {
	Entry uint64
	// Pins is how many to let go of.
	Pins int32
}

// LiveUntil says until when one of the copies kept of an entry is unexpired.
type LiveUntil struct {
	Entry uint64
	// UntilUnix is the latest of the copies' own expiries, or 0 when one of
	// them has none.
	UntilUnix int64
	// Rev orders what is said of an entry: it rises with each change of the
	// entry's copies it is said of, and is never 0.
	Rev uint64
	// Copies is how many copies it is said of: all that are then kept of the
	// entry, 0 when none is any more.
	Copies int32
}

// RunNote says that an engine ran the step of a run: its copy of Entry, at the
// run's replacement count, reported a part besides its metadata complete.
type RunNote struct {
	// Entry is the entry the engine's copy is on.
	Entry uint64
	Run   RunName
	// Evaluated reports that an evaluation of the copy said it, which didn't
	// install the part from a Cloud offer, and not a call that executed or
	// joined.
	Evaluated bool
}
