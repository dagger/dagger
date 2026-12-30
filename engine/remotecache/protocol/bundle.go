package protocol

import (
	"encoding/json"
	"slices"

	"github.com/dagger/dagger/util/hashutil"
	"github.com/opencontainers/go-digest"
)

// A bundle carries cache entries from one cache to another: an engine's to the
// service, and the service's to an engine. Its rows carry records of type R,
// which this package doesn't read: an engine's are dagql's
// (dagql.PersistedRecord).

// Ordinal names a row within a bundle. Zero denotes optional absence.
type Ordinal uint64

// Row is one entry of a bundle.
type Row[R any] struct {
	Ordinal Ordinal `json:"ordinal"`
	// Number is the entry's number in the sending cache. An engine that
	// imports the value keeps it as its Cloud holding's number.
	Number uint64 `json:"senderNumber"`
	// Replacements is the entry's replacement count in the sending
	// cache, read with the record: it orders the value state the record
	// describes.
	Replacements uint64 `json:"senderReplacements,omitempty"`
	// Stamp is, on a value the Cloud sends in full, its entry's change
	// stamp: the Cloud's count of writes at the last change to what a bundle
	// carries of the entry. An engine compares it only within the start of the
	// store the bundle's Store names. An engine that merged the value keeps
	// it, so that a later value of the same entry at the same stamp, a
	// record it holds already, isn't taught again
	// (unchangedCloudRowLocked).
	Stamp uint64 `json:"senderStamp,omitempty"`
	// Record is the record as the engine that made it holds it: it names
	// itself, and every row that it refers to, by that engine's entry numbers.
	// On a value an engine sends, those are the rows' Numbers. The Cloud
	// doesn't read a record, and says beside it, in DepNumbers, which rows it
	// names. Everything else in the bundle names rows by ordinal. A held row
	// has none.
	Record R `json:"record,omitzero"`
	// Deps are the rows of the entries that this one depends on.
	Deps []Ordinal `json:"dependencyIDs,omitempty"`
	// DepNumbers are, on a value the Cloud sends in full, the numbers that its
	// record has for the rows of Deps, one for each: those of the engine that
	// the record came from. One is 0 if the record doesn't refer to the row,
	// as when only an offered part does. Two rows that were one engine's can be
	// one here: Deps then names it twice. An engine sends none, since its
	// record has the rows' own Numbers.
	DepNumbers []uint64 `json:"depNumbers,omitempty"`
	// Contents are, on a value the Cloud sends in full, the content digests
	// that it has learned of the value since it got the record, in that order.
	// The recipient puts them into the record's call, as the engine did that
	// found them out.
	Contents []digest.Digest `json:"contents,omitempty"`
	// Completed says, on a value the Cloud sends in full, that the record's
	// operation has completed since. It was pending when an engine made the
	// record (RecordParts.OperationPending), and some engine has had every part
	// that it makes since. So a sync of the value on the recipient neither runs
	// the operation nor downloads a part. An engine never sets it, and the Cloud
	// sets it on the record of a step that can differ only beside a Run.
	Completed     bool  `json:"completed,omitempty"`
	ExpiresAtUnix int64 `json:"expiresAtUnix,omitempty"`
	// Held, when set, makes this a held row: the recipient's own entry that
	// Held names stands for the row, which carries no record, nor what goes
	// with one. Number, Replacements and ExpiresAtUnix still describe the
	// sending entry, and other rows name it as they name any other. A held
	// row stands for its closure, but its Deps can name rows below it
	// that the bundle carries, which then go with it, and an output can sit
	// on it; the recipient checks such an output against its own copy of the
	// row. The Cloud sends held rows to an engine, with no dependencies and
	// no outputs, and an engine sends them to the Cloud in an export.
	Held *HeldRow `json:"held,omitempty"`
	// Run names the run that made the value, on the record of a step that can
	// differ, once any of the step has run: its own, or the one that the entry
	// took. Records that name one run are of one execution. A held row names
	// none, nor does the record of a step that follows from its inputs.
	//
	// What a missing name says of such a step depends on who sends the row:
	//
	//   - An engine: the step hasn't run there. Its entry still has a V, and
	//     About.Key and Adoption.Was of the rows above are taken over it:
	//     RunName{Hello.CacheID, Number, Replacements}.Value(). It stands for the
	//     sender's own entry alone, so no two engines' records share it.
	//   - The Cloud: it has no run of the step, or it knows one and withholds it,
	//     as when it can't send all of the run's files. Either way the recipient
	//     takes the row as one of a step that hasn't run.
	Run *RunName `json:"run,omitempty"`
	// RunOfImage says that Run is an engine image's: the image of the engine
	// that first exported it shipped the result, so no export carries the run's
	// files. The mark stays with the run in every cache that the record reaches.
	RunOfImage bool `json:"runOfImage,omitempty"`
	// Wrote is, on the record of a step that runs a command and can differ, or
	// on a held row of one, a digest of what the run wrote: each output that the
	// command wrote, by the content of its layer, and each that it left as its
	// inputs had it. Two runs of the step over equal inputs that have one Wrote
	// gave equal values (WroteSelf). An engine sends it once it has a hash of
	// every written output's layer. The Cloud keeps it for the run, and sends it
	// beside a Run.
	Wrote digest.Digest `json:"wrote,omitempty"`
	// About is, on a value an engine sends the Cloud, what the Cloud reads of
	// the value's call. The Cloud sends none, since an engine learns it from
	// the record. A held row has none.
	About *About `json:"about,omitempty"`
	// Parts are, on a value an engine sends the Cloud or the Cloud sends an
	// engine, the parts its record proves complete and those it declares
	// absent or pending, as the engine that sent the record first worked them
	// out: a receiver reads them here instead of decoding the record's
	// payload. Nil on a held row, and on a value whose sender doesn't carry
	// them, such as an engine image's.
	Parts *RecordParts `json:"parts,omitempty"`
	// Reads are what the calls that made this entry read (dagql's
	// ReadRecord.OwnCall): the plan a module function read by and the answers
	// it got, which let a call of the function at another commit be answered
	// by this entry. They are beside the record, not in it, because they name
	// classes and a record's references are only its dependencies. A held row
	// carries none.
	Reads []Read `json:"reads,omitempty"`
	// ReturnedReads are, on a value the Cloud sends, what calls that
	// returned this entry without making it read (dagql's
	// CacheDecision.CallReads). A recipient indexes them as those calls' own
	// (ReadRecord.OwnCall unset), so it doesn't send them on as the entry's.
	// A held row carries them too, since they change while the entry's record
	// doesn't. An engine sends none, and the Cloud takes none, learning them
	// from spans.
	ReturnedReads []Read `json:"returnedReads,omitempty"`
}

// WroteSelf is the self digest of the term that a cache teaches the entry of a
// run whose Wrote it knows, over the inputs of the entry's call, whose self
// digest callSelf is. The term is one of a call that follows from its inputs,
// so that the entries it is taught over equal inputs are of one value.
func WroteSelf(callSelf, wrote digest.Digest) digest.Digest {
	return hashutil.HashStrings("wrote", callSelf.String(), wrote.String())
}

// HeldRow names the recipient's entry that stands for a held row. A sender that
// knows the recipient's own entry names it by Number and Replacements, its
// replacement count there. Otherwise it names, by V, the value of its own entry,
// and the recipient finds one that holds it.
type HeldRow struct {
	V            digest.Digest `json:"v,omitempty"`
	Number       uint64        `json:"number,omitempty"`
	Replacements uint64        `json:"replacements,omitempty"`
	// Unbound says that the sending engine's entry is unbound, which V doesn't
	// tell. Only an engine's export sets it: an engine knows the state of an
	// entry of its own that the Cloud names.
	Unbound bool `json:"unbound,omitempty"`
}

// About is what a cache that doesn't read records has to know of a value's
// call: which call it is, as a cache that merges the record learns it.
type About struct {
	// Recipe is the call's recipe digest.
	Recipe digest.Digest `json:"recipe"`
	// Key is the call's K, if it isn't Recipe.
	Key digest.Digest `json:"key,omitempty"`
	// FollowsFromInputs says that every run of the call's step gives the same
	// value. A step that doesn't say so can differ.
	FollowsFromInputs bool `json:"followsFromInputs,omitempty"`
	// Self and Inputs are the call's term: its self digest, and its inputs in
	// order.
	Self   digest.Digest `json:"self,omitempty"`
	Inputs []Input       `json:"inputs,omitempty"`
	// Extras are the value's other digests, and those that only find it
	// (FindsOnly).
	Extras []ExtraDigest `json:"extras,omitempty"`
	// Field and Type name the call and the type it returns, for a report of the
	// cache to show.
	Field string `json:"field,omitempty"`
	Type  string `json:"type,omitempty"`
	// Imported says that the engine didn't compute the value: it got the
	// record from another cache.
	Imported bool `json:"imported,omitempty"`
	// HoldsNoValue says that the record holds nothing that a run computed: it is
	// of an object that is still to be made, and an engine that gets it makes the
	// object from the entries it has below it. So the record can go to an engine
	// without the run that is below it here. Any other record holds a value, and
	// stands beside the files of that run alone. A record that doesn't say so
	// holds one.
	HoldsNoValue bool `json:"holdsNoValue,omitempty"`
}

// Input is an input of a call: its digest, and whether it is a result, not only
// a digest. The digest of a result is its V.
type Input struct {
	Digest digest.Digest `json:"digest"`
	Result bool          `json:"result,omitempty"`
}

// RecordParts are a record's parts as its sender worked them out (Row.Parts):
// those it proves complete, those it declares absent or pending, and those of
// either that the value's step only copies, each sorted by its key
// (PartAddressKey).
type RecordParts struct {
	Complete []PersistedPartAddress `json:"complete,omitempty"`
	Declared []DeclaredPart         `json:"declared,omitempty"`
	// Copied are the parts that the step doesn't make, but takes from an entry
	// below it, as it does its parent's mounts. That one of them is complete
	// says nothing of whether the step ran.
	Copied []PersistedPartAddress `json:"copied,omitempty"`
	// OperationPending says that the record's operation hadn't completed when
	// the record was made, and that Declared lists every part that the operation
	// makes. So the operation has completed once an engine has all of them
	// (Row.Completed). The record of a container whose metadata is pending
	// doesn't say so, because the metadata is what lists the container's mounts.
	OperationPending bool `json:"operationPending,omitempty"`
}

// Ran reports whether the record proves a part complete that only a run of the
// value's step makes: any but its metadata, and those the step only copies.
func (p RecordParts) Ran() bool {
	return slices.ContainsFunc(p.Complete, func(a PersistedPartAddress) bool {
		return a.Part != "metadata" && !slices.ContainsFunc(p.Copied, func(b PersistedPartAddress) bool {
			return a.Part == b.Part && slices.Equal(a.OutputPath, b.OutputPath)
		})
	})
}

// at returns the part at an address, whose key is key: a declared one, the last
// declared at the key, or one only proven complete, whose state is completed, or
// metadata for the metadata part, the one part whose complete state that is.
func (p RecordParts) at(key string, address PersistedPartAddress) (DeclaredPart, bool) {
	for i := len(p.Declared) - 1; i >= 0; i-- {
		if other, err := PartAddressKey(p.Declared[i].Address); err == nil && other == key {
			return p.Declared[i], true
		}
	}
	for _, complete := range p.Complete {
		if other, err := PartAddressKey(complete); err == nil && other == key {
			state := "completed"
			if address.Part == "metadata" {
				state = "metadata"
			}
			return DeclaredPart{Address: address, State: state}, true
		}
	}
	return DeclaredPart{}, false
}

// DeclaredPart is a part a record declares absent or pending, its state and the
// kind of its value.
type DeclaredPart struct {
	Address PersistedPartAddress `json:"address"`
	State   string               `json:"state"`
	Kind    string               `json:"kind,omitempty"`
}

// Root is a row that the recipient retains.
type Root struct {
	Ordinal       Ordinal `json:"ordinal"`
	ExpiresAtUnix int64   `json:"expiresAtUnix,omitempty"`
}

// Output is one part of a row, with the chain of layers that holds its bytes.
type Output struct {
	Ordinal Ordinal              `json:"ordinal"`
	Address PersistedPartAddress `json:"address"`
	State   string               `json:"state"`
	Value   *PartValue           `json:"value,omitempty"`
	Chain   *OfferedChain        `json:"chain,omitempty"`
	// Prefix, instead of Chain, names the chain the part's layers are the
	// first of: a part that a selected chain's snapshot walk passed carries
	// no copy of the layers the chain carries.
	Prefix *ChainPrefix         `json:"prefix,omitempty"`
	Owner  *PersistedOfferOwner `json:"owner,omitempty"`
	// Layers, with Chain, names the chain's layers by their place in the
	// bundle's Layers, which the chain doesn't carry (ShareChainLayers).
	Layers []int `json:"layers,omitempty"`
}

// ChainPrefix names the first Layers layers of the chain of the bundle's
// output at Ordinal and Address, which carries the chain itself.
type ChainPrefix struct {
	Ordinal Ordinal              `json:"ordinal"`
	Address PersistedPartAddress `json:"address"`
	Layers  int                  `json:"layers"`
}

// Bundle is the rows a cache sends to another, with their roots and the parts
// it sends of them.
type Bundle[R any] struct {
	Roots   []Root   `json:"roots"`
	Rows    []Row[R] `json:"values"`
	Outputs []Output `json:"outputs,omitempty"`
	// Calls are calls that returned one of the bundle's entries other than
	// their own, which a cache that runs them indexes on the entry they
	// returned. Only the Cloud sends them, from the call spans it read.
	Calls []Call `json:"calls,omitempty"`
	// InputDigests are the lists of digests Calls name their inputs by
	// (Call.Inputs). Calls with the same input share its list.
	InputDigests [][]string `json:"inputDigests,omitempty"`
	// Layers and Addresses are the layers its outputs name by place, each
	// with the pack their chains store it in, and their blobs' download
	// addresses, each listed once (ShareChainLayers).
	Layers    []BundleLayer                 `json:"layers,omitempty"`
	Addresses map[digest.Digest]BlobAddress `json:"addresses,omitempty"`
	// Store is, on a bundle the Cloud builds, the identity of its
	// store: its ID and start count (dagql's CacheIdentity.String). Two
	// bundles' stamps compare only when it is the same. A store keeps its
	// stamps across a restart, but one that crashed counts on from its last
	// save, so a count written after that save can come again for another
	// change; and a new store counts from zero. Empty for a store with no
	// identity, whose stamps compare with none.
	Store string `json:"senderCache,omitempty"`
}

// BundleLayer is a layer a bundle's outputs name by place (ShareChainLayers),
// and the pack the chains that name it there store it in, if any
// (OfferedChain.Packs), as a cache holds a layer: a layer one chain stores
// alone and another in a pack is two of the bundle's layers.
type BundleLayer struct {
	Layer ExportLayer   `json:"layer"`
	Pack  digest.Digest `json:"pack,omitempty"`
}

// Call is a call that returned an existing entry, as its identity: the row of
// the entry it returned, the call's K, its term (its self digest
// and, for each of its inputs in order, the digests the input is named by)
// and its extra digests. An input is named by the place, counted
// from 1, of its list in the bundle's InputDigests. A list begins with the
// digest the call's term is derived over, and holds with it digests of the
// input's class, as the sender holds them. A merge puts a list's digests in one
// class and teaches the identity onto the entry the call returned, as the
// entry's cache did when the call completed. An input needs no entry: as to a
// local cache, which knows a call's inputs by their digests alone, the call
// brings no record of it. It owns nothing.
type Call struct {
	// Value is the row of the entry the call returned.
	Value  Ordinal       `json:"value"`
	Inputs []int         `json:"inputs,omitempty"`
	Self   digest.Digest `json:"self,omitempty"`
	// Key is the call's K.
	Key    digest.Digest `json:"key,omitempty"`
	Extras []ExtraDigest `json:"extras,omitempty"`
}

// Read is one call's reads (dagql's ReadRecord), as a bundle carries them to a
// cache that doesn't hold the call's classes: the plan the call read by and the
// classes of what its reads returned, each by digests. An answer is found by
// digest, so a class that an entry of the sender's is a member of travels as
// the digests that entry is known by, and the recipient puts them in one class,
// as a restart does for a class no entry holds.
type Read struct {
	// Base is what fixes the function's own implementation
	// (ReadRecord.BaseSelfDigest).
	Base digest.Digest `json:"base"`
	// Plan is the digest of the plan the call read by, and Steps its steps in
	// the form a plan is saved in, which must have that digest.
	Plan  digest.Digest   `json:"plan"`
	Steps json.RawMessage `json:"steps"`
	// Return is how a call at another commit is given the entry the record is
	// of (ReadReturn), when it is rebuilt: in the form a return is saved in.
	Return json.RawMessage `json:"return,omitempty"`
	// NonRev are the classes of the call's inputs that are results and do not
	// carry the revision, and Answers those of what each of the plan's
	// frontier steps returned, in order. Each class has the digests of a
	// member of it: its V first, then its labeled digests.
	NonRev  [][]string `json:"nonRev,omitempty"`
	Answers [][]string `json:"answers,omitempty"`
}
