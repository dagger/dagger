package dagql

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/dagger/dagger/dagql/call"
)

// PersistEncodeContext is the explicit context handed to every persisted
// object, list and lazy codec while a row is being encoded. It names the row
// being encoded (its ID and recorded call) and supplies the only two reference
// operations a codec may use: ResultRef, which turns an attached result into
// its exact local row ID, and CallID, which preserves a typed call ID in its
// original handle or recipe form. Neither operation establishes value
// equality; both only describe references the row already owns.
type PersistEncodeContext struct {
	cache     PersistedObjectCache
	resultID  uint64
	call      *ResultCall
	path      PersistedRefPath
	quiescent bool
	// parts, when set, collects the complete parts of the row's objects
	// instead of encoding them.
	parts *partDescription
}

type quiescentPersistKey struct{}

// NewPersistEncodeContext returns an encode context for one owner row. cache
// may be nil for detached encoding, in which case every ResultRef fails: a
// detached codec cannot describe row references.
func NewPersistEncodeContext(cache PersistedObjectCache, resultID uint64, call *ResultCall) *PersistEncodeContext {
	return &PersistEncodeContext{cache: cache, resultID: resultID, call: call}
}

// Quiescent reports whether the shutdown persister is encoding after cache
// operations drained. Codecs may wait for transient read-only latch holders
// in this case. Live capture and detached encoding must not wait for bodies.
func (enc *PersistEncodeContext) Quiescent() bool {
	return enc != nil && enc.quiescent
}

// ResultID is the row being encoded, or zero for a detached (inline) value.
func (enc *PersistEncodeContext) ResultID() uint64 {
	if enc == nil {
		return 0
	}
	return enc.resultID
}

// Call is the recorded call of the row being encoded, if known.
func (enc *PersistEncodeContext) Call() *ResultCall {
	if enc == nil {
		return nil
	}
	return enc.call
}

// Cache exposes the row-identity lookup used by this context.
func (enc *PersistEncodeContext) Cache() PersistedObjectCache {
	if enc == nil {
		return nil
	}
	return enc.cache
}

// ReceiverValue returns the value of the result the row's recorded call was
// made on and that result's row, or a nil value and zero when the call has no
// receiver or the cache holds no decoded value for it. A codec whose value is
// derived from its receiver's, as each step of a chain is from the one
// before, uses it to encode only what differs and name the receiver's row for
// the rest: the receiver is a dependency of the row, so the row already owns
// it. Nothing is loaded or decoded.
func (enc *PersistEncodeContext) ReceiverValue() (Typed, uint64) {
	if enc == nil || enc.call == nil || enc.call.Receiver == nil {
		return nil, 0
	}
	ref := enc.call.Receiver
	if ref.ResultID == 0 || ref.shared == nil || uint64(ref.shared.id) != ref.ResultID {
		return nil, 0
	}
	self := ref.shared.loadSelf()
	if self == nil {
		return nil, 0
	}
	return self, ref.ResultID
}

// ResultRef returns the attached local row ID of res. A result that is not
// cache-backed cannot be referenced and is an error: codecs record references
// only to rows that attachment already owns.
func (enc *PersistEncodeContext) ResultRef(res AnyResult) (uint64, error) {
	if enc == nil || enc.cache == nil {
		return 0, fmt.Errorf("persist encode result ref: nil cache")
	}
	if res == nil {
		return 0, fmt.Errorf("persist encode result ref: nil result")
	}
	return enc.cache.PersistedResultID(res)
}

// CallID preserves a typed call ID in its tagged form. Handle-form IDs keep
// their local row identity and exact recursive type; recipe-form IDs keep their
// call description. Nothing is executed or loaded.
func (enc *PersistEncodeContext) CallID(id *call.ID) (string, error) {
	_ = enc
	if id == nil {
		return "", fmt.Errorf("persist encode call ID: nil ID")
	}
	return id.Encode()
}

// SnapshotRole records a declared storage role for the owner row. It only
// validates the declaration; storage is never opened.
func (enc *PersistEncodeContext) SnapshotRole(role, refKey string) (PersistedSnapshotRefLink, error) {
	_ = enc
	if role == "" {
		return PersistedSnapshotRefLink{}, fmt.Errorf("persist encode snapshot role: empty role")
	}
	if refKey == "" {
		return PersistedSnapshotRefLink{}, fmt.Errorf("persist encode snapshot role %q: empty snapshot identity", role)
	}
	return PersistedSnapshotRefLink{RefKey: refKey, Role: role}, nil
}

// PayloadVisit is the visit a record's payload walk makes of the object this
// context encodes, with links as its encoding's snapshot links and no payload.
func (enc *PersistEncodeContext) PayloadVisit(links []PersistedSnapshotRefLink) PersistedPayloadVisit {
	v := PersistedPayloadVisit{Version: persistedResultEnvelopeVersion, Call: enc.Call(), SnapshotLinks: links}
	if enc != nil {
		v.Path = enc.path
	}
	return v
}

// item returns the context for an inline list item of this row.
func (enc *PersistEncodeContext) item(itemCall *ResultCall, index int) *PersistEncodeContext {
	return &PersistEncodeContext{
		cache:     enc.Cache(),
		call:      itemCall,
		path:      enc.path.Field("items").Index(index),
		quiescent: enc.Quiescent(),
		parts:     enc.parts,
	}
}

// PersistDecodeContext is the explicit context handed to every persisted
// object, list and lazy decoder. It names the row being decoded, its recorded
// call and the defining server, and supplies exact reference loads.
type copiedDecodeRolesKey struct{}
type copiedDecodeRoles struct {
	ResultID uint64
	Links    []PersistedSnapshotRefLink
	Imported bool
	// ArmRecipe is set for a row whose record came from another engine and
	// holds no download address for any of its parts: a pending value then
	// decodes with its recipe armed, as local persistence decodes one, so that
	// it evaluates as a local lazy result does.
	ArmRecipe bool
	Host      *PartHost
}

type PersistedSnapshotScope struct {
	OwnerResultID uint64
	OutputPath    PersistedRefPath
}

type PersistDecodeContext struct {
	scope     PersistedSnapshotScope
	cleanup   *OnReleaseFunc
	roles     *copiedDecodeRoles
	imported  bool
	armRecipe bool
	host      *PartHost
	server    *Server
	resultID  uint64
	call      *ResultCall
}

// NewPersistDecodeContext returns a decode context for one owner row. dag is
// the defining server; it may be nil only when the payload declares no
// references and needs no schema.
func NewPersistDecodeContext(dag *Server, resultID uint64, call *ResultCall) *PersistDecodeContext {
	return &PersistDecodeContext{server: dag, resultID: resultID, call: call, scope: PersistedSnapshotScope{OwnerResultID: resultID}}
}

// WithSnapshotRoles supplies an authoritative copied desired map, including empty.
func (dec *PersistDecodeContext) WithSnapshotRoles(links []PersistedSnapshotRefLink) *PersistDecodeContext {
	copy := *dec
	copy.roles = &copiedDecodeRoles{ResultID: dec.scope.OwnerResultID, Links: cloneSnapshotRefLinks(links)}
	return &copy
}

// Server is the defining server for the row being decoded.
func (dec *PersistDecodeContext) Server() *Server {
	if dec == nil {
		return nil
	}
	return dec.server
}

// ResultID is the row being decoded, or zero for an inline value.
func (dec *PersistDecodeContext) ResultID() uint64 {
	if dec == nil {
		return 0
	}
	return dec.resultID
}

// Call is the recorded call of the row being decoded.
func (dec *PersistDecodeContext) Call() *ResultCall {
	if dec == nil {
		return nil
	}
	return dec.call
}

// ResultRef loads the exact local row named by resultID. Zero is explicit
// absence and returns a nil result. The load never substitutes a
// session-selected equivalent; the outer client load still enforces
// transitive resource requirements before serving the owner.
//
// The context borrows the lifetime of the decode that created it: that
// decode already runs inside an admitted cache operation (the owner's load or
// import), so child loads use the internal loader and never begin a new
// operation. A close that started after the owner was admitted therefore
// waits for the child load instead of failing it with ErrCacheClosed, exactly
// as the previous internal object loader behaved; external loads that begin
// after close remain rejected.
func (dec *PersistDecodeContext) ResultRef(ctx context.Context, resultID uint64) (AnyResult, error) {
	if resultID == 0 {
		return nil, nil
	}
	if dec == nil || dec.server == nil {
		return nil, fmt.Errorf("persist decode result ref %d: referenced result requires a dagql server", resultID)
	}
	cache, err := EngineCache(ctx)
	if err != nil {
		return nil, fmt.Errorf("persist decode result ref %d: %w", resultID, err)
	}
	return cache.loadResultByResultID(ctx, "", dec.server, resultID)
}

// HeldResultRef returns a reference to a held dependency without decoding
// it. Use only to retain the row and check session requirements, never as
// a loaded value. A session still has to load it before use.
func (dec *PersistDecodeContext) HeldResultRef(ctx context.Context, resultID uint64) (AnyResult, error) {
	cache, err := EngineCache(ctx)
	if err != nil {
		return nil, err
	}
	lookup, err := cache.sharedResultByResultID(ctx, "", sharedResultID(resultID), sharedResultLookupExact)
	if err != nil {
		return nil, err
	}
	return Result[Typed]{shared: lookup.res}, nil
}

// ResultCall returns the recorded call of the exact local row named by
// resultID, without decoding the row's value: a decoder that needs only what
// a referenced row's call says, such as its type and the module that defines
// it, leaves the value for whoever uses it to load.
func (dec *PersistDecodeContext) ResultCall(ctx context.Context, resultID uint64) (*ResultCall, error) {
	if resultID == 0 {
		return nil, fmt.Errorf("persist decode result call: zero result ID")
	}
	cache, err := EngineCache(ctx)
	if err != nil {
		return nil, fmt.Errorf("persist decode result call %d: %w", resultID, err)
	}
	return cache.loadResultCallByResultID(ctx, "", resultID)
}

// ErrPersistedDecodeMiss marks, wrapped in a decoder's error, a saved value
// that can no longer be rebuilt and whose loss costs only its reuse: what it
// refers to is gone or changed, or it was written by a build that encoded it
// differently. A lookup that chose the entry then misses instead of failing,
// takes the entry back so that no later lookup chooses it, and the call runs
// again, as it would have had the value never been saved.
var ErrPersistedDecodeMiss = errors.New("saved value cannot be rebuilt")

// CallID restores a typed call ID from its tagged form. The empty string is
// explicit absence.
func (dec *PersistDecodeContext) CallID(raw string) (*call.ID, error) {
	_ = dec
	if raw == "" {
		return nil, nil
	}
	var id call.ID
	if err := id.Decode(raw); err != nil {
		return nil, fmt.Errorf("persist decode call ID: %w", err)
	}
	return &id, nil
}

// SnapshotRoles returns the declared storage roles recorded for the owner row.
func (dec *PersistDecodeContext) SnapshotScope() PersistedSnapshotScope {
	if dec == nil {
		return PersistedSnapshotScope{}
	}
	return PersistedSnapshotScope{OwnerResultID: dec.scope.OwnerResultID, OutputPath: slices.Clone(dec.scope.OutputPath)}
}

func (dec *PersistDecodeContext) SnapshotRoles(ctx context.Context) ([]PersistedSnapshotRefLink, error) {
	if dec == nil || dec.scope.OwnerResultID == 0 {
		return nil, fmt.Errorf("persist decode snapshot roles: zero storage owner")
	}
	var links []PersistedSnapshotRefLink
	if dec.roles != nil {
		if dec.roles.ResultID != dec.scope.OwnerResultID {
			return nil, fmt.Errorf("persist decode snapshot roles: carrier owner mismatch")
		}
		links = dec.roles.Links
	} else {
		if len(dec.scope.OutputPath) != 0 {
			return nil, fmt.Errorf("persist decode inline snapshot scope: missing owner carrier")
		}
		cache, err := EngineCache(ctx)
		if err != nil {
			return nil, err
		}
		links, err = cache.PersistedSnapshotLinksByResultID(ctx, dec.scope.OwnerResultID)
		if err != nil {
			return nil, err
		}
	}
	path, err := canonicalPath(dec.scope.OutputPath)
	if err != nil {
		return nil, err
	}
	var selected []PersistedSnapshotRefLink
	for _, link := range links {
		key, err := snapshotLinkKey(link)
		if err != nil {
			return nil, err
		}
		if key.Path == path {
			selected = append(selected, link)
		}
	}
	selected = cloneSnapshotRefLinks(selected)
	for i := range selected {
		selected[i].OutputPath = nil
	}
	return selected, nil
}

// SnapshotRole resolves one declared storage role of the owner row. It only
// returns the recorded identity; storage is never opened here.
func (dec *PersistDecodeContext) SnapshotRole(ctx context.Context, role string) (PersistedSnapshotRefLink, error) {
	links, err := dec.SnapshotRoles(ctx)
	if err != nil {
		return PersistedSnapshotRefLink{}, err
	}
	for _, link := range links {
		if link.Role == role {
			return link, nil
		}
	}
	return PersistedSnapshotRefLink{}, fmt.Errorf("missing persisted snapshot link role %q for owner %d path %s", role, dec.scope.OwnerResultID, dec.scope.OutputPath)
}

// item returns the context for an inline list item of this row.
func (dec *PersistDecodeContext) item(itemCall *ResultCall, index int) *PersistDecodeContext {
	scope := PersistedSnapshotScope{OwnerResultID: dec.scope.OwnerResultID, OutputPath: dec.scope.OutputPath.Field("items").Index(index)}
	var host *PartHost
	if dec.host != nil {
		host = dec.host.at(scope.OutputPath)
	}
	return &PersistDecodeContext{server: dec.Server(), call: itemCall, imported: dec.imported, armRecipe: dec.armRecipe, host: host, scope: scope, roles: dec.roles, cleanup: dec.cleanup}
}

// DecodeLosslessJSON decodes exactly one JSON value, keeping numbers as
// json.Number so integers outside the float64 mantissa survive. Trailing
// content after the value is an error.
func DecodeLosslessJSON(raw []byte) (any, error) {
	var value any
	if err := UnmarshalLosslessJSON(raw, &value); err != nil {
		return nil, err
	}
	return value, nil
}

// UnmarshalLosslessJSON decodes exactly one JSON value into dst, keeping
// untyped numbers as json.Number.
func UnmarshalLosslessJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("trailing data after JSON value")
		}
		return fmt.Errorf("trailing data after JSON value: %w", err)
	}
	return nil
}

// PersistedRefKind classifies a declared reference position.
type PersistedRefKind string

const (
	// PersistedRefSelf is the envelope's own row identity. It is not an
	// ownership edge.
	PersistedRefSelf PersistedRefKind = "self"
	// PersistedRefChild is a required child row the owner depends on.
	PersistedRefChild PersistedRefKind = "child"
	// PersistedRefCall is a descriptive result reference inside a recorded
	// call frame. Nonzero refs keep their existing dependency ownership;
	// digest-only call descriptions add no row.
	PersistedRefCall PersistedRefKind = "call"
	// PersistedRefOutputRole is an immutable output storage role of the owner
	// row, described by a transferable snapshot identity.
	PersistedRefOutputRole PersistedRefKind = "output_role"
	// PersistedRefLocalBacking is a local mutable backing role of the owner
	// row. Its identity is engine-local configuration, never transferred.
	PersistedRefLocalBacking PersistedRefKind = "local_backing"
)

// PersistedRefPathElem is one declared position: a field name or a list
// index relative to the enclosing owner.
type PersistedRefPathElem struct {
	Field   string `json:"field,omitempty"`
	Index   int    `json:"index,omitempty"`
	IsIndex bool   `json:"isIndex,omitempty"`
}

// PersistedRefPath is the declared position of a reference relative to its
// exact owner row, interpreted by codec family and envelope version.
type PersistedRefPath []PersistedRefPathElem

// Field appends a declared field position.
func (p PersistedRefPath) Field(name string) PersistedRefPath {
	cp := make(PersistedRefPath, len(p), len(p)+1)
	copy(cp, p)
	return append(cp, PersistedRefPathElem{Field: name})
}

// Index appends a declared list position.
func (p PersistedRefPath) Index(i int) PersistedRefPath {
	cp := make(PersistedRefPath, len(p), len(p)+1)
	copy(cp, p)
	return append(cp, PersistedRefPathElem{Index: i, IsIndex: true})
}

func (p PersistedRefPath) String() string {
	var sb strings.Builder
	for _, elem := range p {
		if elem.IsIndex {
			sb.WriteString("[" + strconv.Itoa(elem.Index) + "]")
			continue
		}
		if sb.Len() > 0 {
			sb.WriteString(".")
		}
		sb.WriteString(elem.Field)
	}
	return sb.String()
}

// PersistedRef is one declared reference reported by VisitEncodedReferences.
// Row references carry ResultID; storage roles carry Role and RefKey. A
// visitor may replace ResultID or RefKey to relocate the reference; every other
// field is descriptive.
type PersistedRef struct {
	// RecipeID is present only for a declared recipe-form call ID. Its
	// numeric ResultID is zero; a visitor may replace the immutable DAG.
	RecipeID *call.ID
	Kind     PersistedRefKind
	Path     PersistedRefPath
	ResultID uint64
	Role     string
	RefKey   string
}

// PersistedRefVisitor observes or rewrites one declared reference.
type PersistedRefVisitor func(ref *PersistedRef) error

// VisitPersistedRow reports a row reference at path and writes back a
// replacement. It is the shared helper for codec family visitors.
func VisitPersistedRow(visit PersistedRefVisitor, kind PersistedRefKind, path PersistedRefPath, id *uint64) (bool, error) {
	if id == nil || *id == 0 {
		return false, nil
	}
	ref := PersistedRef{Kind: kind, Path: path, ResultID: *id}
	if err := visit(&ref); err != nil {
		return false, err
	}
	if ref.ResultID == 0 {
		return false, fmt.Errorf("persisted reference %s: replaced row %d with zero", path, *id)
	}
	changed := ref.ResultID != *id
	*id = ref.ResultID
	return changed, nil
}

// VisitPersistedCallID reports the row reference inside a handle-form typed
// call ID and writes back a replacement with the same exact type. Recipe-form
// IDs are typed call descriptions with no row references and pass through
// untouched.
func VisitPersistedCallID(visit PersistedRefVisitor, kind PersistedRefKind, path PersistedRefPath, raw *string) (bool, error) {
	if raw == nil || *raw == "" {
		return false, nil
	}
	var id call.ID
	if err := id.Decode(*raw); err != nil {
		return false, fmt.Errorf("persisted reference %s: decode call ID: %w", path, err)
	}
	if !id.IsHandle() {
		ref := PersistedRef{Kind: PersistedRefCall, Path: path, RecipeID: &id}
		if err := visit(&ref); err != nil {
			return false, err
		}
		if ref.RecipeID == &id {
			return false, nil
		}
		if ref.RecipeID == nil || ref.RecipeID.IsHandle() {
			return false, fmt.Errorf("invalid rewritten recipe ID at %s", path)
		}
		rewritten, err := ref.RecipeID.Encode()
		if err != nil {
			return false, err
		}
		changed := rewritten != *raw
		*raw = rewritten
		return changed, nil
	}
	resultID := id.EngineResultID()
	if resultID == 0 {
		return false, nil
	}
	changed, err := VisitPersistedRow(visit, kind, path, &resultID)
	if err != nil || !changed {
		return false, err
	}
	encoded, err := call.NewEngineResultID(resultID, id.Type()).Encode()
	if err != nil {
		return false, fmt.Errorf("persisted reference %s: encode call ID: %w", path, err)
	}
	*raw = encoded
	return true, nil
}

// VisitPersistedSnapshotRoles reports every declared storage role of the owner
// row with one classification and writes back replaced identities in place.
func VisitPersistedSnapshotRoles(visit PersistedRefVisitor, kind PersistedRefKind, path PersistedRefPath, links []PersistedSnapshotRefLink) error {
	for i := range links {
		ref := PersistedRef{Kind: kind, Path: path.Field("snapshotLinks").Index(i), Role: links[i].Role, RefKey: links[i].RefKey}
		if err := visit(&ref); err != nil {
			return err
		}
		if ref.Role != links[i].Role || !slices.Equal(ref.Path, path.Field("snapshotLinks").Index(i)) {
			return fmt.Errorf("snapshot visitor changed declared role or path")
		}
		if ref.RefKey == "" {
			return fmt.Errorf("persisted snapshot role %q: replaced identity with empty key", links[i].Role)
		}
		links[i].RefKey = ref.RefKey
	}
	return nil
}

// PersistedPayloadVisit is the input to a codec family's reference visitor:
// the envelope version, the owner's recorded call, the declared position of
// the payload, its bytes and the owner's storage links. SnapshotLinks may be
// rewritten in place through VisitPersistedSnapshotRoles.
type PersistedPayloadVisit struct {
	Version       int
	Call          *ResultCall
	Path          PersistedRefPath
	Payload       json.RawMessage
	SnapshotLinks []PersistedSnapshotRefLink
	// Memo, when set, is shared by the steps of one pass that each read this
	// payload, so that a codec can decode it once (PayloadMemo).
	Memo *PayloadMemo
	// ReferencesVisitedApart says the caller visits the payload's references
	// itself, with at least the checks a validation's visit makes, so
	// ValidateForeign needn't visit them too.
	ReferencesVisitedApart bool
}

// PayloadMemo carries a codec's decode of one payload between the steps of
// one pass that read it, such as a merge's validation, part mapping and part
// description: the first step to decode the payload keeps its decode in
// Value, and the next reuse it instead of decoding the same bytes again. A
// codec that reuses Value must not change it, but for a family's reference
// visitor, which a pass runs after every other step that reads the payload
// (visitMemoEncodedReferences): the visitor takes the decode, walks its
// references in place, and leaves the memo empty.
type PayloadMemo struct {
	Value any
}

// PersistedPayloadVisitor walks the declared references of one codec family's
// payload without constructing the typed value. It returns the payload,
// rewritten only when a reference was replaced. It performs no provider,
// schema, filesystem or execution work.
type PersistedPayloadVisitor interface {
	VisitPersistedReferences(v PersistedPayloadVisit, visit PersistedRefVisitor) (json.RawMessage, error)
}

// PersistedNoReferences is the visitor for a family whose payload declares no
// references and no storage roles.
type PersistedNoReferences struct{}

func (PersistedNoReferences) VisitPersistedReferences(v PersistedPayloadVisit, _ PersistedRefVisitor) (json.RawMessage, error) {
	if len(v.SnapshotLinks) > 0 {
		return nil, fmt.Errorf("persisted payload at %q declares no references but has %d snapshot links", v.Path, len(v.SnapshotLinks))
	}
	return v.Payload, nil
}

// PersistedObjectFamily identifies one Go payload family: the codec that
// produced an object envelope's bytes. TypeName identifies the GraphQL value;
// the family identifies how its bytes are read.
type PersistedObjectFamily struct {
	// Name is the stable family identifier written into envelopes.
	Name string
	// Typed is a zero value of the Go type whose codec produces this family.
	Typed Typed
	// Visitor walks the family's declared references.
	Visitor  PersistedPayloadVisitor
	Transfer PersistedTransferCodec
}

var (
	persistedFamiliesMu     sync.RWMutex
	persistedFamiliesByName = map[string]PersistedObjectFamily{}
	persistedFamiliesByType = map[reflect.Type]PersistedObjectFamily{}
)

// RegisterPersistedObjectFamily registers a codec family at initialization.
// Registration is independent of schema installation: user schemas add
// GraphQL types, never payload families. Duplicate names or Go types panic.
func RegisterPersistedObjectFamily(family PersistedObjectFamily) {
	if family.Name == "" {
		panic("persisted object family: empty name")
	}
	if family.Typed == nil {
		panic(fmt.Sprintf("persisted object family %q: nil typed value", family.Name))
	}
	if family.Visitor == nil {
		panic(fmt.Sprintf("persisted object family %q: nil visitor", family.Name))
	}
	goType := reflect.TypeOf(family.Typed)
	persistedFamiliesMu.Lock()
	defer persistedFamiliesMu.Unlock()
	if _, dup := persistedFamiliesByName[family.Name]; dup {
		panic(fmt.Sprintf("persisted object family %q registered twice", family.Name))
	}
	if existing, dup := persistedFamiliesByType[goType]; dup {
		panic(fmt.Sprintf("persisted object family %q: Go type %s already registered as %q", family.Name, goType, existing.Name))
	}
	persistedFamiliesByName[family.Name] = family
	persistedFamiliesByType[goType] = family
}

// PersistedObjectFamilyFor returns the family registered for the Go type of
// self.
func PersistedObjectFamilyFor(self Typed) (PersistedObjectFamily, bool) {
	if self == nil {
		return PersistedObjectFamily{}, false
	}
	persistedFamiliesMu.RLock()
	defer persistedFamiliesMu.RUnlock()
	family, ok := persistedFamiliesByType[reflect.TypeOf(self)]
	return family, ok
}

// PersistedObjectFamilyByName returns the registered family with that name.
func PersistedObjectFamilyByName(name string) (PersistedObjectFamily, bool) {
	persistedFamiliesMu.RLock()
	defer persistedFamiliesMu.RUnlock()
	family, ok := persistedFamiliesByName[name]
	return family, ok
}

// PersistedObjectFamilies lists every registered family, sorted by name.
func PersistedObjectFamilies() []PersistedObjectFamily {
	persistedFamiliesMu.RLock()
	defer persistedFamiliesMu.RUnlock()
	families := make([]PersistedObjectFamily, 0, len(persistedFamiliesByName))
	for _, family := range persistedFamiliesByName {
		families = append(families, family)
	}
	sort.Slice(families, func(i, j int) bool { return families[i].Name < families[j].Name })
	return families
}

// PersistedRecord is one persisted row as the reference visitor sees it: its
// identity, generic envelope, recorded call and declared storage links.
type PersistedRecord struct {
	ResultID      uint64                     `json:"resultID"`
	Envelope      PersistedResultEnvelope    `json:"envelope"`
	Call          *ResultCall                `json:"call"`
	SnapshotLinks []PersistedSnapshotRefLink `json:"snapshotLinks,omitempty"`
}

// VisitEncodedReferences walks every declared reference of one persisted row:
// its own identity, list item rows, object payload references through the
// registered family visitor, recorded call references, and storage roles. The
// visitor may replace row identities and storage keys; the returned record
// carries the rewritten forms and the input is left untouched. Shared call
// subgraphs stay shared. No schema, provider, storage or typed construction is
// involved.
func VisitEncodedReferences(rec PersistedRecord, visit PersistedRefVisitor) (PersistedRecord, error) {
	return visitMemoEncodedReferences(rec, nil, visit)
}

// visitMemoEncodedReferences is VisitEncodedReferences for a pass that has
// read the record's payloads already, sharing their decodes in memos
// (payloadMemos): each payload's scope check and its family's visitor read
// the decode a step before them kept there, and the visitor takes it
// (PayloadMemo), so it is the pass's last read of the record's payloads.
// With no memos, each object payload's scope check and visitor still share
// one decode.
func visitMemoEncodedReferences(rec PersistedRecord, memos payloadMemos, visit PersistedRefVisitor) (PersistedRecord, error) {
	if visit == nil {
		return PersistedRecord{}, fmt.Errorf("visit encoded references: nil visitor")
	}
	out := PersistedRecord{
		ResultID:      rec.ResultID,
		SnapshotLinks: cloneSnapshotRefLinks(rec.SnapshotLinks),
	}
	if rec.Envelope.ResultID != 0 && rec.Envelope.ResultID != rec.ResultID {
		return PersistedRecord{}, fmt.Errorf("visit encoded references: envelope names row %d but record is row %d", rec.Envelope.ResultID, rec.ResultID)
	}
	if rec.ResultID != 0 {
		if _, err := VisitPersistedRow(visit, PersistedRefSelf, nil, &out.ResultID); err != nil {
			return PersistedRecord{}, err
		}
	}
	scopes, err := partitionSnapshotLinks(rec.Envelope, out.SnapshotLinks)
	if err != nil {
		return PersistedRecord{}, err
	}
	env, err := visitPersistedEnvelope(rec.Envelope, rec.Call, scopes, nil, true, memos, visit)
	if err != nil {
		return PersistedRecord{}, err
	}
	if env.ResultID != 0 {
		// The root envelope repeats the owner identity already visited above.
		env.ResultID = out.ResultID
	}
	out.Envelope = env
	out.SnapshotLinks = scopes.links
	if rec.Call != nil {
		out.Call = rec.Call.clone()
		if err := visitResultCallReferences(out.Call, visit); err != nil {
			return PersistedRecord{}, err
		}
	}
	return out, nil
}

// visitEncodedPayloadReferences walks the declared references of a row's
// envelope, and its snapshot links, as VisitEncodedReferences does, but not
// the row's own identity or its recorded call, which it passes to the
// payload's family as its owner call: a record merged unprepared, whose
// identity and call are already the cache's, relocates only its payload at
// its first use (prepareFirstUseRecord). It returns the rewritten envelope,
// whose identity is rec's, and links.
func visitEncodedPayloadReferences(rec PersistedRecord, visit PersistedRefVisitor) (PersistedResultEnvelope, []PersistedSnapshotRefLink, error) {
	if visit == nil {
		return PersistedResultEnvelope{}, nil, fmt.Errorf("visit encoded payload references: nil visitor")
	}
	scopes, err := partitionSnapshotLinks(rec.Envelope, cloneSnapshotRefLinks(rec.SnapshotLinks))
	if err != nil {
		return PersistedResultEnvelope{}, nil, err
	}
	env, err := visitPersistedEnvelope(rec.Envelope, rec.Call, scopes, nil, true, nil, visit)
	if err != nil {
		return PersistedResultEnvelope{}, nil, err
	}
	env.ResultID = rec.Envelope.ResultID
	return env, scopes.links, nil
}

// visitPersistedEnvelope walks one envelope's references, an object
// payload's with the decode memos keep for its path, if any
// (visitMemoEncodedReferences).
func visitPersistedEnvelope(env PersistedResultEnvelope, ownerCall *ResultCall, scopes *snapshotLinkScopes, path PersistedRefPath, root bool, memos payloadMemos, visit PersistedRefVisitor) (PersistedResultEnvelope, error) {
	if env.Version != persistedResultEnvelopeVersion {
		return PersistedResultEnvelope{}, fmt.Errorf("visit persisted envelope at %q: unsupported version %d", path, env.Version)
	}
	if !root && (env.Imported || len(env.PendingOffers) != 0) {
		return PersistedResultEnvelope{}, fmt.Errorf("visit persisted envelope at %q: root metadata on inline value", path)
	}
	var err error
	env.PendingOffers, err = clonePartOffers(env.PendingOffers)
	if err != nil {
		return PersistedResultEnvelope{}, err
	}
	for i := range env.PendingOffers {
		if err := visitPersistedPartOffer(&env.PendingOffers[i], path.Field("pendingOffers").Index(i), visit); err != nil {
			return PersistedResultEnvelope{}, err
		}
	}
	if root && env.Kind == persistedResultKindRef {
		return PersistedResultEnvelope{}, fmt.Errorf("visit persisted envelope: root envelope cannot be a result reference")
	}

	switch env.Kind {
	case persistedResultKindNull, persistedResultKindScalar:
		if len(env.Items) != 0 || len(env.ObjectJSON) != 0 {
			return PersistedResultEnvelope{}, fmt.Errorf("visit persisted envelope at %q: %s kind carries a body", path, env.Kind)
		}
		return env, nil
	case persistedResultKindRef:
		if root {
			return PersistedResultEnvelope{}, fmt.Errorf("visit persisted envelope: root envelope cannot be a result reference")
		}
		if _, err := VisitPersistedRow(visit, PersistedRefChild, path, &env.ResultID); err != nil {
			return PersistedResultEnvelope{}, err
		}
		return env, nil
	case persistedResultKindObject:
		return visitPersistedObjectEnvelope(env, ownerCall, scopes, path, memos.at(path), visit)
	case persistedResultKindList:
		items := make([]PersistedResultEnvelope, len(env.Items))
		for i, item := range env.Items {
			itemCall := ownerCall
			if ownerCall != nil {
				itemCall = persistedListItemCall(ownerCall, i+1)
			}
			rewritten, err := visitPersistedEnvelope(item, itemCall, scopes, path.Field("items").Index(i), false, memos, visit)
			if err != nil {
				return PersistedResultEnvelope{}, err
			}
			items[i] = rewritten
		}
		env.Items = items
		return env, nil
	default:
		return PersistedResultEnvelope{}, fmt.Errorf("visit persisted envelope at %q: unsupported kind %q", path, env.Kind)
	}
}

// visitPersistedObjectEnvelope is visitPersistedEnvelope's object case: every
// storage role the owner declares is classified by its family exactly once.
// The payload's scope check and its family's visitor share memo, the
// payload's decode, which the visitor takes; with no memo, they share one of
// their own.
func visitPersistedObjectEnvelope(env PersistedResultEnvelope, ownerCall *ResultCall, scopes *snapshotLinkScopes, path PersistedRefPath, memo *PayloadMemo, visit PersistedRefVisitor) (PersistedResultEnvelope, error) {
	family, ok := PersistedObjectFamilyByName(env.ObjectCodec)
	if !ok {
		return PersistedResultEnvelope{}, fmt.Errorf("visit persisted envelope at %q: unknown object codec family %q for type %q", path, env.ObjectCodec, env.TypeName)
	}
	if memo == nil {
		memo = &PayloadMemo{}
	}
	payloadLinks := scopes.project(path)
	if validator, ok := family.Transfer.(interface {
		ValidateSnapshotScope(PersistedPayloadVisit) error
	}); ok {
		if err := validator.ValidateSnapshotScope(PersistedPayloadVisit{Version: env.Version, Call: ownerCall, Path: path, Payload: env.ObjectJSON, SnapshotLinks: cloneSnapshotRefLinks(payloadLinks), Memo: memo}); err != nil {
			return PersistedResultEnvelope{}, err
		}
	}
	// Every storage role the owner declares must be classified by its
	// family exactly once: an unreported role would keep an unrelocated
	// key silently, and a duplicate report could hide an omitted one.
	roleReports := make(map[string]int, len(payloadLinks))
	countingVisit := func(ref *PersistedRef) error {
		switch ref.Kind {
		case PersistedRefOutputRole, PersistedRefLocalBacking:
			if _, declared := roleReports[ref.Role]; !declared {
				return fmt.Errorf("storage role %q is not declared by the owner's snapshot links", ref.Role)
			}
			roleReports[ref.Role]++
		}
		return visit(ref)
	}
	for _, link := range payloadLinks {
		if _, dup := roleReports[link.Role]; dup {
			return PersistedResultEnvelope{}, fmt.Errorf("visit persisted %s payload at %q: storage role %q declared twice", family.Name, path, link.Role)
		}
		roleReports[link.Role] = 0
	}
	rewritten, err := family.Visitor.VisitPersistedReferences(PersistedPayloadVisit{
		Version:       env.Version,
		Call:          ownerCall,
		Path:          path.Field("objectJSON"),
		Payload:       env.ObjectJSON,
		SnapshotLinks: payloadLinks,
		Memo:          memo,
	}, countingVisit)
	if err != nil {
		return PersistedResultEnvelope{}, fmt.Errorf("visit persisted %s payload at %q: %w", family.Name, path, err)
	}
	for _, link := range payloadLinks {
		if n := roleReports[link.Role]; n != 1 {
			return PersistedResultEnvelope{}, fmt.Errorf("visit persisted %s payload at %q: storage role %q classified %d times, expected exactly once", family.Name, path, link.Role, n)
		}
	}
	if err := scopes.rewrite(path, payloadLinks); err != nil {
		return PersistedResultEnvelope{}, err
	}
	env.ObjectJSON = rewritten
	return env, nil
}

// visitResultCallReferences walks the descriptive references of a recorded
// call in place: receiver, module, argument and implicit-input literals, and
// nested call descriptions, at paths under "call". Each shared frame is
// visited once.
func visitResultCallReferences(frame *ResultCall, visit PersistedRefVisitor) error {
	return visitResultCallReferencesSeen(frame, PersistedRefPath(nil).Field("call"), visit, map[*ResultCall]struct{}{})
}

func visitResultCallReferencesSeen(frame *ResultCall, path PersistedRefPath, visit PersistedRefVisitor, seen map[*ResultCall]struct{}) error {
	if frame == nil {
		return nil
	}
	if _, done := seen[frame]; done {
		return nil
	}
	seen[frame] = struct{}{}
	if frame.Module != nil {
		if err := visitResultCallRefReferences(frame.Module.ResultRef, path.Field("module"), visit, seen); err != nil {
			return err
		}
	}
	if err := visitResultCallRefReferences(frame.Receiver, path.Field("receiver"), visit, seen); err != nil {
		return err
	}
	for i, arg := range frame.Args {
		if arg == nil {
			continue
		}
		if err := visitResultCallLiteralReferences(arg.Value, path.Field("args").Index(i), visit, seen); err != nil {
			return err
		}
	}
	for i, input := range frame.ImplicitInputs {
		if input == nil {
			continue
		}
		if err := visitResultCallLiteralReferences(input.Value, path.Field("implicitInputs").Index(i), visit, seen); err != nil {
			return err
		}
	}
	return nil
}

func visitResultCallRefReferences(ref *ResultCallRef, path PersistedRefPath, visit PersistedRefVisitor, seen map[*ResultCall]struct{}) error {
	if ref == nil {
		return nil
	}
	if ref.ResultID != 0 {
		changed, err := VisitPersistedRow(visit, PersistedRefCall, path, &ref.ResultID)
		if err != nil {
			return err
		}
		if changed {
			// The runtime fast path names the old row; it is never persisted
			// and must not survive a relocation.
			ref.shared = nil
		}
	}
	return visitResultCallReferencesSeen(ref.Call, path, visit, seen)
}

func visitResultCallLiteralReferences(lit *ResultCallLiteral, path PersistedRefPath, visit PersistedRefVisitor, seen map[*ResultCall]struct{}) error {
	if lit == nil {
		return nil
	}
	switch lit.Kind {
	case ResultCallLiteralKindResultRef:
		return visitResultCallRefReferences(lit.ResultRef, path, visit, seen)
	case ResultCallLiteralKindList:
		for i, item := range lit.ListItems {
			if err := visitResultCallLiteralReferences(item, path.Index(i), visit, seen); err != nil {
				return err
			}
		}
	case ResultCallLiteralKindObject:
		for _, field := range lit.ObjectFields {
			if field == nil {
				continue
			}
			if err := visitResultCallLiteralReferences(field.Value, path.Field(field.Name), visit, seen); err != nil {
				return err
			}
		}
	}
	return nil
}

// Imported reports the copied owner origin, never a temporary decoded row.
func (dec *PersistDecodeContext) Imported() bool { return dec != nil && dec.imported }

// ArmRecipe reports whether a value whose record came from another engine
// decodes with its recipe armed, as local persistence decodes a pending value
// (copiedDecodeRoles.ArmRecipe). A value with no recipe decodes as it would
// otherwise.
func (dec *PersistDecodeContext) ArmRecipe() bool { return dec != nil && dec.armRecipe }
func (dec *PersistDecodeContext) PartHost() *PartHost {
	if dec == nil {
		return nil
	}
	return dec.host
}
