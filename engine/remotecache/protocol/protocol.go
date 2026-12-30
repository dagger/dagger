// Package protocol defines the messages an engine and the remote cache
// service exchange over one WebSocket. Both sides import it, so a change to
// the wire format fails to build on the other side. It imports nothing of the
// engine's cache: a bundle's records are the engine's own, which the messages
// that carry a bundle take as a type parameter (Bundle).
//
// Every message is one JSON object in one text message: an Envelope. Either
// side may send requests, and many may be in flight both ways. A reply names
// its request's ID in Re; a reply of type TypeError ends that request only.
package protocol

import (
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/engine/remotecache/pack"
)

const (
	// Version is the version of the protocol between an engine and the
	// service: the messages, the bundles and set files they carry, and what
	// the service reads of an engine's spans and engine events. It is raised
	// when the other side would behave wrongly without knowing of a change;
	// losing a cache hit is not behaving wrongly.
	//
	// A commit that raises it raises dagql.ValueBundleVersion too. An
	// engine's cache pool is its engine version and that bundle version, and
	// two unreleased builds can have one engine version: raising Version alone
	// would leave them in one pool, where the service could give an engine of
	// the new version a set file saved in the old form.
	Version = 3

	// EnginePath is the service endpoint an engine dials. It names Version.
	EnginePath = "/v3/engine"

	// MaxMessageBytes is the largest message either side accepts, set as
	// each side's read limit. A reader closes the connection on a larger
	// message, so a sender answers TypeError with TooLargeMessage instead.
	MaxMessageBytes = 64 << 20

	// ProbeInterval is how often the engine probes its connection: it sends
	// the service a Probe, which the service answers in order, behind what
	// it is already sending that engine. The engine ends the connection when
	// nothing at all arrives on it within ProbeTimeout of a probe. Any byte
	// counts, so a connection that is slow but still delivering stays up.
	ProbeInterval = 15 * time.Second
	ProbeTimeout  = 15 * time.Second

	// CloseTokenRevoked is the WebSocket close status of a connection whose
	// token the service found revoked.
	CloseTokenRevoked = 4001
)

// Error messages both sides recognize.
const (
	TooLargeMessage = "too large"
	// StaleSettle ends a settle whose period is no longer the engine's
	// current one, or that an open with a later period superseded.
	StaleSettle = "stale settle"
)

// Type names a message.
type Type string

const (
	TypeHello    Type = "hello"
	TypeWelcome  Type = "welcome"
	TypeExport   Type = "export"
	TypeExported Type = "exported"
	TypeUpload   Type = "upload"
	TypeUploaded Type = "uploaded"
	TypeMerge    Type = "merge"
	TypeMerged   Type = "merged"
	TypeOffer    Type = "offer"
	TypeOffered  Type = "offered"
	TypeRenew    Type = "renew"
	TypeRenewed  Type = "renewed"
	TypeLookup   Type = "lookup"
	TypeLookedUp Type = "lookedUp"
	TypeOpen     Type = "open"
	TypeOpened   Type = "opened"
	TypeSettle   Type = "settle"
	TypeSettled  Type = "settled"
	TypeClaims   Type = "claims"
	TypeClaimed  Type = "claimed"
	TypeReady    Type = "ready"
	TypeReadied  Type = "readied"
	TypeRestore  Type = "restore"
	TypeRestored Type = "restored"
	TypeProbe    Type = "probe"
	TypeProbed   Type = "probed"
	TypeError    Type = "error"

	TypeFillVolumes    Type = "fillVolumes"
	TypeFillingVolumes Type = "fillingVolumes"
	TypeSaveVolume     Type = "saveVolume"
	TypeVolumeUploads  Type = "volumeUploads"
	TypeSavedVolume    Type = "savedVolume"
	TypeVolumeSaved    Type = "volumeSaved"
)

// ReplyType returns the type of a successful reply to a request, and false
// for a type that is not a request.
func ReplyType(request Type) (Type, bool) {
	switch request {
	case TypeHello:
		return TypeWelcome, true
	case TypeExport:
		return TypeExported, true
	case TypeUpload:
		return TypeUploaded, true
	case TypeMerge:
		return TypeMerged, true
	case TypeOffer:
		return TypeOffered, true
	case TypeRenew:
		return TypeRenewed, true
	case TypeLookup:
		return TypeLookedUp, true
	case TypeOpen:
		return TypeOpened, true
	case TypeSettle:
		return TypeSettled, true
	case TypeClaims:
		return TypeClaimed, true
	case TypeReady:
		return TypeReadied, true
	case TypeRestore:
		return TypeRestored, true
	case TypeProbe:
		return TypeProbed, true
	case TypeFillVolumes:
		return TypeFillingVolumes, true
	case TypeSaveVolume:
		return TypeVolumeUploads, true
	case TypeSavedVolume:
		return TypeVolumeSaved, true
	}
	return "", false
}

// Envelope frames every message. ID numbers a message per sender, from 1; a
// reply names its request's ID in Re, and Re 0 means the message is not a
// reply.
type Envelope struct {
	ID   uint64          `json:"id"`
	Re   uint64          `json:"re,omitempty"`
	Type Type            `json:"type"`
	Body json.RawMessage `json:"body"`
}

// NewEnvelope encodes body into an envelope.
func NewEnvelope(id, re uint64, typ Type, body any) (Envelope, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return Envelope{}, fmt.Errorf("encode %s body: %w", typ, err)
	}
	return Envelope{ID: id, Re: re, Type: typ, Body: raw}, nil
}

// EncodeEnvelope returns the message an envelope of body is, the bytes
// json.Marshal gives for NewEnvelope's envelope, in one encoding: NewEnvelope
// encodes the body into its own bytes, and encoding the envelope checks and
// copies them again.
func EncodeEnvelope(id, re uint64, typ Type, body any) ([]byte, error) {
	data, err := json.Marshal(outgoing{ID: id, Re: re, Type: typ, Body: body})
	if err != nil {
		return nil, fmt.Errorf("encode %s body: %w", typ, err)
	}
	return data, nil
}

// WriteEnvelope writes to w the message EncodeEnvelope returns, as it is
// encoded (WriteJSON): the message is never in memory whole, so w can hold
// it in another form, such as compressed, and a w that refuses more bytes,
// as one bounding the message's size, stops the encoding.
func WriteEnvelope(w io.Writer, id, re uint64, typ Type, body any) error {
	if err := WriteJSON(w, outgoing{ID: id, Re: re, Type: typ, Body: body}); err != nil {
		return fmt.Errorf("encode %s body: %w", typ, err)
	}
	return nil
}

// outgoing is an Envelope whose body is encoded with it.
type outgoing struct {
	ID   uint64 `json:"id"`
	Re   uint64 `json:"re,omitempty"`
	Type Type   `json:"type"`
	Body any    `json:"body"`
}

// Decode decodes the envelope's body into v.
func (e Envelope) Decode(v any) error {
	if err := json.Unmarshal(e.Body, v); err != nil {
		return fmt.Errorf("decode %s body: %w", e.Type, err)
	}
	return nil
}

// Error is the body of a TypeError reply.
type Error struct {
	Message string `json:"message"`
}

// Hello is the engine's first message on a connection.
type Hello struct {
	// CacheID and Generation are the engine cache's identity and start count.
	CacheID       string `json:"cacheID"`
	Generation    uint64 `json:"generation"`
	EngineVersion string `json:"engineVersion"`
	EngineName    string `json:"engineName"`
	// VolumeFormat is the format of the cache volume manifests the engine
	// writes and reads (volumecopy.FormatVersion). Engines of different
	// cache pools share cache volumes when this matches.
	VolumeFormat int `json:"volumeFormat"`
	// Period is the engine's current idle period (Open), and Settled is set
	// when the engine connects already settled for it: the service then asks
	// it for nothing until an Open with a later period.
	Period  uint64 `json:"period"`
	Settled bool   `json:"settled,omitempty"`
	// Restored are the set files (Restore) this engine process merged
	// whole, by digest. The service doesn't offer one again once it has
	// read its answer, which says where its records landed; one whose
	// answer it never read, as when the connection dropped first, it offers
	// again, and the engine answers it Already, with the entries its merge
	// answered.
	Restored []digest.Digest `json:"restored,omitempty"`
	// Image are the engine's entries its image ships: those the merge of the
	// image's bundle at start landed on. The engine never exports such an
	// entry. The image ships parts for the results it was built from, and
	// such an entry takes no part from the service, offered or merged; it
	// ships the records of their closures without any, and such a record
	// takes the service's parts as any entry does. The image merges before
	// the engine first connects and never again, so the set is the
	// process's: every hello of the process names the same entries.
	Image EntryNumbers `json:"image,omitempty"`
}

// Welcome is the service's reply to Hello.
type Welcome struct{}

// Probe asks the service for a reply on the connection itself (see
// ProbeInterval). The service answers it on the connection, never on its
// work path, so the answer waits only behind messages it is already sending.
type Probe struct{}

// Probed answers Probe.
type Probed struct{}

// Open tells the service that a session started on an engine with no live
// session: its idle periods are numbered from 1, and Period is the one that
// begins when the sessions now starting have ended. The service may ask the
// engine for exports again, and a settle for an earlier period is stale.
type Open struct {
	Period uint64 `json:"period"`
}

// Opened is the service's reply to Open.
type Opened struct{}

// Settle asks the service, once the engine has no live session, to finish
// what it wants of the engine for Period: Sessions are the sessions that
// ended and that no Settled has covered, kept across canceled requests and
// reconnections.
//
// IdleSince is when, by the engine's clock, the period's last live session
// ended, which started the engine's bound, and Bound is how long the engine
// waits for Settled from then before it gives up the period's remote-cache
// work. A settle sent again in the same period carries the same two. The
// service records them with the settle, for a run's reader to time its
// answer against the engine's own bound; it decides nothing with them.
type Settle struct {
	Period    uint64          `json:"period"`
	Sessions  []SettleSession `json:"sessions"`
	IdleSince time.Time       `json:"idleSince"`
	Bound     time.Duration   `json:"bound"`
}

// SettleSession is one ended session: ID is the engine session's ID, as its
// telemetry names it (dagger.io/engine.session), and Marker is set when the
// engine sent the session's completion marker, the span the service reads as
// its end row. A session without one has no end row to wait for.
type SettleSession struct {
	ID     string `json:"id"`
	Marker bool   `json:"marker"`
}

// Claims tells the service which Dagger Cloud claim each of the engine's
// sessions started under, which the sessions' telemetry doesn't carry. The
// engine sends each session with a claim
// once on a connection, as it starts or, for a session live at hello or
// ended and not yet settled, after it; always before the settle that lists
// the session. A session with no claim isn't sent.
type Claims struct {
	Sessions []SessionClaim `json:"sessions"`
}

// SessionClaim is one session and its claim: ID is the engine session's ID,
// as its telemetry names it (dagger.io/engine.session), Claim is the claim
// ID its client connected with, and Started is when the session started,
// on the engine's clock, the clock its spans' times are on: the service
// counts how far into the claim's run each of the run's calls came from its
// first session's start.
type SessionClaim struct {
	ID      string    `json:"id"`
	Claim   string    `json:"claim"`
	Started time.Time `json:"started"`
}

// Claimed is the service's reply to Claims. Claims are of those of the
// reported sessions' claims that the service knows the job of.
type Claimed struct {
	Claims []ClaimSets `json:"claims,omitempty"`
}

// ClaimSets says whose answers the sessions of a claim take, where an engine
// holds several that a call can get: those of the files of Sets
// (RestoreSet.Set), the first of the sets first. An engine keeps it for as
// long as its process runs.
type ClaimSets struct {
	Claim string   `json:"claim"`
	Sets  []string `json:"sets"`
}

// Ready tells the service that roots an export left out busy (SkipBusy) can
// be captured now, by number: what kept each out has ended, as an
// evaluation of its row or of a row below it. The engine sends a root once
// for each busy answer, when the last row that kept it out stops being busy,
// or at once when nothing was in flight on them, as after a capture raced a
// change that had already ended. The service asks for a root again when it
// is told it is ready, and not before.
type Ready struct {
	Roots []uint64 `json:"roots"`
}

// Readied is the service's reply to Ready.
type Readied struct{}

// Settled is the service's reply to Settle, sent once it is done with every
// listed session and has no export of the engine in flight or still to ask
// for. The service then asks
// the engine for nothing until an Open with a later period. A settle for a
// period that is not the engine's current one ends with StaleSettle instead.
type Settled struct{}

// Export asks the engine for the values of some of its entries, by number,
// and the selected parts' bytes. Its bundle sends each row the service merged
// over this connection, and that hasn't changed since, as a held row
// (Upload.Merged). In an export that selects parts, a held row keeps its
// links to the rows below it, and a part can sit on it. The Cloud's merge
// refuses the whole bundle as stale if it finds no live entry for any held
// row, or that entry lacks a part the export puts on the held row,
// and commits nothing; the service then sends Upload without Merged, and
// asks for the roots again.
type Export struct {
	Roots   []uint64       `json:"roots"`
	Outputs []ExportOutput `json:"outputs,omitempty"`
}

// ExportOutput selects one part of an entry for upload.
type ExportOutput struct {
	Number  uint64               `json:"number"`
	Address PersistedPartAddress `json:"address"`
}

// SkipReason says why a root was left out of an export or a merge.
type SkipReason string

const (
	// SkipGone: the engine no longer has the entry.
	SkipGone SkipReason = "gone"
	// SkipBusy: the entry could not be captured now; the engine sends Ready
	// for it once it can be. The skip's Message says what was busy.
	SkipBusy SkipReason = "busy"
	// SkipRefused: the engine refused to capture the entry, and would again;
	// the skip's Message says why.
	SkipRefused SkipReason = "refused"
	// SkipExpired: a merged root had expired when the merge decided.
	SkipExpired SkipReason = "expired"
)

// Exported answers Export. Bundle is nil when no root survived. The engine
// keeps the bundle's chains open under ExportID until Upload, or until the
// connection ends. The bundle's records carry no offers of parts: an
// engine's offers are the Cloud's own, and its parts go as the bundle's
// outputs.
type Exported[R any] struct {
	ExportID string        `json:"exportID,omitempty"`
	Bundle   *Bundle[R]    `json:"bundle,omitempty"`
	Skipped  []SkippedRoot `json:"skipped,omitempty"`
}

// SkippedRoot is an exported root left out, by number. Message is the
// engine's error for a busy or refused root, cut to a bounded length.
type SkippedRoot struct {
	Number  uint64     `json:"number"`
	Reason  SkipReason `json:"reason"`
	Message string     `json:"message,omitempty"`
}

// Upload gives the engine one presigned PUT per blob the service needs from
// an export, and one per pack of small blobs it needs stored together. An
// upload with neither needs nothing, and the engine releases the chains.
//
// Merged says the service merged the export's bundle into the Cloud. The
// engine then knows the rows the bundle carried in full, for this
// connection's later exports. An Upload without Merged, for a merge that
// failed, was refused as stale or was skipped, makes the rows the bundle held
// unknown again, so that the next export of the same roots carries them in
// full. It holds nothing that export carried or held; it can hold rows below
// them that earlier merges proved.
//
// Stale, on an Upload without Merged for a merge refused as stale, names by
// the engine's numbers the held rows the Cloud found stale: only those become
// unknown, and the bundle's other held rows stay known. The Cloud names every
// held row stale by one check of the merge; one stale by another check is
// named by the next export's refusal, so each refusal makes at least one row
// unknown until the export merges.
type Upload struct {
	ExportID string                   `json:"exportID"`
	URLs     map[digest.Digest]string `json:"urls"`
	Packs    []UploadPack             `json:"packs,omitempty"`
	Merged   bool                     `json:"merged,omitempty"`
	Stale    []uint64                 `json:"stale,omitempty"`
}

// UploadPack is one pack to upload: its ID, its presigned PUT, and its
// members in order. The engine PUTs the pack's header, then each member.
type UploadPack struct {
	Pack    digest.Digest `json:"pack"`
	URL     string        `json:"url"`
	Members []pack.Member `json:"members"`
}

// Uploaded answers Upload. Done and Failed name blobs and packs; a pack is
// done or failed whole.
type Uploaded struct {
	Done   []digest.Digest `json:"done"`
	Failed []UploadFailure `json:"failed,omitempty"`
}

// UploadFailure is one blob or pack the engine could not upload.
type UploadFailure struct {
	Digest  digest.Digest `json:"digest"`
	Message string        `json:"message"`
}

// Merge gives the engine a bundle of the Cloud's values. Its rows' Numbers
// are the Cloud's numbers, and its outputs carry GET addresses. A held row
// names an entry that the engine is expected to hold (HeldRow). The rows a
// committed merge lands on are the Cloud's records, so the engine's later exports
// over the connection send them as held rows, as they do the rows of an export
// the service merged (Upload.Merged).
type Merge[R any] struct {
	Bundle Bundle[R] `json:"bundle"`
	// Lookup is the ID of the engine's Lookup this merge answers, or 0 for a
	// merge that answers none, such as one of roots lookups deferred. The
	// engine commits a merge that answers a lookup ahead of the others.
	Lookup uint64 `json:"lookup"`
}

// MarshalJSON encodes a merge with its bundle's layers and addresses listed
// once (ShareChainLayers): a merge of a large closure would otherwise
// list each shared base layer, with its address, once for every output on
// it, which put merges over MaxMessageBytes. The engine's merge gives each
// output its chain back (ResolveChainPrefixes).
func (m Merge[R]) MarshalJSON() ([]byte, error) {
	bundle, err := ShareChainLayers(m.Bundle)
	if err != nil {
		return nil, err
	}
	type merge Merge[R]
	return json.Marshal(merge{Bundle: bundle, Lookup: m.Lookup})
}

// Merged answers Merge with what the merge's commit left, read under the lock
// that decided it.
type Merged struct {
	// Generation and EngineTime (Unix nanoseconds) are the engine cache's
	// start count and clock at the commit. They order the reply's retention.
	Generation uint64         `json:"generation"`
	EngineTime int64          `json:"engineTime"`
	Values     []MergedValue  `json:"values"`
	Retained   []RetainedRoot `json:"retained"`
	Skipped    []SkippedValue `json:"skipped,omitempty"`
	// Stale are the bundle's held rows the engine didn't hold when the
	// merge decided: no entry that the row names, one with no value of
	// its own, or an expired one the row hasn't outlived. A reply with Stale
	// committed nothing, and its Values, Retained and Skipped are empty.
	Stale []Ordinal `json:"stale"`
	// Adopted are the engine's entries that took a run as the merge committed.
	Adopted []Adoption `json:"adopted,omitempty"`
}

// MergedValue is the engine entry a bundle record landed on, and its value
// state at the replacement count.
type MergedValue struct {
	Ordinal       Ordinal                `json:"ordinal"`
	Number        uint64                 `json:"number"`
	Replacements  uint64                 `json:"replacements"`
	ExpiresAtUnix int64                  `json:"expiresAtUnix"`
	Deps          []uint64               `json:"deps"`
	Complete      []PersistedPartAddress `json:"complete"`
	Offered       []PersistedPartAddress `json:"offered"`
	// Stored reports that the engine stored the value's record from the
	// bundle (dagql.MergedValue.Stored), not that it kept a value it had:
	// only then is the engine's copy the record the service sent it.
	Stored bool `json:"stored,omitempty"`
	// EntryName is what the entry is called. Its Value is left out only where the
	// entry holds the value of the row that landed on it, or is Unbound. It can be
	// there for one that holds the row's value too.
	EntryName
}

// RetainedRoot is a merged root the engine retains, until ExpiresAtUnix
// (0: never).
type RetainedRoot struct {
	Ordinal       Ordinal `json:"ordinal"`
	ExpiresAtUnix int64   `json:"expiresAtUnix"`
}

// SkippedValue is a bundle root left out, by ordinal.
type SkippedValue struct {
	Ordinal Ordinal    `json:"ordinal"`
	Reason  SkipReason `json:"reason"`
}

// Offer places the Cloud's parts on the engine's own entries, by the
// engine's numbers.
type Offer struct {
	Items []OfferItem `json:"items"`
}

// OfferItem offers parts to one engine entry. Each offer names one of the
// item entry's own parts; OfferedItem's Replacements and Deps are that
// entry's.
type OfferItem struct {
	Number uint64      `json:"number"`
	Offers []CloudPart `json:"offers"`
}

// CloudPart is one offered part and the Cloud counterpart of the entry its
// address resolves to (dagql.CloudPartOffer).
type CloudPart struct {
	Offer              PartOffer `json:"offer"`
	CloudNumber        uint64    `json:"cloudNumber"`
	CloudExpiresAtUnix int64     `json:"cloudExpiresAtUnix"`
	CloudStored        bool      `json:"cloudStored"`
}

// Offered answers Offer, one item per offered item, in order.
type Offered struct {
	Items []OfferedItem `json:"items"`
}

// OfferedItem answers one OfferItem: Gone, or the entry's replacement count
// and direct dependencies with each part's outcome, read where the outcome
// was decided.
type OfferedItem struct {
	Number       uint64        `json:"number"`
	Gone         bool          `json:"gone,omitempty"`
	Replacements uint64        `json:"replacements,omitempty"`
	Deps         []uint64      `json:"deps,omitempty"`
	Parts        []OfferedPart `json:"parts,omitempty"`
}

// OfferedPart is one offered part's outcome.
type OfferedPart struct {
	Address PersistedPartAddress `json:"address"`
	Outcome OfferOutcome         `json:"outcome"`
	Message string               `json:"message,omitempty"`
}

// OfferOutcome is what the engine did with an offered part.
type OfferOutcome string

const (
	OfferAccepted         OfferOutcome = "accepted"
	OfferAlreadyComplete  OfferOutcome = "alreadyComplete"
	OfferExecutionStarted OfferOutcome = "executionStarted"
	OfferUnavailable      OfferOutcome = "unavailable"
	OfferInvalid          OfferOutcome = "invalid"
)

// Renew asks the service for fresh download addresses of an offered chain's
// layers.
type Renew struct {
	RenewalKey string        `json:"renewalKey"`
	Layers     []ExportLayer `json:"layers"`
	NeededBlob digest.Digest `json:"neededBlob"`
	// Packs maps each of the layers stored in a pack to its pack's ID, as
	// the chain's offer carried them.
	Packs map[digest.Digest]digest.Digest `json:"packs,omitempty"`
}

// Renewed answers Renew: an address per layer, or Unavailable when a layer is
// missing.
type Renewed struct {
	Addresses   map[digest.Digest]BlobAddress `json:"addresses,omitempty"`
	Unavailable bool                          `json:"unavailable,omitempty"`
}

// The bounds of a Lookup.
const (
	// LookupMisses is the most misses one Lookup names.
	LookupMisses = 32
	// LookupExtras is the most extra digests one miss names.
	LookupExtras = 8
	// LookupInputDigests is the most digests a miss names one input by.
	LookupInputDigests = 8
)

// Lookup asks the service for the Cloud's values of calls the engine's cache
// missed. The service answers with what it found for each, and sends what
// it found as ordinary merges: one of its own, which names the lookup, a
// placement merge, or one already on its way.
type Lookup struct {
	Misses []LookupMiss `json:"misses"`
}

// LookupMiss is one call the engine's cache missed: its key, its extra digests,
// which the engine's own lookup tries after the key, and its term, which that
// lookup tries last: the call's self digest over its inputs, matched by their
// classes. Field names the call, for logs.
type LookupMiss struct {
	// Key is the call's K, or its O if it takes an unbound input.
	Key    digest.Digest   `json:"key"`
	Extra  []digest.Digest `json:"extra,omitempty"`
	Field  string          `json:"field,omitempty"`
	Self   digest.Digest   `json:"self,omitempty"`
	Inputs []LookupInput   `json:"inputs,omitempty"`
}

// LookupInput is one input of a missed call: at most LookupInputDigests digests
// that name it. The first is its V, or its O if it is unbound. The others are
// those that the engine knows its class by, such as a content digest.
type LookupInput struct {
	Digests []digest.Digest `json:"digests"`
	Unbound bool            `json:"unbound,omitempty"`
}

// LookedUp answers Lookup, one item per miss, in order, as soon as the
// service has resolved the misses. The merges that carry what it found go
// on their own, before or after the answer.
type LookedUp struct {
	Misses []LookedUpMiss `json:"misses"`
}

// LookedUpMiss is what the service found for one miss.
type LookedUpMiss struct {
	Status LookupStatus `json:"status"`
}

// LookupStatus is what the service does for a missed call.
type LookupStatus string

const (
	// LookupUnknown: the Cloud knows none of the call's digests.
	LookupUnknown LookupStatus = "unknown"
	// LookupNotStored: the Cloud has no stored, unexpired value of the call.
	LookupNotStored LookupStatus = "notStored"
	// LookupDeferred: the service sends nothing named for the miss now: the
	// Cloud may store a value of the call, which a merge carries if the
	// engine still lacks it, or the service had no room to look (a full
	// connection answers every miss deferred).
	LookupDeferred LookupStatus = "deferred"
)

// Restore asks the engine to fetch published files of its claims' sets and
// merge their parts (SetFile), each through the path a Merge takes. The
// engine merges heads and wholes on lanes of their own, side by side: the
// heads' lane takes, among the heads downloaded, each head's next part in
// turn, so heads downloaded by then land every first part before any second,
// the earliest to arrive first among equals; each whole merges on a
// lane of its own; and each file's parts merge in the file's order. So a
// head never waits for a whole, even one of another set that started first,
// nor for another head's later parts or its download. A restore can come at any time after Welcome. Nothing in
// a restore fails it: a file that can't be fetched, read or merged is
// reported in Restored, and leaves the engine as it was without it, but for
// the parts that merged.
//
// Claims say whose answers claims' sessions take first (ClaimSets). A restore
// can name no set, to say that alone.
type Restore struct {
	Sets   []RestoreSet `json:"sets"`
	Claims []ClaimSets  `json:"claims,omitempty"`
}

// RestoreSet is one claim's set: its head, its whole, or both. Check names
// the set's check, for logs only. Set names the set, as ClaimSets does; the
// engine records what the set's files answer under it (dagql.AnswerIndex).
type RestoreSet struct {
	Check string   `json:"check"`
	Set   string   `json:"set,omitempty"`
	Head  *SetFile `json:"head,omitempty"`
	Whole *SetFile `json:"whole,omitempty"`
}

// SetFile is one published file of a set: a chain of segments, each a set
// file's bytes of its own (setfile.go), whose parts merge one segment after
// another, in order, as one file's. A set's first file is one segment; one
// the service builds again from the file before it keeps that file's
// segments and adds one, which carries only the records that changed or
// are new. Digest is the chain's (SetFileChain), which names the file in
// Restored and Hello, Size its segments' bytes together, and Table the
// download addresses of the blobs and packs any segment's parts name.
type SetFile struct {
	Digest   digest.Digest    `json:"digest"`
	Size     int64            `json:"size"`
	Segments []SetFileSegment `json:"segments"`
	Table    AddressTable     `json:"table"`
}

// SetFileSegment is one segment of a set file: the digest and size of its
// bytes, its download address, and its role in the file.
type SetFileSegment struct {
	Digest  digest.Digest `json:"digest"`
	Size    int64         `json:"size"`
	Address BlobAddress   `json:"address"`
	Role    SetFileRole   `json:"role,omitempty"`
}

// SetFileRole is what a segment is in its file. A head's first part, what
// its check's run asks for first, is a segment of its own (SetFileFirst),
// and what a later build of the head adds to that part, its lead
// (SetFileLead), follows it and merges in the same turn of a restore's head
// lane as the first part's last part: a head's first part lands in its
// first turns, whatever else its file holds. The rest of a head as its full
// build wrote it, built holding the first part alone, is SetFileRest, and
// the set segment (SetFileSet) ends a file built again. Any other segment
// has no role.
type SetFileRole string

const (
	SetFileFirst SetFileRole = "first"
	SetFileLead  SetFileRole = "lead"
	SetFileRest  SetFileRole = "rest"
	SetFileSet   SetFileRole = "set"
)

// Restored answers Restore once every file it named is done, one item per
// file, as the restore named them, heads first. Generation and EngineTime are
// the engine cache's start count and clock when it answers, as Merged has
// them.
type Restored struct {
	Generation uint64         `json:"generation"`
	EngineTime int64          `json:"engineTime"`
	Files      []RestoredFile `json:"files"`
}

// RestoredFile is what the engine did with one file: Complete when every
// part merged, Already when this engine process had merged it whole and
// merged nothing this time. Parts counts the parts that merged, Records the
// records they carried, and Rows what their merges did with them.
// FirstCommit is the engine's clock, in Unix nanoseconds, when its first
// part committed; FirstPart, when the last part of a head's first part
// committed, its segments of the roles SetFileFirst and SetFileLead, 0 for a
// file with none or one that stopped before; and Error is what stopped it,
// if anything did.
//
// Entries, set when Complete, are the engine entries the file's records
// landed on, by the numbers the engine's rows, replies and prune events
// name them by: one for each record the file carries in full
// (a value with no Held), in the order of its first appearance, segment by
// segment, part by part and within a part in its bundle's Rows order. A
// record a later part carries again in full, as a later segment carries
// one that changed, keeps its place and takes the entry its later copy
// landed on. A record that landed on no entry is 0. A root that had expired
// lands as any record does, on an entry the engine releases when the file
// ends, unless an unexpired root of the file retains or needs it: its number
// then names an entry the cache no longer has. CompleteParts, with
// PartsTable, are the parts each of
// those entries had complete as the merge of the record's last copy that
// landed left it (PackCompleteParts): the engine's own parts for a record
// it kept. Both
// are set when Entries is, and empty when no entry has a complete part.
//
// Adopted are the engine's entries that took a run as the file's parts merged.
// They are set whether or not the file is Complete, and the engine's next spans
// name them too. Others are the entries of Entries that may not hold the value of
// the record that landed on them, and are set when Entries is: every other entry
// of Entries holds it.
//
// With Already, all five are what this engine process's merge of the file
// answered, on this connection or an earlier one.
type RestoredFile struct {
	Digest      digest.Digest `json:"digest"`
	Complete    bool          `json:"complete,omitempty"`
	Already     bool          `json:"already,omitempty"`
	Parts       int           `json:"parts"`
	Records     int           `json:"records"`
	Rows        RowCounts     `json:"rows"`
	FirstCommit int64         `json:"firstCommit,omitempty"`
	FirstPart   int64         `json:"firstPart,omitempty"`
	Error       string        `json:"error,omitempty"`
	Entries     EntryNumbers  `json:"entries,omitempty"`

	PartsTable    []PersistedPartAddress `json:"partsTable,omitempty"`
	CompleteParts []byte                 `json:"completeParts,omitempty"`

	Adopted []Adoption   `json:"adopted,omitempty"`
	Others  []OtherValue `json:"others,omitempty"`
}

// OtherValue is an engine's entry that a file's record landed on and that may
// not hold the record's value, at its replacement count. It always has a Value,
// unless it is Unbound.
type OtherValue struct {
	Number       uint64 `json:"number"`
	Replacements uint64 `json:"replacements,omitempty"`
	EntryName
}

// RowCounts counts merged records by what their merge did with each
// (dagql.MergeRowCounts).
type RowCounts struct {
	Held     int `json:"held,omitempty"`
	Kept     int `json:"kept,omitempty"`
	Created  int `json:"created,omitempty"`
	Replaced int `json:"replaced,omitempty"`
	Retired  int `json:"retired,omitempty"`
}

// AddressTable is a set file's download addresses: one for each blob and
// pack its parts' outputs name, by the layer's digest or the pack's ID. A
// set file carries none of its own, so that only the table is signed again
// as addresses expire. One the store couldn't sign is left out: a read of
// its layer renews it, by its chain's renewal key. One the service's records
// say the store no longer has is in Gone, and is signed for no one.
type AddressTable struct {
	Blobs map[digest.Digest]BlobAddress `json:"blobs,omitempty"`
	Packs map[digest.Digest]BlobAddress `json:"packs,omitempty"`
	Gone  GoneObjects                   `json:"gone,omitzero"`
}

// GoneObjects are the blobs, by digest, and the packs, by ID, that a set
// file's parts name and the service's own records say the store no longer
// has. The engine offers no part of a chain that names one, so that none is
// read, or asked of the service to renew, once the service has said it is gone.
type GoneObjects struct {
	Blobs []digest.Digest `json:"blobs,omitempty"`
	Packs []digest.Digest `json:"packs,omitempty"`
}
