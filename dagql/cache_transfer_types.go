package dagql

import (
	"encoding/json"

	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/dagger/dagger/engine/remotecache/protocol"
)

// The bundles that move entries between caches are the remote cache protocol's
// types, with the records an engine writes.
type (
	// TransferOrdinal names a row within a bundle. Zero denotes optional
	// absence.
	TransferOrdinal         = protocol.Ordinal
	ValueBundle             = protocol.Bundle[PersistedRecord]
	TransferredValue        = protocol.Row[PersistedRecord]
	HeldRow                 = protocol.HeldRow
	TransferredRoot         = protocol.Root
	TransferredOutput       = protocol.Output
	TransferredCall         = protocol.Call
	TransferredRead         = protocol.Read
	TransferredRecordParts  = protocol.RecordParts
	TransferredDeclaredPart = protocol.DeclaredPart
	ChainPrefix             = protocol.ChainPrefix
	BundleLayer             = protocol.BundleLayer
	OfferedChain            = protocol.OfferedChain
	BlobAddress             = protocol.BlobAddress
	PersistedPartAddress    = protocol.PersistedPartAddress
	PersistedOfferOwner     = protocol.PersistedOfferOwner
)

type ValueSelection struct {
	Roots   []AnyResult
	Outputs []SelectedValueOutput
	// LeaveOutOutputsOutsideClosure leaves out a selected output whose entry
	// the captured closure doesn't hold, instead of refusing the selection.
	LeaveOutOutputsOutsideClosure bool
	// EveryRoot sends every root or none: a capture that would leave a root
	// out consumes nothing, and returns a RootsLeftOutError naming the roots
	// it left out, before it opens any chain.
	EveryRoot bool
	// Known are the rows the recipient has merged: the bundle sends each one
	// that hasn't changed as a held row.
	Known *KnownRows
	// ForStore says that the recipient is a store that doesn't read records,
	// as the remote cache service is: the bundle then says beside each record
	// what such a store has to know of it (TransferredValue.About, Parts).
	ForStore bool
}
type SelectedValueOutput struct {
	Result  AnyResult
	Address PersistedPartAddress
}
type SnapshotValue struct {
	Kind     string                      `json:"kind"`
	Path     string                      `json:"path,omitempty"`
	Platform *ocispecs.Platform          `json:"platform,omitempty"`
	Services []TransferredServiceBinding `json:"services,omitempty"`
}
type TransferredServiceBinding struct {
	ServiceResultID uint64   `json:"serviceResultID"`
	Hostname        string   `json:"hostname"`
	Aliases         []string `json:"aliases,omitempty"`
}
type PersistedPartOffer struct {
	Address PersistedPartAddress `json:"address"`
	Value   SnapshotValue        `json:"value"`
	Chain   OfferedChain         `json:"chain"`
	Owner   PersistedOfferOwner  `json:"owner"`
}
type ImportedValue struct {
	Ordinal  TransferOrdinal
	ResultID uint64
}

// ValueBundleVersion is the version of the records and the bundles an engine of
// this source writes, and the only one it merges. A bundle doesn't say it, but
// the file of an engine image's bundle does (EncodeImageBundle).
// cmd/engine-image-entries compares another engine image's bundle with it, to
// know whether an engine of this source can start from those entries.
//
// It is also part of the engine's cache pool (Pool), within which
// engines take each other's records, so it is raised when what a persisted
// record means changes. Two such changes are easy to miss:
//   - a commit that raises protocol.Version raises it too, so that the engines
//     of one pool speak one protocol version;
//   - so does a change to the output of engine/contenthash, as for
//     cachePersistenceSchemaVersion in the local store.
//
// 9: a value the Cloud sends carries its record's complete and
// declared parts (TransferredValue.Parts).
// 10: a layer the remote cache carries is a listing, after the content blobs
// of its larger files (snapshots.MediaTypeListing).
// 11: a bundle's listed layers carry their packs, and an output whose chain
// names its layers by place carries none (BundleLayer).
// 12: a value the Cloud sends in full carries its entry's change
// stamp, and the bundle the cache's identity (TransferredValue.Stamp,
// ValueBundle.Store).
// 13: a call names, for each of its inputs, the row that places it, an
// entry of the input's class (TransferredCall.Inputs).
// 14: a module source carries its .env user defaults as a session secret's
// handle, never the lines (core.ModuleSource.UserDefaults).
// 15: a list a module returns carries its items inline, with no row for each
// item. A bundle of version 14 or older may carry the items of the wrong
// positions at the second level of a list of lists, so it is not merged.
// 16: an entry carries the reads of the calls that made it, and a call those
// it read.
// 18: a call names each of its inputs by digests of the input's class, listed
// in the bundle (ValueBundle.InputDigests), carries no row for it, and travels
// as its identity rather than as its encoding. The reads of the calls that
// returned an entry are on the entry's value (TransferredValue.ReturnedReads),
// no longer on each call.
// 19: a record keeps the numbers of the engine that made it wherever it goes.
// The Cloud doesn't read it, and says beside it which rows those numbers are
// (TransferredValue.DepNumbers), the content digests it learned later
// (TransferredValue.Contents) and whether the record's operation, pending as it
// was made, has completed since (TransferredValue.Completed). An engine says
// beside a record what the Cloud has to know of it (TransferredValue.About,
// TransferredValue.Parts), and a held row has no record. A part's value is its
// kind, its services and a record of the rest (protocol.PartValue). A bundle
// doesn't say its version, nor a call its field.
// 20: the record of a step that can differ names the run that made its value,
// once it has one (TransferredValue.Run), a held row and a call name what an
// entry holds (HeldRow, TransferredCall.Key), and an item of a list has no
// content digest of the list's.
// 21: a call's frame carries Trivial, and a module function call names the kind
// of the source its module reads its context from (contextKind) among its
// implicit inputs, so such a call has another recipe than one a bundle of
// version 20 holds. A frame's content digests differ too: the content checksum
// of a host-synced directory is the engine's checksum of the same files, and a
// null no longer has the digest of a value that holds nothing. A bundle of
// version 20 or older is not merged.
const ValueBundleVersion = 21

// PersistedTransferCodec operates only on encoded copies, without resolving
// schemas, operations, result references or storage.
//
// NormalizeForeign gives a payload its transfer form, and ValidateForeign
// checks that a payload is in transfer form. A payload as NormalizeForeign
// gave it normalizes to itself again, byte for byte, and so does that
// payload once its family's visitor has relocated its references. An engine sends
// each payload as NormalizeForeign gave it, and the remote cache keeps it so.
type PersistedTransferCodec interface {
	NormalizeForeign(PersistedPayloadVisit) (ForeignPayload, error)
	ValidateForeign(PersistedPayloadVisit) error
	MapSnapshotParts(PersistedPayloadVisit) ([]CapturedCodecOutput, error)
}
type ForeignPayload struct{ JSON json.RawMessage }
type CapturedCodecOutput struct {
	Address PersistedPartAddress
	State   string
	// ValueKind remains known when pending output metadata is not yet known.
	ValueKind  string
	Value      *SnapshotValue
	Role       string
	SnapshotID string
	// OperationPending says that the payload's operation hadn't completed when
	// the record was made. MapSnapshotParts sets it on one of the payload's
	// outputs.
	OperationPending bool
}
