package dagql

import "github.com/opencontainers/go-digest"

// What the remote cache's store answers of its entries and of their parts. An
// engine's cache answers none of it.

// EntryClass is an entry's own facts, and the entries of its classes, itself
// among them.
type EntryClass struct {
	Number              uint64
	Stored              bool
	StoredExpiresAtUnix int64
	// Entries are the numbers of the entries in the entry's output
	// equivalence classes, the entry's own included, sorted.
	Entries []uint64
}

// EntryFacts is an entry's own facts.
type EntryFacts struct {
	Number uint64
	// Stored is whether the entry stores a record, and StoredExpiresAtUnix that
	// record's expiry.
	Stored              bool
	StoredExpiresAtUnix int64
	// At is the store's count of changes when these were read: a reader that
	// also reads what a change names keeps whichever is newer.
	At uint64
}

// EntryRecipes are an entry's recipes, sorted.
type EntryRecipes struct {
	Number  uint64
	Recipes []digest.Digest
}

// PartAvailabilityState is what the store has of an entry's part.
type PartAvailabilityState uint8

const (
	// PartUnavailable: the store has neither the part's bytes nor a record
	// that shows the part carries none.
	PartUnavailable PartAvailabilityState = iota
	// PartStored: the part's layer chain is in the blob store.
	PartStored
	// PartAbsent: a stored record maps the part as absent, a part with no
	// bytes, so it is never stored.
	PartAbsent
	// PartUploading: neither stored nor absent, and an upload of the part is
	// in progress for the entry or an entry of its class.
	PartUploading
)

// PartAvailability is the store's answer for a part. Donor is the number of the
// entry whose stored part or record it is: the entry itself if it holds the
// part in the answer's state, and else the lowest-numbered entry of its class
// that does, as of the read. ValidUntilUnix is the moment, after the clock it
// was read at, from which time alone can lower the answer: when the last of
// the entries that hold the part in its state expires, the latest of their
// expiries. It is 0 when none does: a holder that never expires, the entry's
// own record that marks the part absent, which answers whether or not the
// entry has expired, an answer that is unavailable or uploading. Before it,
// only a write changes the state, and the write names the entry when it can
// raise or lower the state or bring that moment sooner. The donor, and the
// moment when another holder expires, can change with no write that names the
// entry.
//
// It carries no part: its readers read what the store has, from whom and until
// when.
type PartAvailability struct {
	State          PartAvailabilityState
	Donor          uint64
	ValidUntilUnix int64
}

// PartQuery is a part of an entry a reader asks about.
type PartQuery struct {
	Number  uint64
	Address PersistedPartAddress
}

// PartAnswer is the answer for one PartQuery, or the error it was answered
// with.
type PartAnswer struct {
	PartAvailability
	Err error
}

// PartStartQuery is a part whose upload is to start, unless AnswerOnly: a reader
// weighing parts it won't upload among those it will reads their answers in the
// same batch, in its order.
type PartStartQuery struct {
	PartQuery
	AnswerOnly bool
}

// PartStart is the answer for one PartStartQuery: the part's answer as the start
// read it, and whether the start counted an upload of it. UploadedBy is, for a
// part not stored in its class, the lowest-numbered entry of the class with an
// upload of it in progress, which refused it, whatever else answers: a part
// marked absent answers absent, with an upload of it counted all the same.
type PartStart struct {
	PartAnswer
	Started    bool
	UploadedBy uint64
}

// PartUpload is an upload of the part at Address for the entry numbered Number.
type PartUpload struct {
	Number  uint64
	Address PersistedPartAddress
}
