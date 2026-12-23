package dagql

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unique"
	"weak"

	telemetry "github.com/dagger/otel-go"
	"github.com/google/uuid"
	set "github.com/hashicorp/go-set/v3"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"
	_ "modernc.org/sqlite"

	"github.com/dagger/dagger/dagql/call"
	persistdb "github.com/dagger/dagger/dagql/persistdb"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/slog"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/opencontainers/go-digest"
	"github.com/vektah/gqlparser/v2/ast"
)

func ValueFunc(v AnyResult) func(context.Context) (AnyResult, error) {
	return func(context.Context) (AnyResult, error) {
		return v, nil
	}
}

type CacheEntryStats struct {
	OngoingCalls            int
	CompletedCalls          int
	RetainedCalls           int
	CompletedCallsByContent int
	OngoingArbitrary        int
	CompletedArbitrary      int
}

type CacheUsageEntry struct {
	ID                        string
	Description               string
	RecordType                string
	RecordTypes               []string
	DagqlCall                 string
	SizeBytes                 int64
	CreatedTimeUnixNano       int64
	MostRecentUseTimeUnixNano int64
	ActivelyUsed              bool
}

type CachePrunePolicy struct {
	All           bool
	Filters       []string
	KeepDuration  time.Duration
	ReservedSpace int64
	MaxUsedSpace  int64
	MinFreeSpace  int64
	TargetSpace   int64

	// CurrentFreeSpace is optional available-disk bytes at prune start used to
	// evaluate MinFreeSpace. When unset, MinFreeSpace behaves as if free space
	// were zero.
	CurrentFreeSpace int64

	// OvershootAllowance, when positive, keeps a prune from freeing far more
	// than it needs. Candidates still go oldest first, but one whose removal
	// would take what the prune has freed past the bytes it needs plus this
	// allowance is passed over, and the next is tried instead: removing one
	// result can release a closure that most of the cache shares. If passing
	// over can't free what the policy requires (the bytes over its maximum or
	// reserved space, or under its minimum free space), the prune runs plain
	// oldest first, so nothing is ever left unprunable. Zero is plain oldest
	// first. PruneMetadataEstimate takes the same allowance through
	// WithOvershootAllowance.
	OvershootAllowance int64
}

type CachePruneReport struct {
	Entries        []CacheUsageEntry
	ReclaimedBytes int64
	// GraphRebuild is what the run's rebuild of the graph's maps did, which
	// follows a run that removed entries (rebuildGraphMaps).
	GraphRebuild GraphMapRebuild
	// DroppedEdges are the retention edges the run dropped, in order.
	DroppedEdges []CacheRetentionDrop
	// DroppedValues counts the values a blob-backed cache's run dropped:
	// those that only holdings kept once their stored roots went.
	DroppedValues int
	// Change is what a blob-backed cache's run changed, its holdings and
	// entries (RemoteChange).
	Change RemoteChange
}

// CacheRetentionDrop is one retention edge a prune run dropped: the entry's
// result number, and the engine's clock under the graph lock that deleted the
// edge. A run drops its edges one by one and releases the lock between them,
// so each drop has its own time.
type CacheRetentionDrop struct {
	ResultID  uint64
	DroppedAt time.Time
}

// The weights of the cache graph's cardinalities in the estimate. Each is the
// heap that a unit of the structure its term counts takes at rest, read from the
// heap-reachability profiles of engines: the bytes under each structure of the
// graph, over the count of the term it grows with, at the same moment
// (internal-docs/cache_pruning.md, "Weights And Counted Memory Against The
// Heap"). A result's is its entry, its links to its terms and its place in the
// cache's other indexes. A term's is the symbolic operation, with the indexes of
// its inputs, its output class and the provenance of its inputs. A class slot's
// is a slot of the union-find of equivalent digests. A digest's is its entries in
// the digest-to-class index and in the digest postings. A dependency edge's is
// the number in its parent's list of dependencies and the one in its
// dependency's list of parents, with the lists' spare room.
//
// Some of a structure's entries grow with something the term does not count. A
// second result under a digest adds to the digest's posting list while the count
// of digests stays, and a second term for a result adds to its associations, so
// a digest's weight is an average over the postings that digests had in the
// profiles, and a result's over their associations.
//
// The weights stand for these structures only. The call frames, the values and
// the memory outside the cache are counted by what they hold, so no weight covers
// them. The state of a result's lazy evaluation, part gates and snapshot links is
// not a weight's either, nor are the engine's schema definitions: the report of
// the estimate against the heap lists each of them as its own line. A
// heap-reachability profile of an engine that served the second workload found 25.7 MiB of
// syntax-tree definitions (ast.FieldDefinition, ast.Definition and
// ast.ArgumentDefinition) held by caches of the server's own, whatever the
// results hold: the description cache of the modules' schema (core.schemaASTs,
// at most 128 module sets, so its size depends on the workload) and the core
// schema's. A prune of results does not free those bytes. The profile prints one
// path per object, so it does not show whether a result refers to them too (a
// cached LLM's tools keep an *ast.Schema, for one), and the 9 MiB more that
// allocation stacks put under schema building at that probe has no verified owner.
//
// The weights of the term, the class slot and the digest are fitted over two
// profiles of an engine that rebuilds the maps of its graph after a prune
// (rebuildGraphMaps): one of an engine that served cli/cli, after a prune that
// removed 24,032 persisted roots (88,386 results), and one of an engine that served
// the second workload and ran no prune (95,994 results). Each term's error is taken
// against its profile's own memory. A unit took, in the two profiles, 506 and 415
// bytes for a term, 28 and 20 for a class slot and 232 and 235 for a digest, and the
// weights lie between. The second workload has more terms, so it weighs more in the
// fit, and a term's weight (428) is nearer its bytes there than in cli/cli (506).
// Over the terms, class slots and digests, the weights count cli/cli at 0.91 of what
// its profile holds under their fields and the second workload at 1.02; the weights
// before this fit counted them at 1.29 and 1.44.
//
// The bytes of a term in the two workloads stay apart, 506 being 22% more than 415,
// and the layout of the maps does not explain it. The model gives each of the term
// maps 256 tables in both workloads (cli/cli's profile shows 256 in each; the second
// workload's does not separate them), and charging each map by heapmodel.MapLayout
// at its length leaves 274 and 231 bytes for a term, 19% more. The sets of the
// class-keyed indexes may: cli/cli has more keys with several members for each term
// (inputEqClassToTerms holds 12,296 such keys for 128,252 terms, 9.6%, where the
// second workload holds 7,803 for 175,019, 4.5%), and each takes a set. The bytes of
// the sets were not measured.
//
// The maps that hold the graph hold more bytes than the model gives for their
// length. A map keeps its tables when entries leave it, and one near the capacity
// of its tables can grow them when its entries are replaced at a steady length.
// The cli/cli profile holds 4.7 MiB of that slack in the maps it separates, after
// the rebuild, and the second workload's 17.8 MiB, which no prune rebuilt (640,964
// results left its maps as its sessions ended). The weights are fitted to bytes
// that include it (docs, "Weights And Counted Memory Against The Heap", the map
// slack).
//
// The weights of a result and an edge are not refitted, because the cli/cli profile
// does not give their bytes: goref's typed scan of resultsByID stopped in it, and
// 220 MiB of what the results hold sit under its $sub_objects$. A result's bytes
// are 965 in the second workload's profile; the 958 is the fit over three earlier
// profiles of cli/cli, which read 904 to 1,056, and a later one read 959. An edge's
// are the deps and depParents of the results: deps holds 5.51 MiB for 954,337 edges
// in the cli/cli profile, where one uint64 for each edge needs 7.28 MiB. An edge
// took 27.8 bytes in the second workload's profile and 19.8 in a profile of cli/cli
// before the rebuild, which the rebuild does not change for these slices, and the
// fit over the two is 21.5, so 21 stays. A result's weight also stands for the
// retention record of each result that has one (persistedEdgesByResult), which is
// not an edge of the dependency graph, and a term's for the results of each term.
// Three structures of the entry are in no weight: its part gates, its release
// functions and the sub-objects of the entry itself (docs, "Weights And Counted
// Memory Against The Heap").
const (
	cacheMetadataResultEstimatedBytes    int64 = 958
	cacheMetadataTermEstimatedBytes      int64 = 428
	cacheMetadataClassSlotEstimatedBytes int64 = 21
	cacheMetadataDigestEstimatedBytes    int64 = 235
	cacheMetadataEdgeEstimatedBytes      int64 = 21

	// The read index's (cache_reads.go): a plan, each of its steps and
	// arguments, and a literal an argument holds.
	cacheMetadataReadPlanEstimatedBytes    int64 = 128
	cacheMetadataReadStepEstimatedBytes    int64 = 128
	cacheMetadataReadArgEstimatedBytes     int64 = 32
	cacheMetadataReadLiteralEstimatedBytes int64 = 192
	// a call of the recipe a literal holds, and each digest it names
	cacheMetadataReadFrameEstimatedBytes  int64 = 256
	cacheMetadataReadDigestEstimatedBytes int64 = 96

	// A plan as a base keeps it for one set of non-revision inputs (a slot),
	// with its place in the bucket's table, and each class of those inputs,
	// which the slot and the key of its bucket both hold.
	cacheMetadataReadSlotEstimatedBytes      int64 = 256
	cacheMetadataReadSlotInputEstimatedBytes int64 = 16

	// A read term, and each class it names with that class's entries in the
	// index's tables.
	cacheMetadataReadTermEstimatedBytes      int64 = 160
	cacheMetadataReadTermInputEstimatedBytes int64 = 96
	// a place of the plan that a term's rebuilt value takes a result from
	cacheMetadataReadRefEstimatedBytes int64 = 32
)

// CacheMetadataEstimate is a coarse estimate of memory retained by the DAGQL
// cache's live results and symbolic graph. It models the existing result,
// term, and allocated eq-class cardinalities, plus the large byte payloads
// whose lengths values report through CachePayloadSizer.
type CacheMetadataEstimate struct {
	ResultCount    int
	TermCount      int
	ClassSlotCount int
	// DigestCount is the number of digests in the cache's digest index
	// (egraphDigestToClass), which a result with more digests has more of.
	DigestCount int
	// EdgeCount is the number of dependency edges between the cache's results:
	// each is a number in the parent's list of dependencies and one in the
	// dependency's list of parents (sharedResult.deps and depParents), which
	// a result of an engine that runs many calls has dozens of.
	EdgeCount       int
	OfferOwnerCount int
	OfferOwnerBytes int64
	PayloadBytes    int64
	// FrameBytes is what the results' call frames hold, each counted once
	// (result_call_bytes.go).
	FrameBytes int64
	// ExternalBytes is what the engine holds in memory for the snapshots the
	// results own, which the engine reports (WithExternalBytes). A prune's
	// simulation shares it among the results that own snapshots.
	ExternalBytes int64
	// StateBytes is what the results' snapshot, lazy evaluation and
	// complete-part state is charged: the weight of each structure a result
	// has, and of each optional part of one that it holds
	// (cache_state_charge.go). It is the total of the charges recorded now, and
	// reading it makes no pass over the results: a result is charged for a
	// structure it makes after it joins when the next metadata prune snapshot or
	// usage publication reaches it, so StateBytes can be short of what the
	// results hold, by at most the weights of all the structures and optional
	// parts of all the results less StateBytes. StateByStructure is StateBytes by
	// structure as the last pass that visited every result and completed found
	// them, and StateRefreshedUnixNano when that pass completed (0 before the
	// first). StateBytes less the sum of StateByStructure is what the results
	// that joined or left, and the passes that stopped, changed since.
	StateBytes             int64
	StateByStructure       [StateStructureCount]int64
	StateRefreshedUnixNano int64
	// UsageBytes is what the results' usage maps are charged (usageMapsBytes):
	// the sizes and record types that the usage measurement published for the
	// identities each result owns. A result that owns none has no map. It is
	// exact at every moment, because the maps change only together with it.
	UsageBytes int64
	// UsageChainBytes is what the memo of snapshot chains that usage passes carry
	// from one to the next takes (snapshotChainBytes). It is counted as it stands
	// and not credited to any result: removing results does not free it.
	UsageChainBytes int64
	// GraphMapEntries and GraphMapRemoved are, for each map of the graph that a
	// prune may rebuild (GraphMapName), its length and the keys deleted from it
	// since it was made (mapSlack). The estimate does not charge them: a profile
	// of the engine's heap is read against them, since the tables a map holds
	// depend on how many entries it has held, which these two bound.
	GraphMapEntries [GraphMapCount]int64
	GraphMapRemoved [GraphMapCount]int64
	// ReadIndexBytes is what the read index holds (cache_reads.go), or on the
	// Cloud what it keeps of the read records (cache_kept_reads.go).
	ReadIndexBytes int64
	EstimatedBytes int64
}

// CachePayloadSizer is implemented by values that can retain a large
// in-memory byte payload, such as file contents held as a recipe, so the
// structural estimate can count it. CachePayloadBytes must be cheap: report
// lengths already at hand, never walk or serialize the value. The cache calls
// it once, outside its own locks, before the result is published.
type CachePayloadSizer interface {
	CachePayloadBytes() int64
}

func cachePayloadBytes(val Typed) int64 {
	n, _ := sizedCachePayloadBytes(val)
	return n
}

// sizedCachePayloadBytes is cachePayloadBytes, and whether val reports a size
// at all: a value that doesn't leaves whatever size its row had.
func sizedCachePayloadBytes(val Typed) (int64, bool) {
	if val == nil {
		return 0, false
	}
	if nullable, ok := val.(Derefable); ok {
		inner, valid := nullable.Deref()
		if !valid {
			return 0, false
		}
		val = inner
	}
	sizer, ok := UnwrapAs[CachePayloadSizer](val)
	if !ok {
		return 0, false
	}
	return max(sizer.CachePayloadBytes(), 0), true
}

// remeasurePayloadAfterLazy measures a result's value again once a group of its
// lazy evaluation has completed: evaluation fills in what the recipe left out,
// so the size taken at publication is a lower bound. It keeps the size the row
// has when the value reports none, and when the row's payload changed after the
// size was read, since that change measured it too. Callers hold no cache locks:
// sizing may take the value's own lock.
func (c *Cache) remeasurePayloadAfterLazy(shared *sharedResult, lz *resultLazy) {
	if shared == nil || shared.id == 0 {
		return
	}
	// One remeasure of a result at a time. Two groups of a value update it in
	// place, so a revision doesn't tell their sizes apart: the group that
	// takes its size later publishes it later, and its size is the newer.
	lz.sizeMu.Lock()
	defer lz.sizeMu.Unlock()
	shared.payloadMu.RLock()
	self, revision := shared.self, shared.payloadRevision
	shared.payloadMu.RUnlock()
	n, sized := sizedCachePayloadBytes(self)
	if !sized {
		return
	}
	read := c.readGraphAs(workUpkeep)
	defer read.Unlock()
	shared.payloadMu.RLock()
	current := shared.payloadRevision == revision
	shared.payloadMu.RUnlock()
	if current {
		c.setResultPayloadBytesLocked(shared, n)
	}
}

// remeasurePayloadAfterPublication measures a result's value again once its
// dependencies are attached and its lazy evaluation is registered: the hooks that
// attach dependencies and the binding of the part host allocate what the value did
// not hold when its size was first taken. Like remeasurePayloadAfterLazy it keeps
// the size the row has when the value reports none, and when the row's payload
// changed after the size was read. Callers hold no cache locks: sizing may take
// the value's own lock.
func (c *Cache) remeasurePayloadAfterPublication(shared *sharedResult) {
	if shared == nil || shared.id == 0 {
		return
	}
	shared.payloadMu.RLock()
	self, revision := shared.self, shared.payloadRevision
	shared.payloadMu.RUnlock()
	n, sized := sizedCachePayloadBytes(self)
	if !sized {
		return
	}
	read := c.readGraphAs(workUpkeep)
	defer read.Unlock()
	shared.payloadMu.RLock()
	current := shared.payloadRevision == revision
	shared.payloadMu.RUnlock()
	if current {
		c.setResultPayloadBytesLocked(shared, n)
	}
}

// CacheMetadataPruneReport summarizes an automatic structural pruning pass.
// Unlike CachePruneReport, it never contains one entry per removed root.
type CacheMetadataPruneReport struct {
	MaximumEstimatedBytes int64
	TargetEstimatedBytes  int64
	Triggered             bool

	Before     CacheMetadataEstimate
	AfterPrune CacheMetadataEstimate

	CandidateCount                int
	PlannedRootCount              int
	SimulatedCollectedResultCount int
	SimulatedStructuralBytes      int64
	RemovedPersistedRootCount     int
	CandidatesExhausted           bool
	// RemovableBytes is what removing every candidate would free, set by a
	// prune that counts only what it can remove (WithRemovableOnly).
	RemovableBytes int64
	// GraphRebuild is what the pass's rebuild of the graph's maps did, which
	// follows a pass that removed roots (rebuildGraphMaps).
	GraphRebuild GraphMapRebuild
	// DroppedEdges are the retention edges the pass dropped, in order.
	DroppedEdges []CacheRetentionDrop
	// DroppedValues counts the values a blob-backed cache's pass dropped:
	// those that only holdings kept once their stored roots went.
	DroppedValues int
	// Change is what a blob-backed cache's pass changed, its holdings and
	// entries (RemoteChange).
	Change RemoteChange

	SnapshotGCAttempted bool
	SnapshotGCSucceeded bool
	Duration            time.Duration
}

type persistedEdge struct {
	resultID          sharedResultID
	createdAtUnixNano int64
	expiresAtUnix     int64
	unpruneable       bool
}

// 19: self payload envelopes are version 3: attached absent values keep
// their row identity, scalars decode losslessly, lists rebuild their declared
// recursive type from the recorded call, object envelopes name their codec
// family, and list items naming another row carry no duplicated body. Older
// envelopes flatten list types and lose absent-row identity, so they are
// wiped on import.
//
// 18: container payloads retain completion and snapshot descriptors per part,
// replacing the whole-container ready/recipe split. Older payloads cannot
// express that distinction and are wiped on import.
//
// 17: module object private-field handles became tracked dependency results
// persisted as result refs. Older snapshots may hold untracked scalar handle
// strings whose referents were never retained (and whose IDs may have been
// reused), so they are wiped rather than imported.
// Schema 20 includes canonical output_path and the (result_id, output_path,
// role) storage key. Earlier private schema-20 stores reset on import failure.
//
// 22: results record each entry's replacement count and whether the recipe
// index named it, so a restart restores one current entry per recipe. Older
// stores cannot tell a recipe's current entry from others of its recipe and
// are wiped on import.
//
// 23: results record whether their call declined persistence
// (DeclinePersistence). An older engine reading a newer store drops the mark
// when it saves, and a declined value would then gain a retention edge from
// its next persistable hit, so stores of another version are wiped on import.
//
// 24: the engine image's built-in SDK container operation
// (Query._builtinContainer) is gone: the built-in SDKs' files come through the
// image's entries. Older stores holding its records cannot decode them, so
// they are wiped on import.
//
// A store also holds answers the engine's content checksum computed
// (engine/contenthash), such as Directory.digest's, whose format a release
// may change. A change to the checksum's output raises this version, so an
// old store is wiped rather than serving an old digest beside new ones.
//
// 27: an entry's record and call frame are saved in a row of their own
// (result_records), apart from its results row, which holds its change stamp
// too; a save writes only the rows that changed (persistKept). Older stores
// keep the record in the results row, so they are wiped on import.
//
// 28: a module source holds its .env user defaults as a session secret's
// handle, never the lines (core.ModuleSource.UserDefaults). Older stores
// hold sources with the lines in them, so they are wiped on import.
//
// 29: a list a module returns is saved with its items inline, and an item
// that holds no result of its own has no row. An older store holds a row for
// each item, and at the second level of a list of lists those rows hold the
// items of the wrong positions, so older stores are wiped on import.
//
// 30: the read index is saved (read_plans, read_plan_slots, read_terms and
// read_term_inputs), so that what a function read, and the results that
// answer a call of it at another commit, are back after a restart. A store of
// an older version has none, and is wiped on import as any store of another
// version is.
const cachePersistenceSchemaVersion = "30"

// blobBackedStoreFormat names the format a blob-backed cache saves its stored
// records in (encodeStoredRow), on top of the schema: it saves in a format of
// its own, so an engine's store keeps its version when only the Cloud's
// format changes.
//
// 2: a stored record's saved row carries the parts its record proves
// complete (storedRowHeader.Complete).
//
// 3: a stored record's saved row names the run that made it (RunName) and
// whether, and how, the Cloud learned that run ran its step. Older Cloud
// stores name none, so every record would read as no run's; they are wiped
// on import.
const blobBackedStoreFormat = "compressed-records-3"

// persistenceSchemaVersion is the schema version the cache saves under, and
// restores only from.
func (c *Cache) persistenceSchemaVersion() string {
	if c.blobBacked {
		return cachePersistenceSchemaVersion + "+" + blobBackedStoreFormat
	}
	return cachePersistenceSchemaVersion
}

var ErrCacheRecursiveCall = fmt.Errorf("recursive call detected")
var ErrCacheSessionReleased = errors.New("cache session released")

// ErrLazySessionRetryExhausted reports exhausted foreign-session takeovers.
// The returned error also wraps the last producer-release cause.
var ErrLazySessionRetryExhausted = errors.New("lazy attempt retry budget exhausted")
var ErrCacheSessionNotReleased = errors.New("cache session release not started")
var ErrCacheClosed = errors.New("cache closed")
var ErrUnavailablePart = errors.New("imported filesystem part is unavailable")
var ErrPersistStateNotReady = errors.New("persist state not ready")

// errAttachRefusedByProducerRelease classifies a dependency-attachment
// failure caused by the publishing session's own release refusing an
// attachment-time claim. It wraps only the error latched on the attach
// barrier: a reader from another live session that parked on the barrier is
// innocent (a fresh execution would succeed), so the hit-serve paths convert
// such a failure to a miss instead of surfacing the producer's release as
// the reader's own error. Every other attachment failure propagates to
// parked readers unchanged, and the publishing invocation itself always
// keeps the attachment error.
var errAttachRefusedByProducerRelease = errors.New("dependency attachment refused by the producing session's release")

const cacheSessionReleasedBit uint64 = 1 << 63

// cacheSessionLifecycle is retained for the engine lifetime, matching the
// released-session tombstone lifetime. lifecycle packs the release bit and the
// active operation count into one atomic word so operation admission does not
// contend on the cache-wide session mutex. Release and admission are linearized
// by compare-and-swap on this word.
type cacheSessionLifecycle struct {
	lifecycle atomic.Uint64

	releaseMu      sync.Mutex
	releasePlan    *cacheSessionReleasePlan
	cleanupStarted bool
	releaseDone    chan struct{}
	releaseErr     error
	// released closes when the session is marked released: before its
	// in-flight operations finish, unlike releaseDone.
	released chan struct{}
}

type cacheSessionReleasePlan struct {
	ctx               context.Context
	sessionID         string
	resultIDs         map[sharedResultID]struct{}
	arbitraryCallKeys map[string]struct{}
}

type cacheOperation struct {
	cache     *Cache
	session   *cacheSessionLifecycle
	sessionID string
	active    bool
}

func (c *Cache) beginCacheOperation() (cacheOperation, error) {
	if c == nil {
		return cacheOperation{}, errors.New("begin cache operation: nil cache")
	}
	if c.closing.Load() {
		return cacheOperation{}, ErrCacheClosed
	}
	c.activeGlobalOperations.Add(1)
	if c.closing.Load() {
		c.endCacheOperation()
		return cacheOperation{}, ErrCacheClosed
	}
	return cacheOperation{cache: c, active: true}, nil
}

func (c *Cache) sessionLifecycle(sessionID string) *cacheSessionLifecycle {
	if sessionID == "" {
		return nil
	}
	if state, ok := c.sessionLifecycles.Load(sessionID); ok {
		return state.(*cacheSessionLifecycle)
	}
	state := &cacheSessionLifecycle{releaseDone: make(chan struct{}), released: make(chan struct{})}
	actual, _ := c.sessionLifecycles.LoadOrStore(sessionID, state)
	return actual.(*cacheSessionLifecycle)
}

func (c *Cache) beginSessionOperation(sessionID string) (cacheOperation, error) {
	if sessionID == "" {
		return c.beginCacheOperation()
	}
	if c == nil {
		return cacheOperation{}, errors.New("begin cache operation: nil cache")
	}
	if c.closing.Load() {
		return cacheOperation{}, ErrCacheClosed
	}

	state := c.sessionLifecycle(sessionID)
	for {
		old := state.lifecycle.Load()
		if old&cacheSessionReleasedBit != 0 {
			return cacheOperation{}, fmt.Errorf("%w: %q", ErrCacheSessionReleased, sessionID)
		}
		if old == cacheSessionReleasedBit-1 {
			return cacheOperation{}, fmt.Errorf("begin cache operation for session %q: active operation count overflow", sessionID)
		}
		if state.lifecycle.CompareAndSwap(old, old+1) {
			if c.closing.Load() {
				rejected := cacheOperation{cache: c, session: state, sessionID: sessionID, active: true}
				rejected.finish(false)
				return cacheOperation{}, ErrCacheClosed
			}
			op := cacheOperation{cache: c, session: state, sessionID: sessionID, active: true}
			if c.testAfterSessionOperationEnter != nil {
				c.testAfterSessionOperationEnter(sessionID)
			}
			return op, nil
		}
	}
}

func (c *Cache) beginContextOperation(ctx context.Context) (cacheOperation, error) {
	sessionID := ""
	if clientMetadata, err := engine.ClientMetadataFromContext(ctx); err == nil {
		sessionID = clientMetadata.SessionID
	}
	return c.beginSessionOperation(sessionID)
}

// finish ends an operation. A value-bearing success is refused when release
// won the atomic race with operation exit. The server drains handler-origin
// calls before release, so this refusal is reserved for doomed detached work.
func (op *cacheOperation) finish(valueBearingSuccess bool) bool {
	if op == nil || !op.active {
		return false
	}
	op.active = false

	lateRefusal := false
	if op.session != nil {
		if op.cache.testBeforeSessionOperationExit != nil {
			op.cache.testBeforeSessionOperationExit(op.sessionID)
		}
		for {
			old := op.session.lifecycle.Load()
			count := old &^ cacheSessionReleasedBit
			if count == 0 {
				panic(fmt.Sprintf("cache operation count underflow for session %q", op.sessionID))
			}
			lateRefusal = valueBearingSuccess && old&cacheSessionReleasedBit != 0
			lastReleasedOperation := old == cacheSessionReleasedBit|1
			if lastReleasedOperation {
				// Once the session count reaches zero, this global-only token keeps
				// Cache.Close from observing quiescence while cleanup hooks run.
				op.cache.activeGlobalOperations.Add(1)
			}
			if op.session.lifecycle.CompareAndSwap(old, old-1) {
				if lastReleasedOperation {
					if err := op.cache.tryCleanupReleasedSession(op.session); err != nil {
						op.cache.recordReleaseCleanupError(op.sessionID, true, err)
					}
					op.cache.endCacheOperation()
				}
				break
			}
			if lastReleasedOperation {
				op.cache.endCacheOperation()
			}
		}
		op.cache.signalQuiescenceWaiter()
	} else {
		op.cache.endCacheOperation()
	}
	return lateRefusal
}

// sessionReleased reports whether the operation's session has been released.
// An operation that is not bound to a session reports false.
func (op *cacheOperation) sessionReleased() bool {
	return op != nil && op.session != nil && op.session.lifecycle.Load()&cacheSessionReleasedBit != 0
}

func (c *Cache) endCacheOperation() {
	if c.activeGlobalOperations.Add(-1) != 0 {
		return
	}
	c.signalQuiescenceWaiter()
}

func (c *Cache) signalQuiescenceWaiter() {
	if !c.closing.Load() {
		return
	}
	c.operationWaitMu.Lock()
	if c.operationWaitCh != nil {
		close(c.operationWaitCh)
		c.operationWaitCh = nil
	}
	c.operationWaitMu.Unlock()
}

func (c *Cache) operationsQuiescent() bool {
	if c.activeGlobalOperations.Load() != 0 {
		return false
	}
	quiescent := true
	c.sessionLifecycles.Range(func(_, value any) bool {
		state := value.(*cacheSessionLifecycle)
		if state.lifecycle.Load()&^cacheSessionReleasedBit != 0 {
			quiescent = false
			return false
		}
		return true
	})
	return quiescent
}

func (c *Cache) waitForQuiescence(ctx context.Context) error {
	c.closing.Store(true)
	if c.testAfterCacheClosing != nil {
		c.testAfterCacheClosing()
	}
	for !c.operationsQuiescent() {
		c.operationWaitMu.Lock()
		if c.operationsQuiescent() {
			c.operationWaitMu.Unlock()
			break
		}
		if c.operationWaitCh == nil {
			c.operationWaitCh = make(chan struct{})
		}
		waitCh := c.operationWaitCh
		c.operationWaitMu.Unlock()

		select {
		case <-waitCh:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
	return nil
}

func (c *Cache) markSessionReleased(state *cacheSessionLifecycle) (uint64, bool) {
	for {
		old := state.lifecycle.Load()
		if old&cacheSessionReleasedBit != 0 {
			return old, false
		}
		if state.lifecycle.CompareAndSwap(old, old|cacheSessionReleasedBit) {
			return old, true
		}
	}
}

func (c *Cache) recordReleaseCleanupError(sessionID string, deferred bool, err error) {
	if err == nil {
		return
	}
	mode := "synchronous"
	if deferred {
		mode = "deferred"
	}
	slog.Error("dagql cache session cleanup failed", "sessionID", sessionID, "mode", mode, "err", err)
	c.releaseCleanupErrMu.Lock()
	c.releaseCleanupErr = errors.Join(c.releaseCleanupErr, fmt.Errorf("%s release session %q: %w", mode, sessionID, err))
	c.releaseCleanupErrMu.Unlock()
}

func (c *Cache) releaseCleanupError() error {
	c.releaseCleanupErrMu.Lock()
	defer c.releaseCleanupErrMu.Unlock()
	return c.releaseCleanupErr
}

type CachePersistenceResetReason string

const (
	CachePersistenceResetNone            CachePersistenceResetReason = ""
	CachePersistenceResetSchemaMismatch  CachePersistenceResetReason = "schema_mismatch"
	CachePersistenceResetUncleanShutdown CachePersistenceResetReason = "unclean_shutdown"
	CachePersistenceResetImportFailure   CachePersistenceResetReason = "import_failure"
)

func NewCache(
	ctx context.Context,
	dbPath string,
	snapshotManager bkcache.SnapshotManager,
	snapshotGC func(context.Context) error,
	opts ...CacheOption,
) (*Cache, error) {
	c := &Cache{
		traceBootID:       newTraceBootID(),
		snapshotManager:   snapshotManager,
		snapshotGC:        snapshotGC,
		partContentSource: NewPartContentSource(nil),
		partPrefetchRoom:  func(int64) bool { return true },
		storedLayers:      &storedLayers{},
	}
	for _, opt := range opts {
		opt(c)
	}
	c.nameLocks()
	c.countsFrames = !c.blobBacked

	if dbPath == "" {
		if err := c.reconcileEmptyOwnerLeases(ctx); err != nil {
			return nil, err
		}
		if c.blobBacked {
			c.startStoredBodyWorker()
		}
		return c, nil
	}

	db, persistDB, err := prepareCacheDBs(ctx, dbPath, c.blobBacked)
	if err != nil {
		return nil, err
	}
	c.sqlDB = db
	c.pdb = persistDB
	c.persistSeed = maphash.MakeSeed()
	c.hasStore = true

	schemaVersionVal, found, err := c.pdb.SelectMetaValue(ctx, persistdb.MetaKeySchemaVersion)
	if err != nil {
		if closeErr := closeCacheDBs(db, c.pdb); closeErr != nil {
			return nil, errors.Join(fmt.Errorf("read schema_version metadata: %w", err), closeErr)
		}
		return nil, fmt.Errorf("read schema_version metadata: %w", err)
	}
	if found && schemaVersionVal != c.persistenceSchemaVersion() {
		c.persistenceResetReason = CachePersistenceResetSchemaMismatch
		c.tracePersistStoreWipedSchemaMismatch(ctx, c.persistenceSchemaVersion(), schemaVersionVal)
		slog.Warn("dagql persistence store schema version mismatch; wiping and cold-starting", "expected", c.persistenceSchemaVersion(), "actual", schemaVersionVal)
		c.readWipedCacheID(ctx)
		if err := c.reopenWiped(ctx, dbPath, "close db before schema-version wipe", "wipe schema-mismatched persistence db"); err != nil {
			return nil, err
		}
		db = c.sqlDB
	}

	// An engine wipes its store after a stop that was not clean, because its
	// snapshots may no longer match it. A blob-backed cache has no snapshots,
	// and its store is a whole, consistent save at every commit (Checkpoint),
	// so it restores the last save however its process ended, a crash
	// included, and never marks its store dirty. Its store is written with
	// synchronous=NORMAL (prepareCacheDBs), so an operating-system crash or a
	// power loss leaves it whole too, though it can lose the latest save.
	cleanShutdownVal, found, err := c.pdb.SelectMetaValue(ctx, persistdb.MetaKeyCleanShutdown)
	if err != nil {
		if closeErr := closeCacheDBs(db, c.pdb); closeErr != nil {
			return nil, errors.Join(fmt.Errorf("read clean_shutdown metadata: %w", err), closeErr)
		}
		return nil, fmt.Errorf("read clean_shutdown metadata: %w", err)
	}
	if c.uncleanStore(found, cleanShutdownVal) {
		c.persistenceResetReason = CachePersistenceResetUncleanShutdown
		c.tracePersistStoreWipedUncleanShutdown(ctx, cleanShutdownVal)
		slog.Warn("dagql persistence store marked unclean; wiping and cold-starting", "cleanShutdown", cleanShutdownVal)
		c.readWipedCacheID(ctx)
		if err := c.reopenWiped(ctx, dbPath, "close db before wipe", "wipe unclean persistence db"); err != nil {
			return nil, err
		}
		db = c.sqlDB
	}
	if err := c.importPersistedState(ctx); err != nil {
		if keepStoreAfterImportError(ctx, err) {
			return nil, errors.Join(err, closeCacheDBs(db, c.pdb))
		}
		c.persistenceResetReason = CachePersistenceResetImportFailure
		c.tracePersistStoreWipedImportFailure(ctx, err)
		slog.Warn("dagql persistence import failed; wiping and cold-starting", "err", err)
		c.readWipedCacheID(ctx)
		if err := c.reopenWiped(ctx, dbPath, "close db before import-wipe", "wipe persistence db after import failure"); err != nil {
			return nil, err
		}
		db, persistDB = c.sqlDB, c.pdb
		// No caller has been admitted. Discard the failed import's graph and
		// private decoded values before accepting the empty replacement store.
		var releases []OnReleaseFunc
		for _, row := range c.resultsByID {
			if row != nil && row.onRelease != nil {
				releases = append(releases, row.onRelease)
			}
		}
		if err := runOnReleaseFuncs(context.WithoutCancel(ctx), releases); err != nil {
			return nil, errors.Join(err, closeCacheDBs(db, persistDB))
		}
		c = &Cache{traceBootID: c.traceBootID, snapshotManager: snapshotManager, snapshotGC: snapshotGC, partContentSource: c.partContentSource, storedLayers: &storedLayers{}, persistenceResetReason: CachePersistenceResetImportFailure, wipedCacheID: c.wipedCacheID, sqlDB: db, pdb: persistDB, hasStore: true}
		for _, opt := range opts {
			opt(c)
		}
		c.nameLocks()
		if err := c.reconcileEmptyOwnerLeases(ctx); err != nil {
			return nil, errors.Join(err, closeCacheDBs(db, persistDB))
		}
	}

	if err := c.pdb.UpsertMeta(ctx, persistdb.MetaKeySchemaVersion, c.persistenceSchemaVersion()); err != nil {
		if closeErr := closeCacheDBs(db, c.pdb); closeErr != nil {
			return nil, errors.Join(fmt.Errorf("set persistence schema version: %w", err), closeErr)
		}
		return nil, fmt.Errorf("set persistence schema version: %w", err)
	}
	if err := c.openIdentity(ctx); err != nil {
		return nil, errors.Join(err, closeCacheDBs(db, c.pdb))
	}
	// The store is marked in use only now, once nothing in the open can fail:
	// an engine's next open wipes a store marked in use (uncleanStore), so an
	// open that fails before this point, a cancelled one included, leaves
	// the mark as the last close left it.
	if err := c.markStoreDirty(ctx); err != nil {
		if closeErr := closeCacheDBs(db, c.pdb); closeErr != nil {
			return nil, errors.Join(fmt.Errorf("mark clean_shutdown=0 at startup: %w", err), closeErr)
		}
		return nil, fmt.Errorf("mark clean_shutdown=0 at startup: %w", err)
	}
	c.countBootRestored()
	// The import changed every entry it restored, and no reader keeps answers
	// from before an open: nothing is handed back for it.
	c.egraphMu.Lock()
	c.clearChangesLocked()
	c.egraphMu.Unlock()
	if c.blobBacked {
		c.startStoredBodyWorker()
		c.queueRestoredTaughtContent()
	}
	return c, nil
}

// keepStoreAfterImportError reports whether a store whose import failed with
// err is kept as it is, and the open fails, rather than wiped for a cold
// start. It is kept when a lease reconciliation failed, and when the caller
// cancelled the open: the failure then says nothing of the store, and its own
// error may or may not wrap the cancellation, depending on the call that met
// it. The import only reads the store, so the next open restores it as the
// last save left it. The open releases no result of the import, which would
// remove the owner leases that the store's rows still point at.
func keepStoreAfterImportError(ctx context.Context, err error) bool {
	if errors.Is(err, errOwnerLeaseReconciliation) {
		return true
	}
	if ctx.Err() != nil {
		slog.Warn("dagql persistence import cancelled; keeping the store", "err", err)
		return true
	}
	return false
}

// uncleanStore reports whether an engine's store was left by a stop that
// was not clean, so its snapshots may no longer match it. A blob-backed
// cache's never is (see NewCache).
func (c *Cache) uncleanStore(found bool, cleanShutdown string) bool {
	return found && cleanShutdown != "1" && !c.blobBacked
}

// markStoreDirty marks an engine's store in use until a clean close. A
// blob-backed cache never marks its store dirty (see NewCache).
func (c *Cache) markStoreDirty(ctx context.Context) error {
	if c.blobBacked {
		return nil
	}
	return c.pdb.UpsertMeta(ctx, persistdb.MetaKeyCleanShutdown, "0")
}

// countBootRestored counts, once the restore has fully succeeded, the entries
// it installed, type definitions aside.
func (c *Cache) countBootRestored() {
	c.egraphMu.Lock()
	defer c.egraphMu.Unlock()
	for _, res := range c.resultsByID {
		if !res.profileSkip() {
			c.bootRestoredResults++
		}
	}
}

// CacheOption configures a Cache at construction.
type CacheOption func(*Cache)

// WithExternalBytes sets the function that reports what the engine holds in
// memory for the snapshots the cache's results own, which the estimate counts
// (CacheMetadataEstimate.ExternalBytes). It must be cheap, and must not take
// the cache's locks: the cache calls it before it locks.
func WithExternalBytes(bytes func() int64) CacheOption {
	return func(c *Cache) { c.externalBytes = bytes }
}

// WithEngineInstanceID names the engine instance that owns the cache. The
// debug snapshot reports it as engine_instance.
func WithEngineInstanceID(id string) CacheOption {
	return func(c *Cache) {
		c.engineInstanceID = id
	}
}

// BootRestoredResults returns the number of entries the cache's boot restore
// installed, not counting type definitions: entries whose call is
// profile-skipped.
func (c *Cache) BootRestoredResults() int {
	if c == nil {
		return 0
	}
	read := c.readGraphAs(workUpkeep)
	defer read.Unlock()
	return c.bootRestoredResults
}

// PersistedResults returns the number of entries the cache's store holds
// after its last successful persistence.
func (c *Cache) PersistedResults() int {
	if c == nil {
		return 0
	}
	read := c.readGraphAs(workUpkeep)
	defer read.Unlock()
	return c.persistedResults
}

// PersistedWritten returns how many of those entries the last successful
// persistence wrote: the entries whose rows changed since the one before, or
// that are new. A save leaves the others as the store holds them.
func (c *Cache) PersistedWritten() int {
	if c == nil {
		return 0
	}
	read := c.readGraphAs(workUpkeep)
	defer read.Unlock()
	return c.persistedWritten
}

// PersistSnapshotHeld returns how long the cache's last successful
// persistence held the cache's lock for reading in its longest single hold
// (readStore): the longest a writer of the cache, and every reader behind
// that writer, can have waited for it.
func (c *Cache) PersistSnapshotHeld() time.Duration {
	if c == nil {
		return 0
	}
	read := c.readGraphAs(workUpkeep)
	defer read.Unlock()
	return c.persistSnapshotHeld
}

// SaveRead is how the read of the store by the cache's last successful
// persistence went, holding the cache's lock for reading in pieces
// (readStore).
type SaveRead struct {
	// LongestHold is its longest single hold of the lock, Held all its
	// holds together, and Took its whole time, from its first hold to the
	// end of its last.
	LongestHold, Held, Took time.Duration
	// Holds counts its holds; Rounds the rounds in which it read again, in
	// pieces, what writers changed while it read; and LastHoldUnits the
	// entries, terms and classes its last hold read again.
	Holds, Rounds, LastHoldUnits int
}

// LastSaveRead returns how the read of the store by the cache's last
// successful persistence went.
func (c *Cache) LastSaveRead() SaveRead {
	if c == nil {
		return SaveRead{}
	}
	read := c.readGraphAs(workUpkeep)
	defer read.Unlock()
	w := c.persistWalk
	return SaveRead{LongestHold: w.longest, Held: w.held, Took: w.took, Holds: w.pieces, Rounds: w.rounds, LastHoldUnits: w.last}
}

// CacheIdentity names a persistent cache across the engine processes that open
// it: ID is a random ID created with the cache's database, and Generation
// counts the opens of that database, 1 for the first.
type CacheIdentity struct {
	ID         string
	Generation uint64
}

// String is the identity as telemetry carries it: "<ID>/<Generation>".
func (id CacheIdentity) String() string {
	return id.ID + "/" + strconv.FormatUint(id.Generation, 10)
}

// Identity returns the cache's identity, zero for a cache without a
// persistence database.
func (c *Cache) Identity() CacheIdentity {
	if c == nil {
		return CacheIdentity{}
	}
	return c.identity
}

// OpenedExisting reports that the cache opened an existing database rather
// than creating one or wiping the one it found.
func (c *Cache) OpenedExisting() bool {
	return c != nil && c.openedExisting
}

// WipedCacheID returns the identity of the persistence database the cache
// wiped when it opened, if it wiped one that had an identity.
func (c *Cache) WipedCacheID() string {
	if c == nil {
		return ""
	}
	return c.wipedCacheID
}

// readWipedCacheID remembers the identity of the database about to be wiped.
// The first wipe's identity is the one the previous process used.
func (c *Cache) readWipedCacheID(ctx context.Context) {
	if c.wipedCacheID != "" || c.pdb == nil {
		return
	}
	if id, found, err := c.pdb.SelectMetaValue(ctx, persistdb.MetaKeyCacheID); err == nil && found {
		c.wipedCacheID = id
	}
}

// openIdentity reads the cache's identity, creating it for a new database,
// and records this open as the identity's next generation. It moves the
// result counter past the numbers the previous process allocated, saved or
// not, so a number names one entry for the life of the identity.
func (c *Cache) openIdentity(ctx context.Context) error {
	identity, existing, err := c.readIdentity(ctx, c.pdb)
	if err != nil {
		return err
	}
	c.identity = identity
	c.openedExisting = existing
	return nil
}

// readIdentity is openIdentity's work on the store q reads and writes: a
// follower that takes the store over does it in the transaction that checks
// the store (TakeOver). It reports whether the store held an identity
// already.
func (c *Cache) readIdentity(ctx context.Context, q *persistdb.Queries) (_ CacheIdentity, existing bool, _ error) {
	id, found, err := q.SelectMetaValue(ctx, persistdb.MetaKeyCacheID)
	if err != nil {
		return CacheIdentity{}, false, fmt.Errorf("read cache_id metadata: %w", err)
	}
	if !found {
		id = uuid.NewString()
		if err := q.UpsertMeta(ctx, persistdb.MetaKeyCacheID, id); err != nil {
			return CacheIdentity{}, false, fmt.Errorf("set cache_id metadata: %w", err)
		}
	}
	var generation uint64
	if val, found, err := q.SelectMetaValue(ctx, persistdb.MetaKeyGeneration); err != nil {
		return CacheIdentity{}, false, fmt.Errorf("read generation metadata: %w", err)
	} else if found {
		if generation, err = strconv.ParseUint(val, 10, 64); err != nil {
			return CacheIdentity{}, false, fmt.Errorf("parse generation metadata %q: %w", val, err)
		}
	}
	generation++
	if err := q.UpsertMeta(ctx, persistdb.MetaKeyGeneration, strconv.FormatUint(generation, 10)); err != nil {
		return CacheIdentity{}, false, fmt.Errorf("set generation metadata: %w", err)
	}
	if err := c.raiseNextResultIDFromStore(ctx, q); err != nil {
		return CacheIdentity{}, false, err
	}
	return CacheIdentity{ID: id, Generation: generation}, found, nil
}

// raiseNextResultIDFromStore moves the result counter past the numbers the
// store's last save says were allocated, which no entry the store holds may
// carry: a number allocated and pruned before the save is not in its rows.
func (c *Cache) raiseNextResultIDFromStore(ctx context.Context, q *persistdb.Queries) error {
	val, found, err := q.SelectMetaValue(ctx, persistdb.MetaKeyNextResultID)
	if err != nil {
		return fmt.Errorf("read next_result_id metadata: %w", err)
	}
	if !found {
		return nil
	}
	next, err := strconv.ParseUint(val, 10, 64)
	if err != nil {
		return fmt.Errorf("parse next_result_id metadata %q: %w", val, err)
	}
	c.raiseNextResultID(sharedResultID(next))
	return nil
}

// reopenWiped closes the persistence databases, deletes their files and opens
// fresh ones for a cold start after a rejected store. closeMsg and wipeMsg
// name the stage in errors.
func (c *Cache) reopenWiped(ctx context.Context, dbPath, closeMsg, wipeMsg string) error {
	if closeErr := closeCacheDBs(c.sqlDB, c.pdb); closeErr != nil {
		return errors.Join(errors.New(closeMsg), closeErr)
	}
	if err := wipeSQLiteFiles(dbPath); err != nil {
		return fmt.Errorf("%s: %w", wipeMsg, err)
	}
	db, persistDB, err := prepareCacheDBs(ctx, dbPath, c.blobBacked)
	if err != nil {
		return err
	}
	c.sqlDB = db
	c.pdb = persistDB
	return nil
}

// acquireSessionResultLocked records a session edge and its ownership unit in
// one critical section. The caller must hold egraphMu, for reading or
// writing; this function nests sessionMu inside it. The edge is recorded
// under sessionMu and the ownership unit is an atomic increment, so
// concurrent claims under the read lock do not race, and no collection or
// release can run between the result's selection and its claim: those take
// the write lock.
func (c *Cache) acquireSessionResultLocked(ctx context.Context, sessionID string, shared *sharedResult) (bool, int, error) {
	if c == nil || sessionID == "" || shared == nil || shared.id == 0 {
		return false, 0, nil
	}

	wcprof.Lock(ctx, &c.sessionMu, sessionsLockIdent)
	defer c.sessionMu.Unlock()
	if c.sessionLifecycle(sessionID).lifecycle.Load()&cacheSessionReleasedBit != 0 {
		return false, 0, fmt.Errorf("%w: %q", ErrCacheSessionReleased, sessionID)
	}
	if _, found := c.resultsByID[shared.id]; !found {
		return false, 0, fmt.Errorf("track session result %d: result is not registered", shared.id)
	}
	if c.sessionResultIDsBySession == nil {
		c.sessionResultIDsBySession = make(map[string]map[sharedResultID]struct{})
	}
	if c.sessionResultIDsBySession[sessionID] == nil {
		c.sessionResultIDsBySession[sessionID] = make(map[sharedResultID]struct{})
	}
	if _, found := c.sessionResultIDsBySession[sessionID][shared.id]; found {
		return true, len(c.sessionResultIDsBySession[sessionID]), nil
	}
	c.sessionResultIDsBySession[sessionID][shared.id] = struct{}{}
	if c.testAfterSessionResultRecord != nil {
		c.testAfterSessionResultRecord()
	}
	c.incrementIncomingOwnershipLocked(ctx, shared)
	return false, len(c.sessionResultIDsBySession[sessionID]), nil
}

// attachHold keeps the results a publication attaches alive while the
// publication's producer session is released. The run's publication claims
// everything it attaches for the producer's session, and a session that is
// released accepts no new claim. When a caller of another session has joined
// the run, that caller still needs the publication to finish, so a claim the
// released session refuses is taken as one ownership unit of this hold
// instead (acquireAttachmentClaimLocked). The publication ends by releasing
// the hold, and by then the published result owns what it attached. A run
// that no other session joined fails its attachment on the refusal, as it
// would without the hold.
type attachHold struct {
	mu        sync.Mutex
	sessionID string
	// isOpen is true from the start of the run's publication until its hold is
	// released.
	isOpen bool
	pinned map[sharedResultID]*sharedResult
}

// open starts the hold for the claims of sessionID.
func (h *attachHold) open(sessionID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sessionID = sessionID
	h.isOpen = true
}

// pin records that the hold owns one unit of res, and reports whether the hold
// is open for sessionID at all and whether this is its first unit of res. A
// result is pinned once however many claims reach it, so that releasing the
// hold drops exactly the units it took.
func (h *attachHold) pin(sessionID string, res *sharedResult) (open, first bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.isOpen || h.sessionID != sessionID {
		return false, false
	}
	if _, found := h.pinned[res.id]; found {
		return true, false
	}
	if h.pinned == nil {
		h.pinned = make(map[sharedResultID]*sharedResult)
	}
	h.pinned[res.id] = res
	return true, true
}

// close ends the hold and returns what it pinned.
func (h *attachHold) close() []*sharedResult {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.isOpen = false
	pinned := make([]*sharedResult, 0, len(h.pinned))
	for _, res := range h.pinned {
		pinned = append(pinned, res)
	}
	h.pinned = nil
	return pinned
}

// acquireAttachmentClaimLocked is the claim of a result attached under a
// run's publication for the publishing session, in the critical section that
// acquireSessionResultLocked has. It takes the session's claim, and when the
// session is released, one ownership unit of the run's attach hold instead if
// the context belongs to a run whose publication is for that session and a
// caller of another session is still waiting on the run. Any other refusal is
// the claim's own.
// The caller holds egraphMu, for reading or writing.
func (c *Cache) acquireAttachmentClaimLocked(ctx context.Context, sessionID string, shared *sharedResult) (int, error) {
	_, trackedCount, err := c.acquireSessionResultLocked(ctx, sessionID, shared)
	if err == nil || !errors.Is(err, ErrCacheSessionReleased) {
		return trackedCount, err
	}
	oc, _ := ctx.Value(publishingRunContextKey{}).(*ongoingCall)
	if oc == nil || oc.foreignActive.Load() == 0 {
		return 0, err
	}
	// The released session's claim returns before it checks that the result is
	// registered, so the hold checks it.
	if _, found := c.resultsByID[shared.id]; !found {
		return 0, fmt.Errorf("track session result %d: result is not registered", shared.id)
	}
	open, first := oc.attachHold.pin(sessionID, shared)
	if !open {
		return 0, err
	}
	if first {
		c.incrementIncomingOwnershipLocked(ctx, shared)
	}
	return 0, nil
}

// releaseAttachHold ends the run's attach hold and drops the ownership units
// it took, collecting whatever that leaves unowned.
func (c *Cache) releaseAttachHold(ctx context.Context, oc *ongoingCall) error {
	pinned := oc.attachHold.close()
	if len(pinned) == 0 {
		return nil
	}
	c.lockGraphFor(ctx, workPublication)
	var (
		queue []*sharedResult
		errs  error
	)
	for _, res := range pinned {
		var err error
		queue, err = c.decrementIncomingOwnershipLocked(ctx, res, queue)
		errs = errors.Join(errs, err)
	}
	releases, collectErr := c.collectUnownedResultsLocked(context.WithoutCancel(ctx), queue)
	c.egraphMu.Unlock()
	return errors.Join(errs, collectErr, runOnReleaseFuncs(context.WithoutCancel(ctx), releases))
}

func (c *Cache) trackSessionResult(ctx context.Context, sessionID string, res AnyResult, hitCache bool) error {
	if c == nil || sessionID == "" || res == nil {
		return nil
	}
	shared := res.cacheSharedResult()
	if shared == nil || shared.id == 0 {
		return nil
	}

	read := c.readGraph(ctx, workDependency)
	trackedCount, err := c.acquireAttachmentClaimLocked(ctx, sessionID, shared)
	read.Unlock()
	if err != nil {
		return err
	}

	if c.traceEnabled() {
		c.traceSessionResultTracked(ctx, sessionID, res, hitCache, trackedCount)
	}
	return nil
}

// recomputeRequiredSessionResourcesLocked rebuilds res's stored
// requiredSessionResources one level deep off each dep's own stored set. It
// reports whether the stored set changed and bumps the result's requirement
// generation when it did, so serve paths comparing the generation against a
// selection-time capture can detect every growth of the set. Callers hold
// the egraphMu write lock.
func (c *Cache) recomputeRequiredSessionResourcesLocked(res *sharedResult) (bool, error) {
	if res == nil {
		return false, nil
	}

	var reqs *set.TreeSet[SessionResourceHandle]
	for _, handle := range []SessionResourceHandle{res.sessionResourceHandle, res.boundSession} {
		if handle == "" {
			continue
		}
		if reqs == nil {
			reqs = set.NewTreeSet(compareSessionResourceHandles)
		}
		reqs.Insert(handle)
	}
	for _, depID := range res.deps {
		dep := c.resultsByID[depID]
		if dep == nil {
			return false, fmt.Errorf("recompute required session resources: missing dep result %d", depID)
		}
		if dep.requiredSessionResources == nil {
			continue
		}
		if reqs == nil {
			reqs = dep.requiredSessionResources.Copy()
		} else {
			reqs = reqs.Union(dep.requiredSessionResources).(*set.TreeSet[SessionResourceHandle])
		}
	}
	if reqs != nil && reqs.Empty() {
		reqs = nil
	}
	if sessionResourceSetsEqual(res.requiredSessionResources, reqs) {
		return false, nil
	}
	res.requiredSessionResources = reqs
	res.requiredSessionResourcesGen.Add(1)
	return true, nil
}

func sessionResourceSetsEqual(a, b *set.TreeSet[SessionResourceHandle]) bool {
	if a == nil || a.Empty() {
		return b == nil || b.Empty()
	}
	if b == nil || b.Empty() {
		return false
	}
	return a.Equal(b)
}

func (c *Cache) BindSessionResource(_ context.Context, sessionID string, clientID string, handle SessionResourceHandle, value any) error {
	if c == nil {
		return errors.New("bind session resource: nil cache")
	}
	if sessionID == "" {
		return errors.New("bind session resource: empty session ID")
	}
	if clientID == "" {
		return errors.New("bind session resource: empty client ID")
	}
	if handle == "" {
		return errors.New("bind session resource: empty handle")
	}
	if value == nil {
		return errors.New("bind session resource: nil concrete value")
	}

	c.sessionMu.Lock()
	if c.sessionLifecycle(sessionID).lifecycle.Load()&cacheSessionReleasedBit != 0 {
		c.sessionMu.Unlock()
		return fmt.Errorf("%w: %q", ErrCacheSessionReleased, sessionID)
	}
	if c.sessionResourcesBySession == nil {
		c.sessionResourcesBySession = make(map[string]map[SessionResourceHandle]*sessionResourceBindings)
	}
	if c.sessionResourcesBySession[sessionID] == nil {
		c.sessionResourcesBySession[sessionID] = make(map[SessionResourceHandle]*sessionResourceBindings)
	}
	sessionBindings := c.sessionResourcesBySession[sessionID]
	bindings := sessionBindings[handle]
	if bindings == nil {
		bindings = &sessionResourceBindings{
			byClientID: make(map[string]any),
		}
		sessionBindings[handle] = bindings
	}
	bindings.byClientID[clientID] = value
	bindings.latestClientID = clientID
	c.addSessionHandleLocked(sessionID, handle)
	c.sessionMu.Unlock()

	return nil
}

// ReleaseSessionResource drops a short-lived resource with a unique handle.
// Do not remove another client's bindings or mutate published handle sets.
func (c *Cache) ReleaseSessionResource(sessionID, clientID string, handle SessionResourceHandle) {
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	bindings := c.sessionResourcesBySession[sessionID][handle]
	if bindings == nil {
		return
	}
	delete(bindings.byClientID, clientID)
	if len(bindings.byClientID) > 0 {
		if bindings.latestClientID == clientID {
			bindings.latestClientID = ""
		}
		return
	}
	delete(c.sessionResourcesBySession[sessionID], handle)
	if handles := c.sessionHandlesBySession[sessionID]; handles != nil {
		next := handles.Copy()
		next.Remove(handle)
		c.sessionHandlesBySession[sessionID] = next
	}
}

// boundSessionHandle returns the handle that only sessionID holds, which
// requires a result bound to the session (BindToSession), and records that
// the session holds it. Session release drops it with the session's other
// handles, so no lookup is served the session's bound results after that.
func (c *Cache) boundSessionHandle(sessionID string) (SessionResourceHandle, error) {
	if sessionID == "" {
		return "", errors.New("empty session ID")
	}
	handle := SessionResourceHandle("dagql.session:" + sessionID)
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	if c.sessionLifecycle(sessionID).lifecycle.Load()&cacheSessionReleasedBit != 0 {
		return "", fmt.Errorf("%w: %q", ErrCacheSessionReleased, sessionID)
	}
	c.addSessionHandleLocked(sessionID, handle)
	return handle, nil
}

// addSessionHandleLocked records that sessionID holds handle. Requires
// sessionMu.
func (c *Cache) addSessionHandleLocked(sessionID string, handle SessionResourceHandle) {
	if c.sessionHandlesBySession == nil {
		c.sessionHandlesBySession = make(map[string]*set.TreeSet[SessionResourceHandle])
	}
	// A published handle set is never modified: the lookup filter reads it
	// after dropping sessionMu. A new handle replaces the set with a copy.
	if handles := c.sessionHandlesBySession[sessionID]; handles == nil || !handles.Contains(handle) {
		next := set.NewTreeSet(compareSessionResourceHandles)
		if handles != nil {
			next = handles.Copy()
		}
		next.Insert(handle)
		c.sessionHandlesBySession[sessionID] = next
	}
}

func (c *Cache) SetVolatileVars(_ context.Context, sessionID, k, v string) error {
	if sessionID == "" {
		return errors.New("set volatile vars: empty session ID")
	}
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	if c.sessionLifecycle(sessionID).lifecycle.Load()&cacheSessionReleasedBit != 0 {
		return fmt.Errorf("%w: %q", ErrCacheSessionReleased, sessionID)
	}

	if c.sessionVolatileVarsBySession == nil {
		c.sessionVolatileVarsBySession = make(map[string]map[string]string)
	}
	if c.sessionVolatileVarsBySession[sessionID] == nil {
		c.sessionVolatileVarsBySession[sessionID] = make(map[string]string)
	}
	c.sessionVolatileVarsBySession[sessionID][k] = v
	return nil
}

func (c *Cache) ResolveVolatileVars(_ context.Context, sessionID string) map[string]string {
	if sessionID == "" {
		return nil
	}
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	if c.sessionLifecycle(sessionID).lifecycle.Load()&cacheSessionReleasedBit != 0 {
		return nil
	}

	if c.sessionVolatileVarsBySession == nil {
		return nil
	}
	if c.sessionVolatileVarsBySession[sessionID] == nil {
		return nil
	}
	return maps.Clone(c.sessionVolatileVarsBySession[sessionID])
}

func (c *Cache) ResolveSessionResource(
	ctx context.Context,
	sessionID string,
	clientID string,
	handle SessionResourceHandle,
) (any, error) {
	candidates, err := c.ResolveSessionResourceCandidates(ctx, sessionID, clientID, handle)
	if err != nil {
		return nil, err
	}
	return candidates[0].Value, nil
}

func (c *Cache) ResolveSessionResourceCandidates(
	_ context.Context,
	sessionID string,
	clientID string,
	handle SessionResourceHandle,
) ([]SessionResourceCandidate, error) {
	if c == nil {
		return nil, errors.New("resolve session resource: nil cache")
	}
	if sessionID == "" {
		return nil, errors.New("resolve session resource: empty session ID")
	}
	if clientID == "" {
		return nil, errors.New("resolve session resource: empty client ID")
	}
	if handle == "" {
		return nil, errors.New("resolve session resource: empty handle")
	}

	c.sessionMu.Lock()
	if c.sessionLifecycle(sessionID).lifecycle.Load()&cacheSessionReleasedBit != 0 {
		c.sessionMu.Unlock()
		return nil, fmt.Errorf("%w: %q", ErrCacheSessionReleased, sessionID)
	}
	sessionBindings := c.sessionResourcesBySession[sessionID]
	bindings := sessionBindings[handle]
	if bindings == nil || len(bindings.byClientID) == 0 {
		c.sessionMu.Unlock()
		return nil, fmt.Errorf("resolve session resource %q: no bound resource for session %q", handle, sessionID)
	}

	candidates := make([]SessionResourceCandidate, 0, len(bindings.byClientID))
	seen := make(map[string]struct{}, len(bindings.byClientID))
	appendCandidate := func(candidateClientID string) {
		if candidateClientID == "" {
			return
		}
		if _, ok := seen[candidateClientID]; ok {
			return
		}
		value, ok := bindings.byClientID[candidateClientID]
		if !ok {
			return
		}
		seen[candidateClientID] = struct{}{}
		candidates = append(candidates, SessionResourceCandidate{
			ClientID: candidateClientID,
			Value:    value,
		})
	}

	appendCandidate(clientID)
	appendCandidate(bindings.latestClientID)

	otherClientIDs := make([]string, 0, len(bindings.byClientID))
	for candidateClientID := range bindings.byClientID {
		if _, ok := seen[candidateClientID]; ok {
			continue
		}
		otherClientIDs = append(otherClientIDs, candidateClientID)
	}
	slices.Sort(otherClientIDs)
	for _, candidateClientID := range otherClientIDs {
		appendCandidate(candidateClientID)
	}
	c.sessionMu.Unlock()

	if len(candidates) == 0 {
		return nil, fmt.Errorf("resolve session resource %q: no binding for client %q in session %q", handle, clientID, sessionID)
	}
	return candidates, nil
}

func (c *Cache) captureSessionLazySpanContext(ctx context.Context, sessionID string, res AnyResult) {
	if c == nil || sessionID == "" || res == nil {
		return
	}
	shared := res.cacheSharedResult()
	if shared == nil || shared.id == 0 {
		return
	}
	spanCtx := trace.SpanContextFromContext(ctx)
	if !spanCtx.IsValid() {
		return
	}
	// A call the server's telemetry didn't span, such as a repeat it
	// deduplicated or a trivial accessor, runs under the span of whatever
	// made it, typically the client's request. That span names no call, so
	// a capture under a call's own span replaces it.
	own, _ := ownCallSpan(ctx, CurrentCall(ctx))
	provisional := !own.IsValid() || own.SpanID() != spanCtx.SpanID()

	wcprof.Lock(ctx, &c.sessionMu, sessionsLockIdent)
	// A detached writer arriving after release must not recreate the session
	// maps ReleaseSession deleted: session IDs are single-use, so nothing
	// would ever delete the recreated entry again.
	if c.sessionLifecycle(sessionID).lifecycle.Load()&cacheSessionReleasedBit != 0 {
		c.sessionMu.Unlock()
		return
	}
	if c.sessionLazySpansBySession == nil {
		c.sessionLazySpansBySession = make(map[string]map[sharedResultID]trace.SpanContext)
	}
	if c.sessionLazySpansBySession[sessionID] == nil {
		c.sessionLazySpansBySession[sessionID] = make(map[sharedResultID]trace.SpanContext)
	}
	spans := c.sessionLazySpansBySession[sessionID]
	_, exists := spans[shared.id]
	_, wasProvisional := c.sessionLazySpansProvisional[sessionID][shared.id]
	switch {
	case !exists:
		spans[shared.id] = spanCtx
		if provisional {
			if c.sessionLazySpansProvisional == nil {
				c.sessionLazySpansProvisional = make(map[string]map[sharedResultID]struct{})
			}
			if c.sessionLazySpansProvisional[sessionID] == nil {
				c.sessionLazySpansProvisional[sessionID] = make(map[sharedResultID]struct{})
			}
			c.sessionLazySpansProvisional[sessionID][shared.id] = struct{}{}
		}
	case wasProvisional && !provisional:
		spans[shared.id] = spanCtx
		delete(c.sessionLazySpansProvisional[sessionID], shared.id)
	}
	c.sessionMu.Unlock()
}

func (c *Cache) sessionLazySpanContext(ctx context.Context, sessionID string, resultID sharedResultID) (trace.SpanContext, bool) {
	if c == nil || sessionID == "" || resultID == 0 {
		return trace.SpanContext{}, false
	}

	wcprof.Lock(ctx, &c.sessionMu, sessionsLockIdent)
	spanCtx := c.sessionLazySpansBySession[sessionID][resultID]
	c.sessionMu.Unlock()
	if !spanCtx.IsValid() {
		return trace.SpanContext{}, false
	}
	return spanCtx, true
}

// sessionLazyAnchor is the evaluation of a lazy result in a session that
// carries the result's cause links, and the install spans it links. Later
// evaluations of the result in the session link only the anchor.
type sessionLazyAnchor struct {
	spanCtx trace.SpanContext
	// producer is the call the anchor links as the one that returned the
	// result (sessionLazySpanContext).
	producer trace.SpanContext
	installs []trace.SpanContext // sorted by compareSpanContexts
}

// sessionLazyAnchorFor returns the session's anchor for resultID if it links
// producer as the call that returned the result and every one of
// installCtxs, sorted by compareSpanContexts. The session's call for the
// result can change: a call with its own span replaces one whose span named
// no call (captureSessionLazySpanContext), and an anchor that links the old
// one no longer stands for the new.
func (c *Cache) sessionLazyAnchorFor(ctx context.Context, sessionID string, resultID sharedResultID, producer trace.SpanContext, installCtxs []trace.SpanContext) (trace.SpanContext, bool) {
	wcprof.Lock(ctx, &c.sessionMu, sessionsLockIdent)
	anchor, ok := c.sessionLazyAnchors[sessionID][resultID]
	c.sessionMu.Unlock()
	if !ok || !anchor.producer.Equal(producer) || !spanContextsCover(anchor.installs, installCtxs) {
		return trace.SpanContext{}, false
	}
	return anchor.spanCtx, true
}

func (c *Cache) recordSessionLazyAnchor(ctx context.Context, sessionID string, resultID sharedResultID, spanCtx, producer trace.SpanContext, installCtxs []trace.SpanContext) {
	wcprof.Lock(ctx, &c.sessionMu, sessionsLockIdent)
	defer c.sessionMu.Unlock()
	// Same released-session refusal as the other session telemetry writers.
	if c.sessionLifecycle(sessionID).lifecycle.Load()&cacheSessionReleasedBit != 0 {
		return
	}
	if c.sessionLazyAnchors == nil {
		c.sessionLazyAnchors = make(map[string]map[sharedResultID]sessionLazyAnchor)
	}
	if c.sessionLazyAnchors[sessionID] == nil {
		c.sessionLazyAnchors[sessionID] = make(map[sharedResultID]sessionLazyAnchor)
	}
	c.sessionLazyAnchors[sessionID][resultID] = sessionLazyAnchor{spanCtx: spanCtx, producer: producer, installs: installCtxs}
}

// spanContextsCover reports whether have holds every span context in want.
// Both are sorted by compareSpanContexts.
func spanContextsCover(have, want []trace.SpanContext) bool {
	i := 0
	for _, w := range want {
		for i < len(have) && compareSpanContexts(have[i], w) < 0 {
			i++
		}
		if i == len(have) || compareSpanContexts(have[i], w) != 0 {
			return false
		}
	}
	return true
}

// captureSessionResultInstallSpan records the current span context as an
// install site for res in the given session. This wires explicit provenance
// for lazy failure attribution: the resume span of a later-failing lazy value
// looks up its install spans here and adds them as cause links.
//
// Trivial fields (auto-generated unwrap accessors) skip capture so they don't
// claim ownership of values they merely return.
func (c *Cache) captureSessionResultInstallSpan(ctx context.Context, sessionID string, res AnyResult) {
	if c == nil || sessionID == "" || res == nil {
		return
	}
	if CurrentFieldIsTrivial(ctx) {
		return
	}
	shared := res.cacheSharedResult()
	if shared == nil || shared.id == 0 {
		return
	}
	spanCtx := trace.SpanContextFromContext(ctx)
	if !spanCtx.IsValid() {
		return
	}

	// Module API call returns own their result's entire transitive dep
	// closure: module-returned values are typically constructed by inner SDK
	// calls whose own install spans aren't visible to the user, so failures
	// anywhere in the construction chain attribute back to the module API
	// span. Closure ownership is recorded once on the returned result and
	// resolved on demand by walking dep edges upward from the result being
	// evaluated (installAncestorIDsLocked), rather than eagerly fanning the
	// span out across every result in the closure.
	call := CurrentCall(ctx)
	ownsClosure := call != nil && call.Module != nil
	c.recordSessionResultInstallSpanLocked(ctx, sessionID, shared.id, spanCtx, ownsClosure)
}

// sessionResultInstallSpan is one recorded install site for a result in a
// session: the span context of the API call that returned/owns the result,
// plus whether that ownership extends over the result's transitive dep
// closure (module API call returns).
type sessionResultInstallSpan struct {
	spanCtx     trace.SpanContext
	ownsClosure bool
}

// spanKey identifies a span: its trace and span IDs.
type spanKey struct {
	traceID trace.TraceID
	spanID  trace.SpanID
}

func spanKeyOf(spanCtx trace.SpanContext) spanKey {
	return spanKey{traceID: spanCtx.TraceID(), spanID: spanCtx.SpanID()}
}

// sessionResultInstalls is a result's install sites in a session, one per
// span. Most results have one, so the first is kept inline. The next few go
// in a slice, searched in order; a result installed by more spans than that,
// such as a shared base every call returns, keeps them in a map.
type sessionResultInstalls struct {
	first sessionResultInstallSpan
	few   []sessionResultInstallSpan
	many  map[spanKey]sessionResultInstallSpan
	// ownsClosure records that one of the spans owns the result's closure.
	// An ancestor walk asks it of every result above the one resuming, and
	// most own none.
	ownsClosure bool
}

// maxFewInstallSpans is how many further install spans a result keeps in a
// slice before it moves them to a map.
const maxFewInstallSpans = 8

func (installs *sessionResultInstalls) record(spanCtx trace.SpanContext, ownsClosure bool) {
	installs.ownsClosure = installs.ownsClosure || ownsClosure
	key := spanKeyOf(spanCtx)
	merge := func(install *sessionResultInstallSpan) {
		install.spanCtx = spanCtx
		install.ownsClosure = install.ownsClosure || ownsClosure
	}
	if !installs.first.spanCtx.IsValid() || spanKeyOf(installs.first.spanCtx) == key {
		merge(&installs.first)
		return
	}
	if installs.many != nil {
		install := installs.many[key]
		merge(&install)
		installs.many[key] = install
		return
	}
	for i := range installs.few {
		if spanKeyOf(installs.few[i].spanCtx) == key {
			merge(&installs.few[i])
			return
		}
	}
	var install sessionResultInstallSpan
	merge(&install)
	if len(installs.few) < maxFewInstallSpans {
		installs.few = append(installs.few, install)
		return
	}
	installs.many = make(map[spanKey]sessionResultInstallSpan, len(installs.few)+1)
	for _, few := range installs.few {
		installs.many[spanKeyOf(few.spanCtx)] = few
	}
	installs.many[key] = install
	installs.few = nil
}

func (installs *sessionResultInstalls) all(yield func(sessionResultInstallSpan) bool) {
	if !installs.first.spanCtx.IsValid() || !yield(installs.first) {
		return
	}
	for _, install := range installs.few {
		if !yield(install) {
			return
		}
	}
	for _, install := range installs.many {
		if !yield(install) {
			return
		}
	}
}

func (c *Cache) recordSessionResultInstallSpanLocked(ctx context.Context, sessionID string, resultID sharedResultID, spanCtx trace.SpanContext, ownsClosure bool) {
	wcprof.Lock(ctx, &c.sessionMu, sessionsLockIdent)
	defer c.sessionMu.Unlock()
	// Same released-session refusal as the lazy-span writer: never recreate
	// a single-use session's telemetry maps after release deleted them.
	if c.sessionLifecycle(sessionID).lifecycle.Load()&cacheSessionReleasedBit != 0 {
		return
	}
	if c.sessionResultInstallSpans == nil {
		c.sessionResultInstallSpans = make(map[string]map[sharedResultID]*sessionResultInstalls)
	}
	bySession := c.sessionResultInstallSpans[sessionID]
	if bySession == nil {
		bySession = make(map[sharedResultID]*sessionResultInstalls)
		c.sessionResultInstallSpans[sessionID] = bySession
	}
	installs := bySession[resultID]
	if installs == nil {
		installs = &sessionResultInstalls{}
		bySession[resultID] = installs
	}
	installs.record(spanCtx, ownsClosure)
}

// installAncestorIDsLocked returns the IDs of results that transitively
// depend on rootID, found by walking direct dep edges upward via depParents,
// nearest first. rootID itself is excluded. Caller must hold egraphMu at
// least for read.
//
// A result low in a large graph, such as a package the engine image ships
// built, has thousands of ancestors, and every resume of one walks them all,
// so the walk allocates nothing per ancestor: it marks what it visited in a
// pooled bitset, and its result is its own queue.
func (c *Cache) installAncestorIDsLocked(rootID sharedResultID) []sharedResultID {
	if rootID == 0 {
		return nil
	}
	root := c.resultsByID[rootID]
	if root == nil || len(root.depParents) == 0 {
		return nil
	}
	marks := ancestorMarksPool.Get().(*ancestorMarks)
	marks.visit(rootID)
	var out []sharedResultID
	for _, parentID := range root.depParents {
		if marks.visit(parentID) {
			out = append(out, parentID)
		}
	}
	for i := 0; i < len(out); i++ {
		res := c.resultsByID[out[i]]
		if res == nil {
			continue
		}
		for _, parentID := range res.depParents {
			if marks.visit(parentID) {
				out = append(out, parentID)
			}
		}
	}
	marks.unvisit(rootID)
	for _, id := range out {
		marks.unvisit(id)
	}
	ancestorMarksPool.Put(marks)
	return out
}

// ancestorMarks is an ancestor walk's visited set: a bit per result number.
// Result numbers are dense, so the bitset stays small; a walk clears the bits
// it set before it returns the set to the pool.
type ancestorMarks struct{ words []uint64 }

var ancestorMarksPool = sync.Pool{New: func() any { return new(ancestorMarks) }}

// visit marks id and reports whether it was unmarked.
func (m *ancestorMarks) visit(id sharedResultID) bool {
	word, bit := int(id/64), uint64(1)<<(id%64)
	if word >= len(m.words) {
		m.words = append(m.words, make([]uint64, word+1-len(m.words))...)
	}
	if m.words[word]&bit != 0 {
		return false
	}
	m.words[word] |= bit
	return true
}

func (m *ancestorMarks) unvisit(id sharedResultID) {
	m.words[id/64] &^= uint64(1) << (id % 64)
}

// ResultInstallSpans returns install span contexts recorded for res in the
// given session — i.e. the API spans whose call returned (or owns) this
// result. Used to attribute later runtime failures (e.g. a service exiting
// early) back to the API span that installed the value.
func (c *Cache) ResultInstallSpans(ctx context.Context, sessionID string, res AnyResult) []trace.SpanContext {
	if c == nil || sessionID == "" || res == nil {
		return nil
	}
	shared := res.cacheSharedResult()
	if shared == nil || shared.id == 0 {
		return nil
	}
	return c.sessionResultInstallSpanContexts(ctx, sessionID, shared.id)
}

// sessionResultInstallSpanContexts returns the install span contexts for
// resultID in the given session: the spans recorded directly for the result,
// plus closure-owning install spans (module API call returns) recorded for
// any result that transitively depends on it. The upward walk happens here,
// on demand, instead of eagerly materializing the closure at install time.
func (c *Cache) sessionResultInstallSpanContexts(ctx context.Context, sessionID string, resultID sharedResultID) []trace.SpanContext {
	if c == nil || sessionID == "" || resultID == 0 {
		return nil
	}

	walk := c.readLockGraphAs(ctx, "dagql.installSpans.walk", workOther)
	ancestorIDs := c.installAncestorIDsLocked(resultID)
	c.runlockGraphAs(&walk)

	wcprof.Lock(ctx, &c.sessionMu, sessionsLockIdent)
	defer c.sessionMu.Unlock()
	byResult := c.sessionResultInstallSpans[sessionID]
	if byResult == nil {
		return nil
	}
	seen := make(map[spanKey]struct{})
	var out []trace.SpanContext
	appendInstalls := func(id sharedResultID, closureOwnersOnly bool) {
		installs := byResult[id]
		if installs == nil || closureOwnersOnly && !installs.ownsClosure {
			return
		}
		for install := range installs.all {
			if closureOwnersOnly && !install.ownsClosure {
				continue
			}
			if !install.spanCtx.IsValid() {
				continue
			}
			key := spanKeyOf(install.spanCtx)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, install.spanCtx)
		}
	}
	appendInstalls(resultID, false)
	for _, ancestorID := range ancestorIDs {
		appendInstalls(ancestorID, true)
	}
	if len(out) == 0 {
		return nil
	}
	slices.SortFunc(out, compareSpanContexts)
	return out
}

func lazyResumeLinks(originalSpanCtx trace.SpanContext, installSpanContexts []trace.SpanContext) []trace.Link {
	links := []trace.Link{{SpanContext: originalSpanCtx}}
	seen := map[spanKey]struct{}{spanKeyOf(originalSpanCtx): {}}
	for _, installCtx := range installSpanContexts {
		if !installCtx.IsValid() {
			continue
		}
		key := spanKeyOf(installCtx)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		links = append(links, trace.Link{
			SpanContext: installCtx,
			Attributes: []attribute.KeyValue{
				attribute.String(telemetry.LinkPurposeAttr, telemetry.LinkPurposeCause),
			},
		})
	}
	return links
}

func HasPendingLazyEvaluation(res AnyResult) bool {
	if res == nil {
		return false
	}
	shared := res.cacheSharedResult()
	if shared == nil || shared.id == 0 {
		return false
	}

	if _, ok := UnwrapAs[HasLazyEvaluation](res); !ok && shared.lazy.Load() == nil {
		// A value that can't be lazy whose entry never had lazy state has
		// nothing pending.
		return false
	}
	// The object-side state below is read under mu, which every attempt
	// takes to start.
	lz := shared.lazyState()
	lz.mu.Lock()
	defer lz.mu.Unlock()
	if lz.evalComplete {
		return false
	}
	// Attempt and pending-bookkeeping checks come before object-side state:
	// body completion becomes visible through the retained operation's state
	// while its attempt is still running cache-side bookkeeping. Object-side
	// completion is sufficient only when no attempt is in flight. Any group with an attempt,
	// pending bookkeeping, or an armed stored callback is pending work.
	if g := &lz.whole; g.attempt != nil || g.syncPending || g.eval != nil {
		return true
	}
	for _, g := range lz.partGroups {
		if g.attempt != nil || g.syncPending || g.eval != nil {
			return true
		}
	}
	return lazyEvalFuncOfResult(res) != nil
}

// HasPendingLazyComputation is a reporting query. Local stored-part opening
// remains operational work, but does not turn completed computation pending.
func HasPendingLazyComputation(res AnyResult) bool {
	reporting, ok := UnwrapAs[HasLazyEvaluationReporting](res)
	if !ok {
		return HasPendingLazyEvaluation(res)
	}
	shared := res.cacheSharedResult()
	if shared == nil || shared.id == 0 {
		return false
	}
	// The object-side state it reads is read under mu, which every attempt
	// takes to start.
	lz := shared.lazyState()
	lz.mu.Lock()
	defer lz.mu.Unlock()
	return lz.pendingComputationLocked(reporting)
}

// Read attempts and owed bookkeeping before object consumption. Their purpose
// belongs to the typed value and stays valid after its retained operation completes.
func (lz *resultLazy) pendingComputationLocked(reporting HasLazyEvaluationReporting) bool {
	if lz.evalComplete {
		return false
	}
	if reporting.LazyGroupStoredPart(LazyGroupWhole) == "" && !lz.whole.settled() {
		return true
	}
	for key, group := range lz.partGroups {
		if isPartDeliveryTaskKey(key) {
			continue
		}
		if reporting.LazyGroupStoredPart(key) == "" && !group.settled() {
			return true
		}
	}
	return reporting.HasPendingLazyComputation()
}

// acquireSessionArbitraryLocked records an arbitrary-value session edge and
// its ownership unit in one critical section. The caller must hold callsMu;
// this function nests sessionMu inside it.
func (c *Cache) acquireSessionArbitraryLocked(sessionID string, shared *sharedArbitraryResult) error {
	if c == nil || sessionID == "" || shared == nil {
		return nil
	}

	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	if c.sessionLifecycle(sessionID).lifecycle.Load()&cacheSessionReleasedBit != 0 {
		return fmt.Errorf("%w: %q", ErrCacheSessionReleased, sessionID)
	}
	if c.sessionArbitraryCallKeysBySession == nil {
		c.sessionArbitraryCallKeysBySession = make(map[string]map[string]struct{})
	}
	if c.sessionArbitraryCallKeysBySession[sessionID] == nil {
		c.sessionArbitraryCallKeysBySession[sessionID] = make(map[string]struct{})
	}
	if _, found := c.sessionArbitraryCallKeysBySession[sessionID][shared.callKey]; found {
		return nil
	}
	c.sessionArbitraryCallKeysBySession[sessionID][shared.callKey] = struct{}{}
	if c.testAfterSessionArbitraryRecord != nil {
		c.testAfterSessionArbitraryRecord()
	}
	shared.ownerSessionCount++
	return nil
}

// ReleaseSession marks a session dead immediately. Its return means cleanup is
// complete or irrevocably assigned to the last active cache operation; cleanup
// hooks may therefore run later on that operation's goroutine. Every cleanup
// error is accumulated for Cache.Close; deferred errors are also logged on the
// goroutine that observes them because ReleaseSession has already returned.
func (c *Cache) ReleaseSession(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return fmt.Errorf("release session: empty session ID")
	}
	if c == nil {
		return nil
	}
	op, err := c.beginCacheOperation()
	if err != nil {
		return fmt.Errorf("release session %q: %w", sessionID, err)
	}
	defer op.finish(false)

	state := c.sessionLifecycle(sessionID)
	state.releaseMu.Lock()
	oldLifecycle, newlyReleased := c.markSessionReleased(state)
	if !newlyReleased {
		state.releaseMu.Unlock()
		return nil
	}
	close(state.released)

	c.sessionMu.Lock()
	resultIDs := maps.Clone(c.sessionResultIDsBySession[sessionID])
	arbitraryCallKeys := maps.Clone(c.sessionArbitraryCallKeysBySession[sessionID])
	c.sessionMu.Unlock()
	state.releasePlan = &cacheSessionReleasePlan{
		ctx:               context.WithoutCancel(ctx),
		sessionID:         sessionID,
		resultIDs:         resultIDs,
		arbitraryCallKeys: arbitraryCallKeys,
	}
	state.releaseMu.Unlock()
	if c.testAfterSessionReleaseRecord != nil {
		c.testAfterSessionReleaseRecord()
	}

	if oldLifecycle&^cacheSessionReleasedBit != 0 {
		return nil
	}
	cleanupErr := c.tryCleanupReleasedSession(state)
	if cleanupErr != nil {
		c.recordReleaseCleanupError(sessionID, false, cleanupErr)
	}
	return cleanupErr
}

// CancelOnSessionRelease calls cancel when the session that ctx runs in is
// released (ReleaseSession), or at once when it already is. It is for work that
// outlives the request that starts it but not its session: the release of a
// session finishes only when the session's operations have (WaitSessionRelease),
// so work that waits on something slow would hold the session's teardown. stop
// ends the watch, which the work calls when it ends. A context that has no
// cache or no session is never released, and its stop does nothing.
func CancelOnSessionRelease(ctx context.Context, cancel context.CancelFunc) (stop func()) {
	cache, err := EngineCache(ctx)
	if err != nil {
		return func() {}
	}
	sessionID := ""
	if clientMetadata, err := engine.ClientMetadataFromContext(ctx); err == nil {
		sessionID = clientMetadata.SessionID
	}
	state := cache.sessionLifecycle(sessionID)
	if state == nil {
		return func() {}
	}
	select {
	case <-state.released:
		cancel()
		return func() {}
	default:
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-state.released:
			cancel()
		case <-done:
		}
	}()
	return sync.OnceFunc(func() { close(done) })
}

// WaitSessionRelease waits for cleanup started by ReleaseSession to finish.
// Unlike ReleaseSession, its return is a completion barrier: all per-session
// cleanup hooks have returned and no cache operation can produce more work for
// the session. Callers must first call ReleaseSession to tombstone the session.
func (c *Cache) WaitSessionRelease(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return fmt.Errorf("wait for session release: empty session ID")
	}
	if c == nil {
		return nil
	}

	state := c.sessionLifecycle(sessionID)
	if state.lifecycle.Load()&cacheSessionReleasedBit == 0 {
		return fmt.Errorf("%w: %q", ErrCacheSessionNotReleased, sessionID)
	}

	// Prefer an already-completed release even when ctx is also done. This
	// makes the barrier's stored cleanup result stable for late waiters.
	select {
	case <-state.releaseDone:
		state.releaseMu.Lock()
		err := state.releaseErr
		state.releaseMu.Unlock()
		return err
	default:
	}

	select {
	case <-state.releaseDone:
		state.releaseMu.Lock()
		err := state.releaseErr
		state.releaseMu.Unlock()
		return err
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func (c *Cache) tryCleanupReleasedSession(state *cacheSessionLifecycle) error {
	if state == nil || state.lifecycle.Load() != cacheSessionReleasedBit {
		return nil
	}
	state.releaseMu.Lock()
	if state.releasePlan == nil || state.cleanupStarted || state.lifecycle.Load() != cacheSessionReleasedBit {
		state.releaseMu.Unlock()
		return nil
	}
	state.cleanupStarted = true
	plan := state.releasePlan
	state.releaseMu.Unlock()

	err := c.cleanupReleasedSession(plan)

	state.releaseMu.Lock()
	state.releasePlan = nil
	state.releaseErr = err
	close(state.releaseDone)
	state.releaseMu.Unlock()
	return err
}

func (c *Cache) cleanupReleasedSession(plan *cacheSessionReleasePlan) error {
	if plan == nil {
		return nil
	}
	ctx := plan.ctx
	var (
		rerr       error
		onReleases []OnReleaseFunc
	)
	step := c.lockGraphAs(ctx, "dagql.releaseSession")
	queue := make([]*sharedResult, 0, len(plan.resultIDs))
	for resultID := range plan.resultIDs {
		var err error
		queue, err = c.removeSessionResultLocked(ctx, plan.sessionID, resultID, len(plan.resultIDs), queue)
		rerr = errors.Join(rerr, err)
	}
	collectReleases, collectErr := c.collectUnownedResultsLocked(ctx, queue)
	onReleases = append(onReleases, collectReleases...)
	rerr = errors.Join(rerr, collectErr)
	c.unlockGraphAs(step)

	rerr = errors.Join(rerr, runOnReleaseFuncs(ctx, onReleases))
	for callKey := range plan.arbitraryCallKeys {
		var onRelease OnReleaseFunc
		c.callsMu.Lock()
		res := c.completedArbitraryCalls[callKey]
		if res == nil {
			res = c.ongoingArbitraryCalls[callKey]
		}
		if res != nil {
			res.ownerSessionCount--
			if res.ownerSessionCount < 0 {
				res.ownerSessionCount = 0
			}
			if res.ownerSessionCount == 0 && res.waiters == 0 {
				if existing := c.ongoingArbitraryCalls[callKey]; existing != nil && existing.id == res.id {
					delete(c.ongoingArbitraryCalls, callKey)
				}
				if existing := c.completedArbitraryCalls[callKey]; existing != nil && existing.id == res.id {
					delete(c.completedArbitraryCalls, callKey)
				}
				onRelease = res.onRelease
			}
		}
		c.callsMu.Unlock()
		if onRelease != nil {
			rerr = errors.Join(rerr, onRelease(ctx))
		}
	}

	c.sessionMu.Lock()
	delete(c.sessionResultIDsBySession, plan.sessionID)
	delete(c.sessionArbitraryCallKeysBySession, plan.sessionID)
	delete(c.sessionLazySpansBySession, plan.sessionID)
	delete(c.sessionLazySpansProvisional, plan.sessionID)
	delete(c.sessionResultInstallSpans, plan.sessionID)
	delete(c.sessionLazyAnchors, plan.sessionID)
	// The session's reads that count are reported or never will be.
	c.partReads.forgetSession(plan.sessionID)
	delete(c.sessionResourcesBySession, plan.sessionID)
	delete(c.sessionVolatileVarsBySession, plan.sessionID)
	delete(c.sessionHandlesBySession, plan.sessionID)
	c.sessionMu.Unlock()
	return rerr
}

// removeSessionResultLocked removes the ownership unit for a snapshotted
// session edge when its result is still registered. The caller must hold
// egraphMu.
func (c *Cache) removeSessionResultLocked(ctx context.Context, sessionID string, resultID sharedResultID, trackedCount int, queue []*sharedResult) ([]*sharedResult, error) {
	shared := c.resultsByID[resultID]
	if shared == nil {
		return queue, nil
	}
	if c.traceEnabled() {
		c.traceSessionResultReleasing(ctx, sessionID, Result[Typed]{shared: shared}, "release_session", 1, trackedCount)
	}
	return c.decrementIncomingOwnershipLocked(ctx, shared, queue)
}

func (c *Cache) snapshotSessionResultIDs() map[sharedResultID]struct{} {
	roots, _ := c.snapshotSessionResultIDsCancelable(nil)
	return roots
}

func (c *Cache) snapshotSessionResultIDsCancelable(checker *pruneCancellationChecker) (map[sharedResultID]struct{}, error) {
	if c == nil {
		return nil, nil
	}
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	if err := checker.checkNow(); err != nil {
		return nil, err
	}
	if len(c.sessionResultIDsBySession) == 0 {
		return nil, nil
	}
	roots := make(map[sharedResultID]struct{})
	for _, resultIDs := range c.sessionResultIDsBySession {
		for resultID := range resultIDs {
			if checker != nil {
				if err := checker.check(); err != nil {
					return nil, err
				}
			}
			roots[resultID] = struct{}{}
		}
	}
	return roots, nil
}

// upsertPersistedEdgeLocked requires egraphMu for writing.
// persistedEdgeUpsertUnchangedLocked reports whether a pruneable
// upsertPersistedEdgeLocked of res with expiresAtUnix would change nothing:
// res is no longer registered, or its edge exists and the expiry merge keeps
// it as it is. The caller holds egraphMu, for reading or writing.
func (c *Cache) persistedEdgeUpsertUnchangedLocked(res *sharedResult, expiresAtUnix int64) bool {
	if c == nil || res == nil || res.id == 0 {
		return true
	}
	if _, found := c.resultsByID[res.id]; !found {
		return true
	}
	edge, found := c.persistedEdgesByResult[res.id]
	if !found {
		return false
	}
	return edge.unpruneable || mergeSharedResultExpiryUnix(edge.expiresAtUnix, expiresAtUnix) == edge.expiresAtUnix
}

func (c *Cache) upsertPersistedEdgeLocked(ctx context.Context, res *sharedResult, expiresAtUnix int64, unpruneable bool) {
	if c == nil || res == nil || res.id == 0 {
		return
	}
	// Collection can legitimately win a race with deferred callers, so a stale
	// upsert is a no-op rather than an error.
	if _, found := c.resultsByID[res.id]; !found {
		return
	}
	if c.persistedEdgesByResult == nil {
		c.persistedEdgesByResult = make(map[sharedResultID]persistedEdge)
	}
	edge, found := c.persistedEdgesByResult[res.id]
	if !found {
		createdAtUnixNano := res.loadPayloadState().createdAtUnixNano
		if createdAtUnixNano == 0 {
			createdAtUnixNano = time.Now().UnixNano()
		}
		edge = persistedEdge{
			resultID:          res.id,
			createdAtUnixNano: createdAtUnixNano,
			expiresAtUnix:     expiresAtUnix,
		}
		c.incrementIncomingOwnershipLocked(ctx, res)
	}
	if unpruneable {
		edge.unpruneable = true
		edge.expiresAtUnix = 0
		c.setExpiryLocked(res, 0)
		c.markEntryClassLocked(res.id, StampUnpruneable)
	} else if !edge.unpruneable {
		edge.expiresAtUnix = mergeSharedResultExpiryUnix(edge.expiresAtUnix, expiresAtUnix)
	}
	c.persistedEdgesByResult[res.id] = edge
	c.noteSavedEntryLocked(res.id)
	if !found {
		c.poolRootLocked(res, 1)
	}
}

// resultState reads what a span reports of res: its complete parts, then,
// under the graph lock, its dependencies, its own expiry, and its retention:
// the edge, merged with the call's publication's edge while that is still to
// be created, as the creation will merge it. Once created, only the edge
// counts, so a prune that drops it is seen. It reports false once res has
// left the cache.
func (c *Cache) resultState(ctx context.Context, res *sharedResult, pendingEdge *pendingRetention) (CacheResultState, bool) {
	parts, sizes := c.spanPartKeysAndSizes(ctx, res)
	read := c.readLockGraphGathered(ctx, workOther)
	defer read.Unlock()
	if c.resultsByID[res.id] != res {
		return CacheResultState{}, false
	}
	state := CacheResultState{
		Deps:          sortedResultIDs(res.deps),
		ExpiresAtUnix: res.expiresAtUnix,
		Parts:         parts,
		PartSizes:     sizes,
		Replacements:  res.replacements,
	}
	edge, found := c.persistedEdgesByResult[res.id]
	pending := pendingEdge != nil && !pendingEdge.created
	switch {
	case found && edge.unpruneable:
		state.Retained = true
	case found && pending:
		state.Retained = true
		state.RetentionExpiresAtUnix = mergeSharedResultExpiryUnix(edge.expiresAtUnix, pendingEdge.expiresAtUnix)
	case found:
		state.Retained = true
		state.RetentionExpiresAtUnix = edge.expiresAtUnix
	case pending:
		state.Retained = true
		state.RetentionExpiresAtUnix = pendingEdge.expiresAtUnix
	}
	return state, true
}

func (c *Cache) MakeResultUnpruneable(ctx context.Context, res AnyResult) error {
	if c == nil {
		return fmt.Errorf("make result unpruneable: nil cache")
	}
	if res == nil {
		return fmt.Errorf("make result unpruneable: nil result")
	}
	shared := res.cacheSharedResult()
	if shared == nil || shared.id == 0 {
		return fmt.Errorf("make result unpruneable: result is not cache-backed")
	}

	c.lockGraphFor(ctx, workDependency)
	if _, found := c.resultsByID[shared.id]; !found {
		c.egraphMu.Unlock()
		return fmt.Errorf("make result unpruneable: result %d was already collected", shared.id)
	}
	c.upsertPersistedEdgeLocked(ctx, shared, 0, true)
	c.egraphMu.Unlock()
	return nil
}

// removePersistedEdge drops the result's retention edge, the only place a
// prune deletes an edge, and collects what that leaves unowned. It reports
// whether it dropped an edge, and when: the engine's clock under the graph
// lock that deleted it. The one other deletion is a failed in-place
// replacement's, which collects its entry with the edge (cache_current_entry.go).
func (c *Cache) removePersistedEdge(ctx context.Context, resultID sharedResultID) (droppedAt time.Time, removed bool, _ error) {
	droppedAt, removed, _, err := c.removePrunedEdge(ctx, resultID)
	return droppedAt, removed, err
}

// removePrunedEdge is removePersistedEdge for a prune. On a blob-backed cache
// the cascade goes through holdings, and it also reports how many values it
// dropped (dropPrunedValuesLocked).
func (c *Cache) removePrunedEdge(ctx context.Context, resultID sharedResultID) (droppedAt time.Time, removed bool, droppedValues int, _ error) {
	if c == nil || resultID == 0 {
		return time.Time{}, false, 0, nil
	}

	var (
		res        *sharedResult
		queue      []*sharedResult
		onReleases []OnReleaseFunc
		rerr       error
	)
	step := c.lockGraphAs(ctx, "dagql.prune.removeEdge")
	edge, found := c.persistedEdgesByResult[resultID]
	if !found || edge.unpruneable {
		c.unlockGraphAs(step)
		return time.Time{}, false, 0, nil
	}
	deleteCounted(c.persistedEdgesByResult, resultID, &c.graphSlack.persistedEdgesByResult)
	c.noteSavedEntryLocked(resultID)
	droppedAt = time.Now()
	res = c.resultsByID[resultID]
	if res != nil {
		c.poolRootLocked(res, -1)
		var err error
		queue, err = c.decrementIncomingOwnershipLocked(ctx, res, queue)
		rerr = errors.Join(rerr, err)
		if c.blobBacked {
			queue, droppedValues, err = c.dropPrunedValuesLocked(ctx, []*sharedResult{res})
			rerr = errors.Join(rerr, err)
		}
	}
	collectReleases, collectErr := c.collectUnownedResultsLocked(ctx, queue)
	onReleases = append(onReleases, collectReleases...)
	rerr = errors.Join(rerr, collectErr)
	// A prune drops its edges each in a hold of its own and hands its marks
	// back once it ends: this hold's stamps apply now, while the classes the
	// drops changed still name their entries.
	c.stampPendingLocked()
	c.unlockGraphAs(step)
	if c.testAfterRetentionDrop != nil {
		c.testAfterRetentionDrop(resultID)
	}

	// The entry is gone, so what it held is released even if the prune is
	// cancelled meanwhile.
	return droppedAt, true, droppedValues, errors.Join(rerr, runOnReleaseFuncs(context.WithoutCancel(ctx), onReleases))
}

func (c *Cache) incrementIncomingOwnershipLocked(ctx context.Context, res *sharedResult) {
	if c == nil || res == nil {
		return
	}
	count := res.incomingOwnershipCount.Add(1)
	c.traceRefAcquired(ctx, res, count)
}

// retainOwned takes one more ownership of res while something else owns it,
// without the graph lock, and reports whether it did. A count of 0 it leaves
// alone: a release under the write lock may be collecting the entry. An
// entry is collected only once its count is 0, so while the ownership taken
// here is held, the entry stays registered.
func (c *Cache) retainOwned(ctx context.Context, res *sharedResult) bool {
	for {
		count := res.incomingOwnershipCount.Load()
		if count <= 0 {
			return false
		}
		if res.incomingOwnershipCount.CompareAndSwap(count, count+1) {
			c.traceRefAcquired(ctx, res, count+1)
			return true
		}
	}
}

// releaseOwned lets go of an ownership retainOwned took. A release that
// leaves the entry owned takes no lock. One that leaves it unowned, its
// other owners having let go meanwhile, collects it under the write lock,
// as any release that leaves an entry unowned does.
func (c *Cache) releaseOwned(ctx context.Context, res *sharedResult) error {
	count := res.incomingOwnershipCount.Add(-1)
	c.traceRefReleased(ctx, res, count)
	if count > 0 {
		return nil
	}
	if count < 0 {
		c.traceRefUnderflow(ctx, res, count)
		return fmt.Errorf("incoming ownership underflow for result %d", res.id)
	}
	ctx = context.WithoutCancel(ctx)
	c.lockGraphForCtx(ctx, workPart)
	releases, err := c.collectUnownedResultsLocked(ctx, c.enqueueCollectibleResultLocked(nil, res))
	c.egraphMu.Unlock()
	return errors.Join(err, runOnReleaseFuncs(ctx, releases))
}

func (c *Cache) enqueueCollectibleResultLocked(queue []*sharedResult, res *sharedResult) []*sharedResult {
	if c == nil || res == nil || res.id == 0 {
		return queue
	}
	if _, found := c.resultsByID[res.id]; !found {
		return queue
	}
	if res.incomingOwnershipCount.Load() != 0 {
		return queue
	}
	return append(queue, res)
}

func (c *Cache) decrementIncomingOwnershipLocked(ctx context.Context, res *sharedResult, queue []*sharedResult) ([]*sharedResult, error) {
	if c == nil || res == nil {
		return queue, nil
	}
	count := res.incomingOwnershipCount.Add(-1)
	c.traceRefReleased(ctx, res, count)
	if count < 0 {
		c.traceRefUnderflow(ctx, res, count)
		return queue, fmt.Errorf("incoming ownership underflow for result %d", res.id)
	}
	return c.enqueueCollectibleResultLocked(queue, res), nil
}

// collectUnownedResultsLocked removes each result of queue that nothing owns,
// and then each dependency that its removal leaves unowned, and returns what
// the removed results release, to run once egraphMu is released. As it
// finishes, it frees the classes that ended since the collector last ran
// (freeEndedEqClassesLocked): the ones its removals left with no use, and
// any other a union joined away or an operation made and never used.
// Requires egraphMu for writing.
func (c *Cache) collectUnownedResultsLocked(ctx context.Context, queue []*sharedResult) ([]OnReleaseFunc, error) {
	if c == nil {
		return nil, nil
	}

	var (
		rerr       error
		onReleases []OnReleaseFunc
	)

	for len(queue) > 0 {
		res := queue[len(queue)-1]
		queue = queue[:len(queue)-1]

		if _, found := c.resultsByID[res.id]; !found {
			continue
		}
		if res.incomingOwnershipCount.Load() != 0 {
			continue
		}

		for _, offer := range res.partOffersLocked() {
			more, err := c.retirePartOfferLocked(ctx, res, offer.held.Address)
			queue = append(queue, more...)
			rerr = errors.Join(rerr, err)
		}

		depIDs := make([]sharedResultID, 0, len(res.deps))
		for _, depID := range res.deps {
			depIDs = append(depIDs, depID)
		}

		c.removeResultFromEgraphLocked(ctx, res)
		if res.onRelease != nil {
			onReleases = append(onReleases, res.onRelease)
		}
		res.deps = nil
		c.dependencyEdges -= int64(len(res.depParents))
		res.depParents = nil

		for _, depID := range depIDs {
			c.forgetDependencyEdgeLocked(res.id, depID)
			depRes := c.resultsByID[depID]
			if depRes == nil {
				continue
			}
			c.traceDependencyRemoved(ctx, res.id, depID, "parent_collected")
			var err error
			queue, err = c.decrementIncomingOwnershipLocked(ctx, depRes, queue)
			rerr = errors.Join(rerr, err)
		}
	}
	c.freeEndedEqClassesLocked()
	if testCollected != nil {
		testCollected(c)
	}

	return onReleases, rerr
}

// testCollected, set only by tests, runs as each collection finishes, under
// its hold of egraphMu, once it has freed the classes that ended.
var testCollected func(*Cache)

func runOnReleaseFuncs(ctx context.Context, onReleases []OnReleaseFunc) error {
	var rerr error
	for _, onRelease := range onReleases {
		if onRelease == nil {
			continue
		}
		rerr = errors.Join(rerr, onRelease(ctx))
	}
	return rerr
}

func resultSnapshotLeaseID(resultID sharedResultID, role string, path ...PersistedRefPath) string {
	var scope PersistedRefPath
	if len(path) != 0 {
		scope = path[0]
	}
	canonical, err := canonicalPath(scope)
	if err != nil {
		panic(err)
	} // all callers validate the map first
	return resultSnapshotLeaseIDForKey(resultID, snapshotOwnerKey{Path: canonical, Role: role})
}
func resultSnapshotLeaseIDForKey(resultID sharedResultID, key snapshotOwnerKey) string {
	data, _ := json.Marshal([2]any{json.RawMessage(key.Path), key.Role})
	return fmt.Sprintf("dagql/result/%d/%s", resultID, url.PathEscape(string(data)))
}

func joinOnRelease(a, b OnReleaseFunc) OnReleaseFunc {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	default:
		return func(ctx context.Context) error {
			return errors.Join(a(ctx), b(ctx))
		}
	}
}

type snapshotOwnerKey struct {
	Path string
	Role string
}

func desiredSnapshotLinksForResult(ctx context.Context, res *sharedResult, forSync bool) ([]PersistedSnapshotRefLink, error) {
	if res == nil {
		return nil, nil
	}
	state := res.loadPayloadState()
	if state.hasValue && state.self != nil {
		return collectSnapshotOwnerLinks(ctx, state.self, res.loadResultCall(), forSync)
	}
	if state.snapshotLinkIntent != nil {
		return cloneSnapshotRefLinks(state.snapshotLinkIntent.Links), nil
	}
	return cloneSnapshotRefLinks(state.snapshotOwnerLinks), nil
}

func (c *Cache) resultSnapshotLeaseCleanup(res *sharedResult) OnReleaseFunc {
	if c == nil || c.snapshotManager == nil || res == nil {
		return nil
	}

	return func(ctx context.Context) error {
		if res.id == 0 {
			return nil
		}

		seen := make(map[snapshotOwnerKey]struct{})
		var rerr error
		for _, link := range res.loadSnapshotOwnerLinks() {
			if link.Borrowed {
				continue
			}
			key, err := snapshotLinkKey(link)
			if err != nil {
				rerr = errors.Join(rerr, err)
				continue
			}
			seen[key] = struct{}{}
		}
		res.payloadMu.RLock()
		if s := res.snapshots.Load(); s != nil {
			for _, key := range s.leaseCleanupRoles {
				seen[key] = struct{}{}
			}
		}
		res.payloadMu.RUnlock()
		for key := range seen {
			rerr = errors.Join(rerr, c.snapshotManager.RemoveLease(ctx, resultSnapshotLeaseIDForKey(res.id, key)))
		}

		return rerr
	}
}

func (c *Cache) syncResultSnapshotLeases(ctx context.Context, res *sharedResult) error {
	if c == nil || c.snapshotManager == nil || res == nil || res.id == 0 {
		return nil
	}

	// Serialize the read-diff-write per result: two interleaved syncs can
	// transiently store a link set missing a link the other just attached.
	// Concurrent per-group attempts make concurrent syncs routine, so the
	// case is removed rather than left to a later sync's repair.
	snapshots := res.snapshotState()
	wcprof.Lock(ctx, &snapshots.leaseSyncMu, "dagql.sharedResult.leaseSyncMu")
	defer snapshots.leaseSyncMu.Unlock()
	return c.syncResultSnapshotLeasesLocked(ctx, res)
}

// syncResultSnapshotLeasesLocked is syncResultSnapshotLeases with the result's
// leaseSyncMu held.
func (c *Cache) syncResultSnapshotLeasesLocked(ctx context.Context, res *sharedResult) error {
	links, err := desiredSnapshotLinksForResult(ctx, res, true)
	if err != nil {
		return err
	}
	c.markDependencyBorrowed(ctx, res, links)

	oldLinks := res.loadSnapshotOwnerLinks()

	oldByKey := make(map[snapshotOwnerKey]PersistedSnapshotRefLink, len(oldLinks))
	newByKey := make(map[snapshotOwnerKey]PersistedSnapshotRefLink, len(links))
	seenKeys := make(map[snapshotOwnerKey]PersistedSnapshotRefLink, len(links))

	// A borrowed link gets no lease of its own (PersistedSnapshotRefLink),
	// but is stored with the others: the result's record names every
	// snapshot it holds.
	for _, link := range oldLinks {
		key, err := snapshotLinkKey(link)
		if err != nil {
			return err
		}
		if !link.Borrowed {
			oldByKey[key] = link
		}
	}
	for _, link := range links {
		key, err := snapshotLinkKey(link)
		if err != nil {
			return err
		}
		if link.RefKey == "" {
			return fmt.Errorf("empty snapshot key")
		}
		if prev, found := seenKeys[key]; found {
			return fmt.Errorf(
				"sync result %d snapshot owner leases: conflicting desired links for %q: %q vs %q",
				res.id,
				key.Role,
				prev.RefKey,
				link.RefKey,
			)
		}
		seenKeys[key] = link
		if !link.Borrowed {
			newByKey[key] = link
		}
	}

	for key, oldLink := range oldByKey {
		newLink, ok := newByKey[key]
		if !ok || newLink.RefKey != oldLink.RefKey {
			if err := c.snapshotManager.RemoveLease(
				ctx,
				resultSnapshotLeaseIDForKey(res.id, key),
			); err != nil {
				return err
			}
		}
	}

	for key, newLink := range newByKey {
		oldLink, ok := oldByKey[key]
		if !ok || oldLink.RefKey != newLink.RefKey {
			res.payloadMu.Lock()
			res.snapshotState().addLeaseCleanupRoleLocked(key)
			res.payloadMu.Unlock()
			if err := c.snapshotManager.AttachLease(
				ctx,
				resultSnapshotLeaseIDForKey(res.id, key),
				newLink.RefKey,
			); err != nil {
				return err
			}
		}
	}

	newLinks := make([]PersistedSnapshotRefLink, 0, len(seenKeys))
	for _, link := range seenKeys {
		newLinks = append(newLinks, link)
	}
	res.storeSnapshotOwnerLinks(newLinks)

	return nil
}

// markDependencyBorrowed marks borrowed each link of res whose snapshot a
// result res depends on holds. A decode's lease sync gives res's dependencies
// as its load read them (graphReads.depsOf); otherwise they are read under
// the graph lock.
func (c *Cache) markDependencyBorrowed(ctx context.Context, res *sharedResult, links []PersistedSnapshotRefLink) {
	deps, read := graphReadsOf(ctx).depsOf(res)
	if !read {
		readHold := c.readLockGraphGathered(ctx, workDependency)
		deps = c.dependencyResultsLocked(res)
		readHold.Unlock()
	}
	markHeldBorrowed(links, deps)
}

// markHeldBorrowed marks borrowed each link whose snapshot one of deps holds,
// owned or borrowed, as a part copied from a dependency is: a dependency is
// kept while its dependents keep their values, so its hold keeps the snapshot.
func markHeldBorrowed(links []PersistedSnapshotRefLink, deps []*sharedResult) {
	for i := range links {
		refKey := links[i].RefKey
		if slices.ContainsFunc(deps, func(dep *sharedResult) bool { return dep.holdsSnapshot(refKey) }) {
			links[i].Borrowed = true
		}
	}
}

// holdsSnapshot reports whether res has an owner link to the snapshot.
func (res *sharedResult) holdsSnapshot(refKey string) bool {
	res.payloadMu.RLock()
	defer res.payloadMu.RUnlock()
	links, _ := res.snapshotLinksLocked()
	return slices.ContainsFunc(links, func(link PersistedSnapshotRefLink) bool { return link.RefKey == refKey })
}

// markImportedBorrowedLocked marks the restored links that the owner lease
// sync would borrow, so that a restart holds the leases the running engine
// held. Borrowed is not saved, so the mark moves no payload revision. Requires
// egraphMu for writing.
func (c *Cache) markImportedBorrowedLocked() {
	for _, res := range c.resultsByID {
		links := res.loadSnapshotOwnerLinks()
		if len(links) == 0 || len(res.deps) == 0 {
			continue
		}
		markHeldBorrowed(links, c.dependencyResultsLocked(res))
		res.payloadMu.Lock()
		res.snapshotState().ownerLinks = links
		res.payloadMu.Unlock()
	}
}

// borrowedSnapshotKeys returns the keys of res's owner links that are marked
// borrowed, or nil when none is.
func (res *sharedResult) borrowedSnapshotKeys() (map[snapshotOwnerKey]bool, error) {
	var borrowed map[snapshotOwnerKey]bool
	for _, link := range res.loadSnapshotOwnerLinks() {
		if !link.Borrowed {
			continue
		}
		key, err := snapshotLinkKey(link)
		if err != nil {
			return nil, err
		}
		if borrowed == nil {
			borrowed = map[snapshotOwnerKey]bool{}
		}
		borrowed[key] = true
	}
	return borrowed, nil
}

// dependencyResultsLocked returns the results res depends on that are still
// in the cache. Requires egraphMu.
func (c *Cache) dependencyResultsLocked(res *sharedResult) []*sharedResult {
	deps := make([]*sharedResult, 0, len(res.deps))
	for _, id := range res.deps {
		if dep := c.resultsByID[id]; dep != nil {
			deps = append(deps, dep)
		}
	}
	return deps
}

func (c *Cache) SyncResultSnapshotOwnerLeases(ctx context.Context, res AnyResult) (rerr error) {
	if c == nil || res == nil {
		return nil
	}
	op, err := c.beginContextOperation(ctx)
	if err != nil {
		return fmt.Errorf("sync result snapshot owner leases: %w", err)
	}
	defer op.finish(false)

	shared := res.cacheSharedResult()
	if shared == nil || shared.id == 0 {
		return nil
	}
	return c.syncResultSnapshotLeases(ctx, shared)
}

func prepareCacheDBs(ctx context.Context, dbPath string, blobBacked bool) (*sql.DB, *persistdb.Queries, error) {
	// for now, it's okay if an engine loses its cache after a catastrophic
	// crash (it's just a cache afterall), we'll take the better performance.
	// A blob-backed cache's store is the Cloud's pool, which an operating
	// system crash or a power loss must not corrupt: in WAL mode, NORMAL
	// keeps the database whole, and syncs at checkpoints, not at every
	// commit.
	synchronous := "synchronous=OFF"
	if blobBacked {
		synchronous = "synchronous=NORMAL"
	}
	connURL := &url.URL{
		Scheme: "file",
		Path:   dbPath,
		RawQuery: url.Values{
			"_pragma": []string{ // ref: https://www.sqlite.org/pragma.html
				// WAL mode for better concurrency behavior and performance
				"journal_mode=WAL",

				// wait up to 10s when there are concurrent writers
				"busy_timeout=10000",

				// OFF for an engine, NORMAL for a blob-backed cache (above)
				synchronous,

				// other pragmas to possible worth consideration someday:
				// cache_size
				// threads
				// optimize
			},
			"_txlock": []string{"immediate"}, // use BEGIN IMMEDIATE for transactions
		}.Encode(),
	}
	db, err := sql.Open("sqlite", connURL.String())
	if err != nil {
		return nil, nil, fmt.Errorf("open %s: %w", connURL, err)
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, nil, fmt.Errorf("ping %s: %w", connURL, err)
	}
	if _, err := db.Exec(persistdb.Schema); err != nil {
		db.Close()
		return nil, nil, fmt.Errorf("migrate persistence schema: %w", err)
	}
	persistDB, err := persistdb.Prepare(ctx, db)
	if err != nil {
		db.Close()
		return nil, nil, fmt.Errorf("prepare persistence queries: %w", err)
	}

	return db, persistDB, nil
}

func closeCacheDBs(db *sql.DB, persistDB *persistdb.Queries) error {
	var err error
	if persistDB != nil {
		err = errors.Join(err, persistDB.Close())
	}
	if db != nil {
		err = errors.Join(err, db.Close())
	}
	return err
}

// RemoveCachePersistenceStore deletes the cache's persistence database. It
// returns the identity the database had, if it could be read, so the caller
// can name the cache it wiped.
func RemoveCachePersistenceStore(ctx context.Context, dbPath string) (wipedCacheID string, _ error) {
	if _, err := os.Stat(dbPath); err == nil {
		if db, q, err := prepareCacheDBs(ctx, dbPath, false); err == nil {
			if id, found, err := q.SelectMetaValue(ctx, persistdb.MetaKeyCacheID); err == nil && found {
				wipedCacheID = id
			}
			_ = closeCacheDBs(db, q)
		}
	}
	return wipedCacheID, wipeSQLiteFiles(dbPath)
}

func wipeSQLiteFiles(dbPath string) error {
	removeIfExists := func(path string) error {
		err := os.Remove(path)
		if err == nil || errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := removeIfExists(dbPath); err != nil {
		return err
	}
	if err := removeIfExists(dbPath + "-wal"); err != nil {
		return err
	}
	if err := removeIfExists(dbPath + "-shm"); err != nil {
		return err
	}
	return nil
}

// Names of the cache's locks in profiles' lock waits.
const (
	egraphLockIdent        = "dagql.egraph"
	sessionsLockIdent      = "dagql.sessions"
	callsMuIdent           = "dagql.calls"
	resultDecodeLockIdent  = "dagql.result.decode"
	resultPayloadLockIdent = "dagql.result.payload"
)

// nameLocks gives the cache's locks the names their holds are recorded under
// (wcprof.RWMutex.Name). A cache calls it as it is made, before any other
// goroutine has the lock.
func (c *Cache) nameLocks() {
	c.egraphMu.Name(egraphLockIdent)
}

// lockGraphAs takes the graph lock for writing as a profile step of its
// own, name, for a caller whose context may carry no op of its own, such as
// a pass the engine starts by itself: a wait behind the hold names the step,
// and the step's op spans the wait and the hold. unlockGraphAs releases the
// lock and ends the step. When nothing records, the step is empty and costs
// a nil check. Its callers are the engine's own passes: it holds the lock as
// upkeep.
func (c *Cache) lockGraphAs(ctx context.Context, name string) Step {
	ctx, step := BeginStep(ctx, name)
	c.lockGraphFor(ctx, workUpkeep)
	return step
}

// unlockGraphAs releases the graph lock lockGraphAs took as step, and ends
// the step.
func (c *Cache) unlockGraphAs(step Step) {
	c.egraphMu.Unlock()
	step.End(nil)
}

// readLockGraphAs takes the graph lock for reading as a profile step of its
// own, name, for a reader that may hold it long, such as a walk of the
// graph: a writer that waits behind readers names only the readers, and the
// step's op spans this reader's wait and hold, which a recording's analysis
// lines up with that writer's wait. Its hold is of the work ctx names, or
// otherwise (readGraph). runlockGraphAs releases the lock and ends the step.
// When nothing records, the step is empty and costs a nil check.
func (c *Cache) readLockGraphAs(ctx context.Context, name string, otherwise cacheWork) graphReadStep {
	ctx, step := BeginStep(ctx, name)
	return graphReadStep{step: step, read: c.readGraph(ctx, otherwise)}
}

// graphReadStep is a hold of the graph lock for reading as a profile step
// of its own (readLockGraphAs).
type graphReadStep struct {
	step Step
	read wcprof.ReadHold
}

// runlockGraphAs releases the graph lock readLockGraphAs took as step, and
// ends the step.
func (c *Cache) runlockGraphAs(step *graphReadStep) {
	step.read.Unlock()
	step.step.End(nil)
}

type Cache struct {
	testTransferCopied func(uint64)
	// testCopyLate, when set, runs once an export has copied a held row's
	// record after its chains opened, before checking it (copyLate). True
	// leaves the row unread, as though it held no snapshot a chain walked.
	testCopyLate             func(*sharedResult) bool
	testTransferPlanPrepared func(int) error
	testBeforeTransferCommit func()

	// testFirstUseInstall, nil but in tests, runs as a first use has
	// prepared a record's payload and is about to take the entry's payload
	// lock to install it (prepareMerged).
	testFirstUseInstall     func(*sharedResult)
	testAfterTransferCommit func()
	testPartRouted          func(uint64)
	testOwnerWalked         func(uint64)

	// testWarmStarted, nil but in tests, runs as a merge's commit starts
	// timing its warming (CommitValueMerge, MergeReply.Warm).
	testWarmStarted func()

	// partsWithoutSource counts the parts read with no source.
	partsWithoutSource partsWithoutSource
	// recordRerunsNoOffers counts the entries logged as run again for
	// want of any part offer (logRecordRunForWantOfOffers).
	recordRerunsNoOffers atomic.Uint64
	// firstUseStats are what first uses prepared of the records merges left
	// unprepared (FirstUse). Guarded by firstUseMu.
	firstUseMu    sync.Mutex
	firstUseStats FirstUseStats
	firstUsePaths [numCacheWork]FirstUsePath
	// firstUseRoutes are what each route merged and what first uses made
	// of it (FirstUseStats.Routes). Guarded by firstUseMu.
	firstUseRoutes [numMergeRoutes]FirstUseRoute
	// lookupWaits counts the lookups' waits for the graph lock, and landing
	// the sets of the Cloud's records landing now (LookupLockWaits,
	// Landing).
	lookupWaits lookupLockWaits
	landing     atomic.Int32

	// testBetweenLateMissHolds, nil but in tests, runs between
	// LateRemoteMisses's hold of the graph lock and its last hold of the
	// lookups' lock.
	testBetweenLateMissHolds func()
	// testCaptureWriteLock, nil but in tests, runs as holding rows for a
	// capture, or letting them go, is about to take egraphMu for writing.
	// capturePieceSize, when set, is how many rows holdRowsForCapture takes
	// in one hold (capturePieceRows otherwise).
	testCaptureWriteLock func()
	capturePieceSize     int
	// testWarmHeld and testWarmCaptured, nil but in tests, run as a merge's
	// warming has held its targets, before it captures them, and once it
	// has, before it lets them go (warmMergeTargetParts).
	testWarmHeld, testWarmCaptured func()

	// readPieceSize, when set, is how many steps a read in pieces takes in
	// one hold of egraphMu (readPieceSteps otherwise), and
	// testReadPieceYielded runs between two of its holds, with none held.
	readPieceSize        int
	testReadPieceYielded func()
	// testBatchAnswered runs after each answer of a batch read
	// (AvailableParts, RemoteHoldingInfos, EntriesHeld, EntriesFacts) or
	// each part of a start batch (StartPartUploads), with
	// egraphMu held for reading, i the answer's index; testBatchGaveWay runs
	// as a batch read lets egraphMu go between two answers, with none held.
	testBatchAnswered func(i int)
	testBatchGaveWay  func()
	// testPersistRead, nil but in tests, runs for each entry a save reads
	// while it holds egraphMu for reading, with egraphMu held.
	// testPersistWalked runs once a save's walk has read every unit, with
	// egraphMu let go, before the save reads again what writers noted.
	testPersistRead   func()
	testPersistWalked func()

	// testRecordPayloadPreparing runs as a merge starts preparing the
	// record of an ordinal with its payload; an error refuses that record.
	testRecordPayloadPreparing func(uint64) error

	// testRelocatedUnderLock runs when a merge's commit relocates a record
	// under egraphMu, with the record's ordinal.
	testRelocatedUnderLock func(uint64)
	// testNoPrerelocation, when set, keeps a merge from relocating its
	// records before its commit takes egraphMu.
	testNoPrerelocation bool
	// testMergesInstallWhole, when set, has a blob-backed cache's merge
	// install each record whole, as it installs a record its commit
	// relocates under egraphMu, though its preparation made the record's
	// body (preparedBody): a test of the readers of a record held whole.
	testMergesInstallWhole bool
	// testNoUnchangedRows, when set, has a merge teach every kept record of
	// the Cloud's again, as one whose entry never merged it would be
	// (unchangedCloudRowLocked): a test compares the two.
	testNoUnchangedRows bool
	// testKeepEveryKnownRow, when set, has a content export carry every
	// known row of its closure, as it did before it left out the ones
	// nothing in its bundle stands on (keepNeededRows), so a test can merge
	// both and compare them.
	testKeepEveryKnownRow bool
	// testKeepRecordCopies, when set, keeps a prepared merge holding what
	// only its preparation reads: the copies of its bundle's records, its
	// records' frames bound to its private cache (dropRecordCopies), and its
	// early decision.
	testKeepRecordCopies bool
	// testPrivateMergeCache runs once a merge's preparation has built the
	// private cache it derives identities in (privateMergeCache), with it.
	testPrivateMergeCache func(*Cache)
	// testPrerelocated runs once a merge has relocated its records before
	// its commit, with the numbers each relocation used, by ordinal and
	// provisional number, which it may change.
	testPrerelocated func(map[uint64]map[uint64]sharedResultID)
	// testMergeReplyPartsDecoding runs as a merge's reply decodes its
	// values' part addresses from their keys.
	testMergeReplyPartsDecoding func()

	// testPartInstalled runs as a part install's last act, after it has
	// released every lock.
	testPartInstalled func()

	// testStoredSizeMeasure runs before StoredSizes measures each value,
	// testStoredSizesHold after each hold of egraphMu it takes, with the
	// hold's length, and testStoredTransferNormalized after a build
	// normalizes a record and before it keeps it.
	testStoredSizeMeasure        func()
	testStoredSizesHold          func(time.Duration)
	testStoredTransferNormalized func()
	// testStoredSizesAloneMarks runs as StoredSizesAlone marks the roots
	// that reach an entry and what it reaches.
	testStoredSizesAloneMarks func()
	// clock, nil unless WithClock sets it, is the clock the cache judges
	// expiry by (time.Now when nil), wherever it decides one. Set once, as
	// the cache is made.
	clock func() time.Time
	// testCallTermsBuilt runs each time an entry's kept calls are grouped
	// by term (keptCallTermsLocked).
	testCallTermsBuilt func()
	// testCallTermKeyed runs each time a kept call's term key is taken
	// (keptCallTermKeyLocked). Tests only.
	testCallTermKeyed func()
	// testDonorClassRead runs each time a class's entries are read for a
	// part's donors (storedPartDonorLocked). Tests only.
	testDonorClassRead func()
	// testRepairWholeClass, when set, has a union keep the class of higher
	// rank and its repair walk every term of the class that survives, as
	// before a union kept the class more terms take as an input and its
	// repair walked only the terms it moved (mergeEqClassesLocked), so a
	// test can compare the two.
	testRepairWholeClass bool
	// testFreeEndedEqClasses, when set, frees the classes that ended in
	// place of freeEndedEqClassesLocked, so that a test can compare it with
	// another way of freeing them.
	testFreeEndedEqClasses func()
	// testStoredBodies runs after the body worker installs a batch, with the
	// number of entries it read.
	testStoredBodies func(int)
	// testTaughtContent runs after the body worker gives a batch of entries'
	// frames the content digests their spans taught (applyTaughtContent),
	// with the number of frames it rewrote.
	testTaughtContent func(int)
	// testTaughtContentGiven runs after the body worker gives one entry's
	// frame its waiting taught digests, before it records that, holding no
	// lock.
	testTaughtContentGiven func()
	// restoredTaught are the entries a restore gave taught content digests
	// their saved frame hadn't taken, until the body worker starts.
	restoredTaught []*sharedResult
	// testRecipeFromBody runs when a recipe is read from a stored body's
	// kept digest, for an entry without a decoded frame
	// (recipeDigestForCachedResult). Only a blob-backed cache's entries, and
	// a merge's held rows standing in for them, have such bodies: an
	// engine's test sets it to check it never runs there. A merge's private
	// cache takes its cache's.
	testRecipeFromBody func()

	// storedBodies is a blob-backed cache's body worker, which compresses
	// the records merges store (cache_stored_body.go).
	storedBodies *storedBodyWorker

	// storedSizeEncodes counts StoredSizes' first measurements of values.
	storedSizeEncodes atomic.Uint64

	// storedBundleBuilds counts StoredBundle's builds (StoredBundleBuilds),
	// and storedBundlesBuiltAgain those built again in one hold
	// (StoredBundlesBuiltAgain).
	storedBundleBuilds      atomic.Uint64
	storedBundlesBuiltAgain atomic.Uint64

	// taughtContentQueued counts the entries queued for a frame rewrite
	// because a span taught a content digest their frame lacked,
	// taughtContentRewrites the frames rewritten, taughtContentCarried the
	// taught digests found already on the frame, taughtContentNanos the
	// time the rewrites took (applyTaughtContent), and
	// taughtContentBundlesWaiting the bundle builds that found an entry not
	// yet recorded as taking all its taught digests, taughtContentDropped
	// the entries whose taught digests a drop took (dropValueLocked), and
	// taughtContentRefilled those of them a record filled again
	// (TaughtContentStats).
	taughtContentQueued         atomic.Uint64
	taughtContentRewrites       atomic.Uint64
	taughtContentCarried        atomic.Uint64
	taughtContentNanos          atomic.Int64
	taughtContentBundlesWaiting atomic.Uint64
	taughtContentDropped        atomic.Uint64
	taughtContentRefilled       atomic.Uint64

	offerOwners      map[offerOwnerID]*offerOwner
	nextOfferOwnerID offerOwnerID
	// callsMu protects in-flight call bookkeeping and arbitrary in-memory call maps.
	callsMu sync.Mutex
	// sessionMu protects per-session tracked cache-backed results, arbitrary
	// values, resources, and telemetry maps. Hot operation admission uses the
	// per-session atomic lifecycle records below instead of this global mutex.
	sessionMu sync.Mutex
	// egraphMu protects all e-graph state and indexes. A call's own paths
	// take it with wcprof.ReadLock and WriteLock, so a profile shows the time
	// they wait for it (egraphLockIdent).
	egraphMu wcprof.RWMutex
	// graphSlack counts the keys deleted from the graph's plain maps since each
	// was made (cache_graph_rebuild.go), and testGraphMapRebuilt, in tests, runs
	// after a rebuild's hold of egraphMu for one map ends. Guarded by egraphMu.
	graphSlack          graphMapSlack
	testGraphMapRebuilt func(name string)
	// graphMapsList is graphMaps, made once (graphMapList).
	graphMapsOnce sync.Once
	graphMapsList []graphMap

	// engineInstanceID names the engine instance that owns the cache, for the
	// debug snapshot. bootRestoredResults counts the entries the boot restore
	// installed that are not type definitions, persistedResults the
	// entries the store holds after the last successful persistence,
	// persistedWritten how many of them it wrote, persistSnapshotHeld the
	// longest its read of the store held egraphMu for reading in one hold,
	// and persistWalk how that read went. persistNotes are what writers
	// changed while a save read the store. They are guarded by egraphMu.
	engineInstanceID    string
	bootRestoredResults int
	persistedResults    int
	persistedWritten    int
	persistSnapshotHeld time.Duration
	persistWalk         persistWalk
	persistNotes        persistNotes
	// blobBacked marks a cache that keeps parts in a blob store: only it
	// accepts SetStoredPart (WithBlobStore).
	blobBacked bool
	// storedLayers holds each distinct layer of the chains of the parts the
	// cache holds once: a blob-backed cache's stored parts', an engine's
	// offered parts'.
	storedLayers *storedLayers
	// pool is a blob-backed cache's pool, kept as the cache changes, as
	// its prunes' two stages measure it (cache_pool_measure.go). Guarded by
	// egraphMu.
	pool poolMeasure
	// entriesByRecipe maps each recipe digest to its entry. remoteCaches
	// keeps each held engine cache's own indexes, the entry of each of its
	// holdings among them. All guarded by egraphMu. See
	// cache_remote_entries.go.
	entriesByRecipe map[digest.Digest]sharedResultID
	remoteCaches    map[CacheID]*remoteCacheState
	// changes are the holdings and entries changed since the last write
	// handed them back, on a blob-backed cache only: nil on any other
	// (cache_change_marks.go). Guarded by egraphMu.
	changes *changeMarks
	// changeHook, if set, is called with each change the writes hand back, as
	// it is taken (WithChangeHook).
	changeHook func(RemoteChange)
	// unheldCandidates are the numbers the writes since the last hand-back
	// left named by no holding (RemoteChange.UnheldCandidates), handed back
	// with the marks. Guarded by egraphMu.
	unheldCandidates []HolderKey
	// uploads counts, on a blob-backed cache, the uploads of parts its
	// reader marks in progress, by entry and part address key
	// (StartPartUploads, EndPartUploads). Memory only, as the reader's own
	// claims are. Guarded by uploadsMu, not egraphMu: AvailablePart reads a
	// count under its hold of egraphMu for reading, and the reader names
	// what a count changed itself (ClassChange, EndPartUploads). uploadsMu
	// is a leaf: taken alone, under egraphMu in either mode, or under a lock
	// of the reader's own, and nothing is taken while it is held.
	uploadsMu sync.Mutex
	uploads   map[sharedResultID]map[string]int
	// writes counts, on a blob-backed cache, the changes to what stored
	// bundles carry (stampEntryLocked): each entry keeps the count of the
	// last one (sharedResult.changedAt), and a stored bundle the count it was
	// built at (StoredBundleResult.Position). A save keeps the count and each
	// entry's stamp, and an open takes them back (persistdb.MetaKeyBundleWrites),
	// so a bundle's position taken before a restart compares after it.
	// restoredWrites is the count the open took back (RestoredPosition):
	// after a crash it is the last save's, which a bundle built since can be
	// above, while writes moves on from it as soon as the cache runs.
	// Guarded by egraphMu.
	writes         uint64
	restoredWrites uint64

	closing                atomic.Bool
	activeGlobalOperations atomic.Int64
	operationWaitMu        sync.Mutex
	operationWaitCh        chan struct{}

	// runTelemetry copies what a run emits to the calls of other sessions that
	// wait on it (RunTelemetry). Nil when nothing does.
	runTelemetry RunTelemetry

	// owedPartReport receives the complete parts entries' spans left out; see
	// WithOwedPartReport. Set at construction.
	owedPartReport func([]OwedPart)
	// partReads reports the parts of entries work reads; see
	// WithPartReadReport. Nil unless set at construction.
	partReads *partReadLog
	// owedParts are the entries whose span reported only their settled
	// parts, each owing a report of its complete parts; see owedPartReports.
	owedParts owedPartReports
	// busyEnds are the watches of the ends of what keeps rows busy; see
	// WatchBusyEnds.
	busyEnds busyEnds
	// testOwedPartsRead, when set, runs after a pass of owed reports has read
	// an entry's parts, before the pass ends.
	testOwedPartsRead func(*sharedResult)

	// sessionLifecycles retains one small atomic record per session for the
	// engine lifetime. The packed release bit and operation count make admission
	// linearizable without global lock traffic.
	sessionLifecycles sync.Map

	releaseCleanupErrMu sync.Mutex
	releaseCleanupErr   error

	// checkpointMu serializes Checkpoint's saves.
	checkpointMu sync.Mutex
	// followers is how many followers are attached (AttachFollower): while
	// any is, a save writes the save log. It changes under checkpointMu.
	followers atomic.Int32
	// saveLogReset says the next save deletes the save log before it writes
	// its own, if a follower is attached: one has attached since the last
	// save, or the last has detached. It changes under checkpointMu, and a
	// save clears it once it commits (applyPersistStateSnapshot).
	saveLogReset bool
	// hasStore says the cache has a persistence database. It is set when the
	// cache opens it, and never changes.
	hasStore bool
	// follower says the cache is a copy of a store another process writes
	// (OpenFollowerCache): it never writes the store, and a close of it
	// discards it. followedSeq is the number of the save its copy holds.
	follower    bool
	followedSeq atomic.Int64
	// dbPath is where a follower's store is, for the open it makes when it
	// takes the store over (TakeOver).
	dbPath string
	// persistKept is what the persistence database holds, as the last
	// committed save wrote it or the open read it, and persistSeed the seed
	// of its fingerprints, made when the cache opens: a save writes only
	// what differs from it (persistKept). Only the saver uses them, under
	// checkpointMu or in Close after quiescence.
	persistKept persistKept
	persistSeed maphash.Seed
	// testPersistPrints are, in tests that note always, what the last save
	// read (persistPrints). Only the saver uses them.
	testPersistPrints *persistPrints

	persistenceResetReason CachePersistenceResetReason
	// identity names the cache's persistence database across the engine
	// processes that open it, and openedExisting reports that this open found
	// the database's identity already there. wipedCacheID is the identity of a
	// database this open wiped. Set by NewCache.
	identity       CacheIdentity
	openedExisting bool
	wipedCacheID   string

	// calls that are in progress, keyed by a combination of the call key and the concurrency key
	// two calls with the same call+concurrency key will be "single-flighted" (only one will actually run)
	ongoingCalls map[callConcurrencyKeys]*ongoingCall

	// sharedRunsByRecipe and sharedRunsBySelf index the runs that take callers
	// of other sessions (indexSharedRunLocked), by the recipe digest and by the
	// self digest of their call, under callsMu. A recipe digest names one run,
	// and a self digest, which is the call's field and arguments without the
	// results it takes as inputs, the runs of all the receivers and inputs it is
	// called on, oldest first. A run is in them while it takes joins, and leaves
	// them when it ends or fails (retireOngoingCallLocked).
	sharedRunsByRecipe map[digest.Digest]*ongoingCall
	sharedRunsBySelf   map[digest.Digest][]*ongoingCall

	// sharedJoins, sharedReleases and sharedReleaseWait count the calls that
	// joined another session's run, those of them that had to run their call
	// themselves by reason, and how long those had waited (SharedCallStats).
	sharedJoins       atomic.Uint64
	sharedReleaseMu   sync.Mutex
	sharedReleases    map[string]uint64
	sharedReleaseWait time.Duration

	// sharedCycleRefusals counts the calls of other sessions that were refused a
	// join because it would have closed a cycle between runs
	// (checkJoinCycleLocked), and waitSeq orders the joins under callsMu.
	sharedCycleRefusals atomic.Uint64
	waitSeq             uint64

	//
	// indexes for eq classes, which are disjoint sets of digests considered equivalent and interchangeable
	//

	// freeEqClassIDs are the numbers of the classes freed, which new classes
	// take before a new number. A slot whose parent is 0 is free.
	freeEqClassIDs []eqClassID
	// endedEqClasses are the classes that may have ended since the collector
	// last freed them: made, joined into another, or left with no use
	// (freeEndedEqClassesLocked).
	endedEqClasses []eqClassID

	// map of eqClassID -> all digests in that class
	eqClassToDigests map[eqClassID]*idSet[string]

	// map of eqClassID -> all labeled extra digests known to belong to that class
	eqClassExtraDigests map[eqClassID][]call.ExtraDigest

	// map of digest -> eqClassID for the class that digest is in, if any
	// due to the sets being disjoint, a digest is enforced to only be in one
	// set at a time (any overlap results in union of the sets)
	egraphDigestToClass map[string]eqClassID

	// callInputEntries are, for each digest that is an input of a call kept
	// on an entry (entryCalls), those entries, each with how many
	// of its calls name it: a change to the digest's class changes the term
	// their calls derive, and so their kept grouping and index
	// (forgetCallTermsLocked).
	callInputEntries map[string]map[sharedResultID]int

	// keptReadPlans, keptReads and keptReadBytes are, on the Cloud, what it
	// keeps of the read records its engines sent (cache_kept_reads.go): the
	// plans they read by, once each, the records of the calls that made each
	// entry, and what all of them hold. The records of a call that returned an
	// entry are on its kept call. An engine keeps none of it (reads). Guarded
	// by egraphMu.
	keptReadPlans map[digest.Digest]*internedReadPlan
	keptReads     map[sharedResultID][]*keptRead
	keptReadBytes int64

	// the parent of the given eqClassID, slice is index by eqClassID so it's
	// conceptually a map of eqClassID->parent eqClassID
	egraphParents []eqClassID

	// the rank of the given eqClassID, slice is index by eqClassID so it's
	// conceptually a map of eqClassID->rank
	egraphRanks []uint8

	// egraphUses counts, at each root, the uses of its class by live terms
	// and entries, indexed like egraphParents; liveEqClasses counts the
	// roots with any (cache_eqclass_uses.go).
	egraphUses    []uint32
	liveEqClasses int

	//
	// indexes for terms
	//

	nextEgraphTermID egraphTermID
	// egraphUnions counts the unions of two classes, so that a write can
	// tell whether it taught an entry anything (identityMarkLocked).
	egraphUnions uint64
	// egraphRepairWalks counts the terms the repairs after unions have
	// walked (mergeEqClassesLocked).
	egraphRepairWalks uint64

	// term ID -> term
	egraphTerms map[egraphTermID]*egraphTerm

	// term digest -> all terms with that digest
	egraphTermsByTermDigest idSetIndex[string, egraphTermID]

	//
	// indexes for results
	//

	// nextSharedResultID is the next entry number to give out
	// (takeResultIDs): numbers are unique for the cache's life, and never 0.
	// It moves on atomically, so that a merge's preparation reserves its
	// records' numbers without the graph lock (prepareValueMerge): a writer
	// waits for every reader in progress, and every new reader waits behind
	// it. Every other use holds egraphMu for what it does beside it.
	nextSharedResultID atomic.Uint64

	// result id -> result
	resultsByID map[sharedResultID]*sharedResult
	// resultPayloadBytes is the sum of payloadBytes over resultsByID. Change
	// resultsByID only through putResultLocked and deleteResultLocked so the
	// two stay in step. It is atomic so that a registered result's size can
	// change under egraphMu held for reading (setResultPayloadBytesLocked):
	// registration changes only under egraphMu held for writing.
	resultPayloadBytes atomic.Int64
	// resultFrameBytes is the bytes of the frames that a result of resultsByID
	// holds, each once however many hold it (ResultCall.holders): it changes
	// by a frame's bytes when the frame gets its first holder and when it
	// loses its last. A cache that doesn't count frames (countsFrames) keeps it
	// at 0.
	resultFrameBytes atomic.Int64
	// chargeMu guards every change to an entry's charge (sharedResult.charged),
	// to the total of the charges and to what the last full pass found (state):
	// the join, replacement and removal of an entry, a reset, the charging of an
	// entry and a reading. It is a leaf: taken after egraphMu, held for reading
	// or writing, and nothing else is taken under it.
	chargeMu sync.Mutex
	state    stateLedger
	// chargeSnapMu lets one metadata prune snapshot at a time charge the entries
	// it visits. Such a snapshot holds egraphMu for reading, so two can overlap,
	// and each reads what the other has charged. It is taken before egraphMu.
	// A pass that holds egraphMu for writing needs no other lock to charge.
	chargeSnapMu sync.Mutex
	// snapshotChargeStep, when set, runs in a metadata prune's snapshot after it
	// charges an entry, with the entry and how many it has charged, and may
	// return an error that ends the snapshot. Tests set it to stop or hold a
	// snapshot where they want.
	snapshotChargeStep func(res *sharedResult, visited int) error
	// pruneBeforeSnapshot, when set, runs in a metadata prune between its first
	// reading of the estimate and its snapshot, where the graph lock is
	// released. Tests set it to change the cache there.
	pruneBeforeSnapshot func()
	// dependencyEdges is the number of dependency edges of the results of
	// resultsByID, as the lists of parents of the results hold them
	// (depParents): it changes where a result's edge to a dependency is made
	// (rememberDependencyEdgeLocked) and forgotten (forgetDependencyEdgeLocked),
	// and when a result leaves the cache with parents still listed. It changes
	// under egraphMu held for writing.
	dependencyEdges int64
	// externalBytes reports the memory the engine holds for the snapshots the
	// results own (WithExternalBytes), or is nil.
	externalBytes func() int64
	// countsFrames is whether the cache counts its results' frames in its
	// estimate: an engine's does. A blob-backed cache measures its pool
	// instead, and the private cache a merge prepares in holds frames it
	// shares with the cache the merge lands them in.
	countsFrames bool

	// map of eq class -> all terms that have it as an input, needed during repair to
	// figure out all the terms that need repair after eq class union
	inputEqClassToTerms idSetIndex[eqClassID, egraphTermID]

	// reads is what the calls of module functions read, which answers a call
	// again at another commit (cache_reads.go). Its terms are not terms of the
	// e-graph, though they use its classes.
	reads readIndex

	// reverse index from canonical output eq class to all terms whose outputs are
	// currently represented by that class
	outputEqClassToTerms idSetIndex[eqClassID, egraphTermID]

	// reverse index from materialized result to all output eq classes it is
	// currently associated with
	resultOutputEqClasses idSetIndex[sharedResultID, eqClassID]

	// inverse of resultOutputEqClasses, keyed by canonical output eq-class root
	outputEqClassResults idSetIndex[eqClassID, sharedResultID]

	// explicit result<->term associations. These are distinct from output eq
	// class membership: multiple results can share an output eq class, but
	// cache lookup for a matched term should first prefer results that were
	// actually observed for that term before falling back to equivalent outputs.
	// termResults holds each term's results and resultTerms each result's terms;
	// nearly every term has one result and every result one term.
	termResults idSetIndex[egraphTermID, sharedResultID]
	resultTerms idSetIndex[sharedResultID, egraphTermID]

	// Reverse index from any known result-associated digest to materialized results.
	// This includes request recipe+extra digests and result recipe+extra digests.
	egraphResultsByDigest digestPostings
	// Exact reverse postings recorded for ordinary runtime results. Imported
	// class-wide postings are deliberately omitted and marked broad instead.
	resultIndexedDigests  map[sharedResultID][]string
	broadlyIndexedResults map[sharedResultID]struct{}
	restoredDigestGroups  map[sharedResultID][]*importedPostingGroup

	// Explicit retained-root edges for persisted results.
	persistedEdgesByResult map[sharedResultID]persistedEdge

	// per-term input provenance indicates whether each input slot was
	// result-backed or digest-only when the term was observed
	termInputProvenance map[egraphTermID][]egraphInputProvenanceKind

	// in-progress and completed opaque in-memory calls, keyed by call key
	ongoingArbitraryCalls   map[string]*sharedArbitraryResult
	completedArbitraryCalls map[string]*sharedArbitraryResult
	// nextArbitraryResultID allocates engine-lifetime-unique identities for
	// arbitrary entries; guarded by callsMu.
	nextArbitraryResultID uint64

	sessionResultIDsBySession         map[string]map[sharedResultID]struct{}
	sessionArbitraryCallKeysBySession map[string]map[string]struct{}
	sessionLazySpansBySession         map[string]map[sharedResultID]trace.SpanContext
	// sessionLazySpansProvisional marks the sessionLazySpansBySession entries
	// captured under a span that is not the call's own, which a capture
	// under a call's own span replaces (captureSessionLazySpanContext).
	sessionLazySpansProvisional map[string]map[sharedResultID]struct{}
	// sessionResultInstallSpans records which API spans returned/own which
	// results in a session. Lazy resume spans cause-link the install spans of
	// the result being evaluated so dagui can resolve pending state and mark
	// owners caused-failed. Direct installs are recorded per result (owned
	// dependency edges copy the owning span onto the dep at attach time);
	// module API call returns are recorded once on the returned result with
	// ownsClosure set, and lookups resolve closure ownership on demand by
	// walking dep edges upward via depParents.
	sessionResultInstallSpans map[string]map[sharedResultID]*sessionResultInstalls
	// sessionLazyAnchors holds, per session and result, the evaluation that
	// carries the result's cause links; see beginOTelLazyOp.
	sessionLazyAnchors           map[string]map[sharedResultID]sessionLazyAnchor
	sessionResourcesBySession    map[string]map[SessionResourceHandle]*sessionResourceBindings
	sessionHandlesBySession      map[string]*set.TreeSet[SessionResourceHandle]
	sessionVolatileVarsBySession map[string]map[string]string

	sqlDB *sql.DB
	// persistent normalized cache store (disk persistence/import).
	pdb *persistdb.Queries

	traceBootID     string
	traceSeq        uint64
	traceImportRuns uint64

	snapshotManager   bkcache.SnapshotManager
	partContentSource *PartContentSource
	// imageEntriesCause, once set, is why some of the engine image's entries
	// aren't in the cache (SetImageEntriesCause).
	imageEntriesCause atomic.Pointer[string]
	snapshotGC        func(context.Context) error

	// partPrefetcher, started on the first planned offer, prefetches the
	// parts the service planned; partPrefetchMu orders its start and its
	// close. partPrefetchConfig, when set before the first planned offer,
	// replaces its bounds, for tests; partPrefetchRoom is
	// WithPartPrefetchRoom's check.
	partPrefetcher     atomic.Pointer[partPrefetcher]
	partPrefetchMu     sync.Mutex
	partPrefetchConfig *partPrefetchConfig
	partPrefetchRoom   func(need int64) bool
	// partDemandBytes is the bytes installs downloaded themselves over the
	// cache's life, whether or not parts are prefetched.
	partDemandBytes atomic.Int64
	// partPlan holds the planned part fetches its worker hasn't found offers
	// for yet (PlanPartFetch).
	partPlan partFetchPlan

	// usageSnapshotChains carries the parent chains the last usage pass
	// resolved into the next one; see snapshotChains.
	usageSnapshotChainsMu sync.Mutex
	usageSnapshotChains   snapshotChainMemo
	// usageChainBytes is what the memo above takes (snapshotChainBytes), as of the
	// last pass that kept one. The estimate counts it as it stands: removing
	// results does not free it, and the next usage pass keeps only the chains it
	// visits.
	usageChainBytes atomic.Int64

	// Test hooks are nil in production. Tests use them to pause inside or
	// between lifecycle critical sections without timing-based coordination.
	testAfterSessionResultRecord    func()
	testAfterSessionArbitraryRecord func()
	testAfterSessionReleaseRecord   func()
	testAfterHandoffHoldAcquired    func(*ongoingCall)
	testAfterLazyEvalFinish         func(*lazyEvalAttempt)
	testAfterLazyEvalJoin           func(*lazyEvalAttempt)
	testAfterCallbackWaiterCheck    func()
	// testBeforePublicationLock runs in a run, at the end of its publication,
	// before the publication takes callsMu for the last time.
	testBeforePublicationLock func()
	// testBeforeForeignDecision runs in a run, in the operation it began on the
	// session of a foreign waiter, before it decides for the waiter, and
	// testAfterForeignDecisions after it decided for
	// all of them and before it wakes any waiter. testAfterWaitSelect runs in a
	// foreign waiter once it is woken, and testBeforeOwnRunRetry in a caller
	// released from a run, before it runs its call itself.
	testBeforeForeignDecision      func(string)
	testAfterForeignDecisions      func(*ongoingCall)
	testAfterWaitSelect            func(bool)
	testBeforeOwnRunRetry          func(string)
	testAfterSessionOperationEnter func(string)
	testBeforeSessionOperationExit func(string)
	testAfterCacheClosing          func()
	// testAfterFollowerSnapshot runs once a follower's read transaction has its
	// snapshot, before it reads the store's tables.
	testAfterFollowerSnapshot func()
	// testBeforePrunePolicy runs at the start of each disk prune policy.
	testBeforePrunePolicy func(policyIdx int)
	// testAfterLazyAttemptReleased runs on the attempt's goroutine after its
	// row hold is released and before its operation ends: the point after
	// which a caller returned by attempt.done can count ownership.
	testAfterLazyAttemptReleased func(*lazyEvalAttempt)
	// testBeforeWaiterLeave runs in each waiter of a published call, before it
	// leaves; the last to leave commits the call's retention edge.
	testBeforeWaiterLeave func()
	// testAfterRetentionDrop runs after a retention edge is dropped, with no
	// lock held.
	testAfterRetentionDrop func(sharedResultID)
	// persisted-decode singleflight hooks (ensurePersistedHitValueLoaded):
	// before acquiring the decode state's mu in the join-or-lead region, after a
	// joiner captured the published channel, and after a leader published
	// a fresh channel.
	testPersistDecodePreLock       func(uint64)
	testPersistDecodeJoined        func(uint64)
	testPersistDecodeLeadPublished func(uint64)
	// serve-time requirement re-validation hook: after a serve path left the
	// selection critical section and before it compares the captured
	// requirement generation (lookupCacheForRequest, lookupCacheForDigests,
	// loadResultByResultID).
	testBeforeServeRequirementRecheck func(*sharedResult)
	// publication hook: after the pre-lock digest derivations and before the
	// indexing critical section (initCompletedResult), the window in which a
	// structural ref's target can be collected out from under the
	// publication.
	testBeforePublicationIndex func(*ongoingCall)
	// testAfterLookupMiss runs in a call whose lookup missed, before it looks
	// for a run to join: the window in which the run of an identical call can
	// end (getOrInitCallInner).
	testAfterLookupMiss func(*CallRequest)
	// publication hook: a publication found its recipe's current entry still
	// attaching and is about to wait for that attachment
	// (initCompletedResult).
	testPublicationWaitsOnAttachment func(*sharedResult)
	// testMergeWaitsOnAttachment observes a merge waiting on a target whose
	// dependency attachment is still open.
	testMergeWaitsOnAttachment func(*sharedResult)
	// testMergeCommitLocked observes a merge's commit each time it has taken
	// the graph lock.
	testMergeCommitLocked func()
	// testMergeGraphVisited, nil but in tests, runs for each entry a merge's
	// cycle check visits (checkMergeGraphLocked).
	testMergeGraphVisited func(sharedResultID)
	// testOfferBeforeDecision runs in offerPart between the capture of the
	// offered row and the lock that decides the outcome.
	testOfferBeforeDecision func(*sharedResult)
	// testServableVisited runs for each result a candidate collection or
	// equivalence test examines (servableCandidateLocked), under E.
	testServableVisited func(sharedResultID)
	// testBeforePartCommit sees every preparation as Commit receives it.
	testBeforePartCommit func(*PreparedReadyPart)
	// testInResultIDLookup runs inside sharedResultByResultID's session
	// critical section, before the canonical-equivalent selection.
	testInResultIDLookup func(*sharedResult)

	closeOnce sync.Once
	closeErr  error
}

type callConcurrencyKeys struct {
	callKey        string
	concurrencyKey string
	// session names the session of a run that only that session's callers join:
	// the run a foreign waiter makes when it runs its call itself. It is empty
	// for every other run.
	session string
}

type OnReleaseFunc = func(context.Context) error

type sharedResultID uint64

// takeResultIDs reserves n consecutive entry numbers and returns the first:
// numbers start at 1, and none is given out twice (nextSharedResultID). The
// numbers of a reservation no entry takes stay unused, as gaps.
func (c *Cache) takeResultIDs(n uint64) sharedResultID {
	for {
		next := c.nextSharedResultID.Load()
		first := next
		if first == 0 {
			first = 1
		}
		if c.nextSharedResultID.CompareAndSwap(next, first+n) {
			return sharedResultID(first)
		}
	}
}

// raiseNextResultID moves the next entry number on to at least next, never
// back: past the numbers a persisted cache gave out.
func (c *Cache) raiseNextResultID(next sharedResultID) {
	for {
		current := c.nextSharedResultID.Load()
		if current >= uint64(next) || c.nextSharedResultID.CompareAndSwap(current, uint64(next)) {
			return
		}
	}
}

// lazyEvalAttempt is one execution of a shared result's lazy callback. The
// shared result publishes the current attempt under the lazy state's mu while its callback
// is running. Waiters keep this record after callback completion so they can
// consume that attempt's outcome without reading or decrementing a later
// attempt's state. All fields except the immutable done channel are read or
// written under the shared result's lazy state's mu.
type lazyEvalAttempt struct {
	token            *PartTaskToken
	done             chan struct{}
	cancel           context.CancelCauseFunc
	waiters          int
	err              error
	retry            bool   // err came from cancellation of this attempt's callback context
	releasedProducer string // callback failed after this attempt's producer session was released

	// profOpID and spanCtx are the native and OTel wait targets for this
	// attempt. They are minted under the lazy state's mu before the attempt is published.
	// Their zero values mean that the corresponding telemetry source did not
	// record this attempt.
	profOpID uint64
	spanCtx  trace.SpanContext

	// waits are the waits the attempt's callback has on other runs and on lazy
	// evaluations (the wait graph), and ended is set when the callback has
	// returned. Both are guarded by callsMu, not the lazy state's mu.
	waits waitSet
	ended bool
}

func (a *lazyEvalAttempt) waitSet() *waitSet { return &a.waits }

func (a *lazyEvalAttempt) waitEnded() bool { return a.ended }

// Nobody joins an attempt: a wait on it is the waiter's own.
func (a *lazyEvalAttempt) waitReuseDeclined() bool { return false }

type sessionResourceBindings struct {
	latestClientID string
	byClientID     map[string]any
}

type SessionResourceCandidate struct {
	ClientID string
	Value    any
}

func compareSessionResourceHandles(a, b SessionResourceHandle) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

func compareSharedResults(a, b *sharedResult) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return -1
	case b == nil:
		return 1
	default:
		return compareSharedResultID(a.id, b.id)
	}
}

func compareSpanContexts(a, b trace.SpanContext) int {
	aTraceID := a.TraceID()
	bTraceID := b.TraceID()
	if cmp := bytes.Compare(aTraceID[:], bTraceID[:]); cmp != 0 {
		return cmp
	}
	aSpanID := a.SpanID()
	bSpanID := b.SpanID()
	return bytes.Compare(aSpanID[:], bSpanID[:])
}

// CacheUsageSizeProvider resolves concrete snapshot sizes for cache usage accounting.
type CacheUsageSizeProvider interface {
	SnapshotSize(context.Context, string) (int64, error)
}

type cacheUsageSizer interface {
	// CacheUsageSize returns the concrete size of the cached payload when known.
	// ok=false means "size is currently unknown/not available".
	CacheUsageSize(context.Context, CacheUsageSizeProvider, string) (sizeBytes int64, ok bool, err error)
}

type hasCacheUsageIdentity interface {
	// CacheUsageIdentities returns the stable identities for deduplicating
	// physical storage accounting across cache results that share snapshots.
	CacheUsageIdentities() []string
}

// hasCheckedCacheUsageIdentity is hasCacheUsageIdentity for a value that
// other goroutines evaluate in place while the cache can already see it. It
// reads its identities only when no evaluation is mutating it, and returns an
// error, such as ErrPersistStateNotReady, when one is. The usage pass then
// falls back to the row's recorded snapshot links instead of waiting on the
// evaluation, as PersistedSnapshotRefLinksChecked does for persistence capture.
type hasCheckedCacheUsageIdentity interface {
	CacheUsageIdentitiesChecked() ([]string, error)
}

type cacheUsageMayChange interface {
	// CacheUsageMayChange reports whether usage size can change over time for the
	// same usage identity (for example mutable cache volume snapshots).
	CacheUsageMayChange() bool
}

// sharedResult holds cache-entry state and shared payload published to per-call Result values.
type sharedResult struct {
	inlineBorrow *PartHost
	// merged is the Cloud merge that installed the entry's value, on an
	// engine: its route and when it committed (mergeOrigin). Nil for a
	// value the engine computed, and for one restored after a restart. It
	// goes with the value. Guarded by egraphMu.
	merged *mergeOrigin
	// run is, on the Cloud, the run its stored record comes from: the engine
	// entry that ran it, set when a merge installs the record
	// (mergeRunLocked). runRan is how the Cloud learned that run ran its step,
	// or runNotRan for a record that is a recipe as far as it knows
	// (noteHoldingRanLocked, ownRunRanLocked). Both go with the value, and
	// neither is sent to an engine: run is nil on an engine, which keeps no
	// runs, and on a Cloud entry with no stored record. Nothing decides by
	// them in this cache. Guarded by egraphMu.
	run *RunName
	// storedParts are the parts whose layer chains are in this cache's own
	// blob store, by part address key, their layers the cache's
	// (storedLayers). Only a blob-backed cache (the Cloud) sets them, in
	// changeStoredPartsLocked. Guarded by egraphMu.
	storedParts storedPartList
	// storedRecordBytes is the size of the record a blob-backed cache stores
	// for the entry, as persistence writes it (encodedRecordBytes), or 0.
	// Written through setStoredRecordBytesLocked. Guarded by egraphMu.
	storedRecordBytes int64
	// storedTransfer is the entry's stored record normalized for transfer,
	// which StoredBundle keeps (storedTransferRecordLocked) and dropping or
	// replacing the value releases. Builds hold egraphMu for reading, so it is set
	// atomically.
	storedTransfer atomic.Pointer[storedTransferRecord]
	// stored is, on a blob-backed cache, the entry's stored record held
	// compressed (cache_stored_body.go), once its body is made: its
	// persistedEnvelope is then a light envelope, which entries of its
	// content share and nothing changes (sharedLightStoredEnvelope). Guarded
	// by egraphMu, and set under payloadMu too.
	stored *storedBody
	// partFacts are, on a blob-backed cache, the parts of the entry's stored
	// record with its frame, whole or compressed, made with the record or
	// the frame and replaced with either (cache_stored_body.go); nil without
	// a stored record. Guarded by egraphMu, and set under payloadMu too, for
	// a save that reads them with the record (loadPayloadState).
	partFacts *partFacts
	// changedAt is, on a blob-backed cache, the write count (Cache.writes)
	// of the last write that changed what a stored bundle carries of the
	// entry (stampEntryLocked), saved with its stored row; and stampCause
	// what that write was (StampCause), for diagnostics, which isn't saved.
	// Guarded by egraphMu.
	changedAt uint64
	// transferRevision and dependencyOwnershipRevision move when what a
	// transfer capture copies of the row changes: its value, payload or
	// expiry (a replacement, a prune, a merge), or its dependencies. A
	// capture checks both after copying (checkCopied), and a recipient knows
	// the row at them (KnownRows). Guarded by egraphMu.
	transferRevision            uint64
	dependencyOwnershipRevision uint64
	// offers are the entry's part offers' bookkeeping (entryOffers): nil
	// until an offer is first attached to it or an offer owner holds it
	// (offersStateLocked), as on every entry of a blob-backed cache.
	// Guarded by egraphMu.
	offers *entryOffers
	// id is the stable cache-local identity for this materialized result.
	id sharedResultID
	// replacements counts how many times this entry's value was replaced in
	// place (D9); it names the value that reports of its parts and
	// dependencies describe. Persisted and guarded by egraphMu. See
	// cache_current_entry.go.
	replacements uint64
	// holders are what the cache knows about other caches' copies of this
	// entry, sorted by holding key, so that one engine cache's holdings are
	// one run of them (cacheHolderRefsLocked); nil when it has none.
	// recipeKeys are the entriesByRecipe keys that name it. Both guarded by
	// egraphMu.
	holders    *entryHolders
	recipeKeys []digest.Digest
	// calls are, on the Cloud, the calls its engines reported returning this
	// entry other than its own (entryCalls): nil until one is kept on it
	// (callsStateLocked), as on every entry of an engine. Guarded by
	// egraphMu.
	calls *entryCalls
	// list is the entry's place among list items (listLinks), or nil on an
	// entry that is neither a list whose items were read nor such an item.
	// Not persisted; guarded by egraphMu. See cache_list_items.go.
	list *listLinks

	// Immutable payload shared by all per-call Result values, with isObject.
	self Typed
	// objClass refers to the ObjectType originally used to wrap this result
	// the first time it became an AnyObjectResult. While that class's server
	// is alive, reconstruction reuses it so the cache does not need to
	// resolve the concrete type through the result's call graph (which costs
	// a ModDepsForCall + Schema build for results whose type lives in a
	// module that is not installed in the caller's schema). Unset when the
	// result has not yet been wrapped as an object (e.g. just imported from
	// persistence and not yet decoded).
	objClass objectClassRef
	// resultCall is the non-lossy semantic/provenance call-node metadata
	// for this materialized result. It is used for canonical recipe
	// reconstruction and telemetry hierarchy reconstruction, not execution or
	// liveness.
	//
	// Cache-owned frames remain immutable once published. The mutable part is
	// which frame is currently published for this shared result.
	resultCallMu sync.RWMutex
	resultCall   *ResultCall
	// frameContent is the content digest of the last decoded frame stored on
	// the result (storeResultCall), and frameContentKnown whether one was. A
	// frame a restored body holds is known once it is decoded. Guarded by
	// resultCallMu.
	frameContent digest.Digest
	// taughtContent is, on a blob-backed cache, the content digests spans
	// taught the entry and how far its frame has taken them
	// (taughtContent): nil until one is first taught it, or a replacement
	// leaves it a frame's to take (taughtStateLocked), as on every entry of
	// an engine. Requires egraphMu.
	taughtContent *taughtContent
	// payloadMu guards lazy payload publication for imported persisted hits and
	// prune-accounting timestamps that can change after initial publication.
	// It counts the writes to what the entry's saved record holds (recordLock).
	payloadMu recordLock

	// The entry's small fields follow payloadMu, kept together so that they
	// share words.

	// poolRefs counts what keeps the entry in a blob-backed cache's pool:
	// one for its retention edge, and one for each entry in the pool that
	// depends on it. inPool is whether the pool's kept measure counts it:
	// it has a value of its own and poolRefs is above 0
	// (cache_pool_measure.go). Both guarded by egraphMu.
	poolRefs int32
	// atomicBits are the entry's flags that are set once it is shared, by code
	// that holds no lock for writing: entryRecipeRunLogged, and in the bits of
	// entryReadMarksMask what the resolver that made the entry's value read of
	// the commit its caller ran at from outside its inputs, when its call was
	// keyed to its session (readMarkAmbientRevision): a later call in that
	// session that this entry answers did the same read. The marks are set at
	// publication. The bits share the word of an atomic flag because the
	// entry has no byte left for them (TestAnEntryFitsGosSizeClassOf576Bytes).
	atomicBits atomic.Uint32
	// Origin is immutable; slots and graph revisions are guarded by egraphMu.
	imported bool
	// persistDeclined records that the call that computed the entry's value
	// declined to persist it (DeclinePersistence), so no hit persists it
	// either. Set before the entry is indexed, and with the value when a
	// replacement in place installs another. Guarded by egraphMu once
	// indexed.
	persistDeclined bool
	// inPool is whether the pool's kept measure counts the entry (see
	// poolRefs).
	inPool bool
	// runRan is how the Cloud learned that run ran its step (see run).
	runRan runRanBy
	// stampCause is what the write that set changedAt was (see changedAt).
	stampCause StampCause
	// isObject is part of the immutable payload (see self).
	isObject bool
	// frameContentKnown is whether frameContent is known (see frameContent).
	frameContentKnown bool
	// taughtDropped marks an entry whose taught digests a drop took, until a
	// record fills it again (taughtContentRefilled). Requires egraphMu.
	taughtDropped bool
	// hasValue distinguishes "initialized with a nil value" from "not initialized".
	hasValue bool
	// payloadRefused marks an entry whose merged payload failed at its
	// first use and was taken back (takeBackRefusedMerged). Guarded by
	// egraphMu.
	payloadRefused bool
	// registered is set by putResultLocked, before the result enters
	// resultsByID, and never cleared: a result that is, or once was, in the
	// cache. A walk finds a result's frame by ID only through resultsByID, so
	// the frame of a result that isn't registered can't be behind anything a
	// walk memoized. Guarded by resultCallMu, which putResultLocked takes to
	// set it and storeResultCall holds to read it; id, which putResultLocked's
	// callers write under egraphMu alone, can't be read there. A plain bool
	// because it sits in the padding after the bools above, where the entry
	// has room (TestAnEntryFitsGosSizeClassOf576Bytes); an atomic.Bool is four
	// bytes and doesn't fit. See registeredFrameReplacements.
	registered bool
	// charged is what the entry was last charged for in the estimate's state
	// term (stateCode): which of its snapshot, lazy and complete-part structures
	// it had, and which of their optional parts. It sits in the byte that the small fields leave of the entry's
	// last word, which a size class of 576 bytes has no other room for
	// (TestAnEntryFitsGosSizeClassOf576Bytes). Guarded by Cache.chargeMu, which is
	// taken with egraphMu held for reading or writing, and changes only with the
	// ledger's total.
	charged stateCode

	onRelease OnReleaseFunc
	// deps tracks exact materialized child-result dependencies used for
	// release/liveness propagation and persistence closure. This includes
	// explicit out-of-band deps and exact resultCall refs mirrored into deps
	// during materialization. Sorted by number (resultIDSet).
	deps resultIDSet
	// depParents is the reverse index for direct deps. It lets install-span
	// lookups walk dep edges upward on demand to find closure-owning installs
	// (module API call returns) for the result being evaluated. Sorted by
	// number (resultIDSet), but nothing reads it in order.
	depParents resultIDSet
	// boundSession is the handle that only the session that computed the
	// result holds, when its call bound the result to its session
	// (BindToSession). It is a requirement like a session-resource handle.
	// Set before the entry is indexed, and with the value when a replacement
	// in place installs another.
	boundSession SessionResourceHandle
	// sessionResourceHandle is set when this result is itself an attached
	// session-resource handle leaf. requiredSessionResources is the flattened
	// transitive set of handle requirements for cache-hit validation.
	sessionResourceHandle    SessionResourceHandle
	requiredSessionResources *set.TreeSet[SessionResourceHandle]
	// requiredSessionResourcesGen counts changes to requiredSessionResources
	// for a registered result. It is bumped by the same egraphMu write
	// critical section that changes the stored set
	// (recomputeRequiredSessionResourcesLocked) and read with a plain atomic
	// load by serve paths: a hit whose generation still matches the value
	// captured inside the selection critical section is serving the exact
	// set the selection-time subset check validated, so the locked re-check
	// can be skipped.
	requiredSessionResourcesGen atomic.Uint64
	// snapshots are the snapshots the entry's value owns (resultSnapshots):
	// nil until its links are first set or a lease sync of it runs
	// (snapshotState), as on an entry that owns none.
	snapshots       atomic.Pointer[resultSnapshots]
	payloadRevision uint64

	// expiresAtUnix is the in-memory TTL deadline for cache-hit eligibility.
	// 0 means "never expires".
	expiresAtUnix int64
	// persistedEnvelope is populated for imported rows and decoded lazily on
	// first cache-hit use in a server-aware context.
	persistedEnvelope *PersistedResultEnvelope
	// firstUse is, on an entry holding a record merged from the Cloud whose
	// payload is not prepared yet, what preparing it at its first use takes
	// (mergedFirstUse): persistedEnvelope's payload names rows by the
	// Cloud's numbers until then. Guarded by payloadMu, beside
	// persistedEnvelope.
	firstUse *mergedFirstUse
	// payloadBytes is this result's share of Cache.resultPayloadBytes: the
	// large in-memory byte payload its value or envelope retains, measured
	// once before publication. Once registered it changes only through
	// setResultPayloadBytesLocked, under egraphMu held for reading or writing.
	payloadBytes atomic.Int64
	// completeParts caches the row's complete parts for the revision of its
	// value they were read from (see completePartKeys).
	completeParts atomic.Pointer[rowCompleteParts]
	// unavailableParts are the parts of the value that a demand found no
	// source for, by part address key. Until each is complete, a lookup
	// passes the entry by (servableLocked), and its call runs again, as on an
	// engine that never had the entry. Guarded by egraphMu.
	unavailableParts map[string]struct{}

	// Prune-accounting metadata. Sizes are unknown until explicitly measured.
	createdAtUnixNano  int64
	lastUsedAtUnixNano int64
	// cacheUsageSizeByIdentity and cacheUsageRecordTypeByID are nil for an entry
	// that owns no identity. Once registered they change only through
	// setUsageMapsLocked, under egraphMu held for writing, which keeps the
	// cache's charge for them (Cache.state.usage) exact.
	cacheUsageSizeByIdentity map[string]int64
	cacheUsageRecordTypeByID map[string]string
	// description and recordType name the entry for prune accounting and
	// debugging: the field it was made for, or its recipe, and its record
	// type. Most entries share them with many others, so each is held as a
	// handle (internString): one copy of each name for the process, and a
	// word of the entry.
	description unique.Handle[string]
	recordType  unique.Handle[string]

	// incomingOwnershipCount is the authoritative liveness count derived from
	// session edges, persisted edges, and result dependency edges. It is atomic
	// because a session claim increments it under the egraphMu read lock;
	// every decrement that leaves it at 0, and every check that drives
	// collection, holds the write lock, so no claim can run concurrently with
	// them. A span's hold of an entry its caller owns (retainOwned) takes
	// and lets go of one more ownership without the lock: it never raises a
	// count of 0, and its release takes the write lock when it leaves 0.
	incomingOwnershipCount atomic.Int64

	// attachment is the entry's dependency attachment while it is open, or
	// once it has failed (resultAttachment): nil when none is open and the
	// last ended cleanly, as on an entry that never attached.
	attachment atomic.Pointer[resultAttachment]

	// decode is the decode of the entry's persisted payload, and its last
	// outcome (resultDecode): nil until a hit first joins or leads one
	// (decodeState), as on an entry whose payload is never decoded.
	decode atomic.Pointer[resultDecode]

	// partGate is the row's part state (PartGateCell), made the first time
	// its parts are gated, hosted or scanned (partGateCell): nil on an entry
	// whose parts nothing has touched, as on every entry a blob-backed cache
	// restores.
	partGate atomic.Pointer[PartGateCell]

	// lazy is the entry's lazy evaluation state (resultLazy): nil until its
	// value is registered as lazy or an evaluation of it starts
	// (lazyState), as on every entry whose value is never lazy.
	lazy atomic.Pointer[resultLazy]
}

// resultSnapshots are the snapshots an entry's value owns, and the leases
// that hold them. An entry has none until its links are first set or a
// lease sync of it runs (sharedResult.snapshotState), and keeps them from
// then on. One with none owns no snapshots.
type resultSnapshots struct {
	// leaseSyncMu serializes syncResultSnapshotLeases for this result.
	// Concurrent per-group attempts make concurrent lease syncs routine,
	// and the read-diff-write sync can transiently drop stored links
	// under interleaving. It does I/O and must never nest inside the lazy
	// state's mu.
	leaseSyncMu sync.Mutex
	// ownerLinks are the exact direct snapshot-owner links currently
	// attached for this result. They are the source of truth for owner lease
	// cleanup and debug output. Persistence export for newly encoded objects
	// derives links from the same object encode pass that produced the payload.
	// They are not child-result deps. ownerLinks, linkIntent and
	// leaseCleanupRoles are guarded by the entry's payloadMu.
	ownerLinks []PersistedSnapshotRefLink
	linkIntent *snapshotLinkIntent
	// leaseCleanupRoles are the roles of the leases the entry may have, in the
	// order they were added: a container adds one for its metadata, one for its root
	// and one for each mount whose snapshot it does not borrow, and nothing else
	// bounds them. Adding a role compares it with each one held.
	leaseCleanupRoles []snapshotOwnerKey
}

// snapshotState returns res's snapshot state, making it if res has none.
func (res *sharedResult) snapshotState() *resultSnapshots {
	if s := res.snapshots.Load(); s != nil {
		return s
	}
	res.snapshots.CompareAndSwap(nil, &resultSnapshots{})
	return res.snapshots.Load()
}

// addLeaseCleanupRoleLocked records that a lease of role key may need
// removing when the entry leaves. Requires the entry's payloadMu.
func (s *resultSnapshots) addLeaseCleanupRoleLocked(key snapshotOwnerKey) {
	if !slices.Contains(s.leaseCleanupRoles, key) {
		s.leaseCleanupRoles = append(s.leaseCleanupRoles, key)
	}
}

// snapshotLinksLocked returns res's owner links and its link intent, or
// none when it owns no snapshots. Requires payloadMu.
func (res *sharedResult) snapshotLinksLocked() ([]PersistedSnapshotRefLink, *snapshotLinkIntent) {
	s := res.snapshots.Load()
	if s == nil {
		return nil, nil
	}
	return s.ownerLinks, s.linkIntent
}

// resultLazy is an entry's lazy evaluation state. An entry has none until
// its value is registered as lazy, an evaluation of it starts, or something
// reads its value's own lazy state or holds its lock
// (sharedResult.lazyState), and keeps it from then on. An entry with none
// is in the state a new resultLazy describes: a reader that finds none and
// reads nothing of the value answers as for that state, and makes none.
type resultLazy struct {
	generation uint64 // mu; zero is never issued

	// sizeMu orders the remeasures of the entry's value after its groups
	// complete (remeasurePayloadAfterLazy).
	sizeMu sync.Mutex

	// mu guards whole, partGroups, and evalComplete.
	mu sync.Mutex
	// partGroups holds the named evaluation groups of a parts value
	// (HasLazyEvaluationParts). nil until a named group is first used, so
	// plain values and whole-group values allocate nothing. Per value
	// exactly one regime is in use: a parts value never uses whole and a
	// non-parts value never uses named groups.
	partGroups map[LazyGroupKey]*lazyGroupState
	// whole is the implicit whole-result evaluation group: the lazy state
	// of values that do not split their deferred work.
	whole lazyGroupState
	// evalComplete is the result-level completion latch: everything
	// deferred anywhere on this result is settled. It is the fast path;
	// correctness derives from the group state.
	evalComplete bool
	// groupsMade is whether partGroups is made. It is set where the map is made
	// and cleared where it is dropped, under mu, and read without it by the
	// charge of the entry's state (stateCode), which must not wait for mu: see
	// there. It sits in the bytes that evalComplete leaves of the last word, so
	// the structure keeps its size (TestStateStructuresAreTheSizeClassesTheirWeightsAre).
	groupsMade atomic.Bool
}

// lazyState returns res's lazy evaluation state, making it if res has
// none.
func (res *sharedResult) lazyState() *resultLazy {
	if lz := res.lazy.Load(); lz != nil {
		return lz
	}
	res.lazy.CompareAndSwap(nil, &resultLazy{})
	return res.lazy.Load()
}

// lazyGroupState is one evaluation group's cache-side lazy state. All
// fields are guarded by the owning entry's resultLazy.mu.
type lazyGroupState struct {
	continuation       *lazyTaskContinuation
	nativeInstallation *PartTaskToken
	// eval is the stored callback for this group.
	eval LazyEvalFunc
	// complete records that this group's evaluation succeeded.
	complete bool
	// attempt is the currently published attempt for this group.
	attempt *lazyEvalAttempt
	// syncPending records that a callback body already consumed its
	// object-side lazy state but the attempt's cache-side bookkeeping
	// (snapshot-lease sync, lease release) has not yet succeeded. The next
	// attempt then retries only that bookkeeping instead of treating the nil
	// object-side callback as completed evaluation.
	syncPending bool
}

// groupStateLocked returns group's state record, allocating the
// named-group record on first use. mu must be held; the returned pointer
// stays valid after unlocking (records are never removed) but its fields
// remain guarded by mu.
func (lz *resultLazy) groupStateLocked(group LazyGroupKey) *lazyGroupState {
	if group == LazyGroupWhole {
		return &lz.whole
	}
	st := lz.partGroups[group]
	if st == nil {
		if lz.partGroups == nil {
			lz.partGroups = make(map[LazyGroupKey]*lazyGroupState)
			lz.groupsMade.Store(true)
		}
		st = &lazyGroupState{}
		lz.partGroups[group] = st
	}
	return st
}

type resultAttachmentState uint8

const (
	resultAttachmentClean resultAttachmentState = iota
	resultAttachmentOpen
	resultAttachmentFailed
)

func (res *sharedResult) attachmentState() resultAttachmentState {
	if res == nil {
		return resultAttachmentFailed
	}

	a := res.attachment.Load()
	if a == nil {
		return resultAttachmentClean
	}
	select {
	case <-a.waitCh:
		if a.err != nil {
			return resultAttachmentFailed
		}
		return resultAttachmentClean
	default:
		return resultAttachmentOpen
	}
}

// resultAttachment is an attachment of an entry's dependencies: a
// publication's, or a merge's that replaces the entry's value. The entry
// holds it from when it opens (openAttachment) until it ends cleanly
// (endAttachment); one that failed stays, so the entry reads as failed.
type resultAttachment struct {
	// waitCh is closed when the attachment ends.
	waitCh chan struct{}
	// err is why the attachment failed: written before waitCh is closed,
	// and read only after.
	err error
	// holder is the op and span holding the attachment open, when either is
	// recorded, for a publication that waits for it.
	holder *attachHolder
}

// endedAttachment is the wait of an attachment that has ended.
var endedAttachment = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// openAttachment opens an attachment of res's dependencies, held by holder.
func (res *sharedResult) openAttachment(holder *attachHolder) {
	res.attachment.Store(&resultAttachment{waitCh: make(chan struct{}), holder: holder})
}

// endAttachment ends res's open attachment with err, and reports whether
// one was open. An attachment that ends cleanly leaves the entry, which
// then reads as never having attached; one that fails stays.
func (res *sharedResult) endAttachment(err error) bool {
	a := res.attachment.Load()
	if a == nil {
		return false
	}
	select {
	case <-a.waitCh:
		return false
	default:
	}
	a.err = err
	close(a.waitCh)
	if err == nil {
		res.attachment.CompareAndSwap(a, nil)
	}
	return true
}

// attachmentWait returns what to wait on for res's attachment to end, and
// its holder: an ended wait and no holder when none is open.
func (res *sharedResult) attachmentWait() (<-chan struct{}, *attachHolder) {
	a := res.attachment.Load()
	if a == nil {
		return endedAttachment, nil
	}
	return a.waitCh, a.holder
}

// resultDecode is the singleflight decode of an entry's persisted payload
// for a hit (ensurePersistedHitValueLoaded), and its last outcome. An
// entry has none until a hit first joins or leads a decode
// (sharedResult.decodeState), and keeps it from then on. One with none is
// in the state a new resultDecode describes.
type resultDecode struct {
	mu     sync.Mutex
	waitCh chan struct{}
	err    error
	// retry records whether err was caused by the decode leader's own
	// context being canceled. A woken joiner with a healthy context retries
	// such an attempt instead of returning the departed leader's error as
	// its own.
	retry bool
	// leaseSyncPending records that the decoded payload was installed but
	// syncResultSnapshotLeases has not yet succeeded. While set, readers
	// must join or lead a sync-only decode attempt before the value is
	// served, so a leader that failed or was canceled between the install
	// and finishPersistDecode cannot leave the owner-lease set silently
	// unsynchronized.
	leaseSyncPending bool
}

// decodeState returns res's decode state, making it if res has none.
func (res *sharedResult) decodeState() *resultDecode {
	if d := res.decode.Load(); d != nil {
		return d
	}
	res.decode.CompareAndSwap(nil, &resultDecode{})
	return res.decode.Load()
}

// A non-nil intent describes the complete desired map, even when empty.
type snapshotLinkIntent struct{ Links []PersistedSnapshotRefLink }

type sharedResultPayloadState struct {
	// recordWrites is the count of writes to the entry's saved record
	// (recordLock), read before the rest.
	recordWrites    uint32
	payloadRevision uint64
	imported        bool
	// sessionResourceHandle and boundSession are the row's, read with the
	// rest of its value: a Cloud's replacement in place writes them under
	// payloadMu, beside a capture that reads them outside egraphMu.
	sessionResourceHandle SessionResourceHandle
	boundSession          SessionResourceHandle
	snapshotLinkIntent    *snapshotLinkIntent
	self                  Typed
	isObject              bool
	hasValue              bool
	objClass              objectClassRef
	persistedEnvelope     *PersistedResultEnvelope
	stored                *storedBody
	partFacts             *partFacts
	snapshotOwnerLinks    []PersistedSnapshotRefLink
	createdAtUnixNano     int64
	lastUsedAtUnixNano    int64
}

func (res *sharedResult) loadResultCall() *ResultCall {
	if res == nil {
		return nil
	}
	res.resultCallMu.RLock()
	frame := res.resultCall
	res.resultCallMu.RUnlock()
	return frame
}

func (res *sharedResult) storeResultCall(frame *ResultCall) {
	if res == nil {
		return
	}
	res.resultCallMu.Lock()
	if res.resultCall != nil && res.resultCall != frame {
		resultCallFrameGeneration.Add(1)
		if res.registered {
			registeredFrameReplacements.Add(1)
		}
	}
	res.resultCall = frame
	if frame != nil {
		res.frameContent, res.frameContentKnown = frame.ContentDigest(), true
	}
	// The saved record holds the frame (recordLock).
	res.payloadMu.noteWrite()
	res.resultCallMu.Unlock()
}

// dropResultCall clears the frame of a result being removed from the cache.
// Unlike storeResultCall, it starts no new frame generation: a removed
// result's ID is never registered again, so no lookup can reach another frame
// under it, and the answers memoized while it was registered still hold.
func (res *sharedResult) dropResultCall() {
	if res == nil {
		return
	}
	res.resultCallMu.Lock()
	res.resultCall = nil
	res.payloadMu.noteWrite()
	res.resultCallMu.Unlock()
}

// frameProfileSkip reports the frame's wcprof profile-skip decision (nil-safe).
// The bit is set once by core.AroundFunc and travels with the frame, so reading
// it is the lock-free truth wherever a frame is in hand.
func frameProfileSkip(frame *ResultCall) bool {
	return frame != nil && frame.ProfileSkip
}

// profileSkip reports the producer result's wcprof profile-skip decision, read off
// its stored call frame. Lazy profiling reads the PRODUCER's flag here (the forcer is
// a different recipe than the producer, so a waiter's own bit must not be used) —
// keep it so, or a cross-recipe wait can dangle.
func (res *sharedResult) profileSkip() bool {
	return frameProfileSkip(res.loadResultCall())
}

// loadSelf is loadPayloadState's self alone, for the accessors that read
// nothing else: it doesn't copy the snapshot links.
func (res *sharedResult) loadSelf() Typed {
	if res == nil {
		return nil
	}
	res.payloadMu.RLock()
	self := res.self
	res.payloadMu.RUnlock()
	return self
}

func (res *sharedResult) loadPayloadState() sharedResultPayloadState {
	if res == nil {
		return sharedResultPayloadState{}
	}
	res.payloadMu.RLock()
	ownerLinks, linkIntent := res.snapshotLinksLocked()
	state := sharedResultPayloadState{
		recordWrites:          res.payloadMu.writes.Load(),
		payloadRevision:       res.payloadRevision,
		imported:              res.imported,
		sessionResourceHandle: res.sessionResourceHandle,
		boundSession:          res.boundSession,
		snapshotLinkIntent:    linkIntent,
		self:                  res.self,
		isObject:              res.isObject,
		hasValue:              res.hasValue,
		objClass:              res.objClass,
		persistedEnvelope:     res.persistedEnvelope,
		stored:                res.stored,
		partFacts:             res.partFacts,
		snapshotOwnerLinks:    cloneSnapshotRefLinks(ownerLinks),
		createdAtUnixNano:     res.createdAtUnixNano,
		lastUsedAtUnixNano:    res.lastUsedAtUnixNano,
	}
	res.payloadMu.RUnlock()
	return state
}

// objectClassRef refers to the class that wrapped a cached result by its
// type name and its server, without keeping either alive. Classes carry field
// resolvers that capture the server they were installed into (module classes
// do), and cache entries can outlive that server by a long time, so holding
// the class itself would keep the whole server alive. The type name is a
// handle (internString), as many entries share it.
type objectClassRef struct {
	server   weak.Pointer[Server]
	typeName unique.Handle[string]
}

func newObjectClassRef(class ObjectType) objectClassRef {
	bound, ok := class.(interface{ weakServer() weak.Pointer[Server] })
	if !ok {
		return objectClassRef{}
	}
	return objectClassRef{server: bound.weakServer(), typeName: internString(class.TypeName())}
}

// load returns the referenced class if it is named typeName and its server
// is still alive.
func (ref objectClassRef) load(typeName string) (ObjectType, bool) {
	if handleString(ref.typeName) != typeName {
		return nil, false
	}
	srv := ref.server.Value()
	if srv == nil {
		return nil, false
	}
	return srv.ObjectType(typeName)
}

func (ref objectClassRef) live() bool {
	return ref.server.Value() != nil
}

// setObjClass remembers the ObjectType used to wrap this result the first
// time it became an AnyObjectResult. Once remembered, other classes are
// ignored to preserve the first observation, until that class's server is
// gone.
func (res *sharedResult) setObjClass(class ObjectType) {
	if res == nil || class == nil {
		return
	}
	res.payloadMu.Lock()
	res.setObjClassLocked(class)
	res.payloadMu.Unlock()
}

// setObjClassLocked is setObjClass for callers holding payloadMu.
func (res *sharedResult) setObjClassLocked(class ObjectType) {
	if !res.objClass.live() {
		res.objClass = newObjectClassRef(class)
	}
}

func (res *sharedResult) loadSnapshotOwnerLinks() []PersistedSnapshotRefLink {
	if res == nil {
		return nil
	}
	res.payloadMu.RLock()
	ownerLinks, _ := res.snapshotLinksLocked()
	links := cloneSnapshotRefLinks(ownerLinks)
	res.payloadMu.RUnlock()
	return links
}

// storeSnapshotOwnerLinks replaces res's owner links. The payload revision
// moves only when the set of links changes: an owner lease sync that finds
// them as they were changes nothing a capture of the row reads.
func (res *sharedResult) storeSnapshotOwnerLinks(links []PersistedSnapshotRefLink) {
	if res == nil {
		return
	}
	res.payloadMu.Lock()
	defer res.payloadMu.Unlock()
	ownerLinks, _ := res.snapshotLinksLocked()
	if sameSnapshotRefLinkSet(ownerLinks, links) {
		return
	}
	res.snapshotState().ownerLinks = cloneSnapshotRefLinks(links)
	res.payloadRevision++
}

// sameSnapshotRefLinkSet reports whether a and b hold the same links, in any
// order.
func sameSnapshotRefLinkSet(a, b []PersistedSnapshotRefLink) bool {
	if len(a) != len(b) {
		return false
	}
	key := func(link PersistedSnapshotRefLink) string {
		return fmt.Sprintf("%q %q %q %t", link.RefKey, link.Role, link.OutputPath, link.Borrowed)
	}
	counts := make(map[string]int, len(a))
	for _, link := range a {
		counts[key(link)]++
	}
	for _, link := range b {
		k := key(link)
		if counts[k] == 0 {
			return false
		}
		counts[k]--
	}
	return true
}

// resultIsObject classifies whether val should be treated as an object result
// for cache purposes. When it is, it also returns the class that wraps it, so
// callers can stash the class alongside isObject: every object result
// records the class that wrapped it, which it can reuse while that class's
// server is alive.
func resultIsObject(val AnyResult, resolver TypeResolver) (bool, ObjectType, error) {
	if resolver == nil {
		return false, nil, errors.New("type resolver is nil")
	}
	if val == nil {
		return false, nil, nil
	}
	if obj, ok := val.(AnyObjectResult); ok {
		return true, obj.ObjectType(), nil
	}
	typ := val.Type()
	if typ == nil || typ.Elem != nil || typ.Name() == "" {
		return false, nil, nil
	}
	objType, ok := resolver.ObjectType(typ.Name())
	if !ok {
		return false, nil, nil
	}
	// Not every value whose type name matches the object class is instantiable
	// as that class — a Nullable[*T] value has typ.Name() == T but isn't
	// directly a T, for instance. Treat instantiation failure as 'not an
	// object of this class' rather than as a hard error.
	if _, err := objType.New(val); err != nil {
		return false, nil, nil //nolint:nilerr // see comment above
	}
	return true, objType, nil
}

func sharedResultObjectTypeName(res *sharedResult, state sharedResultPayloadState) string {
	if res == nil || !state.isObject {
		return ""
	}
	if frame := res.loadResultCall(); frame != nil && frame.Type != nil && frame.Type.NamedType != "" {
		return frame.Type.NamedType
	}
	if state.persistedEnvelope != nil && state.persistedEnvelope.TypeName != "" {
		return state.persistedEnvelope.TypeName
	}
	if state.self != nil && state.self.Type() != nil {
		return state.self.Type().Name()
	}
	return ""
}

// resolverForSharedResultObject returns a resolver that can instantiate the
// cached object's concrete type, rebuilding a dependency-aware schema from
// the result's call graph if the current resolver does not have the type.
//
// This is the fallback path for object reconstruction; the common path reuses
// the class captured on the shared result at construction time (objClass),
// while that class's server is alive.
// Persisted-envelope decoding still uses this directly because there is no
// in-memory value to derive a class from at decode time.
func resolverForSharedResultObject(ctx context.Context, resolver TypeResolver, res *sharedResult, typeName string) (TypeResolver, error) {
	return resolverForSharedResultType(ctx, resolver, res, persistedEnvelopeTypeName{name: typeName, object: true})
}

// resolverForSharedResultType generalizes resolverForSharedResultObject to
// scalar and enum types: a persisted enum or custom scalar defined by a module
// needs that module's schema installed before its envelope can decode, exactly
// as a module object does.
func resolverForSharedResultType(ctx context.Context, resolver TypeResolver, res *sharedResult, typ persistedEnvelopeTypeName) (TypeResolver, error) {
	typeName := typ.name
	if resolver == nil || res == nil || typeName == "" {
		return resolver, nil
	}
	if typ.object {
		if _, ok := resolver.ObjectType(typeName); ok {
			return resolver, nil
		}
	} else if _, ok := resolver.ScalarType(typeName); ok {
		return resolver, nil
	}
	srv, ok := resolver.(*Server)
	if !ok || srv.resultServerForCall == nil {
		return resolver, nil
	}
	resultCall := res.loadResultCall()
	if resultCall == nil {
		return resolver, nil
	}
	resolved, err := srv.resultServerForCall(ctx, resultCall)
	if err != nil {
		return nil, fmt.Errorf("resolve schema for result %d type %q: %w", res.id, typeName, err)
	}
	if resolved == nil {
		return resolver, nil
	}
	return resolved, nil
}

func wrapSharedResultWithResolver(ctx context.Context, res *sharedResult, hitCache bool, resolver TypeResolver) (AnyResult, error) {
	ret := Result[Typed]{
		shared:   res,
		hitCache: hitCache,
	}
	if res == nil {
		return ret, nil
	}
	state := res.loadPayloadState()
	if !state.isObject {
		return ret, nil
	}
	typeName := sharedResultObjectTypeName(res, state)
	if state.self == nil {
		switch {
		case state.persistedEnvelope != nil:
			return nil, fmt.Errorf("reconstruct object result %q: persisted payload has not been decoded", typeName)
		case state.hasValue:
			return nil, fmt.Errorf("reconstruct object result %q: invalid payload state (hasValue=true, self=nil)", typeName)
		default:
			return nil, fmt.Errorf("reconstruct object result %q: missing typed payload", typeName)
		}
	}
	if typeName == "" {
		return nil, fmt.Errorf("reconstruct object result: missing type name")
	}
	// Prefer the current resolver's class so cache hits re-wrap against the
	// reading server (which may have its own per-view/per-server resolvers).
	if resolver != nil {
		if objType, ok := resolver.ObjectType(typeName); ok {
			return objType.New(ret)
		}
	}
	// Resolver doesn't know the type — typically a cross-module hit where the
	// concrete type lives in a module not installed in the caller's schema.
	// Reuse the class captured at result construction while its server is
	// alive; it works regardless of where the result is being read from.
	if objType, ok := state.objClass.load(typeName); ok {
		return objType.New(ret)
	}
	if resolver == nil {
		return nil, fmt.Errorf("reconstruct object result %q: missing type resolver", typeName)
	}
	// Last resort: rebuild a dep-aware resolver from the result's call frame.
	// Reached when the captured class's server is gone, or when class capture
	// missed a path (e.g., a value materialized in core/object.go's
	// ConvertFromSDKResult against a server that doesn't have the producing
	// module installed, or a persisted import loaded by ID before any
	// class-bearing wrap). The resolved class is cached back so subsequent
	// reconstructions skip this branch while its server is alive.
	depResolver, err := resolverForSharedResultObject(ctx, resolver, res, typeName)
	if err != nil {
		return nil, err
	}
	if depResolver != nil {
		if objType, ok := depResolver.ObjectType(typeName); ok {
			objRes, err := objType.New(ret)
			if err != nil {
				return nil, fmt.Errorf("reconstruct object result %q: %w", typeName, err)
			}
			res.setObjClass(objType)
			return objRes, nil
		}
	}
	return nil, fmt.Errorf("reconstruct object result %q: unknown object type", typeName)
}

// ongoingCall tracks one in-flight GetOrInitCall execution and points at the
// shared result payload that will be returned to waiters.
// pendingRetention is a persistable publication's retention edge until the
// last of the call's waiters creates it: the candidate expiry the edge is
// created with, and whether it has been created. Every waiter's evidence
// shares it, so a span reads it together with the edge, under the graph lock:
// once created, only the edge itself counts. created is guarded by egraphMu.
type pendingRetention struct {
	expiresAtUnix int64
	created       bool
}

type ongoingCall struct {
	callConcurrencyKeys callConcurrencyKeys
	// runTelemetry is the telemetry of the run, which a caller of another
	// session that joins it follows (RunTelemetry). Set before the run is
	// published, by its leader, and nil if the run has none to copy.
	runTelemetry RunTelemetrySource
	// isPersistable is monotonic persistence intent aggregated from every
	// request admitted to this call. The call-state path uses callsMu, while
	// debug snapshots can read independently, so all accesses remain atomic.
	isPersistable atomic.Bool
	// needsPersistedEdge records that successful publication must commit the
	// aggregate persistence intent before dropping its handoff ownership.
	needsPersistedEdge         bool
	persistedEdgeExpiresAtUnix int64
	// pendingEdge is that edge until the last waiter creates it, shared with
	// every waiter's cache evidence. Set with needsPersistedEdge.
	pendingEdge *pendingRetention
	// persistDecline is the resolver's DeclinePersistence, in sharedWorkCtx,
	// and resDeclined the published entry's mark, read with the entry under
	// egraphMu: a call that adopted a value another call declined doesn't
	// persist it either.
	persistDecline *persistDecline
	resDeclined    bool
	ttlSeconds     int64
	// expiryLimit is the resolver's ExpireBy, in sharedWorkCtx.
	expiryLimit *expiryLimit
	// borrowed is the resolver's RequireSessionResourcesOf, in
	// sharedWorkCtx.
	borrowed *borrowedResults
	// readCollector collects what the calls of the module function this call
	// runs read, and is nil for any other call. resolverMarks are what the
	// resolver of a call keyed to its session read of the commit it ran at
	// (cachedReadContext).
	readCollector *ReadCollector
	resolverMarks *readMarks
	// readUnrecorded is why the call has no record of what its function read,
	// when it has none: from the hook before the function ran, or from the
	// collector when it finished (finishReadWork, in the callback's
	// goroutine, so read after the call completes).
	readUnrecorded readUnrecorded
	// readReport is the record the call made, or was answered by, when the call
	// returned the entry of another call: it travels with the call
	// (CacheDecision.CallReads). Set with readUnrecorded.
	readReport *callReadReport
	// readServed is the record that answered the call before its callback
	// ran, when one did (serveFromReads), and readHit is whether one did.
	// Set in the run, so read after the call completes.
	readServed *readServed
	readHit    bool
	// readPlansChecked and readStepsChecked are how many plans the check made
	// again before the callback ran or a record answered the call, and how
	// many steps those made. readStepsByManifest is how many of those steps a
	// manifest digest answered without a result.
	readPlansChecked    int
	readStepsChecked    int
	readStepsByManifest int
	// readPlansEvicted is how many plans the bound evicted as the call's own
	// record was indexed.
	readPlansEvicted  int
	handoffHoldActive bool
	// initCompletedResultErr is why the run's publication failed. Set by the
	// run before it closes waitCh, read by waiters after it.
	initCompletedResultErr error
	// adopted records that publication adopted the recipe's live current
	// entry in place of the new value, and adoptedRemote and adoptedMergedAt
	// that entry's merge origin (cache evidence). Set by the run's publication
	// before it closes waitCh, read by waiters after it.
	adopted         bool
	adoptedRemote   bool
	adoptedMergedAt int64
	// adoptedRoute is the route of that merge.
	adoptedRoute MergeRoute
	// keptOverRemote records that publication found the recipe's current
	// entry holding a Cloud merge's record and kept the new value, whose
	// content was made, in its place, and keptOverRemoteMergedAt when that
	// merge committed (cache evidence). Set and read as adopted is.
	keptOverRemote         bool
	keptOverRemoteMergedAt int64
	// keptOverRemoteRoute is the route of that merge.
	keptOverRemoteRoute MergeRoute

	// waitCh is closed when the run ends: after its callback failed, after
	// every waiter left, or after it published its result.
	waitCh chan struct{}
	// reuseDeclinedCh is closed when the resolver declines reuse
	// (DeclineReuse), to release the callers that joined the call.
	reuseDeclinedCh             chan struct{}
	cancel                      context.CancelCauseFunc
	waiters                     int
	err                         error
	val                         AnyResult
	sharedWorkCtx               context.Context
	clientScopeLease            *engine.ClientLifecycleLease
	releaseOperationLeaseFn     func(context.Context) error
	releaseSharedWorkLeasesOnce sync.Once
	// producerClosed is set under callsMu when the callback or the result's
	// publication failed after the session whose scope the work runs under began
	// closing. The call is retired from ongoingCalls at the same time, so a
	// waiter from a live session can take the work over with its own callback.
	producerClosed bool

	// producerSession, producerReq and producerResolver are the session,
	// request and type resolver of the call that started the run, taken when
	// it started. The run publishes its own result with them, whether or not
	// that session is still live, and no waiter ever does: a waiter of
	// another session could claim and index the result only under its own.
	producerSession  string
	producerReq      *CallRequest
	producerResolver TypeResolver
	// session is the run's own operation on the producer's session, held from
	// the run's start until it ends. The session's cleanup waits for it, so
	// releasing the session cannot collect what the callback loaded before
	// publication has claimed it.
	session cacheOperation
	// publishing is set under callsMu when the callback succeeded with waiters
	// left, and the run goes on to publish. published is set under callsMu
	// when the publication ends, which is also when the run leaves
	// ongoingCalls. A waiter that leaves while the run is publishing takes
	// nothing down with it: the run releases its own hold when it ends.
	publishing bool
	published  bool
	// foreign are the callers of other sessions than the producer's that joined
	// the run (foreignWaiter), kept under callsMu, and foreignActive is how many
	// of them still wait, read without the lock. Every join goes through
	// joinRunLocked, which classifies the caller by its session.
	foreign       []*foreignWaiter
	foreignActive atomic.Int32
	// foreignOperations are the operations the run began on the sessions of its
	// foreign waiters while it decided for them, and that outlast the decision
	// because the session was released meanwhile. Only the run's goroutine
	// touches them, and it ends them once the waiters are woken.
	foreignOperations []cacheOperation
	// sharedRecipe, termSelf and termInputs are what a run that takes callers of
	// other sessions is found by (indexSharedRunLocked), and what its term is
	// formed from when a call of another session decides to join it. They are set
	// before the run is indexed and never change. inputIDs are the cached results
	// its call's frame refers to, whose session resource requirements a call
	// joining the run reads: read from the frame when first needed
	// (resultInputIDs), which only a call of another session that may join the
	// run needs.
	sharedRecipe digest.Digest
	termSelf     digest.Digest
	termInputs   []digest.Digest
	inputIDsOnce sync.Once
	inputIDs     []sharedResultID
	// joinClosed is set under callsMu when the run stops taking joins: it
	// failed, or published, or every waiter left.
	joinClosed bool
	// attachHold keeps what the publication attaches alive for the producer's
	// session once that session is released.
	attachHold attachHold

	// profOpID is the wcprof op for the shared execution of this call, when
	// profiling is enabled. Waiters record wait events against it.
	profOpID uint64
	// execSpanCtx is the OTel call_exec span for the shared execution, the analog
	// of profOpID for the OTel profiling source. It is minted
	// and stashed under callsMu before this ongoingCall is published, so every
	// joiner has a valid wait target (target-before-primitive). Invalid when
	// telemetry is off.
	execSpanCtx trace.SpanContext
	// pubSpan is the OTel dagql.publishResult span of the result's
	// publication, while it runs.
	pubSpan trace.Span
	// publication is where the run's publication began, once it has: a wait on
	// the run that goes on through it ends as two (endCallWait). Set once under
	// callsMu, and never changed.
	publication *runPublication

	// profSkip snapshots the target call's frame ProfileSkip at claim time (oc.res
	// is not yet set when joiners wait). Every singleflight wait checks this
	// TARGET flag — never the waiter's own — so a wait is emitted iff the target's
	// call_exec/native op was, keeping mint and wait consistent and dangle-proof.
	profSkip bool

	// waits are the waits this call's work has on other runs and on lazy
	// evaluations (the wait graph). Guarded by callsMu.
	waits waitSet

	// workEnded is set under callsMu when the call's resolver has returned. What
	// the work left running, such as a service, makes requests under the call
	// that wait on nothing the call's end depends on.
	workEnded bool

	res *sharedResult
}

func (oc *ongoingCall) waitSet() *waitSet { return &oc.waits }

// runPublication is the beginning of a run's publication: when it began, and
// the op and the span that record it, which a wait on the run through the
// publication targets.
type runPublication struct {
	at      time.Time
	opID    uint64
	spanCtx trace.SpanContext
}

func (oc *ongoingCall) waitEnded() bool { return oc.workEnded }

func (oc *ongoingCall) waitReuseDeclined() bool { return oc.persistDecline.isReuseDeclined() }

// retireOngoingCallLocked closes the run oc to joins: it removes oc from
// ongoingCalls if it is still the published call for its keys, since a
// successor that took the keys over keeps its entry, and from the indexes of
// shared runs. callsMu must be held.
func (c *Cache) retireOngoingCallLocked(oc *ongoingCall) {
	if c.ongoingCalls[oc.callConcurrencyKeys] == oc {
		delete(c.ongoingCalls, oc.callConcurrencyKeys)
	}
	// A run that ends takes no join from any session.
	oc.joinClosed = true
	c.unindexSharedRunLocked(oc)
}

// errJoinedCallDeclinedReuse tells a caller that joined a call whose resolver
// declined reuse (DeclineReuse) that the call's result isn't its own: it runs
// the call itself (getOrInitCallTakingOver).
var errJoinedCallDeclinedReuse = errors.New("the call it joined declined reuse of its result")

// releaseJoinersOfDeclinedReuse is the call's DeclineReuse: it takes oc out of
// ongoingCalls, so no caller joins it from now on, and releases the callers
// that joined it. Called once, by the resolver, so the channel closes once.
func (c *Cache) releaseJoinersOfDeclinedReuse(oc *ongoingCall) {
	c.callsMu.Lock()
	defer c.callsMu.Unlock()
	c.retireOngoingCallLocked(oc)
	// What the run does from here is not for the waiters of other sessions
	// either, whose copies of it end before it goes on. Each is marked in this hold
	// of callsMu, before any is woken, so that no exclusion claims it from now on.
	for _, fw := range oc.foreignWaitersLocked() {
		fw.releasedByDecline = true
		cutCopyLocked(fw)
	}
	close(oc.reuseDeclinedCh)
}

// clientScopeSessionClosed reports whether ctx runs under a client scope whose
// session has been removed.
func clientScopeSessionClosed(ctx context.Context) bool {
	scope, ok := engine.ClientScopeFromContext(ctx)
	return ok && scope.Lease().SessionClosed()
}

// logProducerRemovedOutcome records how shared work running under ctx ended
// when the session it runs under had been removed: if it succeeded, its
// waiters keep the value; if it failed, waiters still waiting may take it
// over. It tells how often letting such work run, rather than cancelling it at
// removal, pays off. Callers log each piece of work's final outcome once.
func logProducerRemovedOutcome(ctx context.Context, work, key string, err error) {
	scope, ok := engine.ClientScopeFromContext(ctx)
	if !ok || !scope.Lease().SessionClosed() {
		return
	}
	if err != nil {
		slog.InfoContext(ctx, "shared work failed after its producer's session was removed",
			"work", work, "key", key, "producerSession", scope.SessionID(), "error", err)
		return
	}
	slog.InfoContext(ctx, "shared work succeeded after its producer's session was removed",
		"work", work, "key", key, "producerSession", scope.SessionID())
}

func (oc *ongoingCall) releaseSharedWorkLeases(ctx context.Context) error {
	if oc == nil {
		return nil
	}
	var err error
	oc.releaseSharedWorkLeasesOnce.Do(func() {
		if oc.releaseOperationLeaseFn != nil {
			err = oc.releaseOperationLeaseFn(ctx)
		}
		oc.clientScopeLease.Release()
	})
	return err
}

// newDetachedResult creates a non-cache-backed Result from an explicit call
// frame and value. The result holds a clone of the frame, which shares the
// frame's strings: the frame is one the cache or another result holds, not
// one built from a request (NewResultForCall detaches those).
func newDetachedResult[T Typed](call *ResultCall, self T) Result[T] {
	return newResultWithFrame(call.clone(), self)
}

// newResultWithFrame creates a non-cache-backed Result that holds resultCall
// itself, which the caller must not use again.
func newResultWithFrame[T Typed](resultCall *ResultCall, self T) Result[T] {
	return Result[T]{
		shared: &sharedResult{
			self:       self,
			resultCall: resultCall,
			hasValue:   true,
		},
	}
}

// normalizePendingResultCallRefs resolves each ref in frame given by its call
// to the result sessionID would be served for that call (resultIDForCall).
func (c *Cache) normalizePendingResultCallRefs(ctx context.Context, sessionID string, frame *ResultCall) error {
	if err := c.normalizePendingResultCallRefsWithSeen(ctx, sessionID, frame, map[*ResultCall]struct{}{}); err != nil {
		return err
	}
	// Resolving a ref drops the call it embedded, so the frame is measured
	// again, once, before it is published.
	frame.sealBytes()
	return nil
}

// canonicalEquivalentSharedResultLocked picks the canonical equivalent of res
// from its output classes, falling back to res itself when no candidate is
// selectable. requireCleanAttachment restricts candidates to results whose
// dependency attachment finished cleanly: publication adoption skips the
// attach barrier and commits persistence at the handoff without re-checking
// attachment, so adoption must never swap to a result whose attachment could
// still fail. It only reads the e-graph: the caller holds egraphMu for
// reading or writing.
func (c *Cache) canonicalEquivalentSharedResultLocked(sessionID string, res *sharedResult, nowUnix int64, requireCleanAttachment bool) *sharedResult {
	if res == nil || res.id == 0 {
		return nil
	}

	candidates := newSharedResultSet()
	for outputEqID := range c.outputEqClassRootsLocked(res.id) {
		c.appendOutputEqClassResultsLocked(candidates, outputEqID, nowUnix, nil)
	}
	if requireCleanAttachment {
		clean := newSharedResultSet()
		for cand := range candidates.Items() {
			if cand.attachmentState() == resultAttachmentClean {
				clean.Insert(cand)
			}
		}
		candidates = clean
	}

	if canonical := c.selectLookupCandidateForSessionLocked(sessionID, candidates); canonical != nil {
		return canonical
	}
	return res
}

func (c *Cache) normalizePendingResultCallRefsWithSeen(ctx context.Context, sessionID string, frame *ResultCall, seen map[*ResultCall]struct{}) error {
	if frame == nil {
		return nil
	}
	if _, ok := seen[frame]; ok {
		return fmt.Errorf("cycle while normalizing pending call refs")
	}
	seen[frame] = struct{}{}
	defer delete(seen, frame)

	if err := c.normalizePendingResultCallRefWithSeen(ctx, sessionID, frame.Receiver, seen); err != nil {
		return fmt.Errorf("receiver: %w", err)
	}
	if frame.Module != nil {
		if err := c.normalizePendingResultCallRefWithSeen(ctx, sessionID, frame.Module.ResultRef, seen); err != nil {
			return fmt.Errorf("module: %w", err)
		}
	}
	for _, arg := range frame.Args {
		if arg == nil {
			continue
		}
		if err := c.normalizePendingResultCallLiteralWithSeen(ctx, sessionID, arg.Value, seen); err != nil {
			return fmt.Errorf("arg %q: %w", arg.Name, err)
		}
	}
	for _, input := range frame.ImplicitInputs {
		if input == nil {
			continue
		}
		if err := c.normalizePendingResultCallLiteralWithSeen(ctx, sessionID, input.Value, seen); err != nil {
			return fmt.Errorf("implicit input %q: %w", input.Name, err)
		}
	}
	return nil
}

func (c *Cache) normalizePendingResultCallRefWithSeen(ctx context.Context, sessionID string, ref *ResultCallRef, seen map[*ResultCall]struct{}) error {
	if ref == nil {
		return nil
	}
	if err := ref.Validate(); err != nil {
		return err
	}
	if ref.Call == nil {
		return nil
	}
	if err := c.normalizePendingResultCallRefsWithSeen(ctx, sessionID, ref.Call, seen); err != nil {
		return err
	}
	resultID, err := c.resultIDForCall(ctx, sessionID, ref.Call)
	if err != nil {
		return err
	}
	ref.ResultID = uint64(resultID)
	if lookup, err := c.sharedResultByResultID(ctx, "", resultID, sharedResultLookupExact); err == nil {
		ref.shared = lookup.res
	}
	ref.Call = nil
	return nil
}

func (c *Cache) normalizePendingResultCallLiteralWithSeen(ctx context.Context, sessionID string, lit *ResultCallLiteral, seen map[*ResultCall]struct{}) error {
	if lit == nil {
		return nil
	}
	switch lit.Kind {
	case ResultCallLiteralKindResultRef:
		return c.normalizePendingResultCallRefWithSeen(ctx, sessionID, lit.ResultRef, seen)
	case ResultCallLiteralKindList:
		for _, item := range lit.ListItems {
			if err := c.normalizePendingResultCallLiteralWithSeen(ctx, sessionID, item, seen); err != nil {
				return err
			}
		}
	case ResultCallLiteralKindObject:
		for _, field := range lit.ObjectFields {
			if field == nil {
				continue
			}
			if err := c.normalizePendingResultCallLiteralWithSeen(ctx, sessionID, field.Value, seen); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Cache) AttachResult(ctx context.Context, sessionID string, resolver TypeResolver, res AnyResult) (AnyResult, error) {
	if sessionID == "" {
		return nil, errors.New("attach result: empty session ID")
	}
	op, err := c.beginSessionOperation(sessionID)
	if err != nil {
		return nil, fmt.Errorf("attach result: %w", err)
	}
	attached, attachErr := c.attachResult(ctx, sessionID, resolver, res)
	if op.finish(attachErr == nil && attached != nil) {
		return nil, fmt.Errorf("attach result: %w: %q", ErrCacheSessionReleased, sessionID)
	}
	return attached, attachErr
}

func (c *Cache) attachResult(ctx context.Context, sessionID string, resolver TypeResolver, res AnyResult) (AnyResult, error) {
	if sessionID == "" {
		return nil, errors.New("attach result: empty session ID")
	}
	if resolver == nil {
		return nil, errors.New("attach result: type resolver is nil")
	}
	if res == nil {
		return nil, nil
	}
	shared := res.cacheSharedResult()
	if shared == nil {
		return nil, fmt.Errorf("attach dependency result: missing shared result")
	}
	if objVal, ok := res.(AnyObjectResult); ok {
		shared.setObjClass(objVal.ObjectType())
	}
	if shared.id != 0 {
		// Claim first, under the graph lock, before the unlocked refresh
		// below: a successful claim pins the result for the rest of the
		// attachment, so another session's release cannot collect it
		// between here and the refresh. The claim checks the caller's
		// session tombstone before registration, so the caller's own
		// release fails here with the release refusal; a claim that finds
		// the result already collected fails the attachment loudly, and
		// that is an invariant violation by the caller rather than a case
		// to handle - every production acquisition path claims at
		// acquisition or reaches the result through a claimed one, whose
		// dependency edges pin it.
		if err := c.trackSessionResult(ctx, sessionID, res, true); err != nil {
			return nil, fmt.Errorf("attach dependency result: claim cache-backed result: %w", err)
		}
		loaded, err := c.ensurePersistedHitValueLoaded(ctx, resolver, res)
		if err != nil {
			return nil, fmt.Errorf("attach dependency result: refresh cache-backed value: %w", err)
		}
		touchSharedResultLastUsed(shared, time.Now().UnixNano())
		c.traceAttachResultReusedCacheBacked(ctx, sessionID, shared)
		return loaded, nil
	}
	frame := shared.loadResultCall()
	if frame == nil {
		return nil, fmt.Errorf("attach dependency result: missing result call frame")
	}
	req := &CallRequest{
		ResultCall: frame.clone(),
	}
	if err := c.normalizePendingResultCallRefs(ctx, sessionID, req.ResultCall); err != nil {
		return nil, fmt.Errorf("attach dependency result: normalize pending result call refs: %w", err)
	}
	shared.storeResultCall(req.ResultCall)
	c.traceResultCallFrameUpdated(ctx, shared, "attach_result_normalized", frame, req.ResultCall)

	callDigest, err := req.deriveRecipeDigest(c)
	if err != nil {
		return nil, fmt.Errorf("attach dependency result: derive request digest: %w", err)
	}
	requestSelf, requestInputRefs, err := req.selfDigestAndInputRefs(c)
	if err != nil {
		return nil, fmt.Errorf("attach dependency result: derive request term digests: %w", err)
	}
	requestInputs := make([]digest.Digest, 0, len(requestInputRefs))
	for _, ref := range requestInputRefs {
		dig, err := ref.inputDigest(c)
		if err != nil {
			return nil, fmt.Errorf("attach dependency result: derive request term input digest: %w", err)
		}
		requestInputs = append(requestInputs, dig)
	}

	hitRes, hit, err := c.lookupCacheForRequest(ctx, sessionID, resolver, req, callDigest, requestSelf, requestInputs, requestInputRefs)
	if err != nil {
		return nil, fmt.Errorf("attach dependency result: %w", err)
	}
	if hit {
		c.registerLazyEvaluation(hitRes.cacheSharedResult(), hitRes)
		return hitRes, nil
	}

	oc := &ongoingCall{
		val: res,
	}
	if err := c.initCompletedResult(ctx, resolver, oc, req, sessionID); err != nil {
		// An adoption whose losing value failed to release still holds the
		// adopted entry: release that hold, as the claim error below does.
		return nil, errors.Join(
			fmt.Errorf("attach dependency result: %w", err),
			c.releaseOngoingCallHandoff(ctx, oc),
		)
	}
	if oc.res == nil {
		return nil, fmt.Errorf("attach dependency result: completed without initialized result")
	}
	if err := c.trackSessionResult(ctx, sessionID, Result[Typed]{shared: oc.res}, false); err != nil {
		return nil, errors.Join(
			fmt.Errorf("attach dependency result: claim initialized result: %w", err),
			c.releaseOngoingCallHandoff(ctx, oc),
		)
	}
	if relErr := c.releaseOngoingCallHandoff(ctx, oc); relErr != nil {
		return nil, fmt.Errorf("attach dependency result: release publication hold: %w", relErr)
	}
	touchSharedResultLastUsed(oc.res, time.Now().UnixNano())

	attachedRes := Result[Typed]{shared: oc.res}
	attached, err := c.ensurePersistedHitValueLoaded(ctx, resolver, attachedRes)
	if err != nil {
		return nil, fmt.Errorf("attach dependency result: normalize attached result: %w", err)
	}
	attachedShared := attached.cacheSharedResult()
	if attachedShared == nil || attachedShared.id == 0 {
		return nil, fmt.Errorf("attach dependency result: attached result missing shared result ID")
	}
	return attached, nil
}

// AddExplicitDependency records a retention edge from parent to dep after
// parent has already been published, so dep stays alive as long as parent's
// cache entry does. The dep may carry session-resource requirements even
// though the parent has settled: the recompute cascades the grown required
// set to the parent and every ancestor deriving its set from it, each growth
// bumps the affected result's requirement generation, and serve paths
// compare that generation against their selection-time capture, so a hit
// selected before the edge landed cannot be served under the old, smaller
// required set.
func (c *Cache) AddExplicitDependency(ctx context.Context, parent AnyResult, dep AnyResult, reason string) error {
	return c.addExplicitDependency(ctx, parent, dep, reason)
}

func (c *Cache) addExplicitDependency(ctx context.Context, parent AnyResult, dep AnyResult, reason string) error {
	return c.addExplicitDependencies(ctx, parent, []AnyResult{dep}, reason)
}

// addExplicitDependencies records a retention edge from parent to each dep in
// one egraphMu critical section, recomputing the required sets once for all
// of them rather than once per edge.
func (c *Cache) addExplicitDependencies(ctx context.Context, parent AnyResult, deps []AnyResult, reason string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if parent == nil {
		return nil
	}
	depShareds := make([]*sharedResult, 0, len(deps))
	for _, dep := range deps {
		if dep == nil {
			continue
		}
		depShared := dep.cacheSharedResult()
		if depShared == nil || depShared.id == 0 {
			return fmt.Errorf("add explicit dependency: dep %T is not an attached result in this cache", dep)
		}
		depShareds = append(depShareds, depShared)
	}
	if len(depShareds) == 0 {
		return nil
	}

	parentShared := parent.cacheSharedResult()
	if parentShared == nil || parentShared.id == 0 {
		return fmt.Errorf("add explicit dependency: parent %T is not an attached result in this cache", parent)
	}
	c.lockGraphFor(ctx, workDependency)
	defer c.egraphMu.Unlock()

	// Numeric result IDs are engine-lifetime unique, so registration under
	// the ID means release has not collected the result in the meantime.
	if _, found := c.resultsByID[parentShared.id]; !found {
		return fmt.Errorf("add explicit dependency: parent result %d was already collected", parentShared.id)
	}
	for _, depShared := range depShareds {
		if _, found := c.resultsByID[depShared.id]; !found {
			return fmt.Errorf("add explicit dependency: dep result %d was already collected", depShared.id)
		}
	}
	return c.addExplicitDependenciesLocked(ctx, parentShared, depShareds, reason)
}

func (c *Cache) addExplicitDependencyLocked(
	ctx context.Context,
	parentRes *sharedResult,
	depRes *sharedResult,
	reason string,
) error {
	return c.addExplicitDependenciesLocked(ctx, parentRes, []*sharedResult{depRes}, reason)
}

func (c *Cache) addExplicitDependenciesLocked(
	ctx context.Context,
	parentRes *sharedResult,
	deps []*sharedResult,
	reason string,
) error {
	if parentRes == nil {
		return nil
	}
	c.noteSavedEntryLocked(parentRes.id)
	added := false
	for _, depRes := range deps {
		if depRes == nil || depRes.id == parentRes.id {
			continue
		}
		if !parentRes.deps.add(depRes.id) {
			continue
		}
		parentRes.dependencyOwnershipRevision++
		c.rememberDependencyEdgeLocked(parentRes, depRes)
		c.incrementIncomingOwnershipLocked(ctx, depRes)
		c.traceExplicitDepAdded(ctx, parentRes.id, depRes.id, reason)
		added = true
	}
	if !added {
		return nil
	}

	// The new deps can extend the parent's stored required set, and every
	// result already depending on the parent derives its own stored set from
	// it, so a change must cascade upward through depParents until the sets
	// stop changing. At publication time the parent is fresh and has no
	// depParents; the cascade matters for a retention edge added to an
	// already-published result. The cascade runs inside the same egraphMu
	// critical section as the edge insertion and terminates because a
	// re-enqueue requires a strict change and the sets are bounded. Running
	// it once after all the edges keeps a result with many deps linear in
	// them. Each change bumps that result's requirement generation, which is
	// what serve-time re-validation compares against its selection-time
	// capture.
	queue := []*sharedResult{parentRes}
	for len(queue) > 0 {
		res := queue[0]
		queue = queue[1:]
		changed, err := c.recomputeRequiredSessionResourcesLocked(res)
		if err != nil {
			return err
		}
		if !changed {
			continue
		}
		for _, ancestorID := range res.depParents {
			if ancestor := c.resultsByID[ancestorID]; ancestor != nil {
				queue = append(queue, ancestor)
			}
		}
	}

	return nil
}

// rememberDependencyEdgeLocked records that parentRes depends on depRes,
// which its deps already name: depRes's reverse edge, and its hold in the
// pool if parentRes is there. Requires egraphMu for writing.
func (c *Cache) rememberDependencyEdgeLocked(parentRes *sharedResult, depRes *sharedResult) {
	c.poolDependencyLocked(parentRes, depRes, 1)
	if parentRes == nil || depRes == nil || parentRes.id == 0 || depRes.id == 0 || parentRes.id == depRes.id {
		return
	}
	if depRes.depParents.add(parentRes.id) {
		c.dependencyEdges++
	}
}

// forgetDependencyEdgeLocked forgets that the entry numbered parentID
// depends on the one numbered depID, which its deps no longer name, or won't
// once the caller has forgotten them all: the reverse edge, and the hold in
// the pool if the parent is there. Requires egraphMu for writing.
func (c *Cache) forgetDependencyEdgeLocked(parentID sharedResultID, depID sharedResultID) {
	depRes := c.resultsByID[depID]
	c.poolDependencyLocked(c.resultsByID[parentID], depRes, -1)
	if depRes == nil {
		return
	}
	if depRes.depParents.remove(parentID) {
		c.dependencyEdges--
	}
}

type Result[T Typed] struct {
	// shared points at immutable payload + lifecycle state shared by all per-call Result values.
	shared *sharedResult

	// per-call cache-hit signal for callers/tests.
	hitCache bool

	// derefView means the result should present the dereferenced view of a
	// nullable/shared wrapper payload while keeping the same sharedResult.
	derefView bool

	// nullableWrapped means the result should present the same shared payload as
	// a nullable wrapper view while keeping the same sharedResult.
	nullableWrapped bool
}

var _ AnyResult = Result[Typed]{}

func (r Result[T]) Type() *ast.Type {
	self := r.shared.loadSelf()
	if r.shared == nil || self == nil {
		var zero T
		return zero.Type()
	}
	if r.nullableWrapped {
		var innerType *ast.Type
		if r.derefView {
			if inner, ok := derefTyped(self); ok && inner != nil {
				innerType = inner.Type()
			}
		} else {
			innerType = self.Type()
		}
		if innerType != nil {
			cp := *innerType
			cp.NonNull = false
			return &cp
		}
	}
	if r.derefView {
		if inner, ok := derefTyped(self); ok && inner != nil && inner.Type() != nil {
			cp := *inner.Type()
			cp.NonNull = true
			return &cp
		}
	}
	return self.Type()
}

// ID returns the runtime handle ID of the instance.
func (r Result[T]) ID() (*call.ID, error) {
	if r.shared == nil {
		return nil, fmt.Errorf("result has no shared payload")
	}
	if r.shared.id == 0 {
		return nil, fmt.Errorf("result %T is detached", r.Self())
	}
	typ := r.Type()
	if typ == nil {
		return nil, fmt.Errorf("result %T has no type", r.Self())
	}
	return call.NewEngineResultID(uint64(r.shared.id), call.NewType(typ)), nil
}

func (r Result[T]) RecipeID(ctx context.Context) (*call.ID, error) {
	call := r.shared.loadResultCall()
	if r.shared == nil || call == nil {
		return nil, fmt.Errorf("result %T has no call frame", r.Self())
	}
	c, err := EngineCache(ctx)
	if err != nil {
		return nil, err
	}
	return call.recipeID(ctx, c)
}

func (r Result[T]) RecipeDigest(ctx context.Context) (digest.Digest, error) {
	call := r.shared.loadResultCall()
	if r.shared == nil || call == nil {
		return "", fmt.Errorf("result %T has no call frame", r.Self())
	}
	c, err := EngineCache(ctx)
	if err != nil {
		return "", err
	}
	return call.deriveRecipeDigest(c)
}

func (r Result[T]) ContentPreferredDigest(ctx context.Context) (digest.Digest, error) {
	call := r.shared.loadResultCall()
	if r.shared == nil || call == nil {
		return "", fmt.Errorf("result %T has no call frame", r.Self())
	}
	c, err := EngineCache(ctx)
	if err != nil {
		return "", err
	}
	return call.deriveContentPreferredDigest(c)
}

func (r Result[T]) ResultCall() (*ResultCall, error) {
	call := r.shared.loadResultCall()
	if r.shared == nil || call == nil {
		return nil, fmt.Errorf("result %T has no call frame", r.Self())
	}
	return call.clone(), nil
}

func (r Result[T]) Self() T {
	self, ok := UnwrapAs[T](r.Unwrap())
	if !ok {
		var zero T
		return zero
	}
	return self
}

func (r Result[T]) SetField(field reflect.Value) error {
	return assign(field, r.Self())
}

// Unwrap returns the inner value of the instance.
func (r Result[T]) Unwrap() Typed {
	self := r.shared.loadSelf()
	if r.shared == nil {
		var zero T
		return zero
	}
	if self == nil {
		var zero T
		return zero
	}
	if r.nullableWrapped {
		wrapped := self
		if r.derefView {
			if inner, ok := derefTyped(self); ok && inner != nil {
				wrapped = inner
			}
		}
		return DynamicNullable{
			Elem:  wrapped,
			Value: wrapped,
			Valid: true,
		}
	}
	if r.derefView {
		if inner, ok := derefTyped(self); ok && inner != nil {
			return inner
		}
	}
	return self
}

func (r Result[T]) DerefValue() (AnyResult, bool) {
	self := r.shared.loadSelf()
	if r.derefView {
		return r, true
	}
	if r.nullableWrapped {
		r.nullableWrapped = false
		return r, true
	}
	if r.shared == nil || self == nil {
		return r, true
	}
	inner, valid := derefTyped(self)
	if !valid {
		if _, ok := any(self).(Derefable); ok {
			return nil, false
		}
		return r, true
	}
	if anyRes, ok := inner.(AnyResult); ok {
		return anyRes, true
	}
	return r.resultWithDerefView(), true
}

func (r Result[T]) beginNthValueOperation(ctx context.Context, nth int) (cacheOperation, string, error) {
	if r.shared == nil || r.shared.id == 0 {
		return cacheOperation{}, "", nil
	}
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return cacheOperation{}, "", fmt.Errorf("load %dth value from %T: current client metadata: %w", nth, r.Self(), err)
	}
	if clientMetadata.SessionID == "" {
		return cacheOperation{}, "", fmt.Errorf("load %dth value from %T: empty session ID", nth, r.Self())
	}
	cache, err := EngineCache(ctx)
	if err != nil {
		return cacheOperation{}, "", fmt.Errorf("load %dth value from %T: current dagql cache: %w", nth, r.Self(), err)
	}
	op, err := cache.beginSessionOperation(clientMetadata.SessionID)
	if err != nil {
		return cacheOperation{}, "", fmt.Errorf("load %dth value from %T: %w", nth, r.Self(), err)
	}
	return op, clientMetadata.SessionID, nil
}

func (r Result[T]) NthValue(ctx context.Context, nth int) (ret AnyResult, rerr error) {
	op, sessionID, err := r.beginNthValueOperation(ctx, nth)
	if err != nil {
		return nil, err
	}
	defer func() {
		if op.finish(rerr == nil && ret != nil) {
			ret = nil
			rerr = fmt.Errorf("load %dth value from %T: %w: %q", nth, r.Self(), ErrCacheSessionReleased, sessionID)
		}
	}()

	self := r.Self()
	enumerableSelf, ok := any(self).(Enumerable)
	if !ok {
		return nil, fmt.Errorf("cannot get %dth value from %T", nth, self)
	}
	parentCall := r.shared.loadResultCall()
	if r.shared == nil || parentCall == nil {
		return nil, fmt.Errorf("cannot get %dth value from %T without call frame", nth, self)
	}
	detached, err := enumerableSelf.NthValue(nth, parentCall)
	if err != nil || detached == nil {
		return detached, err
	}
	if r.shared.id == 0 {
		return detached, nil
	}

	if childShared := detached.cacheSharedResult(); childShared != nil && childShared.id != 0 {
		return r.claimCacheBackedNthValue(ctx, nth, self, childShared)
	}

	srv := CurrentDagqlServer(ctx)
	if srv == nil {
		return nil, fmt.Errorf("load %dth value from %T: missing dagql server in context", nth, self)
	}
	if parentCall.Type == nil || parentCall.Type.Elem == nil {
		return nil, fmt.Errorf("cannot get %dth value from %T without element type", nth, self)
	}
	req := &CallRequest{
		ResultCall: parentCall.fork(),
		ListItem:   true,
	}
	req.Type = req.Type.Elem.clone()
	req.Receiver = &ResultCallRef{ResultID: uint64(r.shared.id), shared: r.shared}
	req.Nth = int64(nth)
	if shared := detached.cacheSharedResult(); shared != nil && shared.id == 0 {
		shared.storeResultCall(req.ResultCall.clone())
	}
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("load %dth value from %T: current client metadata: %w", nth, self, err)
	}
	if clientMetadata.SessionID == "" {
		return nil, fmt.Errorf("load %dth value from %T: empty session ID", nth, self)
	}
	cache, err := EngineCache(ctx)
	if err != nil {
		return nil, fmt.Errorf("load %dth value from %T: current dagql cache: %w", nth, self, err)
	}
	if child := detached.cacheSharedResult(); child != nil {
		// The borrow belongs to this read. The item is shared by every reader
		// of the list, so nothing is stored on it.
		if binding, ok := UnwrapAs[HasPartHostBinding](detached); ok {
			req.inlineBorrow = binding.PartHostBinding()
		}
		if req.inlineBorrow == nil && child.inlineBorrow == nil {
			// An item of a module's list that holds results stays inline in
			// the list, and its attach hook ran when the list was attached,
			// so its row borrows the list's value and the cache doesn't run
			// the hook again. A present optional is looked through.
			item, present := detached.DerefValue()
			if present && item != nil {
				_, list := UnwrapAs[Enumerable](item)
				_, moduleList := any(self).(DynamicResultArrayOutput)
				if list || (moduleList && holdsResults(item)) {
					host := cache.partHostFor(r.shared)
					if r.shared.inlineBorrow != nil {
						host = r.shared.inlineBorrow
					}
					req.inlineBorrow = host.at(host.path.Field("items").Index(nth - 1))
				}
			}
		}
	}
	return cache.GetOrInitCall(ctx, clientMetadata.SessionID, srv, req, func(context.Context) (AnyResult, error) {
		return detached, nil
	})
}

// claimCacheBackedNthValue returns an element that already has its own cache
// row: reconstructed through the resolver and claimed by the caller's session.
func (r Result[T]) claimCacheBackedNthValue(ctx context.Context, nth int, self T, childShared *sharedResult) (AnyResult, error) {
	srv := CurrentDagqlServer(ctx)
	if srv == nil {
		return nil, fmt.Errorf("load %dth value from %T: missing dagql server in context", nth, self)
	}
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("load %dth value from %T: current client metadata: %w", nth, self, err)
	}
	if clientMetadata.SessionID == "" {
		return nil, fmt.Errorf("load %dth value from %T: empty session ID", nth, self)
	}
	cache, err := EngineCache(ctx)
	if err != nil {
		return nil, fmt.Errorf("load %dth value from %T: current dagql cache: %w", nth, self, err)
	}
	touchSharedResultLastUsed(childShared, time.Now().UnixNano())
	retResAny, err := wrapSharedResultWithResolver(ctx, childShared, true, srv)
	if err != nil {
		return nil, fmt.Errorf("load %dth value from %T: reconstruct result: %w", nth, self, err)
	}
	if err := cache.trackSessionResult(ctx, clientMetadata.SessionID, retResAny, true); err != nil {
		return nil, fmt.Errorf("load %dth value from %T: claim cache-backed result: %w", nth, self, err)
	}
	return retResAny, nil
}

func (r Result[T]) resultWithDerefView() Result[T] {
	r.derefView = true
	r.nullableWrapped = false
	return r
}

func (r Result[T]) withDerefViewAny() AnyResult {
	return r.resultWithDerefView()
}

func (r Result[T]) resultNullableWrapped() Result[T] {
	r.nullableWrapped = true
	return r
}

func (r Result[T]) NullableWrapped() AnyResult {
	return r.resultNullableWrapped()
}

func derefTyped(val Typed) (Typed, bool) {
	derefable, ok := any(val).(Derefable)
	if !ok {
		return nil, false
	}
	return derefable.Deref()
}

// WithContentDigest sets the content identity and optionally attaches the same
// digest under additional informational labels. Existing labelled entries remain.
func (r Result[T]) WithContentDigest(ctx context.Context, contentDigest digest.Digest, additionalLabels ...string) (Result[T], error) {
	if contentDigest == "" {
		return r, fmt.Errorf("set content digest on %T: empty digest", r.Self())
	}
	if r.shared == nil {
		return r, fmt.Errorf("set content digest on %T: missing shared result", r.Self())
	}
	if r.shared.id != 0 {
		cache, err := EngineCache(ctx)
		if err != nil {
			return r, fmt.Errorf("set content digest on %T: current dagql cache: %w", r.Self(), err)
		}
		if err := cache.TeachContentDigest(ctx, r, contentDigest, additionalLabels...); err != nil {
			return r, err
		}
		return r, nil
	}

	state := r.shared.loadPayloadState()
	frame := r.shared.loadResultCall()
	if frame == nil {
		return r, fmt.Errorf("set content digest on %T: missing call frame", r.Self())
	}
	deps := slices.Clone(r.shared.deps)
	r.shared = &sharedResult{
		self:                  state.self,
		isObject:              state.isObject,
		objClass:              state.objClass,
		resultCall:            frame.fork(),
		hasValue:              state.hasValue,
		deps:                  deps,
		sessionResourceHandle: r.shared.sessionResourceHandle,
		requiredSessionResources: func() *set.TreeSet[SessionResourceHandle] {
			if r.shared.requiredSessionResources == nil {
				return nil
			}
			return r.shared.requiredSessionResources.Copy()
		}(),
		persistedEnvelope:  state.persistedEnvelope,
		createdAtUnixNano:  state.createdAtUnixNano,
		lastUsedAtUnixNano: state.lastUsedAtUnixNano,
		cacheUsageSizeByIdentity: func() map[string]int64 {
			if len(r.shared.cacheUsageSizeByIdentity) == 0 {
				return nil
			}
			cp := make(map[string]int64, len(r.shared.cacheUsageSizeByIdentity))
			for id, sz := range r.shared.cacheUsageSizeByIdentity {
				cp[id] = sz
			}
			return cp
		}(),
		cacheUsageRecordTypeByID: func() map[string]string {
			if len(r.shared.cacheUsageRecordTypeByID) == 0 {
				return nil
			}
			cp := make(map[string]string, len(r.shared.cacheUsageRecordTypeByID))
			for id, recordType := range r.shared.cacheUsageRecordTypeByID {
				cp[id] = recordType
			}
			return cp
		}(),
		description: r.shared.description,
		recordType:  r.shared.recordType,
	}
	if len(state.snapshotOwnerLinks) > 0 {
		r.shared.snapshotState().ownerLinks = state.snapshotOwnerLinks
	}
	frame = r.shared.loadResultCall()
	replaced := false
	for i, extra := range frame.ExtraDigests {
		if extra.Label != call.ExtraDigestLabelContent {
			continue
		}
		frame.ExtraDigests[i].Digest = contentDigest
		replaced = true
		break
	}
	if !replaced {
		frame.ExtraDigests = append(frame.ExtraDigests, call.ExtraDigest{
			Label:  call.ExtraDigestLabelContent,
			Digest: contentDigest,
		})
	}
	for _, label := range additionalLabels {
		extra := call.ExtraDigest{Digest: contentDigest, Label: label}
		if !slices.Contains(frame.ExtraDigests, extra) {
			frame.ExtraDigests = append(frame.ExtraDigests, extra)
		}
	}
	return r, nil
}

func (r Result[T]) WithSessionResourceHandle(ctx context.Context, handle SessionResourceHandle) (Result[T], error) {
	if err := ctx.Err(); err != nil {
		return r, err
	}
	if handle == "" {
		return r, fmt.Errorf("set session resource handle on %T: empty handle", r.Self())
	}
	if r.shared == nil {
		return r, fmt.Errorf("set session resource handle on %T: missing shared result", r.Self())
	}
	if r.shared.id != 0 {
		cache, err := EngineCache(ctx)
		if err != nil {
			return r, fmt.Errorf("set session resource handle on %T: current dagql cache: %w", r.Self(), err)
		}
		read := cache.readGraphAs(workDependency)
		defer read.Unlock()

		// Numeric result IDs are engine-lifetime unique, so a registered ID
		// still names this exact result.
		if _, found := cache.resultsByID[r.shared.id]; !found {
			return r, fmt.Errorf("set session resource handle on %T: result %d was already collected", r.Self(), r.shared.id)
		}
		// A registered result may already have been served through the
		// session filter. Changing the handle here would rewrite the
		// result's own requirement outside the egraphMu-guarded recompute
		// that maintains the stored sets and their generations, invisibly
		// to ancestors deriving their sets from it, so only the identical
		// no-op is permitted.
		if r.shared.sessionResourceHandle == handle {
			return r, nil
		}
		return r, fmt.Errorf("set session resource handle on %T: result %d is already attached; its session-resource handle cannot change", r.Self(), r.shared.id)
	}

	state := r.shared.loadPayloadState()
	frame := r.shared.loadResultCall()
	deps := slices.Clone(r.shared.deps)
	reqs := set.NewTreeSet(compareSessionResourceHandles)
	if r.shared.requiredSessionResources != nil {
		reqs = r.shared.requiredSessionResources.Copy()
	}
	reqs.Insert(handle)
	r.shared = &sharedResult{
		self:                     state.self,
		isObject:                 state.isObject,
		objClass:                 state.objClass,
		resultCall:               frame,
		hasValue:                 state.hasValue,
		deps:                     deps,
		sessionResourceHandle:    handle,
		requiredSessionResources: reqs,
		persistedEnvelope:        state.persistedEnvelope,
		createdAtUnixNano:        state.createdAtUnixNano,
		lastUsedAtUnixNano:       state.lastUsedAtUnixNano,
		cacheUsageSizeByIdentity: func() map[string]int64 {
			if len(r.shared.cacheUsageSizeByIdentity) == 0 {
				return nil
			}
			cp := make(map[string]int64, len(r.shared.cacheUsageSizeByIdentity))
			for id, sz := range r.shared.cacheUsageSizeByIdentity {
				cp[id] = sz
			}
			return cp
		}(),
		cacheUsageRecordTypeByID: func() map[string]string {
			if len(r.shared.cacheUsageRecordTypeByID) == 0 {
				return nil
			}
			cp := make(map[string]string, len(r.shared.cacheUsageRecordTypeByID))
			for id, recordType := range r.shared.cacheUsageRecordTypeByID {
				cp[id] = recordType
			}
			return cp
		}(),
		description: r.shared.description,
		recordType:  r.shared.recordType,
	}
	if len(state.snapshotOwnerLinks) > 0 {
		r.shared.snapshotState().ownerLinks = state.snapshotOwnerLinks
	}
	if frame != nil {
		r.shared.storeResultCall(frame.fork())
	}
	return r, nil
}

// WithContentDigestAny is WithContentDigest but returns an AnyResult, required
// for polymorphic code paths like module function call plumbing.
func (r Result[T]) WithContentDigestAny(ctx context.Context, customDigest digest.Digest, additionalLabels ...string) (AnyResult, error) {
	return r.WithContentDigest(ctx, customDigest, additionalLabels...)
}

func (r Result[T]) WithSessionResourceHandleAny(ctx context.Context, handle SessionResourceHandle) (AnyResult, error) {
	return r.WithSessionResourceHandle(ctx, handle)
}

// String returns the instance in Class@sha256:... format.
func (r Result[T]) String() string {
	typ := r.Type()
	if typ == nil {
		return "<nil>@<nil>"
	}
	id, err := r.ID()
	if err != nil {
		return fmt.Sprintf("%s@<detached>", typ.Name())
	}
	enc, err := id.Encode()
	if err != nil {
		return fmt.Sprintf("%s@<encode-error>", typ.Name())
	}
	return fmt.Sprintf("%s@%s", typ.Name(), enc)
}

func (r Result[T]) MarshalJSON() ([]byte, error) {
	id, err := r.ID()
	if err != nil {
		return nil, err
	}
	return json.Marshal(id)
}

func (r Result[T]) HitCache() bool {
	return r.hitCache
}

func (r Result[T]) cacheSharedResult() *sharedResult {
	return r.shared
}

type ObjectResult[T Typed] struct {
	Result[T]
	class Class[T]
}

var _ AnyObjectResult = ObjectResult[Typed]{}

func (r ObjectResult[T]) MarshalJSON() ([]byte, error) {
	return r.Result.MarshalJSON()
}

func (r ObjectResult[T]) DerefValue() (AnyResult, bool) {
	self := r.shared.loadSelf()
	if r.derefView {
		return r, true
	}
	if r.shared == nil || self == nil {
		return r, true
	}
	inner, valid := derefTyped(self)
	if !valid {
		if _, ok := any(self).(Derefable); ok {
			return nil, false
		}
		return r, true
	}
	if anyRes, ok := inner.(AnyResult); ok {
		return anyRes, true
	}
	r.Result = r.Result.resultWithDerefView()
	return r, true
}

func (r ObjectResult[T]) SetField(field reflect.Value) error {
	return assign(field, r.Result)
}

// ObjectType returns the ObjectType of the instance.
func (r ObjectResult[T]) ObjectType() ObjectType {
	return r.class
}

func (r ObjectResult[T]) Receiver(ctx context.Context, srv *Server) (AnyObjectResult, error) {
	if srv == nil {
		return nil, fmt.Errorf("receiver: server is nil")
	}
	ctx = srvToContext(ctx, srv)
	call, err := r.ResultCall()
	if err != nil {
		return nil, err
	}
	if call.Receiver == nil {
		return nil, nil
	}
	if call.Receiver.ResultID == 0 {
		return nil, fmt.Errorf("receiver: result is detached")
	}
	cache, err := EngineCache(srvToContext(ctx, srv))
	if err != nil {
		return nil, fmt.Errorf("receiver: current dagql cache: %w", err)
	}
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("receiver: current client metadata: %w", err)
	}
	if clientMetadata.SessionID == "" {
		return nil, fmt.Errorf("receiver: empty session ID")
	}
	res, err := cache.loadResultByResultID(ctx, clientMetadata.SessionID, srv, call.Receiver.ResultID)
	if err != nil {
		return nil, fmt.Errorf("receiver: load result %d: %w", call.Receiver.ResultID, err)
	}
	obj, ok := res.(AnyObjectResult)
	if !ok {
		return nil, fmt.Errorf("receiver: result %d is %T, not object result", call.Receiver.ResultID, res)
	}
	return obj, nil
}

func (r ObjectResult[T]) WithContentDigest(ctx context.Context, contentDigest digest.Digest, additionalLabels ...string) (ObjectResult[T], error) {
	res, err := r.Result.WithContentDigest(ctx, contentDigest, additionalLabels...)
	if err != nil {
		return ObjectResult[T]{}, err
	}
	return ObjectResult[T]{
		Result: res,
		class:  r.class,
	}, nil
}

func (r ObjectResult[T]) WithSessionResourceHandle(ctx context.Context, handle SessionResourceHandle) (ObjectResult[T], error) {
	res, err := r.Result.WithSessionResourceHandle(ctx, handle)
	if err != nil {
		return ObjectResult[T]{}, err
	}
	return ObjectResult[T]{
		Result: res,
		class:  r.class,
	}, nil
}

// WithContentDigestAny is WithContentDigest but returns an AnyResult, required
// for polymorphic code paths like module function call plumbing.
func (r ObjectResult[T]) WithContentDigestAny(ctx context.Context, customDigest digest.Digest, additionalLabels ...string) (AnyResult, error) {
	res, err := r.Result.WithContentDigest(ctx, customDigest, additionalLabels...)
	if err != nil {
		return nil, err
	}
	return ObjectResult[T]{
		Result: res,
		class:  r.class,
	}, nil
}

func (r ObjectResult[T]) WithSessionResourceHandleAny(ctx context.Context, handle SessionResourceHandle) (AnyResult, error) {
	res, err := r.Result.WithSessionResourceHandle(ctx, handle)
	if err != nil {
		return nil, err
	}
	return ObjectResult[T]{
		Result: res,
		class:  r.class,
	}, nil
}

func (r ObjectResult[T]) objectResultWithDerefView() AnyResult {
	r.Result = r.Result.resultWithDerefView()
	return r
}

func (r ObjectResult[T]) withDerefViewAny() AnyResult {
	return r.objectResultWithDerefView()
}

func (r ObjectResult[T]) NullableWrapped() AnyResult {
	return r.Result.resultNullableWrapped()
}

// onSharedResult is res as an object of r's class. It reads nothing from res,
// so it is safe while res's payload is being installed.
func (r ObjectResult[T]) onSharedResult(res *sharedResult) AnyObjectResult {
	return ObjectResult[T]{Result: Result[T]{shared: res}, class: r.class}
}

func (r ObjectResult[T]) cacheSharedResult() *sharedResult {
	return r.shared
}

type cacheContextKey struct {
	key string
}

// publishingRunContextKey holds the run whose publication a context belongs
// to, which is only the context the run publishes under, not the one its
// callback runs under. It scopes the run's attach hold to the publication:
// work the callback left behind claims nothing through it.
type publishingRunContextKey struct{}

type lazyEvalStackCtxKey struct{}
type lazyEvalStackNode struct {
	id sharedResultID
	// group scopes the recursion refusal to one evaluation group: the
	// resolution phase legitimately re-enters the same result for its
	// metadata group before the requested group is entered, so a
	// result-keyed stack would falsely refuse it. Re-entering the same
	// (result, group) is still refused.
	group  LazyGroupKey
	parent *lazyEvalStackNode
}

// freshValueMade reports whether a value fresh from its resolver has its
// content made: a value that reports its laziness has no computation pending
// (HasLazyEvaluationReporting), and one that doesn't has no lazy evaluation.
// A value with no content to make, such as a scalar, is made.
func freshValueMade(val AnyResult) bool {
	if val == nil {
		return true
	}
	if reporting, ok := UnwrapAs[HasLazyEvaluationReporting](val); ok {
		return !reporting.HasPendingLazyComputation()
	}
	return lazyEvalFuncOfResult(val) == nil
}

func lazyEvalFuncOfResult(val AnyResult) LazyEvalFunc {
	if val == nil {
		return nil
	}
	lazy, ok := UnwrapAs[HasLazyEvaluation](val)
	if !ok {
		return nil
	}
	return lazy.LazyEvalFunc()
}

func (c *Cache) registerLazyEvaluation(shared *sharedResult, val AnyResult) {
	if shared == nil || val == nil {
		return
	}

	c.bindPartHost(shared, val)

	// A parts value never stores its whole-result callback: its per-group
	// callbacks are re-read at attempt start (evaluateGroup), and a stored
	// whole callback would keep HasPendingLazyEvaluation true after every
	// group was consumed through parts-scoped passes. Registration only
	// keeps the whole-group path working for non-parts values, which never
	// use named groups, so the whole-group guards below are the "no
	// attempt on any group" guard for them.
	if _, isParts := UnwrapAs[HasLazyEvaluationParts](val); isParts {
		return
	}

	// A value that can't be lazy has nothing to register, and its entry
	// needs no lazy state.
	if _, ok := UnwrapAs[HasLazyEvaluation](val); !ok {
		return
	}

	lz := shared.lazyState()
	lz.mu.Lock()
	defer lz.mu.Unlock()
	// Read object-side lazy state only when no attempt is in flight, for the
	// same reason evaluateGroup does: callback bodies clear their object-side
	// pointer without holding mu, and attempt retirement under mu orders
	// those writes before a reader that observes no attempt. With an
	// attempt published, a stored callback, pending bookkeeping, or completed
	// evaluation, there is nothing to register.
	g := &lz.whole
	if g.eval != nil || lz.evalComplete ||
		g.attempt != nil || g.syncPending {
		return
	}
	if lazyEval := lazyEvalFuncOfResult(val); lazyEval != nil {
		g.eval = lazyEval
	}
}

func lazyEvalStackFromContext(ctx context.Context) *lazyEvalStackNode {
	stack, _ := ctx.Value(lazyEvalStackCtxKey{}).(*lazyEvalStackNode)
	return stack
}

func lazyEvalStackContains(stack *lazyEvalStackNode, id sharedResultID, group LazyGroupKey) bool {
	for cur := stack; cur != nil; cur = cur.parent {
		if cur.id == id && cur.group == group {
			return true
		}
	}
	return false
}

type resumedCallbackSpan struct {
	trace.Span
	sc trace.SpanContext
	tp trace.TracerProvider
}

func (s resumedCallbackSpan) SpanContext() trace.SpanContext {
	return s.sc
}

func (s resumedCallbackSpan) TracerProvider() trace.TracerProvider {
	return s.tp
}

func lazyEvalErrorCausedByContext(ctx context.Context, err error) bool {
	if err == nil || ctx == nil || ctx.Err() == nil {
		return false
	}
	cause := context.Cause(ctx)
	return (cause != nil && errors.Is(err, cause)) || errors.Is(err, ctx.Err())
}

type lazyAttemptRetry uint8

const (
	lazyRetryNone lazyAttemptRetry = iota
	lazyRetryCanceled
	lazyRetryReleasedSession
)

// waitForLazyEvaluation waits for one attempt and reports whether its outcome
// should be retried. A healthy caller may retry its
// callback context cancellation, or a foreign producer's session release. A
// released producer cannot lead its own retry. The caller's cancellation wins.
func (c *Cache) waitForLazyEvaluation(ctx context.Context, shared *sharedResult, attempt *lazyEvalAttempt) (lazyAttemptRetry, error) {
	// An attempt is published under the lazy state's mu, so the entry has
	// one.
	lz := shared.lazyState()
	select {
	case <-attempt.done:
		lz.mu.Lock()
		waitErr := attempt.err
		retry := attempt.retry
		releasedProducer := attempt.releasedProducer
		attempt.waiters--
		lz.mu.Unlock()
		if retry || releasedProducer != "" {
			if ownCause := context.Cause(ctx); ownCause != nil {
				return lazyRetryNone, ownCause
			}
			var sessionID string
			if md, err := engine.ClientMetadataFromContext(ctx); err == nil {
				sessionID = md.SessionID
			}
			if releasedProducer != "" && sessionID != "" && sessionID != releasedProducer && c.sessionLifecycle(sessionID).lifecycle.Load()&cacheSessionReleasedBit != 0 {
				return lazyRetryNone, fmt.Errorf("%w: %q", ErrCacheSessionReleased, sessionID)
			}
			if releasedProducer == "" || (sessionID != "" && sessionID != releasedProducer) {
				if releasedProducer != "" {
					return lazyRetryReleasedSession, waitErr
				}
				return lazyRetryCanceled, waitErr
			}
		}
		// Tag the failure with the result it belongs to so that an enclosing
		// lazy callback's resume span can tell "a prerequisite failed" apart
		// from "my own deferred work failed". See blockedOnPrerequisite.
		if waitErr != nil {
			waitErr = &prerequisiteEvalError{err: waitErr, resultID: shared.id}
		}
		return lazyRetryNone, waitErr
	case <-ctx.Done():
		waitErr := context.Cause(ctx)
		lz.mu.Lock()
		attempt.waiters--
		lastWaiter := attempt.waiters == 0
		cancel := attempt.cancel
		lz.mu.Unlock()
		if lastWaiter && cancel != nil {
			cancel(waitErr)
		}
		return lazyRetryNone, waitErr
	}
}

// prerequisiteEvalError wraps a lazy-evaluation failure with the identity of
// the result whose evaluation failed. It does not change the error message;
// it only carries provenance so enclosing evaluations can classify cascaded
// failures without forcing prerequisite evaluation order.
type prerequisiteEvalError struct {
	err      error
	resultID sharedResultID
}

func (e *prerequisiteEvalError) Error() string { return e.err.Error() }
func (e *prerequisiteEvalError) Unwrap() error { return e.err }

// blockedOnPrerequisite reports whether err originated from evaluating a
// result other than selfID — i.e. the current result's lazy callback was
// blocked by a failing prerequisite rather than failing its own work.
func blockedOnPrerequisite(err error, selfID sharedResultID) bool {
	var prereq *prerequisiteEvalError
	if !errors.As(err, &prereq) {
		return false
	}
	return prereq.resultID != selfID
}

func (c *Cache) Evaluate(ctx context.Context, results ...AnyResult) error {
	switch len(results) {
	case 0:
		return nil
	case 1:
		return c.evaluateOne(ctx, results[0])
	}

	eg, egCtx := errgroup.WithContext(ctx)
	for _, res := range results {
		res := res
		eg.Go(func() error {
			return c.evaluateOne(egCtx, res)
		})
	}
	return eg.Wait()
}

// OperationCompletedElsewhere is a value that can decode from another
// engine's record, and knows whether that record is of an operation that
// completed there.
type OperationCompletedElsewhere interface{ OperationCompletedElsewhere() bool }

// Sync makes sure res's operation completed, with any error it failed with.
// A local hit's operation completed here, so its sync costs nothing. A
// result merged from another engine's record of an operation that completed
// there has nothing left to complete either: its sync returns at once, and
// its content comes when something reads it, downloaded or computed as any
// read of the result gets it. A result that holds its receiver's parts but
// its own (PersistedPartDelegator), as a Container's withEnvVariable does,
// has its own parts for its operation: its sync completes them and syncs the
// receiver, by the same Sync, and the parts it holds of the receiver come as
// the receiver's would. One whose call drops or covers a part of its
// receiver, as a Container's withoutMount does, syncs the receiver only when
// a receiver below it completed elsewhere, because a sync of a receiver
// pending here would make that part too. Otherwise, as any other result, it
// evaluates as Evaluate does, which computes only the parts it holds.
func (c *Cache) Sync(ctx context.Context, res AnyResult) error {
	if CompletedElsewhere(res) {
		return nil
	}
	receiver, own, every, ok := c.delegatedSync(ctx, res)
	if !ok || !every && !c.completedElsewhereBelow(ctx, receiver) {
		return c.Evaluate(ctx, res)
	}
	if len(own) > 0 {
		if err := c.EvaluateParts(ctx, res, own...); err != nil {
			return err
		}
	}
	return c.Sync(ctx, receiver)
}

// completedElsewhereBelow reports whether res, or a receiver it reaches
// through results that hold their receivers' parts, completed elsewhere.
func (c *Cache) completedElsewhereBelow(ctx context.Context, res AnyResult) bool {
	for !CompletedElsewhere(res) {
		receiver, _, _, ok := c.delegatedSync(ctx, res)
		if !ok {
			return false
		}
		res = receiver
	}
	return true
}

// delegatedSync is, for a result whose family says it holds its receiver's
// parts but own (PersistedPartDelegator), the receiver, those own parts and
// whether it holds every part of the receiver. It reports ok false for any
// other result, and for one whose receiver it can't load, which then
// evaluates whole.
func (c *Cache) delegatedSync(ctx context.Context, res AnyResult) (receiver AnyResult, own []PartKey, every, ok bool) {
	shared := res.cacheSharedResult()
	self, call := shared.loadSelf(), shared.loadResultCall()
	if self == nil || call == nil {
		return nil, nil, false, false
	}
	family, ok := PersistedObjectFamilyFor(self)
	if !ok {
		return nil, nil, false, false
	}
	delegator, ok := family.Transfer.(PersistedPartDelegator)
	if !ok {
		return nil, nil, false, false
	}
	id, own, every, ok := delegator.DelegatedParts(call)
	if !ok {
		return nil, nil, false, false
	}
	server := CurrentDagqlServer(ctx)
	if server == nil {
		return nil, nil, false, false
	}
	receiver, err := c.loadResultByResultID(ctx, "", server, id)
	if err != nil || receiver == nil {
		return nil, nil, false, false
	}
	return receiver, own, every, true
}

// CompletedElsewhere reports whether res was merged from another engine's
// record of an operation that completed there.
func CompletedElsewhere(res AnyResult) bool {
	if res == nil {
		return false
	}
	row := res.cacheSharedResult()
	if row == nil || !row.imported {
		return false
	}
	done, ok := UnwrapAs[OperationCompletedElsewhere](res)
	return ok && done.OperationCompletedElsewhere()
}

func (c *Cache) beginEvaluateOne(ctx context.Context, res AnyResult) (cacheOperation, *sharedResult, error) {
	if c == nil {
		return cacheOperation{}, nil, errors.New("evaluate: nil cache")
	}
	if res == nil {
		return cacheOperation{}, nil, nil
	}
	waiterOp, err := c.beginContextOperation(ctx)
	if err != nil {
		return cacheOperation{}, nil, fmt.Errorf("evaluate: %w", err)
	}

	shared := res.cacheSharedResult()
	if shared == nil || shared.id == 0 {
		waiterOp.finish(false)
		return cacheOperation{}, nil, fmt.Errorf("evaluate %T: detached result", res)
	}
	return waiterOp, shared, nil
}

func (c *Cache) evaluateOne(ctx context.Context, res AnyResult) (rerr error) {
	waiterOp, shared, err := c.beginEvaluateOne(ctx, res)
	if err != nil {
		return err
	}
	if shared == nil {
		return nil
	}
	defer func() {
		if waiterOp.finish(rerr == nil) {
			rerr = fmt.Errorf("evaluate: %w: %q", ErrCacheSessionReleased, waiterOp.sessionID)
		}
	}()

	// Work read the entry once it asked for it, though the entry may still
	// be running.
	c.recordPartRead(ctx, shared.id, nil)
	// The entry's evaluation is its own call's work, which reads for it.
	ctx = outsideCountedReads(ctx)
	watch := partReselectWatch{loop: "evaluateOne"}
	for {
		watch.again(ctx, shared, PersistedPartAddress{})
		err := c.evaluateResolved(ctx, res, shared, nil)
		if partCanReselect(err) {
			watch.refused(err)
			continue
		}
		if err == nil {
			c.recordWorkloadUse(ctx, shared, nil)
		}
		return err
	}
}

// EvaluateParts forces only the named parts of one result. On a value
// that does not implement HasLazyEvaluationParts every part is filled by
// the whole-result group, so this degenerates to Evaluate; the same
// conservative fallback applies when no parts are named.
func (c *Cache) EvaluateParts(ctx context.Context, res AnyResult, parts ...PartKey) (rerr error) {
	waiterOp, shared, err := c.beginEvaluateOne(ctx, res)
	if err != nil {
		return err
	}
	if shared == nil {
		return nil
	}
	defer func() {
		if waiterOp.finish(rerr == nil) {
			rerr = fmt.Errorf("evaluate: %w: %q", ErrCacheSessionReleased, waiterOp.sessionID)
		}
	}()

	// Work read the parts once it asked for them, though they may still be
	// being made.
	c.recordPartRead(ctx, shared.id, parts)
	// The entry's evaluation is its own call's work, which reads for it.
	ctx = outsideCountedReads(ctx)
	watch := partReselectWatch{loop: "EvaluateParts"}
	for {
		watch.again(ctx, shared, PersistedPartAddress{})
		err := c.evaluateResolved(ctx, res, shared, parts)
		if partCanReselect(err) {
			watch.refused(err)
			continue
		}
		if err == nil {
			c.recordWorkloadUse(ctx, shared, parts)
		}
		return err
	}
}

// evaluateResolved routes one attached result's demand to its evaluation
// groups: the whole-result group for plain lazy values, the resolved
// named groups for parts values. nil or empty parts means "everything".
func (c *Cache) evaluateResolved(ctx context.Context, res AnyResult, shared *sharedResult, parts []PartKey) error {
	if c.usesPartAcquisition(ctx, res, shared) {
		return c.evaluateAcquiredParts(ctx, res, shared, parts)
	}
	if lz := shared.lazy.Load(); lz != nil {
		lz.mu.Lock()
		complete := lz.evalComplete
		lz.mu.Unlock()
		if complete {
			return nil
		}
	}

	partsVal, ok := UnwrapAs[HasLazyEvaluationParts](res)
	if !ok {
		return c.evaluateGroup(ctx, res, shared, LazyGroupWhole, nil)
	}

	// Resolution runs outside the lazy state's mu: it may re-enter the cache to settle
	// the value's own metadata part before mapping positional parts.
	all := len(parts) == 0
	var resolveParts []PartKey
	if !all {
		resolveParts = parts
	}
	groups, err := partsVal.ResolveLazyEvalGroups(ctx, res, resolveParts)
	if err != nil {
		return err
	}
	if len(groups) == 0 {
		// Cache-side group state can outlive the value's own view of its
		// deferred work: a body that succeeded consumes the object-side
		// work (clearing the value's op entirely once the last group is
		// consumed) while its attempt's bookkeeping is still in flight or
		// failed and pending retry. A resolver can then no longer name
		// any group, and evaluating nothing would report success - or
		// latch completion below - over unfinished bookkeeping. Route the
		// demand to every group with live cache-side state instead: those
		// evaluations join the in-flight attempt or retry only the
		// bookkeeping (their bodies are consumed), never a body.
		groups = shared.pendingLazyGroups()
	}
	// ResolveLazyEvalGroups completes any metadata prerequisite before it
	// returns, so independent resolved groups can start together here.
	switch len(groups) {
	case 0:
	case 1:
		if err := c.evaluateGroup(ctx, res, shared, groups[0], partsVal); err != nil {
			return err
		}
	default:
		eg, egCtx := errgroup.WithContext(ctx)
		for _, group := range groups {
			group := group
			eg.Go(func() error {
				return c.evaluateGroup(egCtx, res, shared, group, partsVal)
			})
		}
		if err := eg.Wait(); err != nil {
			return err
		}
	}

	if all {
		// Only the all-groups pass may set the result-level latch: the
		// group set is final only once metadata is settled, which the
		// resolution above performed before returning the set. The latch
		// additionally requires every KNOWN group state settled - not
		// just the resolved set - so completion can never be recorded
		// while any group still has an attempt, pending bookkeeping, or
		// an armed callback.
		lz := shared.lazyState()
		lz.mu.Lock()
		settled := lz.whole.settled()
		if settled {
			for _, g := range lz.partGroups {
				if !g.settled() {
					settled = false
					break
				}
			}
		}
		if settled {
			for _, group := range groups {
				if !lz.groupStateLocked(group).complete {
					settled = false
					break
				}
			}
		}
		if settled {
			lz.evalComplete = true
		}
		lz.mu.Unlock()
	}
	return nil
}

// settled reports that the group has no live cache-side work: no
// published attempt, no pending bookkeeping, no armed stored callback.
// The lazy state's mu must be held.
func (g *lazyGroupState) settled() bool {
	return g.attempt == nil && !g.syncPending && g.eval == nil
}

// partsEvaluationPartialLocked reports whether a successful parts attempt
// left other work on the result after that attempt was retired. This check
// depends on Container.runLazyGroup consuming final parent delegations before
// its callback returns. mu must be held.
func (lz *resultLazy) partsEvaluationPartialLocked(res AnyResult) bool {
	if reporting, ok := UnwrapAs[HasLazyEvaluationReporting](res); ok {
		return lz.pendingComputationLocked(reporting)
	}
	for _, group := range lz.partGroups {
		if !group.settled() || !group.complete {
			return true
		}
	}
	return lazyEvalFuncOfResult(res) != nil
}

// pendingLazyGroups returns every group with live cache-side state, in a
// deterministic order. Used when resolution can no longer name a
// consumed value's groups.
func (res *sharedResult) pendingLazyGroups() []LazyGroupKey {
	lz := res.lazy.Load()
	if lz == nil {
		return nil
	}
	lz.mu.Lock()
	defer lz.mu.Unlock()
	var groups []LazyGroupKey
	if !lz.whole.settled() {
		groups = append(groups, LazyGroupWhole)
	}
	for key, g := range lz.partGroups {
		if !g.settled() {
			groups = append(groups, key)
		}
	}
	slices.Sort(groups)
	return groups
}

// prepareLazyGroupEvalLocked selects the callback for a new group attempt.
// It also records completion when no callback remains. lz.mu must be held.
func prepareLazyGroupEvalLocked(
	res AnyResult,
	lz *resultLazy,
	g *lazyGroupState,
	group LazyGroupKey,
	partsVal HasLazyEvaluationParts,
) bool {
	if g.syncPending {
		// The callback body already succeeded. Retry only the cache-side
		// bookkeeping from the previous attempt.
		g.eval = nil
		return false
	}

	var currentLazyEval LazyEvalFunc
	if partsVal != nil {
		currentLazyEval = partsVal.LazyEvalFuncForGroup(group)
	} else {
		currentLazyEval = lazyEvalFuncOfResult(res)
	}
	if currentLazyEval != nil {
		g.eval = currentLazyEval
		return false
	}

	g.eval = nil
	g.complete = true
	if partsVal == nil {
		// The whole group is the value's entire deferred work; a parts value's
		// result-level latch is set only by an all-groups pass (evaluateResolved).
		lz.evalComplete = true
	}
	return true
}

// evaluateGroup is the per-(result, group) attempt loop: consult the
// published attempt, trust settled object-side state, or lead a fresh
// attempt. For LazyGroupWhole with a nil partsVal this is exactly the
// former whole-result evaluateOne loop.
func (c *Cache) evaluateGroup(ctx context.Context, res AnyResult, shared *sharedResult, group LazyGroupKey, partsVal HasLazyEvaluationParts) error {
	if isPartTaskKey(group) {
		return c.runLazyTask(ctx, res, shared, group, nil, &LazyTaskSpec{})
	}
	return c.runLazyTask(ctx, res, shared, group, partsVal, nil)
}

// Bound foreign-session takeovers without changing the existing cancellation
// retry contract. Exhaustion is distinct from release of the caller's session.
const maxLazySessionRetries = 3

//nolint:gocyclo // Keep joining, cancellation, and retirement in one shared attempt loop.
func (c *Cache) runLazyTask(ctx context.Context, res AnyResult, shared *sharedResult, group LazyGroupKey, partsVal HasLazyEvaluationParts, spec *LazyTaskSpec) (rerr error) {
	stack := lazyEvalStackFromContext(ctx)
	if stack != nil && lazyEvalStackContains(stack, shared.id, group) {
		return fmt.Errorf("recursive lazy evaluation detected")
	}
	stackCtx := context.WithValue(ctx, lazyEvalStackCtxKey{}, &lazyEvalStackNode{
		id:     shared.id,
		group:  group,
		parent: stack,
	})

	lz := shared.lazyState()
	lz.mu.Lock()
	g := lz.groupStateLocked(group)
	lz.mu.Unlock()
	retries := 0
	for {
		lz.mu.Lock()
		if spec == nil && (lz.evalComplete || g.complete) {
			lz.mu.Unlock()
			return nil
		}
		if spec != nil && spec.NoJoin && (g.attempt != nil || g.syncPending) {
			lz.mu.Unlock()
			return ErrLazyTaskBusy
		}
		// Consult the published attempt before any object-side lazy state.
		// Callback bodies clear their object-side callback pointer while the
		// attempt is still running its cache-side bookkeeping, so object-side
		// state is only trustworthy once no attempt is in flight: retirement
		// happens under the lazy state's mu after the callback returns, ordering the body's
		// writes before a reader that observes no attempt.
		if attempt := g.attempt; attempt != nil {
			lazyOpID := attempt.profOpID
			// The leader initializes this attempt's OTel wait target under
			// the lazy state's mu before publishing the group's attempt pointer
			// (target-before-primitive). A recording leader stores a valid target;
			// an unrecorded leader leaves this fresh attempt record's zero value
			// invalid. A joiner therefore cannot inherit a target from an earlier
			// attempt, and mixed-recording waits remain observable by validation rather than
			// silently linking to the wrong lazy operation.
			lazyOpSpanCtx := attempt.spanCtx
			attempt.waiters++
			lz.mu.Unlock()
			if c.testAfterLazyEvalJoin != nil {
				c.testAfterLazyEvalJoin(attempt)
			}
			// producerSkip drives ONLY the OTel joiner wait below; native is full
			// detail and emits its wait unconditionally.
			producerSkip := shared.profileSkip()
			profWait := wcprof.BeginWait(stackCtx, lazyOpID, wcprof.WaitReasonLazy)
			otelWaitStartNS := time.Now().UnixNano()
			endWait := c.beginLazyWait(stackCtx, attempt)
			retry, waitErr := c.waitForLazyEvaluation(stackCtx, shared, attempt)
			endWait()
			profWait.End()
			// OTel joiner wait edge: the load-bearing edge — the lazy op is in the
			// leader's subtree, not this joiner's, so this wait is the joiner's only
			// causal link to the eval. EmitOTelWait is a no-op when the waiter is
			// non-recording, and observable by validation (targetless) when the target is
			// genuinely invalid (a non-uniform cross-session trace).
			//
			// LOAD-BEARING: check the PRODUCER's stored skip flag, never the
			// joiner's own bit. Elsewhere the profile-skip decision is safe to read
			// off the waiter because a call and its singleflight joiners share one
			// recipe and agree on it; a lazy forcer is a DIFFERENT recipe than the
			// producer, so that agreement does NOT hold here. Checking the
			// producer's flag keeps a non-skipped forcer of a skipped-producer value
			// from emitting an OTel wait into the deliberately absent producer span.
			// Do NOT "simplify" this to the waiter's bit; that creates a dangling
			// cross-recipe wait. Native keeps the full edge.
			if !producerSkip {
				EmitOTelWait(stackCtx, lazyOpSpanCtx, wcprof.WaitReasonLazy, otelWaitStartNS, time.Now().UnixNano())
			}
			if retry != lazyRetryNone {
				if retry == lazyRetryReleasedSession {
					if retries == maxLazySessionRetries {
						return fmt.Errorf("%w after %d foreign-session retries: %w", ErrLazySessionRetryExhausted, maxLazySessionRetries, waitErr)
					}
					retries++
				}
				continue
			}
			return waitErr
		}

		// No attempt is in flight, so object-side lazy state is settled and
		// safe to read. Pending bookkeeping takes precedence over the
		// object-side callback: it means a previous attempt's body already
		// succeeded and consumed the group's deferred work, so the next
		// attempt retries only the bookkeeping even if the value still
		// exposes a non-nil callback. Otherwise a nil object-side callback
		// means nothing deferred remains for this group.
		if spec != nil {
			if g.syncPending {
				g.eval = nil
			} else {
				if spec.Body == nil {
					lz.mu.Unlock()
					return fmt.Errorf("lazy task %q: missing supplied body", group)
				}
				g.eval = spec.Body
				g.complete = false
				g.continuation = nil
			}
		} else if prepareLazyGroupEvalLocked(res, lz, g, group, partsVal) {
			lz.mu.Unlock()
			return nil
		}

		attemptBase, clientScopeLease, err := engine.DetachClientScope(
			stackCtx,
			engine.ClientLeaseSharedWork,
			fmt.Sprintf("lazy/%d", shared.id),
		)
		if err != nil {
			lz.mu.Unlock()
			return fmt.Errorf("acquire lazy client scope: %w", err)
		}
		// The deferred work is the value's, which an earlier call made, and not
		// the read of whichever function forces it: a function that syncs a
		// container runs the container's execs under its own read state, and
		// they would mark it as having read the commit from outside its inputs,
		// and take the calls they make as its own steps.
		attemptBase = WithoutReadState(attemptBase)
		attemptCtx, cancel := context.WithCancelCause(attemptBase)
		attemptOp, err := c.beginContextOperation(attemptCtx)
		if err != nil {
			lz.mu.Unlock()
			cancel(err)
			clientScopeLease.Release()
			return fmt.Errorf("start lazy evaluation: %w", err)
		}
		evalCtx := attemptCtx
		lazyEval := g.eval
		resultCall := shared.loadResultCall()
		if resultCall != nil {
			evalCtx = ContextWithCall(evalCtx, resultCall)
		}
		lz.generation++
		token := &PartTaskToken{ownerSync: make(chan struct{}), row: shared, key: group, generation: lz.generation}
		token.active.Store(true)
		installationToken := token
		if g.syncPending && g.nativeInstallation != nil {
			installationToken = g.nativeInstallation
		}
		var continuation *lazyTaskContinuation
		if spec != nil {
			continuation = g.continuation
			if continuation == nil {
				continuation = &lazyTaskContinuation{spec: *spec, token: token}
			}
		}
		evalCtx = context.WithValue(evalCtx, partTaskContextKey{}, token)
		attempt := &lazyEvalAttempt{
			token:   token,
			done:    make(chan struct{}),
			cancel:  cancel,
			waiters: 1,
		}
		// What the callback waits on, it waits on as the attempt does.
		evalCtx = withWaitNode(evalCtx, attempt)
		// profOpID and spanCtx start invalid on every fresh attempt record. Mint
		// either target below, while the lazy state's mu is still held, before publishing the
		// attempt pointer. A retry whose telemetry source is disabled therefore
		// cannot expose a stale target from a recording attempt.
		//
		// producerSkip drives ONLY the OTel lazy span and OTel lazy waits. When
		// the producer is a reflection/introspection recipe, the OTel source mints
		// no lazy span and all waiters use the same producer-derived condition. Native
		// profiling remains full detail and mints its operation unconditionally.
		producerSkip := frameProfileSkip(resultCall)
		var lazyOp *wcprof.Op
		if wcprof.Enabled(evalCtx) {
			// The run of this result's lazy callback; the class ties the cost back
			// to the call that created the lazy value, and the ident names the
			// task (an evaluation, or a part's acquisition or install).
			evalCtx, lazyOp = wcprof.BeginOp(evalCtx, wcprof.OpKindLazy, profCallClass(resultCall), wcprof.OpOpts{
				Ident:    string(group),
				ClientID: profClientID(stackCtx),
			})
			attempt.profOpID = lazyOp.ID()
		}
		// Mint the OTel lazy span under the lazy state's mu before publishing the attempt, so
		// every joiner sees this attempt's valid target or its deliberate invalid
		// zero value. The callback goroutine adopts and ends the span.
		var (
			lazySpan        trace.Span
			lazyCallbackCtx = evalCtx
			lazyIsResume    bool
		)
		var storedPart PartKey
		if reporting, ok := UnwrapAs[HasLazyEvaluationReporting](res); ok && spec == nil {
			storedPart = reporting.LazyGroupStoredPart(group)
		}
		if OTelProfActive(evalCtx) && !producerSkip {
			// the span starts where the native op does: the preparation
			// between them is the evaluation's own
			var startOpts []trace.SpanStartOption
			if start := lazyOp.StartTime(); !start.IsZero() {
				startOpts = append(startOpts, trace.WithTimestamp(start))
			}
			lazyCallbackCtx, lazySpan, lazyIsResume = c.beginOTelLazyOp(evalCtx, shared.id, group, resultCall, storedPart, startOpts...)
			attempt.spanCtx = lazySpan.SpanContext()
			RecordOpSpan(lazyOp, lazySpan)
		}
		g.attempt = attempt
		lz.mu.Unlock()
		if spec == nil && lazyEval != nil && storedPart == "" {
			if c.logRecordRunForWantOfOffers(stackCtx, shared) && lazySpan != nil {
				lazySpan.SetAttributes(attribute.String(telemetryattrs.CacheValueRerunNoOffersAttr, "true"))
			}
		}

		if spec != nil {
			ownCtx, ownStep := BeginStep(evalCtx, "lazy.ownership")
			c.lockGraphFor(ownCtx, workEvaluation)
			c.incrementIncomingOwnershipLocked(ctx, shared)
			c.egraphMu.Unlock()
			ownStep.End(nil)
		}
		// The leader waits on its attempt as any waiter does, and its edge is in
		// the graph before the callback runs, so the callback's own waits close a
		// cycle through it from their first instruction.
		endWait := c.beginLazyWait(stackCtx, attempt)
		_, spawnStep := BeginStep(evalCtx, "lazy.spawn")
		go func() {
			spawnStep.End(nil)
			// Finish the cache operation (including any deferred ReleaseSession
			// cleanup) before releasing the runtime that owns this work.
			defer clientScopeLease.Release()
			defer attemptOp.finish(false)
			if spec != nil {
				defer func() {
					if err := c.releasePartRow(context.WithoutCancel(attemptCtx), shared); err != nil {
						c.recordReleaseCleanupError(attemptOp.sessionID, true, err)
					}
					if c.testAfterLazyAttemptReleased != nil {
						c.testAfterLazyAttemptReleased(attempt)
					}
				}()
			}
			// The lazy op span and re-pointed callback context were minted under
			// the lazy state's mu before this attempt was published. A span created on one
			// goroutine and ended on another is safe.
			partial := false
			abandoned := false
			defer c.endPartTaskBody(context.WithoutCancel(attemptCtx), token, false)
			callbackCtx, bodyDone, err := c.runLazyEvalBody(lazyCallbackCtx, shared, lazyEval, token, continuation)
			c.endLazyAttempt(attempt)
			if err == nil && spec == nil {
				completeCtx, completeStep := BeginStep(callbackCtx, "lazy.completeNative")
				err = c.completeNativePartTask(completeCtx, installationToken)
				completeStep.End(err)
			}

			retireCtx, retireStep := BeginStep(evalCtx, "lazy.retire")
			wcprof.Lock(retireCtx, &lz.mu, "dagql.sharedResult.lazyMu")
			attempt.err = err
			abandoned = err != nil && lazyEvalErrorCausedByContext(attemptCtx, err)
			attempt.retry = abandoned
			// Session release does not cancel the detached callback context.
			// Attribute it to this producer only when its recorded lifecycle is
			// actually tombstoned; unrelated dependency errors remain failures.
			if errors.Is(err, ErrCacheSessionReleased) && attemptOp.session != nil &&
				attemptOp.session.lifecycle.Load()&cacheSessionReleasedBit != 0 {
				attempt.releasedProducer = attemptOp.sessionID
			}
			// Session removal closes the producer's scope before it tears down
			// any of the callback's dependencies, so any failure after the
			// closure is attributed to it, like a release.
			if err != nil && clientScopeLease.SessionClosed() {
				attempt.releasedProducer = attemptOp.sessionID
			}
			attempt.cancel = nil
			if err == nil {
				g.complete = true
				if partsVal == nil && spec == nil {
					lz.evalComplete = true
				}
				g.eval = nil
				g.syncPending = false
				g.continuation = nil
				g.nativeInstallation = nil
			} else if bodyDone {
				g.syncPending = true
				g.continuation = continuation
				if spec == nil {
					g.nativeInstallation = installationToken
				}
			}
			// Retire the shared pointer only after the callback has finished. Old
			// waiters retain attempt, so they cannot read or decrement a retry's
			// state; new callers may now safely lead a fresh callback. The pointer
			// still names this attempt: publishing a successor requires it to be
			// nil, and only this path clears it.
			g.attempt = nil
			if err == nil && partsVal != nil && spec == nil {
				partial = lz.partsEvaluationPartialLocked(res)
			}
			lz.mu.Unlock()
			retireStep.End(nil)
			if err == nil {
				// The attempt and its bookkeeping are over, so the gate keeps no
				// token of it or of the attempt that installed what it settled.
				// The remeasurement that follows counts the gate without them.
				if continuation != nil {
					retirePartTasks(shared, token, installationToken, continuation.token)
				} else {
					retirePartTasks(shared, token, installationToken)
				}
				c.remeasurePayloadAfterLazy(shared, lz)
			}
			logProducerRemovedOutcome(attemptCtx, "lazy evaluation", fmt.Sprintf("%d/%s", shared.id, group), err)

			// End lazySpan after retiring the attempt but before closing done. The
			// retired state prevents concurrently successful attempts from all
			// reporting stale partial work, while callers still observe an ended
			// and exported span when their wait completes.
			if lazySpan != nil {
				// Lazy evaluation may have learned content since the API span
				// ended. Read the latest frame outside the cache locks.
				frame := shared.loadResultCall()
				var attrs []attribute.KeyValue
				var cacheState lazySpanCacheState
				if lazySpan.IsRecording() {
					if frame != nil {
						digestCtx, digestStep := BeginStep(lazyCallbackCtx, "lazy.contentDigest")
						attrs = AppendContentPreferredDigestAttr(digestCtx, attrs, frame, res)
						digestStep.End(nil)
					}
					stateCtx, stateStep := BeginStep(lazyCallbackCtx, "lazy.cacheState")
					cacheState = c.lazySpanCacheState(context.WithoutCancel(stateCtx), shared, frame)
					stateStep.End(nil)
				}
				_, endStep := BeginStep(evalCtx, "lazy.endSpan")
				endOTelLazyOp(lazySpan, attrs, lazyIsResume, shared.id, partial, abandoned, storedPart, cacheState, &err)
				endStep.End(nil)
			}
			if c.testAfterLazyEvalFinish != nil {
				c.testAfterLazyEvalFinish(attempt)
			}
			// The op ends as its waiters are released: what they wait for
			// after the body (retiring the attempt, the span's end) is its time.
			lazyOp.EndWithResult(profErrOutcome(err), uint64(shared.id))
			close(attempt.done)
			// An evaluation's end frees the record it held, and can complete
			// parts: owed reports may now be made, and a capture it kept the
			// row out of may take it.
			c.wakeOwedPartReports()
			c.busyEnded(shared.id)
		}()

		// Native profiling is full detail and emits the leader wait
		// unconditionally. The OTel leader wait follows lazySpan != nil, which the
		// producer's profile-skip condition above already controls.
		profWait := wcprof.BeginWait(stackCtx, lazyOp.ID(), wcprof.WaitReasonLazy)
		otelWaitStartNS := time.Now().UnixNano()
		retry, waitErr := c.waitForLazyEvaluation(stackCtx, shared, attempt)
		endWait()
		profWait.End()
		if lazySpan != nil {
			// The leader's wait on its own lazy op is redundant with nesting but is
			// emitted for parity with native profiling and executor waits.
			EmitOTelWait(stackCtx, lazySpan.SpanContext(), wcprof.WaitReasonLazy, otelWaitStartNS, time.Now().UnixNano())
		}
		if retry != lazyRetryNone {
			continue
		}
		return waitErr
	}
}

// runLazyEvalBody runs one lazy attempt's callback body under an operation
// lease, ends the part task's body phase, and then finishes the supplied
// continuation or syncs the result's snapshot leases. It returns the context
// the body ran under (the leased context, or the input when no lease could be
// acquired), whether the
// body succeeded and consumed its object-side state (bodyDone: any later
// error in the attempt is cache-side bookkeeping, which stays retryable), and
// the first error.
func (c *Cache) runLazyEvalBody(callbackCtx context.Context, shared *sharedResult, lazyEval func(context.Context) error, token *PartTaskToken, continuation *lazyTaskContinuation) (context.Context, bool, error) {
	_, leaseStep := BeginStep(callbackCtx, "lazy.operationLease")
	leaseCtx, release, leaseErr := withOperationLease(withoutOperationLease(callbackCtx))
	leaseStep.End(leaseErr)
	if leaseErr != nil {
		return callbackCtx, false, fmt.Errorf("acquire operation lease: %w", leaseErr)
	}
	callbackCtx = leaseCtx

	var err error
	bodyDone := false
	if lazyEval != nil {
		err = lazyEval(callbackCtx)
	}
	endCtx, endStep := BeginStep(callbackCtx, "lazy.endBody")
	c.endPartTaskBody(endCtx, token, err == nil)
	endStep.End(nil)
	if continuation != nil && continuation.token.installed.Load() != nil {
		bodyDone = true
	}
	if err == nil {
		bodyDone = continuation == nil || continuation.token.installed.Load() != nil
		if continuation != nil {
			err = continuation.finish(callbackCtx, c, shared)
		} else {
			// A native group body run through its row's PartHost records
			// the parts it filled on token; any other body fills the
			// whole value, which is synced whole.
			stepCtx, step := BeginStep(callbackCtx, "lazyBody.ownerSync")
			err = c.syncTaskPartLeases(stepCtx, shared, token)
			step.End(err)
		}
	}
	releaseCtx, releaseStep := BeginStep(context.WithoutCancel(callbackCtx), "lazyBody.releaseOperationLease")
	releaseErr := release(releaseCtx)
	releaseStep.End(releaseErr)
	if releaseErr != nil && err == nil {
		err = releaseErr
	}
	if err == nil && continuation != nil {
		// Content equivalence requires successful operation-lease cleanup too.
		// Bookkeeping retries retain the original installation's identity.
		stepCtx, step := BeginStep(callbackCtx, "lazyBody.teachContentIdentity")
		err = c.teachTaskContentIdentity(stepCtx, continuation.token)
		step.End(err)
		if err == nil {
			continuation.token.settled.Store(true)
		}
	}
	return callbackCtx, bodyDone, err
}

func (c *Cache) Close(ctx context.Context) error {
	return c.CloseWithShutdownError(ctx, nil)
}

// CloseWithShutdownError is Close for a shutdown that has already failed. A
// non-nil cause keeps the persistence checkpoint dirty even if drain and
// cleanup succeed, and is returned joined with any close errors. It shares
// Close's once, as does CloseDiscardingPersistence: after either has run, it
// returns that earlier result and makes no checkpoint attempt.
func (c *Cache) CloseWithShutdownError(ctx context.Context, cause error) error {
	if c.follower {
		// A copy of a store another process writes has nothing to save.
		return c.CloseDiscardingPersistence()
	}
	c.closeOnce.Do(func() {
		if testCacheClosing != nil {
			testCacheClosing(c)
		}
		// A nil cause leaves ordinary Close unchanged.
		c.closeErr = errors.Join(cause)
		slog.Info(
			"starting dagql cache close",
			"hasSQLDB", c.sqlDB != nil,
			"hasPersistDB", c.pdb != nil,
		)
		// First: the bridge detach sets closing, which refuses every read of
		// a record. The engine's sessions are gone by now, so their
		// evaluations no longer hold records.
		c.closeOwedPartReports(ctx)
		c.closeRemoteCacheBridge()
		c.closePartPrefetch()
		c.closeStoredBodies()
		c.partReads.flush()
		if err := c.waitForQuiescence(ctx); err != nil {
			slog.Error("dagql cache close failed waiting for quiescence; persistence will remain dirty", "err", err)
			c.closeErr = errors.Join(c.closeErr, fmt.Errorf("wait for dagql cache quiescence: %w", err))
		}
		if err := c.releaseCleanupError(); err != nil {
			slog.Error("dagql cache close found session cleanup errors; persistence will remain dirty", "err", err)
			c.closeErr = errors.Join(c.closeErr, err)
		}
		if c.closeErr == nil {
			if err := c.persistCurrentState(ctx); err != nil {
				slog.Error("failed to persist dagql cache during close", "err", err)
				c.closeErr = errors.Join(c.closeErr, err)
			}
		}
		if c.closeErr != nil {
			if closeErr := closeCacheDBs(c.sqlDB, c.pdb); closeErr != nil {
				slog.Error("failed to close dagql persistence databases after cache close error", "err", closeErr)
				c.closeErr = errors.Join(c.closeErr, closeErr)
			}
			c.sqlDB = nil
			c.pdb = nil
			slog.Error("dagql cache close exiting with error", "err", c.closeErr)
			return
		}
		if c.pdb != nil {
			slog.Info("marking dagql cache clean shutdown")
			if err := c.pdb.UpsertMeta(ctx, persistdb.MetaKeyCleanShutdown, "1"); err != nil {
				slog.Warn("failed to mark clean shutdown in persistence metadata", "err", err)
			}
			slog.Warn("successfully marked clean shutdown in persistence metadata")
		}
		if closeErr := closeCacheDBs(c.sqlDB, c.pdb); closeErr != nil {
			slog.Error("failed to close dagql persistence databases", "err", closeErr)
			c.closeErr = closeErr
		}
		c.sqlDB = nil
		c.pdb = nil
		slog.Info("completed dagql cache close successfully")
	})
	return c.closeErr
}

func (c *Cache) CloseDiscardingPersistence() error {
	c.closeOnce.Do(func() {
		if testCacheClosing != nil {
			testCacheClosing(c)
		}
		c.closeRemoteCacheBridge()
		c.closePartPrefetch()
		c.closeStoredBodies()
		// Nothing is reported for a cache whose state is discarded.
		c.stopOwedPartReports()
		slog.Info(
			"discarding dagql cache without persistence",
			"hasSQLDB", c.sqlDB != nil,
			"hasPersistDB", c.pdb != nil,
		)
		if closeErr := closeCacheDBs(c.sqlDB, c.pdb); closeErr != nil {
			slog.Error("failed to close discarded dagql persistence databases", "err", closeErr)
			c.closeErr = errors.Join(c.closeErr, closeErr)
		}
		c.sqlDB = nil
		c.pdb = nil
	})
	return c.closeErr
}

func (c *Cache) PersistenceResetReason() CachePersistenceResetReason {
	if c == nil {
		return CachePersistenceResetNone
	}
	return c.persistenceResetReason
}

func (c *Cache) Size() int {
	c.callsMu.Lock()
	ongoingCalls := len(c.ongoingCalls)
	ongoingArbitrary := len(c.ongoingArbitraryCalls)
	completedArbitrary := len(c.completedArbitraryCalls)
	c.callsMu.Unlock()

	read := c.readGraphAs(workUpkeep)
	completedCalls := c.resultOutputEqClasses.Len()
	read.Unlock()

	// TODO: Re-implement size accounting directly from egraph state instead of
	// relying on mixed index-oriented counters.
	total := ongoingCalls
	total += completedCalls
	total += ongoingArbitrary
	total += completedArbitrary
	return total
}

func (c *Cache) EntryStats() CacheEntryStats {
	c.callsMu.Lock()
	stats := CacheEntryStats{
		OngoingCalls:       len(c.ongoingCalls),
		OngoingArbitrary:   len(c.ongoingArbitraryCalls),
		CompletedArbitrary: len(c.completedArbitraryCalls),
	}
	c.callsMu.Unlock()

	read := c.readGraphAs(workUpkeep)
	stats.CompletedCalls = c.resultOutputEqClasses.Len()
	stats.RetainedCalls = len(c.persistedEdgesByResult)
	read.Unlock()

	return stats
}

// MetadataEstimate returns the current structural estimate of DAGQL cache
// memory. It reads maintained counts and does not inspect payloads or measure
// physical cache usage.
func (c *Cache) MetadataEstimate() CacheMetadataEstimate {
	if c == nil {
		return CacheMetadataEstimate{}
	}
	external := c.readExternalBytes()
	read := c.readGraphAs(workUpkeep)
	defer read.Unlock()
	return c.cacheMetadataEstimateLocked(external)
}

// readExternalBytes returns what the engine reports it holds for the cache's
// snapshots, or 0. Callers hold none of the cache's locks.
func (c *Cache) readExternalBytes() int64 {
	if c.externalBytes == nil {
		return 0
	}
	return c.externalBytes()
}

// cacheMetadataEstimateLocked is the estimate with external as its external
// bytes. It requires egraphMu for reading or writing.
func (c *Cache) cacheMetadataEstimateLocked(external int64) CacheMetadataEstimate {
	classSlots := c.eqClassSlotsLocked()
	estimate := CacheMetadataEstimate{
		ResultCount:     len(c.resultsByID),
		TermCount:       len(c.egraphTerms),
		ClassSlotCount:  classSlots,
		DigestCount:     len(c.egraphDigestToClass),
		EdgeCount:       int(c.dependencyEdges),
		OfferOwnerCount: len(c.offerOwners),
		PayloadBytes:    c.resultPayloadBytes.Load(),
		FrameBytes:      c.resultFrameBytes.Load(),
		ExternalBytes:   external,
		ReadIndexBytes:  c.reads.bytes + c.keptReadBytes,
	}
	for _, owner := range c.offerOwners {
		estimate.OfferOwnerBytes += offerMetadataBytes(owner)
	}
	state := c.readState()
	estimate.StateBytes = state.bytes
	estimate.UsageBytes = state.usageBytes
	if c.countsState() {
		estimate.UsageChainBytes = c.usageChainBytes.Load()
	}
	estimate.StateByStructure = state.refreshBytes
	for i, m := range c.graphMapList() {
		if i >= GraphMapCount {
			break
		}
		estimate.GraphMapEntries[i] = int64(m.entries())
		estimate.GraphMapRemoved[i] = int64(m.removed())
	}
	if !state.refreshedAt.IsZero() {
		estimate.StateRefreshedUnixNano = state.refreshedAt.UnixNano()
	}
	estimate.EstimatedBytes = estimate.OfferOwnerBytes + estimate.PayloadBytes + estimate.FrameBytes + estimate.ExternalBytes + estimate.StateBytes + estimate.UsageBytes + estimate.UsageChainBytes + estimate.ReadIndexBytes +
		cacheMetadataResultEstimatedBytes*int64(estimate.ResultCount) +
		cacheMetadataTermEstimatedBytes*int64(estimate.TermCount) +
		cacheMetadataClassSlotEstimatedBytes*int64(estimate.ClassSlotCount) +
		cacheMetadataDigestEstimatedBytes*int64(estimate.DigestCount) +
		cacheMetadataEdgeEstimatedBytes*int64(estimate.EdgeCount)
	return estimate
}

// putResultLocked registers res under its ID. Requires egraphMu for writing.
func (c *Cache) putResultLocked(res *sharedResult) {
	// Before the result can be found by its ID: see registeredFrameReplacements.
	res.resultCallMu.Lock()
	res.registered = true
	res.resultCallMu.Unlock()
	old := c.resultsByID[res.id]
	if old == res {
		return
	}
	if old != nil {
		c.resultPayloadBytes.Add(-old.payloadBytes.Load())
		c.releaseFrameLocked(old.loadResultCall())
	}
	c.resultPayloadBytes.Add(res.payloadBytes.Load())
	c.chargeFrameLocked(res.loadResultCall())
	// What the entry held is what the result it replaces held.
	before := c.holderBeforeLocked(old)
	c.resultsByID[res.id] = res
	c.chargeJoinedLocked(res, old)
	c.markEntryClassLocked(res.id, StampValue)
	c.holderChangedLocked(res, before)
}

// deleteResultLocked unregisters res. Requires egraphMu for writing.
func (c *Cache) deleteResultLocked(res *sharedResult) {
	if c.resultsByID[res.id] != res {
		return
	}
	c.markLeavingLocked(res.id)
	c.noteSavedEntryLocked(res.id)
	c.forgetListItemLocked(res)
	c.unindexKeptCallsLocked(res)
	c.dropKeptReadsLocked(res)
	c.resultPayloadBytes.Add(-res.payloadBytes.Load())
	// A frame the entry still holds, as the last entry does, is one holder
	// fewer.
	c.releaseFrameLocked(res.loadResultCall())
	deleteCounted(c.resultsByID, res.id, &c.graphSlack.resultsByID)
	c.chargeLeftLocked(res)
	c.partReads.forget(res.id)
	// An entry that leaves the cache leaves its pool, with what it held
	// there.
	c.poolSettleLocked(res)
}

// storeResultCallLocked stores frame as the call of res, which is in the cache,
// and moves res's hold from the frame it held to the new one. A frame that is
// the one res holds adds no holder. A result not yet in the cache holds
// nothing, and putResultLocked makes it hold its frame. Requires egraphMu.
func (c *Cache) storeResultCallLocked(res *sharedResult, frame *ResultCall) {
	old := res.loadResultCall()
	res.storeResultCall(frame)
	if old == frame || c.resultsByID[res.id] != res {
		return
	}
	c.releaseFrameLocked(old)
	c.chargeFrameLocked(frame)
}

// chargeFrameLocked counts a result as one more holder of frame, and the
// frame's bytes in the cache's total if it is the first. Requires egraphMu.
func (c *Cache) chargeFrameLocked(frame *ResultCall) {
	if c.countsFrames {
		c.resultFrameBytes.Add(frame.hold())
	}
}

// releaseFrameLocked counts a result as one holder fewer of frame, and takes
// the frame's bytes out of the cache's total if it was the last. Requires
// egraphMu.
func (c *Cache) releaseFrameLocked(frame *ResultCall) {
	if c.countsFrames {
		c.resultFrameBytes.Add(-frame.unhold())
	}
}

// paidFrameBytes is the bytes a prune that removes res frees of its frame: the
// frame's spine when no other result holds the frame, and the bytes of its
// nodes too when no other held frame points at them. A frame or nodes that
// others hold is credited to none of them, and stays counted when one goes.
func (res *sharedResult) paidFrameBytes() int64 {
	frame := res.loadResultCall()
	if frame == nil || frame.holders.Load() != 1 {
		return 0
	}
	n := frame.ownBytes.Load()
	if nodes := frame.nodes; nodes != nil && nodes.holders.Load() == 1 {
		n += nodes.bytes
	}
	return n
}

// setResultPayloadBytesLocked replaces res's payload size, keeping the
// registered total in step. Requires egraphMu for reading or writing: the
// sizes are atomic, and no hold of it lets res's registration change, so the
// total moves by exactly what res's size does while res is registered.
func (c *Cache) setResultPayloadBytesLocked(res *sharedResult, n int64) {
	old := res.payloadBytes.Swap(n)
	if c.resultsByID[res.id] == res {
		c.resultPayloadBytes.Add(n - old)
	}
}

func (c *Cache) UsageEntriesAll(ctx context.Context) []CacheUsageEntry {
	activeRoots := c.snapshotSessionResultIDs()
	if err := c.measureAllResultSizes(ctx); err != nil {
		slog.Warn("measure cache usage", "err", err)
	}
	read := c.readGraphAs(workUpkeep)
	defer read.Unlock()
	entries := c.usageEntriesLocked(activeRoots)
	return entries
}

func (c *Cache) usageEntriesLocked(activeRoots map[sharedResultID]struct{}) []CacheUsageEntry {
	entries := make([]CacheUsageEntry, 0, len(c.resultsByID))
	for resID, res := range c.resultsByID {
		if res == nil {
			continue
		}
		_, activelyUsed := activeRoots[resID]
		state := res.loadPayloadState()
		createdAt := state.createdAtUnixNano
		lastUsedAt := state.lastUsedAtUnixNano
		if createdAt == 0 {
			createdAt = lastUsedAt
		}
		if lastUsedAt == 0 {
			lastUsedAt = createdAt
		}
		recordTypes := cacheUsageRecordTypesFromMap(res.cacheUsageRecordTypeByID)
		recordType := cacheUsagePrimaryRecordType(recordTypes, handleString(res.recordType))
		dagqlCall := c.cacheUsageDagqlCallLocked(res)
		description := handleString(res.description)
		if description == "" {
			description = fmt.Sprintf("dagql cache result %d", resID)
		}
		sizeBytes := int64(0)
		for _, sz := range res.cacheUsageSizeByIdentity {
			if sz > 0 {
				sizeBytes += sz
			}
		}
		entries = append(entries, CacheUsageEntry{
			ID:                        fmt.Sprintf("dagql.result.%d", resID),
			Description:               description,
			RecordType:                recordType,
			RecordTypes:               recordTypes,
			DagqlCall:                 dagqlCall,
			SizeBytes:                 sizeBytes,
			CreatedTimeUnixNano:       createdAt,
			MostRecentUseTimeUnixNano: lastUsedAt,
			ActivelyUsed:              activelyUsed,
		})
	}

	slices.SortFunc(entries, func(a, b CacheUsageEntry) int {
		switch {
		case a.ID < b.ID:
			return -1
		case a.ID > b.ID:
			return 1
		default:
			return 0
		}
	})
	return entries
}

func (c *Cache) cacheUsageDagqlCallLocked(res *sharedResult) string {
	if c == nil || res == nil {
		return ""
	}
	frame, err := res.entryFrameLocked().decode()
	if err != nil {
		return ""
	}
	return c.cacheUsageDagqlCallOfLocked(frame)
}

// cacheUsageDagqlCallOfLocked is the usage label of an entry's call frame:
// its receiver's type and its field. Requires egraphMu.
func (c *Cache) cacheUsageDagqlCallOfLocked(frame *ResultCall) string {
	if frame == nil {
		return ""
	}

	fieldName := ""
	if identityField, err := resultCallIdentityField(frame); err == nil {
		fieldName = identityField
	}

	receiverTypeName := ""
	if frame.Receiver != nil {
		if receiverRes := c.resultsByID[sharedResultID(frame.Receiver.ResultID)]; receiverRes != nil {
			receiverFrame, _ := receiverRes.entryFrameLocked().decode()
			switch {
			case receiverFrame != nil && receiverFrame.Type != nil && receiverFrame.Type.NamedType != "":
				receiverTypeName = receiverFrame.Type.NamedType
			default:
				receiverState := receiverRes.loadPayloadState()
				receiverTypeName = sharedResultObjectTypeName(receiverRes, receiverState)
			}
		}
	}

	switch {
	case receiverTypeName != "" && fieldName != "":
		return receiverTypeName + "." + fieldName
	case fieldName != "":
		if frame.Kind == ResultCallKindField {
			return "Query." + fieldName
		}
		return fieldName
	default:
		return ""
	}
}

func cacheUsageRecordTypesFromMap(recordTypeByID map[string]string) []string {
	if len(recordTypeByID) == 0 {
		return nil
	}
	recordTypes := make([]string, 0, len(recordTypeByID))
	seen := make(map[string]struct{}, len(recordTypeByID))
	for _, recordType := range recordTypeByID {
		if recordType == "" {
			continue
		}
		if _, ok := seen[recordType]; ok {
			continue
		}
		seen[recordType] = struct{}{}
		recordTypes = append(recordTypes, recordType)
	}
	slices.Sort(recordTypes)
	return recordTypes
}

func cacheUsagePrimaryRecordType(recordTypes []string, fallback string) string {
	switch len(recordTypes) {
	case 0:
		if fallback != "" {
			return fallback
		}
		return "dagql.unknown"
	case 1:
		return recordTypes[0]
	default:
		return "mixed"
	}
}

type cacheUsageMeasurementInput struct {
	row              *sharedResult
	payloadRevision  uint64
	resultID         sharedResultID
	self             Typed
	snapshotLinks    []PersistedSnapshotRefLink
	identities       []string
	existingSizeByID map[string]int64
	sizeMayChange    bool

	// ownIdentities are the payload's own snapshots, before identities was
	// expanded with their ancestors. The payload can only size these.
	ownIdentities []string
	// chainsIncomplete reports that some parent link is unresolved, so the
	// identities may omit snapshots the row retains.
	chainsIncomplete bool
}

type cacheUsageIdentityMeasurement struct {
	sizeBytes  int64
	recordType string
}

func (c *Cache) measureAllResultSizes(ctx context.Context) (rerr error) {
	snapshot, err := c.collectUsageMeasurementInputs(ctx, true)
	if err != nil {
		slog.Warn("collect cache usage inputs", "err", err)
		return err
	}
	defer func() {
		if err := snapshot.close(ctx); err != nil {
			rerr = errors.Join(rerr, err)
		}
	}()
	step := c.lockGraphAs(ctx, "dagql.usage.publish")
	defer c.unlockGraphAs(step)
	snapshot.releaseLocked(context.WithoutCancel(ctx))
	if err := ctx.Err(); err != nil {
		return err
	}
	identities, err := snapshot.finalizeLocked()
	if err != nil {
		return err
	}
	c.publishUsageMeasurementsLocked(snapshot, identities)
	return nil
}

func buildCacheUsageMeasurements(ctx context.Context, snapshotManager bkcache.SnapshotManager, inputs []cacheUsageMeasurementInput) map[sharedResultID]map[string]cacheUsageIdentityMeasurement {
	if len(inputs) == 0 {
		return nil
	}

	inputByResultID := make(map[sharedResultID]cacheUsageMeasurementInput, len(inputs))
	ownerByIdentity := make(map[string]sharedResultID)
	for _, input := range inputs {
		inputByResultID[input.resultID] = input
		for _, identity := range input.identities {
			cur := ownerByIdentity[identity]
			if cur == 0 || input.resultID < cur {
				ownerByIdentity[identity] = input.resultID
			}
		}
	}

	identities := make([]string, 0, len(ownerByIdentity))
	for identity := range ownerByIdentity {
		identities = append(identities, identity)
	}
	slices.Sort(identities)

	measurementByIdentity := make(map[string]cacheUsageIdentityMeasurement, len(ownerByIdentity))
	for _, identity := range identities {
		ownerID := ownerByIdentity[identity]
		input := inputByResultID[ownerID]
		var (
			sizeBytes int64
			ok        bool
			err       error
		)
		if !input.sizeMayChange {
			if existingSizeBytes, found := input.existingSizeByID[identity]; found {
				sizeBytes = existingSizeBytes
				ok = true
			}
		}

		if !ok {
			// Sizing walks directories. A cancelled caller gets no sizes
			// published, so the rest aren't worked out.
			if ctx.Err() != nil {
				return nil
			}
			switch {
			case input.ownIdentities != nil && !slices.Contains(input.ownIdentities, identity):
				// An ancestor of the payload's own snapshots.
				sizeBytes, ok, err = cacheUsageSizeBytesFromSnapshotLink(ctx, snapshotManager, identity)
			case input.self != nil:
				sizeBytes, ok, err = cacheUsageSizeBytesFromSelf(ctx, snapshotManager, input.self, identity)
			case len(input.snapshotLinks) > 0:
				sizeBytes, ok, err = cacheUsageSizeBytesFromSnapshotLink(ctx, snapshotManager, identity)
			}
			if err != nil {
				slog.Warn("failed to determine cache usage size",
					"resultID", ownerID,
					"usageIdentity", identity,
					"err", err)
				continue
			}
			if !ok {
				continue
			}
		}

		recordType, _, err := cacheUsageRecordTypeFromSnapshotMetadata(ctx, snapshotManager, identity)
		if err != nil {
			slog.Warn("failed to determine cache usage record type",
				"resultID", ownerID,
				"usageIdentity", identity,
				"err", err)
		}
		if sizeBytes < 0 {
			sizeBytes = 0
		}
		measurementByIdentity[identity] = cacheUsageIdentityMeasurement{
			sizeBytes:  sizeBytes,
			recordType: recordType,
		}
	}

	published := make(map[sharedResultID]map[string]cacheUsageIdentityMeasurement, len(inputs))
	for _, input := range inputs {
		resultMeasurements := make(map[string]cacheUsageIdentityMeasurement)
		for _, identity := range input.identities {
			if ownerByIdentity[identity] != input.resultID {
				continue
			}
			measurement, ok := measurementByIdentity[identity]
			if !ok {
				continue
			}
			resultMeasurements[identity] = measurement
		}
		if len(resultMeasurements) == 0 {
			continue
		}
		published[input.resultID] = resultMeasurements
	}

	return published
}

// publishUsageMeasurementsLocked assigns each identity to one surviving holder.
// Captured bytes outlive the old size owner, which may have been collected when
// measurement holds were released. Do not publish an incomplete population.
func (c *Cache) publishUsageMeasurementsLocked(snapshot *cacheUsageSnapshot, identities map[sharedResultID][]string) {
	measurements := make(map[string]cacheUsageIdentityMeasurement)
	for _, input := range snapshot.inputs {
		for identity, size := range input.existingSizeByID {
			if prior, ok := measurements[identity]; !ok || size > prior.sizeBytes {
				measurements[identity] = cacheUsageIdentityMeasurement{sizeBytes: size, recordType: input.row.cacheUsageRecordTypeByID[identity]}
			}
		}
	}
	for identity, measurement := range snapshot.measurements {
		measurements[identity] = measurement
	}
	owners := make(map[string]sharedResultID)
	for id, ids := range identities {
		for _, identity := range ids {
			if owner := owners[identity]; owner == 0 || id < owner {
				owners[identity] = id
			}
		}
	}
	// The write lock keeps every other pass out, so each entry is charged for the
	// structures it has now as this loop reaches it, and the pass is complete when
	// the loop is.
	var refresh stateRefresh
	var population usageMapPopulation
	for id, res := range c.resultsByID {
		if c.countsState() {
			refresh.add(c.chargeRow(res))
		}
		// An entry that owns no identity has no map, as one with no record type
		// has no record type map.
		var sizes map[string]int64
		var recordTypes map[string]string
		for _, identity := range identities[id] {
			if owners[identity] != id {
				continue
			}
			measurement, ok := measurements[identity]
			if !ok {
				continue
			}
			if sizes == nil {
				sizes = make(map[string]int64)
			}
			sizes[identity] = measurement.sizeBytes
			if measurement.recordType != "" {
				if recordTypes == nil {
					recordTypes = make(map[string]string)
				}
				recordTypes[identity] = measurement.recordType
			}
		}
		c.setUsageMapsLocked(res, sizes, recordTypes)
		if sizes != nil {
			population.sizeMaps++
			population.sizeEntries += len(sizes)
			population.largest = largerOf(population.largest, len(sizes))
		}
		if recordTypes != nil {
			population.recordTypeMaps++
			population.recordTypeEntries += len(recordTypes)
			population.largest = largerOf(population.largest, len(recordTypes))
		}
		if types := cacheUsageRecordTypesFromMap(recordTypes); len(types) > 0 {
			res.recordType = internString(cacheUsagePrimaryRecordType(types, ""))
			c.noteSavedEntryLocked(res.id)
		}
	}
	if c.countsState() {
		c.publishRefresh(&refresh)
	}
	population.log(len(c.resultsByID), c.readState().usageBytes)
}

// usageMapPopulation counts the usage maps that a publication made, so that the
// weights of the usage term can be read from a log and not projected from a
// profile.
type usageMapPopulation struct {
	sizeMaps, recordTypeMaps       int
	sizeEntries, recordTypeEntries int
	largest                        int
}

func largerOf(a, b int) int {
	if b > a {
		return b
	}
	return a
}

func (p usageMapPopulation) log(results int, usageBytes int64) {
	slog.Debug("published usage maps",
		"results", results,
		"sizeMaps", p.sizeMaps,
		"sizeEntries", p.sizeEntries,
		"recordTypeMaps", p.recordTypeMaps,
		"recordTypeEntries", p.recordTypeEntries,
		"largestMap", p.largest,
		"usageBytes", usageBytes,
	)
}

// Core cache lookup/insert flow is intentionally centralized here.
func (c *Cache) GetOrInitCall(
	ctx context.Context,
	sessionID string,
	resolver TypeResolver,
	req *CallRequest,
	fn func(context.Context) (AnyResult, error),
) (AnyResult, error) {
	if sessionID == "" {
		return nil, errors.New("get or init call: empty session ID")
	}
	// The report is this invocation's: the calls its resolver makes, whose
	// shared work may outlive this caller, are made without it.
	report := callReportFrom(ctx)
	if report != nil {
		ctx = withoutCallReport(ctx)
	}
	scopes := callScopesFrom(ctx)
	if scopes != nil && scopes.record(req) {
		// What stands for this call is bound to its session, so the run whose
		// resolver made it is its session's own, whether or not the resolver says so
		// itself at its end.
		announceBoundRun(ctx)
	}
	reads := readStateFrom(ctx)
	op, err := c.beginSessionOperation(sessionID)
	if err != nil {
		return nil, fmt.Errorf("get or init call: %w", err)
	}
	var cr callReads
	res, callErr := c.getOrInitCall(ctx, sessionID, resolver, req, fn, &cr)
	if report != nil {
		report.reuseDeclined.Store(cr.reuseDeclined)
	}
	var hit *CacheDecision
	if callErr == nil {
		if ev := req.CacheEvidence; ev != nil && ev.Outcome == CacheOutcomeHit && ev.hitLoad != nil {
			// The hit's own work goes on to its return (CacheDecision.HitLoad).
			hit = ev
			ctx = withHitLoad(ctx, ev.hitLoad)
		}
		c.recordCallResultExpiry(ctx, scopes, req, res)
	}
	// A call that declined reuse and failed stands alone as one that didn't.
	scopes.recordCallReuseDeclined(req, cr.reuseDeclined)
	if op.finish(callErr == nil && res != nil) {
		res, callErr = nil, fmt.Errorf("get or init call: %w: %q", ErrCacheSessionReleased, sessionID)
	}
	switch {
	case reads.collector != nil:
		c.recordRead(ctx, reads.collector, req, res, callErr, reads.pinOnly, &cr)
	case reads.marks != nil:
		c.passMarksUp(ctx, reads.marks, req, res, &cr)
	}
	if callErr != nil {
		return nil, callErr
	}
	if hit != nil {
		hit.HitServedAtUnixNano = time.Now().UnixNano()
	}
	return res, nil
}

func (c *Cache) getOrInitCall(
	ctx context.Context,
	sessionID string,
	resolver TypeResolver,
	req *CallRequest,
	fn func(context.Context) (AnyResult, error),
	cr *callReads,
) (AnyResult, error) {
	// Native wcprof is deliberately NOT filtered by profile-skip: it is opt-in / dev-only,
	// off the volume-constrained always-on path, and its value is full detail — so it
	// records the reflection/introspection class too. Only the OTel second source
	// (volume-constrained, always-on) skips that class. ProfileSkip never reaches a
	// native profiling check.
	if !wcprof.Enabled(ctx) || req == nil || req.ResultCall == nil {
		return c.getOrInitCallTakingOver(ctx, sessionID, resolver, req, fn, nil, cr)
	}
	// a call the server's telemetry spanned starts where its span did: the
	// telemetry's preparation since is the call's
	ownSpan, ownStart := ownCallSpan(ctx, req.ResultCall)
	ctx, profOp := wcprof.BeginOp(ctx, wcprof.OpKindCall, profCallClass(req.ResultCall), wcprof.OpOpts{
		ClientID: profClientID(ctx),
		Start:    ownStart,
	})
	// The profile reads why the lookup decided what it did from the decision's
	// carrier, which a recording span arms; with none, it arms one for this
	// invocation only, and disarms it after so the span sees what it would
	// have.
	armed := req.CacheEvidence == nil
	if armed {
		req.CacheEvidence = NewCacheDecision()
	}
	if ownSpan.IsValid() {
		profOp.SetSpan(ownSpan.TraceID(), ownSpan.SpanID())
	}
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		// Clients the call runs (its exec's process, the module it calls)
		// parent what they report to wcprof under the call's span.
		wcprof.MapOTelSpan(ctx, profOp.ID(), sc.TraceID().String(), sc.SpanID().String())
	}
	res, err := c.getOrInitCallTakingOver(ctx, sessionID, resolver, req, fn, profOp, cr)
	profLookupFacts(ctx, profOp, req.CacheEvidence, res)
	if armed {
		req.CacheEvidence = nil
	}
	outcome := profOp.OutcomeHint()
	switch {
	case err != nil:
		outcome = profErrOutcome(err)
	case req.DoNotCache:
		outcome = wcprof.OutcomeDoNotCache
	case res != nil && res.HitCache():
		outcome = wcprof.OutcomeHit
	case outcome == wcprof.OutcomeNone:
		outcome = wcprof.OutcomeOK
	}
	if !handOverCallOpEnd(ctx, req.ResultCall, profOp, outcome, profResultID(res)) {
		profOp.EndWithResult(outcome, profResultID(res))
	}
	return res, err
}

// getOrInitCallTakingOver runs the request, and runs it again when the call it
// joined has nothing for it:
//
//   - A caller released because the call declined reuse makes the call itself,
//     in a call that joins no other, so it can't be released again.
//   - A caller of another session that joined the run of a call (errRunOwnCall)
//     runs the call itself in a run of its own session, which no other session
//     can join, so that nobody joins what is already a second attempt. It
//     joins, though, a run of its own session that another of the session's
//     calls started meanwhile, as the session's calls always share one. The
//     retry takes no budget, since a caller that is not a foreign waiter of a
//     run never gets that error, and every run it starts is its own.
//
// Before either retry the caller's context and session are checked again: a
// caller that is gone, or whose session is released, makes no call.
func (c *Cache) getOrInitCallTakingOver(
	ctx context.Context,
	sessionID string,
	resolver TypeResolver,
	req *CallRequest,
	fn func(context.Context) (AnyResult, error),
	profOp *wcprof.Op,
	cr *callReads,
) (AnyResult, error) {
	attempt := req
	ownRun := false
	for {
		res, err := c.getOrInitCallInner(ctx, sessionID, resolver, attempt, fn, profOp, ownRun, cr)
		// Only the bare signals release the caller: joined with another failure,
		// it is that failure's to return.
		if err == errJoinedCallDeclinedReuse || err == errRunOwnCall {
			if c.testBeforeOwnRunRetry != nil {
				c.testBeforeOwnRunRetry(sessionID)
			}
			if ctx.Err() != nil {
				// The caller left as well: the call isn't its to make.
				return nil, context.Cause(ctx)
			}
			if c.sessionIsReleased(sessionID) {
				// So did its session: nothing is left to run the call for.
				return nil, fmt.Errorf("get or init call: %w: %q", ErrCacheSessionReleased, sessionID)
			}
			if err == errJoinedCallDeclinedReuse {
				// The call this one joined declined reuse of its result, which
				// isn't this caller's own. It makes the call itself: a call that
				// joins no other, so it can't be released again.
				own := *req
				own.ConcurrencyKey = ""
				attempt = &own
			} else {
				ownRun = true
			}
			if ev := req.CacheEvidence; ev != nil {
				// The new attempt decides again, and nothing of the first attempt's
				// lookup, decision or hit is a fact about it. Core only allocates
				// the carrier, so nothing the caller set goes with the reset.
				*ev = *NewCacheDecision()
			}
			continue
		}
		return res, err
	}
}

// partReadScope is what a part read made under a context counts as
// (recordPartRead). A read counts when no call above it, up to the session's
// top, is a cached call that isn't session-bound: every session that gets
// there makes it again, since uncached and session-bound calls run in every
// session, while any other cached call runs only when its lookup misses.
type partReadScope struct {
	counts bool
}

type partReadScopeCtx struct{}

// readScope is the scope of a part read made under ctx. A context no call has
// scoped is at the session's top when no cached call encloses it, and
// otherwise counts as the cached call it names (CallerRecipe).
func readScope(ctx context.Context) partReadScope {
	if scope, ok := ctx.Value(partReadScopeCtx{}).(partReadScope); ok {
		return scope
	}
	return partReadScope{counts: CallerRecipe(ctx) == ""}
}

// withReadScope is ctx with its part reads scoped as scope.
func withReadScope(ctx context.Context, scope partReadScope) context.Context {
	return context.WithValue(ctx, partReadScopeCtx{}, scope)
}

// ReadScope is what the part reads made under a context count as, for a
// nested client to carry from the call its requests are made under to those
// requests, across the client's boundary, which a Go context value doesn't
// cross: a module function's call, or the call of an exec whose process
// calls back in. It is carried beside the call's recipe (CallerRecipe),
// which can't stand for it: a session-bound call names itself there, and an
// uncached call the call above it, while their reads count only when no
// other cached call is above them (partReadScope). The zero ReadScope
// carries nothing.
type ReadScope struct {
	scope partReadScope
	ok    bool
}

// CurrentReadScope is what the part reads made under ctx count as, for the
// requests of a nested client made under it to carry (ContextWithReadScope).
func CurrentReadScope(ctx context.Context) ReadScope {
	return ReadScope{scope: readScope(ctx), ok: true}
}

// ContextWithReadScope is ctx with its part reads counted as scope, which
// CurrentReadScope took under the call a nested client's request is made
// under. The zero ReadScope leaves ctx as it is.
func ContextWithReadScope(ctx context.Context, scope ReadScope) context.Context {
	if !scope.ok {
		return ctx
	}
	return withReadScope(ctx, scope.scope)
}

// outsideCountedReads is ctx for the evaluation of a result a read reads: the
// result's own call's work, which reads for that call, whether or not the read
// counted.
func outsideCountedReads(ctx context.Context) context.Context {
	scope := readScope(ctx)
	if !scope.counts {
		return ctx
	}
	scope.counts = false
	return withReadScope(ctx, scope)
}

//nolint:gocyclo // Core cache lookup/insert flow is intentionally centralized here.
func (c *Cache) getOrInitCallInner(
	ctx context.Context,
	sessionID string,
	resolver TypeResolver,
	req *CallRequest,
	fn func(context.Context) (AnyResult, error),
	profOp *wcprof.Op,
	ownRun bool,
	cr *callReads,
) (AnyResult, error) {
	if sessionID == "" {
		return nil, errors.New("get or init call: empty session ID")
	}
	if resolver == nil {
		return nil, errors.New("get or init call: type resolver is nil")
	}
	if req == nil || req.ResultCall == nil {
		return nil, fmt.Errorf("call request is nil")
	}
	ctx = ContextWithCall(ctx, req.ResultCall)
	// Cache-evidence carrier for this invocation (nil unless core armed it);
	// all writes below are plain field writes on the invoking goroutine.
	ev := req.CacheEvidence
	if ev != nil {
		ev.cache = c
	}

	if req.DoNotCache {
		if req.ReadVerifyNoExec {
			// nothing is cached for it to answer from
			return nil, ErrReadVerifyMiss
		}
		// don't cache, don't dedupe calls, just call it
		if ev != nil {
			// Identity derivation is skipped on this path, so the outcome is
			// the only fact recorded.
			ev.Outcome = CacheOutcomeUncached
		}

		// An uncached call runs whenever the call above it does: its reads
		// count as that call's do.
		val, err := fn(uncachedReadContext(ctx, req, cr))
		if err != nil {
			return nil, err
		}
		if val == nil {
			return nil, nil
		}
		if shared := val.cacheSharedResult(); shared != nil && shared.id != 0 {
			touchSharedResultLastUsed(shared, time.Now().UnixNano())
			normalized, err := wrapSharedResultWithResolver(ctx, shared, false, resolver)
			if err != nil {
				return nil, fmt.Errorf("normalize do-not-cache attached result: %w", err)
			}
			if err := c.trackSessionResult(ctx, sessionID, normalized, false); err != nil {
				return nil, fmt.Errorf("claim do-not-cache attached result: %w", err)
			}
			c.captureSessionResultInstallSpan(ctx, sessionID, normalized)
			return normalized, nil
		}
		if lazyEval := lazyEvalFuncOfResult(val); lazyEval != nil {
			return nil, fmt.Errorf("do-not-cache result %T cannot be lazy", val.Unwrap())
		}

		detached := &sharedResult{
			self:       val.Unwrap(),
			resultCall: req.ResultCall.cloneDetached(),
			hasValue:   true,
		}
		if shared := val.cacheSharedResult(); shared != nil {
			detached.sessionResourceHandle = shared.sessionResourceHandle
			if shared.requiredSessionResources != nil {
				detached.requiredSessionResources = shared.requiredSessionResources.Copy()
			}
		}
		if onReleaser, ok := UnwrapAs[OnReleaser](val); ok {
			return nil, fmt.Errorf("do-not-cache result %T cannot implement OnReleaser", onReleaser)
		}
		var objClass ObjectType
		detached.isObject, objClass, err = resultIsObject(val, resolver)
		if err != nil {
			return nil, fmt.Errorf("classify do-not-cache result: %w", err)
		}
		detached.objClass = newObjectClassRef(objClass)
		if detached.isObject {
			// An interface field can return a concrete object without a cache entry.
			detached.resultCall.Type = NewResultCallType(val.Type())
			normalized, err := wrapSharedResultWithResolver(ctx, detached, false, resolver)
			if err != nil {
				return nil, fmt.Errorf("normalize do-not-cache object result: %w", err)
			}
			return normalized, nil
		}
		return Result[Typed]{shared: detached}, nil
	}

	callDigest, err := req.deriveRecipeDigest(c)
	if err != nil {
		return nil, fmt.Errorf("derive request digest: %w", err)
	}
	// A session-bound call is made again by every session: its reads count as
	// the call above it's do. Any other cached call runs only when its lookup
	// misses: no read under it counts. The scope is set either way, before the
	// call names itself as the caller of the calls under it (CallerRecipe),
	// which the scope of a context no call has scoped would read.
	scope := readScope(ctx)
	if !req.ResultCall.SessionBound() {
		scope.counts = false
	}
	ctx = withReadScope(ctx, scope)
	// The call names the cached call it was made under, and is the caller of
	// the cached calls its resolver makes, if its span is reported: one that
	// isn't, as Generator.sync's isn't, or isn't cached installs nothing, so
	// the calls under it name the reported cached call above it, which the
	// service hears of.
	caller := CallerRecipe(ctx)
	if req.CacheReported {
		ctx = ContextWithCallerRecipe(ctx, callDigest)
	}
	requestSelf, requestInputRefs, err := req.selfDigestAndInputRefs(c)
	if err != nil {
		return nil, fmt.Errorf("derive request term digests: %w", err)
	}
	requestInputs := make([]digest.Digest, 0, len(requestInputRefs))
	for _, ref := range requestInputRefs {
		dig, err := ref.inputDigest(c)
		if err != nil {
			return nil, fmt.Errorf("derive request term input digest: %w", err)
		}
		requestInputs = append(requestInputs, dig)
	}
	if ev != nil {
		ev.Caller = caller
		ev.SelfDigest = requestSelf
		ev.StructuralInputs = requestInputs
		// Best-effort optional fact: pairing derivation shares the self-digest
		// code path, so an error here is not realistically reachable when the
		// derivation above succeeded; if it ever errors, the fact is dropped
		// rather than failing the call.
		if pairingDig, pairingErr := req.pairingDigest(c); pairingErr == nil {
			ev.PairingDigest = pairingDig
		}
	}
	callKey := callDigest.String()
	profOp.SetIdent(callKey)
	if ctx.Value(cacheContextKey{callKey}) != nil {
		return nil, ErrCacheRecursiveCall
	}
	callConcKeys := callConcurrencyKeys{
		callKey:        callKey,
		concurrencyKey: req.ConcurrencyKey,
	}
	if req.ReadVerifyNoExec && req.ReadMetadata.PlanHook != nil && req.ConcurrencyKey != "" {
		// A call that is asked to be answered from the cache alone fails when
		// it is not, which a call that runs must not: it shares no work with
		// the calls that do.
		callConcKeys.concurrencyKey += "\x00read-verify"
	}
	// The run that a foreign waiter makes when it runs its call itself is keyed
	// by its session too, and only that session's callers find it. A call looks
	// for such a run of its own session first, and only then for one that other
	// sessions can join.
	plainKeys := callConcKeys
	ownKeys := callConcKeys
	ownKeys.session = sessionID
	if ownRun {
		callConcKeys = ownKeys
	}
	identity := requestIdentity{recipe: callDigest, self: requestSelf, inputs: requestInputs, inputRefs: requestInputRefs}

	// A call joins a run of another session only if it takes callers of other
	// sessions itself: its request allows it, and its concurrency key is its
	// session, so nothing narrower than the session decides who may share it.
	// A call that is asked to be answered from the cache alone is neither: it
	// ends in a miss where a call that runs does not, so it waits on no run of
	// another session, and none waits on its run, as within a session
	// (callConcKeys).
	shareable := !ownRun && req.CrossSessionJoin && req.ConcurrencyKey != "" &&
		req.ConcurrencyKey == sessionID && !req.ListItem && !req.ReadVerifyNoExec
	hitRes, hit, err := c.lookupCacheForRequest(ctx, sessionID, resolver, req, callDigest, requestSelf, requestInputs, requestInputRefs)
	if err != nil {
		return nil, err
	}
	if hit {
		if ev != nil {
			// The lookup fact only: a hit on a still-pending lazy shell stays
			// outcome=hit while dag.pending/dag.cached keep the evaluation
			// facts (appendStatusAttrs is unchanged).
			ev.Outcome = CacheOutcomeHit
		}
		c.captureSessionLazySpanContext(ctx, sessionID, hitRes)
		c.captureSessionResultInstallSpan(ctx, sessionID, hitRes)
		return hitRes, nil
	}
	if req.ReadVerifyNoExec && req.ReadMetadata.PlanHook == nil {
		// Asked to be answered from the cache alone, and it is not: nothing
		// of it is looked for elsewhere, as it is for a call that runs. A call
		// of a module function goes on, for a record of another commit's may
		// still answer it (serveFromReads).
		return nil, readVerifyMissFor(req)
	}
	if lookup := c.noteRemoteMiss(req, callDigest, requestSelf, requestInputs, profOp.ID()); ev != nil {
		ev.MissRemoteLookup = lookup
	}
	// From its lookup to its check of ongoingCalls a call takes no lock that a
	// run's indexing holds: the run that the call's twin started could otherwise
	// end while the call waits for it, and the call would find no run to join.
	if c.testAfterLookupMiss != nil {
		c.testAfterLookupMiss(req)
	}

	var (
		confirmed   *sharedCandidate
		sharedTries int
	)
	for {
		wcprof.Lock(ctx, &c.callsMu, callsMuIdent)
		if c.ongoingCalls == nil {
			c.ongoingCalls = make(map[callConcurrencyKeys]*ongoingCall)
		}
		var oc *ongoingCall
		if req.ConcurrencyKey != "" {
			oc = c.ongoingCalls[ownKeys]
			if oc == nil {
				oc = c.ongoingCalls[plainKeys]
				if ownRun && oc != nil && oc.producerSession != sessionID {
					// A call that runs itself after it waited for another session's
					// run joins no run of another session again. A run of its own
					// session is another matter: that session's calls share one, as
					// they always did.
					oc = nil
				}
			}
		}
		if oc == nil && confirmed != nil {
			// The run was checked with callsMu released: it joins only if it still
			// takes joins.
			if c.sharedCandidateUsableLocked(sessionID, confirmed, callDigest, requestSelf) {
				oc = confirmed.oc
			}
			confirmed = nil
		}
		if oc == nil && shareable && sharedTries < maxSharedJoinChecks {
			if cands := c.sharedCandidatesLocked(sessionID, callDigest, requestSelf); len(cands) > 0 {
				sharedTries++
				c.callsMu.Unlock()
				confirmed = c.confirmSharedCandidates(ctx, sessionID, req, identity, cands)
				if confirmed == nil {
					// None of them fits: the call runs itself.
					sharedTries = maxSharedJoinChecks
				}
				continue
			}
		}
		if oc == nil {
			break
		}
		foreign, err := c.joinRunLocked(ctx, oc, sessionID, req, identity)
		c.callsMu.Unlock()
		if err != nil {
			return nil, err
		}
		if ev != nil {
			// This invocation's own decision: it deduplicated into the
			// concurrent identical call. Its earlier lookup-miss facts
			// stay in the carrier but are stamped only for executed
			// outcomes (they describe the pre-join probe, not a miss).
			ev.Outcome = CacheOutcomeJoined
		}
		profOp.SetOutcomeHint(wcprof.OutcomeJoined)
		return c.wait(ctx, sessionID, resolver, oc, req, true, foreign, cr)
	}

	// Intentional tradeoff: we do not perform a second e-graph lookup while
	// holding callsMu. A concurrent completion can index and drop its
	// singleflight entry between the first lookup and this point, which may lead
	// to occasional redundant execution instead of a late cache hit. We accept
	// that waste to avoid paying an extra lookup on this miss path.

	// The run holds an operation of its own on the producer's session until it
	// ends: the session's cleanup waits for the operations of the session, so
	// releasing the session cannot collect what the callback loaded before the
	// run's publication has claimed it. A session that is already released
	// starts no run.
	runSession, err := c.beginSessionOperation(sessionID)
	if err != nil {
		c.callsMu.Unlock()
		return nil, fmt.Errorf("start call: %w", err)
	}

	// Make a new call with a lifecycle scope that's only canceled when all
	// caller contexts are canceled. One shared callback owns one client scope
	// lease, regardless of how many waiters join it.
	callCtx := context.WithValue(ctx, cacheContextKey{callKey}, struct{}{})
	sharedBase, clientScopeLease, err := engine.DetachClientScope(
		callCtx,
		engine.ClientLeaseSharedWork,
		"call/"+callKey,
	)
	if err != nil {
		c.callsMu.Unlock()
		runSession.finish(false)
		return nil, fmt.Errorf("acquire shared client scope: %w", err)
	}
	callCtx, cancel := context.WithCancelCause(sharedBase)
	var execOp *wcprof.Op
	if wcprof.Enabled(ctx) {
		// the shared execution of this call's resolver; all singleflighted
		// callers wait on this op (native: full detail, not filtered by profile-skip)
		callCtx, execOp = wcprof.BeginOp(callCtx, wcprof.OpKindCallExec, profCallClass(req.ResultCall), wcprof.OpOpts{
			Ident:    callKey,
			ClientID: profClientID(ctx),
		})
	}
	// The OTel analog of execOp: the call_exec span for the OTel
	// profiling source, minted here — on the call's detached context, under
	// callsMu and before the ongoingCalls publish below (target-before-primitive) —
	// so the resolver's sub-call spans nest under it and every joiner has a valid
	// wait target. Independent of wcprof so the OTel source works from a Cloud
	// trace alone.
	var execSpan trace.Span
	if OTelProfActive(callCtx) && !req.ResultCall.ProfileSkip {
		callCtx, execSpan = beginOTelCallExec(callCtx, callKey, profCallClass(req.ResultCall))
		RecordOpSpan(execOp, execSpan)
	}
	sharedWorkCtx, releaseOperationLease, err := withOperationLease(withoutOperationLease(callCtx))
	if err != nil {
		c.callsMu.Unlock()
		cancel(err)
		clientScopeLease.Release()
		runSession.finish(false)
		execOp.End(wcprof.OutcomeError)
		if execSpan != nil {
			execSpan.End()
		}
		return nil, fmt.Errorf("acquire shared operation lease: %w", err)
	}
	decline := &persistDecline{}
	sharedWorkCtx = context.WithValue(sharedWorkCtx, persistDeclineKey{}, decline)
	expiry := &expiryLimit{}
	sharedWorkCtx = context.WithValue(sharedWorkCtx, expiryLimitKey{}, expiry)
	borrowed := &borrowedResults{}
	sharedWorkCtx = context.WithValue(sharedWorkCtx, borrowedResultsKey{}, borrowed)
	sharedWorkCtx = withoutCallScopes(sharedWorkCtx)
	sharedWorkCtx, resolverMarks := cachedReadContext(sharedWorkCtx, req)
	// The run publishes its result with a copy of the producer's request, so
	// what the producer's caller does with its own request after it leaves
	// cannot reach the publication. The copy shares the request's frame, which
	// nothing changes once a call is made, and takes none of the caller's
	// per-invocation evidence.
	producerReq := *req
	producerReq.CacheEvidence = nil
	var runTelemetry RunTelemetrySource
	if shareable {
		runTelemetry = c.beginRunTelemetry(ctx, req)
	}
	oc := &ongoingCall{
		runTelemetry:            runTelemetry,
		callConcurrencyKeys:     callConcKeys,
		ttlSeconds:              req.TTL,
		waitCh:                  make(chan struct{}),
		reuseDeclinedCh:         make(chan struct{}),
		cancel:                  cancel,
		waiters:                 1,
		clientScopeLease:        clientScopeLease,
		sharedWorkCtx:           sharedWorkCtx,
		persistDecline:          decline,
		expiryLimit:             expiry,
		borrowed:                borrowed,
		resolverMarks:           resolverMarks,
		releaseOperationLeaseFn: releaseOperationLease,
		producerSession:         sessionID,
		producerReq:             &producerReq,
		producerResolver:        resolver,
		session:                 runSession,
		profOpID:                execOp.ID(),
		// snapshot the target's skip decision for the OTel wait condition (oc.res is not
		// set yet when joiners wait). Checking the TARGET's flag keeps the OTel
		// source dangle-proof: a skipped target never minted its call_exec span, so a
		// joiner must not emit a wait into it. Native is unaffected (full detail).
		profSkip: req.ResultCall.ProfileSkip,
	}
	oc.sharedWorkCtx = withWaitNode(oc.sharedWorkCtx, oc)
	decline.raise = func() { c.releaseJoinersOfDeclinedReuse(oc) }
	decline.bindRun = func() { c.bindRunToProducer(oc) }
	borrowed.onBorrow = func() { c.releaseWaitersLackingBorrowed(oc) }
	// The call that starts the run waits on it, and is not one that joined it.
	addWaitLocked(ctx, oc, false, nil)
	if req.IsPersistable {
		oc.isPersistable.Store(true)
	}
	if execSpan != nil {
		// stash the call_exec span context as the joiner wait target, under
		// callsMu and before the ongoingCalls publish below (target-before-primitive)
		oc.execSpanCtx = execSpan.SpanContext()
	}

	if req.ConcurrencyKey != "" {
		c.ongoingCalls[callConcKeys] = oc
	}
	if shareable {
		c.indexSharedRunLocked(oc, identity)
	}

	go c.runCall(oc, callKey, fn, execOp, execSpan)

	c.callsMu.Unlock()
	if ev != nil {
		// The decision fact: the cache chose to execute. It stays recorded even
		// if the resolver later errors — the span's own error/cancel status
		// carries that separately.
		ev.Outcome = CacheOutcomeExecuted
	}
	profOp.SetOutcomeHint(wcprof.OutcomeExecuted)
	return c.wait(ctx, sessionID, resolver, oc, req, false, nil, cr)
}

// runCall is the run of a call: it runs the callback, and publishes the
// result if the callback succeeded and a waiter is left to receive it. It ends
// by releasing everything the run holds, finishing its operation on the
// producer's session, and closing waitCh.
func (c *Cache) runCall(
	oc *ongoingCall,
	callKey string,
	fn func(context.Context) (AnyResult, error),
	execOp *wcprof.Op,
	execSpan trace.Span,
) {
	// However the run ends, it lets go of its session and wakes its waiters.
	defer c.endRun(oc)

	// A call of a module function that runs records what the function reads.
	// Its hook is asked here, in the run, and not before the call has found
	// whether there is a run to join: a call that joins one asks nothing, and
	// what the hook loads of the graph is never between a call's lookup and
	// its check of ongoingCalls. A call keyed to its session is made again in
	// every session: no record of it answers a call at another commit, and its
	// own resolver's marks are what its result carries.
	if req := oc.producerReq; req.ReadMetadata.PlanHook != nil {
		if req.ResultCall.SessionBound() {
			oc.readUnrecorded = readUnrecorded{code: ReadUnrecordedKeyedToSession}
		} else {
			oc.readCollector, oc.readUnrecorded = c.beginReadRecord(stripReadPlanScopes(oc.sharedWorkCtx), req, digest.Digest(callKey))
		}
	}

	// A call of a module function may be answered by what a call at another
	// commit read, before it runs.
	val, served := AnyResult(nil), false
	if oc.producerReq.ReadMetadata.PlanHook != nil {
		val, served = c.serveFromReads(oc, oc.producerSession, oc.producerResolver)
	}
	var err error
	switch {
	case served:
	case oc.producerReq.ReadVerifyNoExec && oc.producerReq.ReadMetadata.PlanHook != nil:
		// asked to be answered from the cache alone, and it is not
		err = ErrReadVerifyMiss
	default:
		// The collector is the function's alone: the run's shared context,
		// which a caller that waits for the run reads, never carries it.
		fnCtx := oc.sharedWorkCtx
		if oc.readCollector != nil {
			fnCtx = ContextWithReadCollector(fnCtx, oc.readCollector)
		}
		val, err = fn(fnCtx)
	}
	oc.err = err
	oc.val = val
	EndProfSpan(execSpan, &err)

	if err != nil {
		wcprof.Lock(oc.sharedWorkCtx, &c.callsMu, callsMuIdent)
		// A failed call takes no more joiners: a caller that arrives now runs
		// the call itself, not the failure of the one that ended.
		//
		// A session that begins closing stops the work that needs it, and removal
		// closes the producer's scope before it tears down any of the work's
		// dependencies, so a failure after the closing began may be what either
		// causes. The waiters take the work over.
		oc.producerClosed = oc.clientScopeLease.SessionClosing()
		c.retireOngoingCallLocked(oc)
		c.callsMu.Unlock()
		// A successful callback's outcome is its publication's, logged there.
		logProducerRemovedOutcome(oc.sharedWorkCtx, "call", callKey, err)
	}
	if c.testAfterCallbackWaiterCheck != nil {
		c.testAfterCallbackWaiterCheck()
	}

	wcprof.Lock(oc.sharedWorkCtx, &c.callsMu, callsMuIdent)
	// Whether it succeeded or failed, the call's work is over, so what the work
	// left running, such as a service, makes requests under the call that wait on
	// nothing the call's end depends on.
	oc.workEnded = true
	// The value is published only for a waiter that is still there to receive
	// it. A waiter that leaves from now on does not stop the publication,
	// which the run ends itself.
	publish := err == nil && oc.waiters > 0
	if publish {
		oc.publishing = true
	}
	c.callsMu.Unlock()
	// The execution's op ends once the callback has taken and let go of
	// callsMu, so that a wait for it is within the op it names.
	execOp.EndWithResult(profErrOutcome(err), profResultID(val))
	if publish {
		c.publishRun(oc)
		return
	}
	if err == nil {
		// No waiter is left to receive the value, so nothing publishes it and
		// nothing owns it: the run releases it, which no collection will.
		c.releaseUnownedValue(context.WithoutCancel(oc.sharedWorkCtx), oc, val)
	}
	_ = oc.releaseSharedWorkLeases(context.WithoutCancel(oc.sharedWorkCtx))
}

// endRun is the end of every run. It lets go of the run's operation on the
// producer's session and then wakes the waiters, so a caller that returns and
// releases its session finds the run no longer holding it: the session's
// cleanup then runs in that release, as it did when no run held the session.
//
// If the session was released while the run went on, the cleanup that was held
// back runs when the operation ends, and it can take long, since it releases
// everything the session claimed. The waiters then belong to other sessions,
// since the producer's own call has failed, and need nothing of that cleanup,
// so they wake first.
func (c *Cache) endRun(oc *ongoingCall) {
	if oc.session.sessionReleased() {
		close(oc.waitCh)
		oc.session.finish(false)
	} else {
		oc.session.finish(false)
		close(oc.waitCh)
	}
	// The same holds for a session of a foreign waiter that was released while
	// the run decided for it: the other foreign sessions' operations ended with
	// their decisions, before the wake.
	oc.finishForeignOperations()
}

// freshValueRelease returns the release hook of a value that a call made and
// the cache does not own yet, or nil if the value has none or is owned
// elsewhere: a result the cache already holds, or an inline borrow, whose
// storage belongs to its host.
func freshValueRelease(val AnyResult) OnReleaseFunc {
	if val == nil {
		return nil
	}
	if shared := val.cacheSharedResult(); shared != nil && (shared.id != 0 || shared.inlineBorrow != nil) {
		return nil
	}
	if onReleaser, ok := UnwrapAs[OnReleaser](val); ok {
		return onReleaser.OnRelease
	}
	return nil
}

// releaseUnownedValue releases a fresh value that no publication took, once.
// A failure is recorded with the cache's release cleanup errors, since nobody
// is left to receive it.
func (c *Cache) releaseUnownedValue(ctx context.Context, oc *ongoingCall, val AnyResult) {
	release := freshValueRelease(val)
	if release == nil {
		return
	}
	if err := release(ctx); err != nil {
		c.recordReleaseCleanupError(oc.producerSession, false, fmt.Errorf("release a value that nothing published: %w", err))
	}
}

// publishRun publishes the result of a run whose callback succeeded, with the
// session, request and resolver of the call that started the run, which it
// does under the producer's scope whether or not the producer's session is
// still live. It ends the run's life in ongoingCalls and releases the run's
// shared leases. The run keeps the hold on the published result until the last
// waiter leaves, and releases it itself if no waiter is left.
func (c *Cache) publishRun(oc *ongoingCall) {
	begunAt := time.Now()
	var pubOp *wcprof.Op
	if oc.profOpID != 0 {
		// result publication (indexing, dependency attachment) parented
		// under the shared execution op; recorded iff the execution was
		// (the op ID carried by the context opts this into recording)
		_, pubOp = wcprof.BeginOp(
			wcprof.ContextWithOpID(context.Background(), oc.profOpID),
			wcprof.OpKindInternal, "dagql.publishResult", wcprof.OpOpts{},
		)
	}
	// OTel analog of pubOp: a native-parity diagnostic span,
	// child of the already-ended call_exec span carried by sharedWorkCtx.
	var pubSpan trace.Span
	if oc.execSpanCtx.IsValid() {
		pubSpan = beginOTelPublishResult(context.WithoutCancel(oc.sharedWorkCtx))
		oc.pubSpan = pubSpan
		RecordOpSpan(pubOp, pubSpan)
	}
	publication := &runPublication{at: begunAt}
	if pubOp != nil {
		publication.opID = pubOp.ID()
	}
	if pubSpan != nil {
		publication.spanCtx = pubSpan.SpanContext()
	}
	c.callsMu.Lock()
	oc.publication = publication
	c.callsMu.Unlock()
	// No call made in publication is one of the function that ran.
	pubCtx := context.WithValue(WithoutReadState(context.WithoutCancel(oc.sharedWorkCtx)), publishingRunContextKey{}, oc)
	if pubOp != nil {
		// what publication waits for is publication's, not the ended
		// execution's
		pubCtx = wcprof.ContextWithOpID(pubCtx, pubOp.ID())
	}
	oc.attachHold.open(oc.producerSession)
	oc.initCompletedResultErr = c.initCompletedResult(pubCtx, oc.producerResolver, oc, oc.producerReq, oc.producerSession)
	// What the publication pinned for the producer's released session is no
	// longer needed: the published result owns what it attached.
	if err := c.releaseAttachHold(pubCtx, oc); err != nil {
		c.recordReleaseCleanupError(oc.producerSession, false, fmt.Errorf("release the publication's temporary holds: %w", err))
	}
	if oc.initCompletedResultErr == nil {
		c.finishReadWork(pubCtx, oc)
	}
	if oc.initCompletedResultErr != nil && (oc.res == nil || oc.res.id == 0) {
		// The publication failed before it registered anything, so nothing
		// owns the value and no collection reaches it. A publication that
		// failed after registering the result released the value itself, by
		// rolling the result back or collecting it, and an adopted or cache-backed
		// result is owned by the cache.
		c.releaseUnownedValue(pubCtx, oc, oc.val)
	}
	EndProfSpan(pubSpan, &oc.initCompletedResultErr)
	oc.pubSpan = nil

	// The publication's op ends once it has taken and let go of callsMu, so
	// that a wait for it is within the op it names.
	if c.testBeforePublicationLock != nil {
		c.testBeforePublicationLock()
	}
	wcprof.Lock(pubCtx, &c.callsMu, callsMuIdent)
	oc.needsPersistedEdge = oc.initCompletedResultErr == nil &&
		oc.res != nil &&
		oc.isPersistable.Load() &&
		!oc.persistDecline.isDeclined() &&
		!oc.resDeclined
	if oc.needsPersistedEdge {
		oc.pendingEdge = &pendingRetention{expiresAtUnix: oc.persistedEdgeExpiresAtUnix}
	}
	// Publication runs under the producer's scope too; see the callback.
	oc.producerClosed = oc.initCompletedResultErr != nil && oc.clientScopeLease.SessionClosing()
	// The run takes no join from here on, so the foreign waiters it decides for
	// are those it has now. A run that declined reuse released every joiner
	// already, so it decides for none: a claim made for a waiter that is gone
	// would take an entry for a session that discards the decision.
	c.retireOngoingCallLocked(oc)
	var foreign []*foreignWaiter
	if oc.initCompletedResultErr == nil && !oc.persistDecline.isReuseDeclined() {
		foreign = oc.foreignWaitersLocked()
	}
	c.callsMu.Unlock()
	if pubOp != nil {
		var resID uint64
		if oc.res != nil {
			resID = uint64(oc.res.id)
		}
		pubOp.EndWithResult(profErrOutcome(oc.initCompletedResultErr), resID)
	}
	// The cache's decision for each foreign waiter is made before any waiter is
	// woken, while the handoff hold pins the result.
	c.decideForeignWaiters(context.WithoutCancel(oc.sharedWorkCtx), oc, foreign)
	if c.testAfterForeignDecisions != nil {
		c.testAfterForeignDecisions(oc)
	}
	c.callsMu.Lock()
	oc.published = true
	noWaiters := oc.waiters == 0
	c.callsMu.Unlock()
	logProducerRemovedOutcome(oc.sharedWorkCtx, "call", oc.callConcurrencyKeys.callKey, oc.initCompletedResultErr)
	_ = oc.releaseSharedWorkLeases(context.WithoutCancel(oc.sharedWorkCtx))
	if noWaiters && oc.handoffHoldActive {
		// Every waiter left while the run published, so none is left to release
		// the hold on the published result: the run does, and the result goes
		// if nobody else owns it.
		if err := c.releaseOngoingCallHandoff(pubCtx, oc); err != nil {
			c.recordReleaseCleanupError(oc.producerSession, false, fmt.Errorf("release the published result's hold: %w", err))
		}
	}
}

func (c *Cache) lookupCallRequest(
	ctx context.Context,
	sessionID string,
	resolver TypeResolver,
	req *CallRequest,
) (AnyResult, bool, error) {
	if sessionID == "" {
		return nil, false, errors.New("lookup call request: empty session ID")
	}
	if resolver == nil {
		return nil, false, errors.New("lookup call request: type resolver is nil")
	}
	if req == nil || req.ResultCall == nil {
		return nil, false, fmt.Errorf("call request is nil")
	}

	callDigest, err := req.deriveRecipeDigest(c)
	if err != nil {
		return nil, false, fmt.Errorf("derive request digest: %w", err)
	}
	requestSelf, requestInputRefs, err := req.selfDigestAndInputRefs(c)
	if err != nil {
		return nil, false, fmt.Errorf("derive request term digests: %w", err)
	}
	requestInputs := make([]digest.Digest, 0, len(requestInputRefs))
	for _, ref := range requestInputRefs {
		dig, err := ref.inputDigest(c)
		if err != nil {
			return nil, false, fmt.Errorf("derive request term input digest: %w", err)
		}
		requestInputs = append(requestInputs, dig)
	}

	hitRes, hit, err := c.lookupCacheForRequest(ctx, sessionID, resolver, req, callDigest, requestSelf, requestInputs, requestInputRefs)
	if err != nil {
		return nil, false, err
	}
	if !hit {
		return nil, false, nil
	}
	return hitRes, true, nil
}

func (c *Cache) lookupCacheForDigests(
	ctx context.Context,
	sessionID string,
	resolver TypeResolver,
	recipeDigest digest.Digest,
	extraDigests []call.ExtraDigest,
) (AnyResult, bool, error) {
	if sessionID == "" {
		return nil, false, errors.New("lookup cache for digests: empty session ID")
	}
	if resolver == nil {
		return nil, false, errors.New("lookup cache for digests: type resolver is nil")
	}
	if recipeDigest == "" {
		return nil, false, nil
	}

	c.lookupLockGraph(ctx)
	// The hit's use is stamped in wall time; its expiry is judged and counted
	// by the cache's clock.
	now := time.Now()
	nowUnix := c.clockNow().Unix()
	match := c.lookupMatchForDigestsLocked(recipeDigest, extraDigests, nowUnix)
	c.traceLookupAttempt(ctx, recipeDigest.String(), "", nil, false)
	hitRes := c.selectLookupCandidateForSessionLocked(sessionID, match.candidates)
	if hitRes == nil {
		c.traceLookupMissNoMatch(ctx, recipeDigest.String(), false, -1, "", 0)
		c.egraphMu.Unlock()
		return nil, false, nil
	}

	c.markEntryClassLocked(hitRes.id, StampLookupHit)
	c.setExpiryLocked(hitRes, mergeSharedResultExpiryUnix(
		hitRes.expiresAtUnix,
		candidateSharedResultExpiryUnix(nowUnix, 0),
	))
	touchSharedResultLastUsed(hitRes, now.UnixNano())
	retRes := Result[Typed]{
		shared:   hitRes,
		hitCache: true,
	}
	c.traceLookupHit(ctx, recipeDigest.String(), hitRes, match.termDigest)
	hitShared := retRes.cacheSharedResult()
	if hitShared == nil || hitShared.id == 0 {
		c.egraphMu.Unlock()
		return nil, false, fmt.Errorf("lookup cache for digests: hit missing shared result ID")
	}

	_, trackedCount, err := c.acquireSessionResultLocked(ctx, sessionID, hitShared)
	// Capture the requirement generation inside the same critical section as
	// the selection-time subset check (see lookupCacheForRequest).
	requiredGenAtSelection := hitShared.requiredSessionResourcesGen.Load()
	c.egraphMu.Unlock()
	if err != nil {
		return nil, false, err
	}

	loadedHit, err := c.ensurePersistedHitValueLoaded(ctx, resolver, retRes)
	if err != nil {
		if errors.Is(err, errAttachRefusedByProducerRelease) {
			// The producing session's release failed the attachment; this
			// reader is innocent, so convert to a miss keeping the
			// recorded session edge (see lookupCacheForRequest).
			return nil, false, nil
		}
		if errors.Is(err, errMergedPayloadRefused) {
			// The hit's merged record was refused at its first use (see
			// lookupCacheForRequest): it is taken back, and the call runs
			// instead.
			c.takeBackRefused(ctx, hitShared, err)
			return nil, false, nil
		}
		return nil, false, err
	}
	if c.testBeforeServeRequirementRecheck != nil {
		c.testBeforeServeRequirementRecheck(hitShared)
	}
	if !c.sessionStillSatisfiesResourceRequirements(ctx, sessionID, hitShared, requiredGenAtSelection) {
		// The required set grew after this hit was selected; fall through
		// to the singleflight, keeping the recorded session edge (see
		// lookupCacheForRequest).
		return nil, false, nil
	}
	if c.traceEnabled() {
		c.traceSessionResultTracked(ctx, sessionID, loadedHit, true, trackedCount)
	}
	return loadedHit, true, nil
}

// endCallWait records, in the profile and in the trace, that the caller waited
// on the run oc until now.
//
// A caller that joined the run, and whose wait went on through the run's
// publication, records the wait as two. The first is a wait on the call's
// execution, which ends where publication began, and the second a wait on the
// publication, which has its own op and span: publication goes on after the
// execution ended, so the time the wait spent there is not a wait on the
// execution. A wait that ended before publication began, or on a run whose
// publication has no op or no span to wait on, is the one wait it always was.
// So is the wait of the run's own caller: it waits on its own execution, inside
// its own row, where publication is part of the work.
func (c *Cache) endCallWait(ctx context.Context, oc *ongoingCall, reason wcprof.WaitReason, profWait *wcprof.Wait, joined bool, start time.Time) {
	// The times stay time.Time for the profile, whose recorder reads the
	// monotonic clock: a time rebuilt from wall nanoseconds would not. The
	// trace reads wall nanoseconds, as it always has.
	end := time.Now()
	var pub *runPublication
	if joined {
		if p := c.publicationOf(oc); p != nil && p.at.Before(end) {
			pub = p
		}
	}
	// The wait on the publication begins where the publication did, or where
	// the wait did if it began later.
	pubFrom := start
	if pub != nil && pub.at.After(start) {
		pubFrom = pub.at
	}
	if pub != nil && pub.opID != 0 {
		profWait.EndAt(pub.at)
		wcprof.RecordWaitOn(ctx, pub.opID, reason, pubFrom, end)
	} else {
		profWait.End()
	}
	if oc.profSkip {
		// check the TARGET's flag (oc.profSkip): a skipped target never minted
		// oc.execSpanCtx, so a recording joiner must not emit a targetless wait that
		// the structural validation would count as unresolved (distinct from a genuine
		// invalid target, which we DO emit so mixed-recording loss still fails loud)
		return
	}
	if pub == nil || !pub.spanCtx.IsValid() {
		EmitOTelWait(ctx, oc.execSpanCtx, reason, start.UnixNano(), end.UnixNano())
		return
	}
	if pub.at.After(start) {
		EmitOTelWait(ctx, oc.execSpanCtx, reason, start.UnixNano(), pub.at.UnixNano())
	}
	EmitOTelWait(ctx, pub.spanCtx, reason, pubFrom.UnixNano(), end.UnixNano())
}

// publicationOf returns where the run's publication began, or nil if it has
// not begun.
func (c *Cache) publicationOf(oc *ongoingCall) *runPublication {
	c.callsMu.Lock()
	defer c.callsMu.Unlock()
	return oc.publication
}

//nolint:gocyclo // wait is a state machine; splitting it obscures the control flow.
func (c *Cache) wait(
	ctx context.Context,
	sessionID string,
	resolver TypeResolver,
	oc *ongoingCall,
	req *CallRequest,
	joined bool,
	fw *foreignWaiter,
	cr *callReads,
) (AnyResult, error) {
	defer c.removeWait(ctx, oc, joined, fw)
	// The caller of the call reads its mark whatever the call's outcome: a call
	// that declined reuse and then failed, as a prompt that was cancelled does,
	// still stands alone, and so does what stands for it (CallScopes). A caller
	// that joined the call never ran it: it reads the mark of the call it makes
	// itself once released (getOrInitCallTakingOver).
	if !joined {
		defer func() { cr.reuseDeclined = oc.persistDecline.isReuseDeclined() }()
	}
	var (
		completionErr error
		canceledErr   error
		completed     bool
	)
	// What the resolver read of the commit is the call's, even when it ends
	// in no result: the function that made the call may have caught the error.
	// A caller that joined the call takes it only with the call's outcome: one
	// that is released, or whose context ends, leaves without it.
	defer func() {
		if !joined || completed {
			cr.resolver |= oc.resolverMarks.load()
		}
	}()

	reason := wcprof.WaitReasonCallExec
	if joined {
		reason = wcprof.WaitReasonSingleflight
	}
	var profWait *wcprof.Wait
	if wcprof.Enabled(ctx) {
		// native: full detail, not filtered by profile-skip
		profWait = wcprof.BeginWait(ctx, oc.profOpID, reason)
	}
	// OTel wait edge: record the blocked interval as a span
	// link on the caller's current span, targeting the call_exec span. For a
	// joiner this is the only edge connecting it to the execution (the
	// load-bearing fix — a singleflight joiner would otherwise lose the wait, and a
	// telemetry-suppressed joiner has no span of its own to carry it); for the executor it is
	// redundant-but-harmless (call_exec already nests under it). Emitted from the
	// cache layer because a telemetry-suppressed caller never enters AroundFunc,
	// and absolute Unix nanos so the loader can rebase to the trace epoch.
	waitStart := time.Now()
	// A foreign waiter's span says, while it runs, that the call waits on
	// another session: the wait edge above is emitted only when the wait ends.
	var sessionWait trace.Span
	if fw != nil {
		sessionWait = beginOTelSessionWait(ctx)
	}
	// A caller that joined the call is released when the resolver declines
	// reuse. The call's own caller isn't: its result is its own.
	var released <-chan struct{}
	if joined {
		released = oc.reuseDeclinedCh
	}
	// A foreign waiter's own session can be released while it waits: nothing is
	// left to serve it, and the run's decision for it is moot. The run can also
	// exclude it while it goes on, because the run's result is not for the
	// waiter's session.
	var (
		sessionReleased <-chan struct{}
		excluded        <-chan struct{}
	)
	var runCopy RunTelemetryCopy
	if fw != nil {
		sessionReleased = c.sessionLifecycle(sessionID).released
		excluded = fw.excluded
		runCopy = c.followRun(ctx, oc, fw, req)
	}
	select {
	case <-oc.waitCh:
		completed = true
	case <-released:
		canceledErr = errJoinedCallDeclinedReuse
	case <-excluded:
		canceledErr = errRunOwnCall
	case <-sessionReleased:
		canceledErr = fmt.Errorf("%w: %q", ErrCacheSessionReleased, sessionID)
	case <-ctx.Done():
		canceledErr = context.Cause(ctx)
	}
	// The wait ends where the select does. What the waiter does after it, such
	// as stopping its copy of the run's telemetry, is not a wait on the run, and
	// the run may have gone on to its publication meanwhile, which the wait must
	// not name.
	if fw != nil {
		fw.waited = time.Since(fw.joinedAt)
	}
	if sessionWait != nil {
		sessionWait.End()
	}
	if fw != nil && c.testAfterWaitSelect != nil {
		c.testAfterWaitSelect(completed)
	}
	c.endCallWait(ctx, oc, reason, profWait, joined, waitStart)
	if runCopy != nil {
		// The copy of the run's telemetry is complete before the call returns,
		// so the waiter's call span ends after it. Only a waiter that takes the
		// run's own result gets the copy to the run's end. Any other waiter
		// stops as one that left does and keeps what was copied: it runs its
		// call itself, or has another entry, so what the run did to its end is
		// not what it shows. The decision is read only once the run woke the
		// waiter, which is after the run set it, and joined is set only on a
		// decision that found the run's result (foreignDecision).
		takesRun := completed && ctx.Err() == nil && !c.sessionIsReleased(sessionID) &&
			fw.decision.joined
		runCopy.Stop(ctx, takesRun)
	}

	if fw != nil && (completed || canceledErr == errRunOwnCall || canceledErr == errJoinedCallDeclinedReuse) {
		// The select above picks at random among the channels that are ready. A
		// foreign waiter whose caller was cancelled, or whose session was
		// released, leaves with its own error whatever the run decided for it or
		// released it for, and a release it did not make is not counted.
		if ctx.Err() != nil {
			completed = false
			canceledErr = context.Cause(ctx)
		} else if c.sessionIsReleased(sessionID) {
			completed = false
			canceledErr = fmt.Errorf("%w: %q", ErrCacheSessionReleased, sessionID)
		}
	}
	if completed && joined && oc.persistDecline.isReuseDeclined() {
		// The call finished as it declined reuse, before this caller was
		// released: its outcome isn't this caller's either. Leaving through
		// the path below, as a caller that stops waiting does, whatever the
		// outcome was.
		completed = false
		canceledErr = errJoinedCallDeclinedReuse
	}
	if completed {
		completionErr = oc.err
	}

	if !completed {
		if fw != nil {
			// A foreign waiter that the run released while it went on runs its call
			// itself: the cache counts it as it counts one released at the run's end.
			switch canceledErr {
			case errJoinedCallDeclinedReuse:
				c.noteSharedRelease(ctx, oc, sessionID, sharedReleaseReuseDeclined, fw.waited)
			case errRunOwnCall:
				c.noteSharedRelease(ctx, oc, sessionID, c.excludedReason(fw), fw.waited)
			}
		}
		wcprof.Lock(ctx, &c.callsMu, callsMuIdent)
		c.leaveRunLocked(oc, fw)
		lastWaiter := oc.waiters == 0
		// Once the run has published, the last waiter to leave releases the
		// hold on the published result. If the run is still publishing, it
		// sees at its end that none is left and releases the hold itself.
		releaseHandoff := lastWaiter && oc.published && oc.handoffHoldActive
		if lastWaiter && !oc.publishing {
			// The run has not reached publication: with no waiter left it stops,
			// and a callback that finishes after that publishes nothing. A run
			// that is publishing goes on to the end, which is its own.
			c.retireOngoingCallLocked(oc)
			oc.cancel(canceledErr)
		}
		c.callsMu.Unlock()
		if releaseHandoff {
			if fw != nil {
				// What the release of the producer's value returns is the
				// producer's, not the waiter's.
				c.releaseHandoffForForeignWaiter(oc)
			} else if relErr := c.releaseOngoingCallHandoff(ctx, oc); relErr != nil {
				return nil, errors.Join(canceledErr, relErr)
			}
		}
		return nil, canceledErr
	}

	if fw != nil {
		// The run's decision for a caller of another session is the caller's.
		return c.finishForeignWait(ctx, sessionID, resolver, oc, req, fw)
	}

	if completionErr != nil {
		if ev := req.CacheEvidence; ev != nil && errors.Is(completionErr, ErrReadVerifyMiss) {
			// A call asked to be answered from the cache alone is never run, so
			// the cache did not choose to execute it: its outcome, set before
			// the answer was known, is none.
			ev.Outcome = ""
		}
		wcprof.Lock(ctx, &c.callsMu, callsMuIdent)
		oc.waiters--
		lastWaiter := oc.waiters == 0
		if lastWaiter {
			c.retireOngoingCallLocked(oc)
			oc.cancel(completionErr)
		}
		c.callsMu.Unlock()
		return nil, completionErr
	}

	if oc.initCompletedResultErr != nil {
		wcprof.Lock(ctx, &c.callsMu, callsMuIdent)
		oc.waiters--
		lastWaiter := oc.waiters == 0
		c.callsMu.Unlock()
		if lastWaiter && oc.handoffHoldActive {
			if relErr := c.releaseOngoingCallHandoff(ctx, oc); relErr != nil {
				return nil, relErr
			}
		}
		return nil, oc.initCompletedResultErr
	}
	if oc.res == nil {
		wcprof.Lock(ctx, &c.callsMu, callsMuIdent)
		oc.waiters--
		lastWaiter := oc.waiters == 0
		c.callsMu.Unlock()
		if lastWaiter && oc.handoffHoldActive {
			if relErr := c.releaseOngoingCallHandoff(ctx, oc); relErr != nil {
				return nil, relErr
			}
		}
		return nil, fmt.Errorf("cache wait completed without initialized result")
	}

	touchSharedResultLastUsed(oc.res, time.Now().UnixNano())
	if ev := req.CacheEvidence; ev != nil {
		// The last waiter creates the edge, possibly after this call's span
		// ends; until then the span reports it as the publication's. The
		// edge is this call's own only when its request is persistable: a
		// waiter that isn't shares an edge another waiter asked for.
		ev.pendingEdge = oc.pendingEdge
		ev.Persisted = req.IsPersistable && oc.pendingEdge != nil
		ev.Adopted = oc.adopted
		ev.AdoptedRemote = oc.adoptedRemote
		ev.AdoptedMergedAtUnixNano = oc.adoptedMergedAt
		ev.AdoptedMergedRoute = oc.adoptedRoute
		ev.KeptOverRemote = oc.keptOverRemote
		ev.KeptOverRemoteMergedAtUnixNano = oc.keptOverRemoteMergedAt
		ev.KeptOverRemoteMergedRoute = oc.keptOverRemoteRoute
		// What the shared call came to is every waiter's that has a span,
		// since the waiter that ran it may have none: the record it made or
		// was answered by, and whether a record answered it. Of identical
		// calls in a session only one has a span, and it may be the one that
		// joined.
		if oc.readReport != nil {
			ev.CallReads, ev.CallReadsOmittedBytes = c.encodeCallReads(*oc.readReport)
		}
		if oc.readHit {
			// The call was answered by a record of another commit's, and
			// nothing ran for it: a hit, found by what it read, on an entry
			// that came from where its target did.
			ev.Outcome = CacheOutcomeHit
			ev.HitRoute = CacheHitRouteReadRecord
			ev.setHitOrigin(oc.readServed.origin)
		}
		if !joined {
			// What the work cost is the caller's that did it, and a span of
			// each waiter would count it again.
			ev.ReadPlansChecked, ev.ReadStepsChecked = oc.readPlansChecked, oc.readStepsChecked
			ev.ReadStepsByManifest = oc.readStepsByManifest
			ev.ReadPlansEvicted = oc.readPlansEvicted
			ev.ReadUnrecorded, ev.ReadUnrecordedCall = oc.readUnrecorded.code, oc.readUnrecorded.call
		}
	}

	retRes := Result[Typed]{
		shared:   oc.res,
		hitCache: oc.readHit,
	}
	claimErr := c.trackSessionResult(ctx, sessionID, retRes, false)
	if claimErr == nil {
		c.captureSessionLazySpanContext(ctx, sessionID, retRes)
		c.captureSessionResultInstallSpan(ctx, sessionID, retRes)
	}
	if c.testBeforeWaiterLeave != nil {
		c.testBeforeWaiterLeave()
	}
	wcprof.Lock(ctx, &c.callsMu, callsMuIdent)
	oc.waiters--
	lastWaiter := oc.waiters == 0
	c.callsMu.Unlock()
	var handoffErr error
	if lastWaiter && oc.handoffHoldActive {
		// The final waiter always completes the centralized handoff so late
		// persistence intent is committed before its temporary ownership drops.
		handoffErr = c.releaseOngoingCallHandoff(ctx, oc)
	}
	if claimErr != nil {
		return nil, errors.Join(fmt.Errorf("wait: claim result: %w", claimErr), handoffErr)
	}
	if handoffErr != nil {
		return nil, handoffErr
	}

	retResAny, err := c.ensurePersistedHitValueLoaded(ctx, resolver, retRes)
	if err != nil {
		return nil, fmt.Errorf("wait: normalize returned result: %w", err)
	}
	return retResAny, nil
}

// releaseOngoingCallHandoff releases the temporary ownership that protects a
// published result until every admitted waiter has finished. Successful
// publication commits aggregate persistence intent inside the same egraph
// critical section before dropping the handoff ownership.
func (c *Cache) releaseOngoingCallHandoff(ctx context.Context, oc *ongoingCall) error {
	if c == nil || oc == nil || oc.res == nil || !oc.handoffHoldActive {
		return nil
	}

	c.lockGraphFor(ctx, workPublication)
	if oc.needsPersistedEdge {
		c.upsertPersistedEdgeLocked(ctx, oc.res, oc.persistedEdgeExpiresAtUnix, false)
		oc.pendingEdge.created = true
	}
	queue, decErr := c.decrementIncomingOwnershipLocked(ctx, oc.res, nil)
	collectReleases, collectErr := c.collectUnownedResultsLocked(context.WithoutCancel(ctx), queue)
	c.egraphMu.Unlock()
	oc.handoffHoldActive = false

	return errors.Join(decErr, collectErr, runOnReleaseFuncs(context.WithoutCancel(ctx), collectReleases))
}

// rollbackPartialPublicationLocked expunges a freshly indexed result whose
// publication failed inside the indexing critical section, before any
// ownership existed. Without it the record would stay registered and
// digest-indexed with a zero ownership count - selectable by lookups and
// reachable by no collection path, since collection is only ever triggered
// by a decrement - and the dependency edges added so far would retain their
// children forever. It removes the record from the e-graph, unwinds the
// partial dependency edges, collects any child that loses its last
// ownership unit, and returns the release hooks to run after the lock
// drops, the failed result's own hook included - the same hooks the
// attachment-failure path runs when it collects a failed publication.
// Callers hold the egraphMu write lock.
func (c *Cache) rollbackPartialPublicationLocked(ctx context.Context, res *sharedResult) ([]OnReleaseFunc, error) {
	if res == nil || res.id == 0 {
		return nil, nil
	}
	depIDs := make([]sharedResultID, 0, len(res.deps))
	for _, depID := range res.deps {
		depIDs = append(depIDs, depID)
	}
	c.removeResultFromEgraphLocked(ctx, res)
	res.deps = nil
	c.dependencyEdges -= int64(len(res.depParents))
	res.depParents = nil

	var (
		queue []*sharedResult
		rerr  error
	)
	for _, depID := range depIDs {
		c.forgetDependencyEdgeLocked(res.id, depID)
		depRes := c.resultsByID[depID]
		if depRes == nil {
			continue
		}
		var err error
		queue, err = c.decrementIncomingOwnershipLocked(ctx, depRes, queue)
		rerr = errors.Join(rerr, err)
	}
	collectReleases, collectErr := c.collectUnownedResultsLocked(ctx, queue)
	rerr = errors.Join(rerr, collectErr)
	if res.onRelease != nil {
		collectReleases = append([]OnReleaseFunc{res.onRelease}, collectReleases...)
	}
	return collectReleases, rerr
}

//nolint:gocyclo // intrinsically long state machine; refactoring would hurt clarity
func (c *Cache) initCompletedResult(ctx context.Context, resolver TypeResolver, oc *ongoingCall, req *CallRequest, sessionID string) error {
	resWasCacheBacked := false
	// now stamps the entry's creation and use, which are wall time. nowUnix
	// is the moment expiry is judged at and counted from: the cache's clock.
	now := time.Now()
	nowUnix := c.clockNow().Unix()
	oc.persistedEdgeExpiresAtUnix = oc.candidateExpiryUnix(nowUnix)
	// One decision for the whole publication: whether the resolver declined
	// reuse (DeclineReuse) is read once, so the stamp and the indexing agree.
	reuseDeclined := oc.persistDecline.isReuseDeclined()
	var (
		resultTermSelf   digest.Digest
		resultTermInputs []digest.Digest
		resultTermRefs   []ResultCallStructuralInputRef
		hasResultTerm    bool
	)
	if req == nil || req.ResultCall == nil {
		return fmt.Errorf("call request is nil")
	}
	finishAttachDeps := func(err error) {
		if resWasCacheBacked || oc.res == nil {
			return
		}
		// The attachment kept the row busy for a capture (BusyRows).
		if oc.res.endAttachment(err) {
			c.busyEnded(oc.res.id)
		}
	}

	// Materialize shared result for this completed call.
	oc.res = &sharedResult{}
	if oc.val != nil {
		if existingRes := oc.val.cacheSharedResult(); existingRes != nil && existingRes.id != 0 {
			c.lockGraphFor(ctx, workPublication)
			oc.res = c.canonicalEquivalentSharedResultLocked(sessionID, existingRes, c.clockNow().Unix(), true)
			// Take the publication handoff hold inside the same critical
			// section as the canonical pick: the adopted result may be owned
			// only by another session, and a concurrent session release must
			// not be able to collect it (running its OnRelease) before this
			// call re-acquires the lock and its waiters claim session
			// ownership.
			c.incrementIncomingOwnershipLocked(ctx, oc.res)
			oc.handoffHoldActive = true
			if c.testAfterHandoffHoldAcquired != nil {
				c.testAfterHandoffHoldAcquired(oc)
			}
			c.egraphMu.Unlock()
			if objVal, ok := oc.val.(AnyObjectResult); ok {
				oc.res.setObjClass(objVal.ObjectType())
			}

			resWasCacheBacked = true
		} else {
			borrow := req.inlineBorrow
			if source := oc.val.cacheSharedResult(); borrow == nil && source != nil {
				borrow = source.inlineBorrow
			}
			if borrow != nil {
				if err := c.validateInlineBorrow(borrow, req, oc.val); err != nil {
					return err
				}
				oc.res.inlineBorrow = borrow
			}
			rowSelf := oc.val.Unwrap()
			var rowReference HasResultReference
			if req.ListItem {
				// A list item's row gets its own copy of the list's inline
				// item, and the copy's reference to its own row is set here,
				// before the row is published and only because the row is new.
				rowSelf, rowReference = listItemRowValue(rowSelf)
			}
			oc.res.self = rowSelf
			if rowReference != nil {
				// The reference is the row itself, as the plain value an
				// optional item holds, and not through the optional that its
				// declared type gives the item.
				reference := decodedResultReference(oc.res, oc.val)
				if plain, ok := reference.DerefValue(); ok && plain != nil {
					reference = plain
				}
				rowReference.InitializeResultReference(reference)
			}
			oc.res.payloadBytes.Store(cachePayloadBytes(oc.res.self))
			if shared := oc.val.cacheSharedResult(); shared != nil {
				if frame := shared.loadResultCall(); frame != nil {
					oc.res.storeResultCall(frame.clone())
					c.traceResultCallFrameUpdated(ctx, oc.res, "init_completed_result_existing_value_frame", nil, oc.res.loadResultCall())
				}
				oc.res.sessionResourceHandle = shared.sessionResourceHandle
				if shared.requiredSessionResources != nil {
					oc.res.requiredSessionResources = shared.requiredSessionResources.Copy()
				}
			}
			if oc.res.loadResultCall() == nil {
				oc.res.storeResultCall(req.ResultCall.cloneDetached())
				c.traceResultCallFrameUpdated(ctx, oc.res, "init_completed_result_request_frame", nil, oc.res.loadResultCall())
			}
			oc.res.hasValue = true
			oc.res.payloadRevision++
			c.poolSettleLocked(oc.res)

			if onReleaser, ok := UnwrapAs[OnReleaser](oc.val); ok && oc.res.inlineBorrow == nil {
				oc.res.onRelease = onReleaser.OnRelease
			}
			isObject, objClass, err := resultIsObject(oc.val, resolver)
			if err != nil {
				return fmt.Errorf("classify completed result: %w", err)
			}
			oc.res.isObject = isObject
			oc.res.objClass = newObjectClassRef(objClass)
		}
	}
	if !resWasCacheBacked {
		oc.res.onRelease = joinOnRelease(c.resultSnapshotLeaseCleanup(oc.res), oc.res.onRelease)
		// Set before the result is indexed, so every hit sees it.
		oc.res.persistDeclined = oc.persistDecline.isDeclined()
		if oc.persistDecline.isBound() {
			handle, err := c.boundSessionHandle(sessionID)
			if err != nil {
				return fmt.Errorf("bind result to session: %w", err)
			}
			oc.res.boundSession = handle
		}
		if reuseDeclined {
			// The result's recipe is its own before anything is derived from
			// the frame or indexed. A call answered with nothing has no frame
			// yet, so it takes the request's.
			frame := oc.res.loadResultCall()
			if frame == nil {
				frame = req.ResultCall
			}
			stamped, err := declinedReuseFrame(ctx, frame)
			if err != nil {
				return fmt.Errorf("stamp result that declined reuse: %w", err)
			}
			oc.res.storeResultCall(stamped)
			c.traceResultCallFrameUpdated(ctx, oc.res, "init_completed_result_declined_reuse_frame", frame, stamped)
		}
	}
	requestForIndex := req
	if oc.res.createdAtUnixNano == 0 {
		oc.res.createdAtUnixNano = now.UnixNano()
	}
	touchSharedResultLastUsed(oc.res, now.UnixNano())
	if oc.res.recordType == (unique.Handle[string]{}) {
		oc.res.recordType = internString(cmp.Or(requestForIndex.Field, "dagql.unknown"))
	}
	if oc.res.description == (unique.Handle[string]{}) {
		if requestForIndex.Field != "" {
			oc.res.description = internString(requestForIndex.Field)
		} else if reqDig, err := requestForIndex.deriveRecipeDigest(c); err == nil {
			oc.res.description = internString(reqDig.String())
		}
	}
	if !resWasCacheBacked {
		if resultCall := oc.res.loadResultCall(); resultCall != nil {
			selfDigest, inputRefs, deriveErr := resultCall.selfDigestAndInputRefs(c)
			if deriveErr != nil {
				return fmt.Errorf("derive result term digests: %w", deriveErr)
			}
			inputDigests := make([]digest.Digest, 0, len(inputRefs))
			for _, ref := range inputRefs {
				dig, err := ref.inputDigest(c)
				if err != nil {
					return fmt.Errorf("derive result term input digest: %w", err)
				}
				inputDigests = append(inputDigests, dig)
			}
			resultTermSelf = selfDigest
			resultTermInputs = inputDigests
			resultTermRefs = inputRefs
			hasResultTerm = true
		}
	}

	requestDigest, err := requestForIndex.deriveRecipeDigest(c)
	if err != nil {
		return fmt.Errorf("derive request digest: %w", err)
	}
	requestSelf, requestInputRefs, err := requestForIndex.selfDigestAndInputRefs(c)
	if err != nil {
		return fmt.Errorf("derive request term digests: %w", err)
	}
	requestInputs := make([]digest.Digest, 0, len(requestInputRefs))
	for _, ref := range requestInputRefs {
		dig, err := ref.inputDigest(c)
		if err != nil {
			return fmt.Errorf("derive request term input digest: %w", err)
		}
		requestInputs = append(requestInputs, dig)
	}
	var responseDigest digest.Digest
	if resultCall := oc.res.loadResultCall(); resultCall != nil {
		responseDigest, err = resultCall.deriveRecipeDigest(c)
		if err != nil {
			return fmt.Errorf("derive result digest: %w", err)
		}
	}
	type resultCallDep struct {
		resultID sharedResultID
		path     string
	}
	var resultCallDeps []resultCallDep
	if !resWasCacheBacked {
		// A call answered with nothing has no value to take a frame from,
		// so the row has none yet; indexing below stores the request frame
		// on it. Its references are the null row's dependencies as much as
		// any other result's: walk the request frame so the row owns the
		// receiver, module and arguments its persisted frame names.
		resultCall := oc.res.loadResultCall()
		if resultCall == nil {
			resultCall = req.ResultCall
		}
		if resultCall != nil {
			seenResults := map[sharedResultID]struct{}{}
			seenCalls := map[*ResultCall]struct{}{}

			var joinPath func(string, string) string
			var walkFrame func(string, *ResultCall) error
			var walkRef func(string, *ResultCallRef) error
			var walkLiteral func(string, *ResultCallLiteral) error

			joinPath = func(prefix string, segment string) string {
				switch {
				case prefix == "":
					return segment
				case segment == "":
					return prefix
				default:
					return prefix + "." + segment
				}
			}

			walkRef = func(path string, ref *ResultCallRef) error {
				if ref == nil {
					return nil
				}
				if ref.Call != nil {
					return walkFrame(path, ref.Call)
				}
				if ref.ResultID == 0 {
					return nil
				}
				resultID := sharedResultID(ref.ResultID)
				if resultID == oc.res.id {
					return nil
				}
				if _, seen := seenResults[resultID]; seen {
					return nil
				}
				seenResults[resultID] = struct{}{}
				resultCallDeps = append(resultCallDeps, resultCallDep{
					resultID: resultID,
					path:     path,
				})
				return nil
			}

			walkLiteral = func(path string, lit *ResultCallLiteral) error {
				if lit == nil {
					return nil
				}
				switch lit.Kind {
				case ResultCallLiteralKindResultRef:
					return walkRef(path, lit.ResultRef)
				case ResultCallLiteralKindList:
					for i, item := range lit.ListItems {
						if err := walkLiteral(fmt.Sprintf("%s[%d]", path, i), item); err != nil {
							return err
						}
					}
				case ResultCallLiteralKindObject:
					for _, field := range lit.ObjectFields {
						if field == nil {
							continue
						}
						if err := walkLiteral(joinPath(path, field.Name), field.Value); err != nil {
							return err
						}
					}
				}
				return nil
			}

			walkFrame = func(path string, frame *ResultCall) error {
				if frame == nil {
					return nil
				}
				if _, seen := seenCalls[frame]; seen {
					return nil
				}
				seenCalls[frame] = struct{}{}

				if err := walkRef(joinPath(path, "receiver"), frame.Receiver); err != nil {
					return fmt.Errorf("receiver: %w", err)
				}
				if frame.Module != nil {
					if err := walkRef(joinPath(path, "module"), frame.Module.ResultRef); err != nil {
						return fmt.Errorf("module: %w", err)
					}
				}
				for _, arg := range frame.Args {
					if arg == nil {
						continue
					}
					if err := walkLiteral(joinPath(path, "arg:"+arg.Name), arg.Value); err != nil {
						return fmt.Errorf("arg %q: %w", arg.Name, err)
					}
				}
				for _, input := range frame.ImplicitInputs {
					if input == nil {
						continue
					}
					if err := walkLiteral(joinPath(path, "implicit_input:"+input.Name), input.Value); err != nil {
						return fmt.Errorf("implicit input %q: %w", input.Name, err)
					}
				}
				return nil
			}

			if err := walkFrame("", resultCall); err != nil {
				return fmt.Errorf("collect result call dependencies: %w", err)
			}
		}
	}

	// Whether the new value's content is made is read before the lock: the
	// value is still this publication's alone, so it can't change meanwhile,
	// and reading it may take the value's own locks.
	made := !resWasCacheBacked && freshValueMade(oc.val)
	if c.testBeforePublicationIndex != nil {
		c.testBeforePublicationIndex(oc)
	}
	c.lockGraphFor(ctx, workPublication)
	// One current entry per recipe (cache_current_entry.go). A fresh value is
	// indexed under the recipe of its stored frame, unless that recipe
	// already has a current entry: then it adopts a live one (D1), waits for
	// one still attaching, replaces an expired one that nothing uses in place,
	// or retires an expired one that something uses (D9). An entry with a
	// part that a demand found no source for (servableLocked) is taken as an
	// expired one: the new value is what makes that part. So is a Cloud
	// merge's record when the new value's content is made: the engine keeps
	// what it made. An entry known only through holdings has no value to
	// adopt: the new value is stored into it, as merge stores a record.
	var (
		adoptedCurrent  bool
		replacedInPlace bool
		unindexed       bool
		replaced        replacedValue
		discardedValue  OnReleaseFunc
		releaseQueue    collectionQueue
		replaceErr      error
	)
	// The recipe is the stored frame's: the value's own frame, or, for a call
	// answered with nothing, the request frame indexing stores on the row.
	recipeDigest := responseDigest
	if recipeDigest == "" {
		recipeDigest = requestDigest
	}
	for !resWasCacheBacked {
		// Each decision reads the clock under the lock that makes it: an
		// entry can expire while this publication waits for the lock or for
		// an attachment, and the new value's expiries count from the
		// decision.
		nowUnix = c.clockNow().Unix()
		oc.persistedEdgeExpiresAtUnix = oc.candidateExpiryUnix(nowUnix)
		cur := c.currentEntryForRecipeLocked(recipeDigest)
		if req.ListItem {
			// A list item read adopts only the item its list recorded for
			// the position (cache_list_items.go). Another entry of the
			// item's recipe stays as it is, and the new item registers
			// beside it.
			item := c.listItemLocked(req, nowUnix)
			if item == nil {
				unindexed = cur != nil
				break
			}
			cur = item
		}
		if cur == nil {
			break
		}
		if !cur.noValueLocked() && !c.resultExpiredAtLocked(cur, nowUnix) && servableLocked(cur) {
			// A value bound to its session is that session's own outcome,
			// which another session's live entry doesn't stand for: it
			// registers beside the entry, not indexed, and its session hits
			// it from then on.
			if oc.res.boundSession != "" {
				unindexed = true
				break
			}
			if cur.attachmentState() == resultAttachmentOpen {
				waitCh, holder := cur.attachmentWait()
				var released <-chan struct{}
				if state := c.sessionLifecycle(sessionID); state != nil {
					released = state.released
				}
				c.egraphMu.Unlock()
				wait := beginAttachWait(ctx, oc.pubSpan, waitCh, holder)
				if c.testPublicationWaitsOnAttachment != nil {
					c.testPublicationWaitsOnAttachment(cur)
				}
				select {
				case <-waitCh:
					wait.end(ctx)
					c.lockGraphFor(ctx, workPublication)
					continue
				case <-released:
				case <-ctx.Done():
				}
				wait.end(ctx)
				// This publication's session was released, or its caller left,
				// while another session's attachment is open. Waiting on would
				// hold the session's release open for as long as that
				// attachment lasts, so the value registers beside the entry,
				// not indexed, as for a session that does not cover the
				// entry's requirements.
				c.lockGraphFor(ctx, workPublication)
				unindexed = true
				break
			}
			// A late explicit dependency can raise the entry's requirements
			// without changing its recipe. A session that does not cover
			// them publishes its own value, not indexed, as it would without
			// D1, and hits it from then on.
			if !c.sessionSatisfiesResourceRequirementsLocked(sessionID, cur) {
				unindexed = true
				break
			}
			// A Cloud merge's record is adopted only while the new value has
			// made nothing yet: the record's content can be fetched, and the
			// new value's would have to be made. A new value whose content is
			// made stays, as a merge keeps an engine's value over a record of
			// its recipe (mergeKeep), so which of the two lands first doesn't
			// decide what the engine holds: the record is taken as an expired
			// entry is, below, replaced in place or retired.
			if cur.imported && made {
				// The record expires at this decision, so it is an expired
				// entry in every respect: replaced in place when nothing uses
				// it, otherwise retired, serving its users only and no lookup.
				c.setExpiryLocked(cur, nowUnix)
				oc.keptOverRemote = true
				oc.keptOverRemoteMergedAt = cur.merged.mergedAt()
				oc.keptOverRemoteRoute = cur.merged.mergeRoute()
			} else {
				// Indexing reads the adopted entry's frame's recipe digest under
				// egraphMu. A frame stored by another path, such as the copy of
				// the request frame a null row gets, may not have it yet:
				// deriving it resolves inputs under egraphMu, so it is derived
				// with the lock released, and the decision is made again.
				if frame := cur.loadResultCall(); frame != nil {
					if _, derived, _ := frame.derivedRecipeDigest(); !derived {
						c.egraphMu.Unlock()
						_, _ = frame.deriveRecipeDigest(c) // a failure is kept on the frame, and indexing returns it
						c.lockGraphFor(ctx, workPublication)
						continue
					}
				}
				// The adopted entry's handoff hold is taken in this critical
				// section, as the cache-backed adoption above does.
				discardedValue = oc.res.onRelease
				resultCallDeps = nil
				oc.res = cur
				c.incrementIncomingOwnershipLocked(ctx, oc.res)
				oc.handoffHoldActive = true
				if c.testAfterHandoffHoldAcquired != nil {
					c.testAfterHandoffHoldAcquired(oc)
				}
				resWasCacheBacked = true
				adoptedCurrent = true
				oc.adopted = true
				oc.adoptedRemote = cur.imported
				oc.adoptedMergedAt = cur.merged.mergedAt()
				oc.adoptedRoute = cur.merged.mergeRoute()
				break
			}
		}
		// A declined value doesn't take over the entry's retention edge, as
		// a replacement in place would: it registers beside the entry, as a
		// value does while the entry is in use.
		_, retained := c.persistedEdgesByResult[cur.id]
		if c.resultInUseLocked(cur) || (oc.res.persistDeclined && retained) {
			c.retireResultLocked(cur)
			break
		}
		replaced, releaseQueue, replaceErr = c.replaceResultValueInPlaceLocked(ctx, cur, oc.res, oc.persistedEdgeExpiresAtUnix)
		oc.res = cur
		replacedInPlace = true
		break
	}
	oc.resDeclined = oc.res.persistDeclined
	// A returned cache-backed result can already be visible to lookups.
	// TTL merge policy for shared results:
	// - 0 means "no TTL for this writer", not necessarily "never expire globally".
	// - if any writer provides TTL, we keep the earliest non-zero expiry.
	// - 0 only remains when all writers are 0.
	//
	// A result the cache already held, returned by a call that declined reuse,
	// is left as it is: it is shared with every call that reaches it, so the
	// call neither lowers its expiry nor is taught to it.
	heldAfterDeclinedReuse := reuseDeclined && resWasCacheBacked
	if !heldAfterDeclinedReuse {
		c.markEntryClassLocked(oc.res.id, StampCallReturned)
		c.setExpiryLocked(oc.res, mergeSharedResultExpiryUnix(
			oc.res.expiresAtUnix,
			oc.candidateExpiryUnix(nowUnix),
		))
	}
	resultCall := oc.res.loadResultCall()
	var indexErr error
	if !heldAfterDeclinedReuse {
		// A new result that declined reuse is indexed under its own recipe
		// alone: the request's recipe and term, which another call at the same
		// request would find it by, are left out (requestFrame nil).
		indexedRequest := requestForIndex.ResultCall
		if reuseDeclined {
			indexedRequest = nil
		}
		indexErr = c.indexWaitResultInEgraphLocked(
			ctx,
			indexedRequest,
			resultCall,
			requestDigest,
			responseDigest,
			requestSelf,
			requestInputs,
			requestInputRefs,
			resultTermSelf,
			resultTermInputs,
			resultTermRefs,
			hasResultTerm,
			oc.res,
		)
	}
	// Indexing registers the fresh result and makes it lookup-visible, but
	// nothing owns it until the handoff hold below, so a failure anywhere in
	// this critical section must roll the partial publication back before
	// unlocking; the error itself still propagates loudly. Adopted results
	// (resWasCacheBacked) are owned by others and pinned by the handoff hold
	// taken at adoption, so they are never rolled back.
	failPartialPublication := func(cause error) error {
		if resWasCacheBacked {
			c.egraphMu.Unlock()
			if adoptedCurrent {
				cause = errors.Join(cause, runOnReleaseFuncs(context.WithoutCancel(ctx), []OnReleaseFunc{discardedValue}))
			}
			return cause
		}
		cleanupCtx := context.WithoutCancel(ctx)
		var replacedErr error
		if replacedInPlace {
			// A replaced entry is rolled back like a fresh one: its retention
			// edge, which kept the old value, goes with it, and so does the
			// ownership its old value's dependency edges held.
			if _, retained := c.persistedEdgesByResult[oc.res.id]; retained {
				deleteCounted(c.persistedEdgesByResult, oc.res.id, &c.graphSlack.persistedEdgesByResult)
				c.noteSavedEntryLocked(oc.res.id)
				c.poolRootLocked(oc.res, -1)
			}
			releaseQueue, replacedErr = c.releaseReplacedDependenciesLocked(cleanupCtx, replaced, releaseQueue)
		}
		releases, rollbackErr := c.rollbackPartialPublicationLocked(cleanupCtx, oc.res)
		if replacedInPlace {
			collectReleases, collectErr := c.collectUnownedResultsLocked(cleanupCtx, releaseQueue)
			releases = append(append(releases, replaced.release), collectReleases...)
			replacedErr = errors.Join(replacedErr, collectErr)
		}
		c.egraphMu.Unlock()
		return errors.Join(cause, rollbackErr, replacedErr, runOnReleaseFuncs(cleanupCtx, releases))
	}
	if replaceErr != nil {
		return failPartialPublication(replaceErr)
	}
	if indexErr != nil {
		return failPartialPublication(indexErr)
	}
	if !resWasCacheBacked && !replacedInPlace && !unindexed {
		c.indexRecipeLocked(recipeDigest, oc.res)
	}
	// A session that does not cover the recorded item's requirements keeps
	// its new item beside it, unrecorded, and so does an item whose call
	// declined reuse: no other read of the position may find it.
	if req.ListItem && !resWasCacheBacked && !reuseDeclined && c.listItemLocked(req, nowUnix) == nil {
		c.recordListItemLocked(req, oc.res)
	}
	for _, dep := range resultCallDeps {
		depID := dep.resultID
		depRes := c.resultsByID[depID]
		if depRes == nil {
			return failPartialPublication(fmt.Errorf("retain result call ref %d: missing cached result", depID))
		}
		if !oc.res.deps.add(depID) {
			continue
		}
		oc.res.dependencyOwnershipRevision++
		c.rememberDependencyEdgeLocked(oc.res, depRes)
		c.incrementIncomingOwnershipLocked(ctx, depRes)
		c.traceResultCallDepAdded(ctx, oc.res.id, depID, dep.path)
	}
	// In the critical section that indexes the call's key, so no lookup by
	// it is served the result before it requires what the resolver borrowed.
	if borrowed := oc.borrowed.load(); len(borrowed) > 0 {
		if err := c.requireBorrowedSessionResourcesLocked(ctx, oc.res, borrowed); err != nil {
			return failPartialPublication(err)
		}
	}
	if _, err := c.recomputeRequiredSessionResourcesLocked(oc.res); err != nil {
		return failPartialPublication(err)
	}
	// The cache-backed path already took the handoff hold when it adopted the
	// canonical result above; only fresh results take it here.
	if !oc.handoffHoldActive {
		c.incrementIncomingOwnershipLocked(ctx, oc.res)
		oc.handoffHoldActive = true
		if c.testAfterHandoffHoldAcquired != nil {
			c.testAfterHandoffHoldAcquired(oc)
		}
	}
	var replacedReleases []OnReleaseFunc
	if replacedInPlace {
		// The new value's dependency edges and the handoff hold are in place:
		// the old value's edges can go now without collecting a dependency
		// both values share, or the entry itself.
		var depErr, collectErr error
		releaseQueue, depErr = c.releaseReplacedDependenciesLocked(ctx, replaced, releaseQueue)
		replacedReleases, collectErr = c.collectUnownedResultsLocked(context.WithoutCancel(ctx), releaseQueue)
		if err := errors.Join(depErr, collectErr); err != nil {
			c.egraphMu.Unlock()
			return errors.Join(err, runOnReleaseFuncs(context.WithoutCancel(ctx), replacedReleases))
		}
	}
	if !resWasCacheBacked {
		oc.res.openAttachment(newAttachHolder(wcprof.CurrentOpID(ctx), oc.pubSpan))
	}
	// The first E unlock of this publication, after direct-edge validation,
	// handoff ownership and attachment-barrier setup are all decided.
	c.egraphMu.Unlock()

	// failAttachment rolls back a publication whose value failed to attach
	// or sync after the critical section, and drops its handoff hold. An
	// entry this publication registered or replaced leaves the recipe index,
	// and a replaced one also loses the retention edge that kept its old
	// value; either is collected unless a reader that hit it while its
	// attachment was open still holds it. The barrier latches the error,
	// classified when the publishing session's own release refused an
	// attachment-time claim.
	failAttachment := func(err error, refusedByRelease bool) error {
		cleanupCtx := context.WithoutCancel(ctx)
		c.lockGraphFor(ctx, workPublication)
		if !resWasCacheBacked {
			c.unindexRecipesLocked(oc.res)
		}
		var (
			queue  []*sharedResult
			decErr error
		)
		if replacedInPlace {
			if _, retained := c.persistedEdgesByResult[oc.res.id]; retained {
				deleteCounted(c.persistedEdgesByResult, oc.res.id, &c.graphSlack.persistedEdgesByResult)
				c.noteSavedEntryLocked(oc.res.id)
				c.poolRootLocked(oc.res, -1)
				queue, decErr = c.decrementIncomingOwnershipLocked(ctx, oc.res, queue)
			}
		}
		queue, holdErr := c.decrementIncomingOwnershipLocked(ctx, oc.res, queue)
		collectReleases, collectErr := c.collectUnownedResultsLocked(cleanupCtx, queue)
		c.egraphMu.Unlock()
		oc.handoffHoldActive = false
		attachErr := errors.Join(err, decErr, holdErr, collectErr, runOnReleaseFuncs(cleanupCtx, collectReleases))
		barrierErr := attachErr
		if refusedByRelease {
			barrierErr = fmt.Errorf("%w: %w", errAttachRefusedByProducerRelease, attachErr)
		}
		finishAttachDeps(barrierErr)
		return attachErr
	}

	if adoptedCurrent {
		// The recipe's live entry was adopted: the new value is not
		// published, so it is released through its normal release path.
		if objVal, ok := oc.val.(AnyObjectResult); ok {
			oc.res.setObjClass(objVal.ObjectType())
		}
		if err := runOnReleaseFuncs(context.WithoutCancel(ctx), []OnReleaseFunc{discardedValue}); err != nil {
			return err
		}
	}
	if replacedInPlace {
		err := errors.Join(
			runOnReleaseFuncs(context.WithoutCancel(ctx), replacedReleases),
			c.finishValueReplacement(context.WithoutCancel(ctx), oc.res, replaced.release),
		)
		if err != nil {
			return failAttachment(err, false)
		}
	}

	// Adoption reuses the existing dependency graph. Reattaching would mutate
	// an object that other calls may already be reading.
	if !resWasCacheBacked {
		if err := c.attachDependencyResults(ctx, sessionID, resolver, oc.res, oc.val); err != nil {
			// Attachment runs under the publishing session, so a session-release
			// refusal in the hook's own error chain can only be that session's
			// release. Latch the classified form on the barrier for parked
			// readers; the classification reads the hook error alone, so the
			// joined cleanup errors cannot reclassify a genuine failure. The
			// publishing invocation keeps the unclassified attachment error.
			// Attachment also runs under the scope of the work that produced
			// the value; a failure after that scope's session was removed is
			// likewise that removal's, whatever the error.
			return failAttachment(err, errors.Is(err, ErrCacheSessionReleased) || clientScopeSessionClosed(ctx))
		}
	}
	if err := func() error {
		if !resWasCacheBacked {
			if err := c.attachInlineHosts(oc.res, oc.val); err != nil {
				return err
			}
		}
		return c.syncResultSnapshotLeases(ctx, oc.res)
	}(); err != nil {
		return failAttachment(err, false)
	}
	if !adoptedCurrent {
		// An adopted entry already carries its own value's registration.
		c.registerLazyEvaluation(oc.res, oc.val)
	}
	if !resWasCacheBacked {
		// The attachment hooks and the binding of the part host gave the value
		// memory that it did not hold when it was measured above (a container's
		// attachment gives each mount of files a source and an array of its own),
		// so the row's size is read again.
		c.remeasurePayloadAfterPublication(oc.res)
	}
	finishAttachDeps(nil)

	return nil
}

type attachResolverCtx struct{}

// AttachmentResolverServer returns the dagql server recorded as the resolver
// for an in-progress dependency-result attachment, if any. It is a
// last-resort lookup for attachment hooks that need to load stored
// references when no other server is reachable from the context.
func AttachmentResolverServer(ctx context.Context) *Server {
	val := ctx.Value(attachResolverCtx{})
	if val == nil {
		return nil
	}
	return val.(*Server)
}

func (c *Cache) attachDependencyResults(ctx context.Context, sessionID string, resolver TypeResolver, parent *sharedResult, val AnyResult) error {
	if parent == nil || val == nil {
		return nil
	}
	if parent.inlineBorrow != nil {
		return c.retainBorrowedHeldResults(ctx, parent, val)
	}
	withKinds, hasKinds := UnwrapAs[HasDependencyResultsKinds](val)
	withDeps, hasDeps := UnwrapAs[HasDependencyResults](val)
	if !hasKinds && !hasDeps {
		return nil
	}
	// Attachment hooks may need to load stored references (e.g. module object
	// private-field handles). Record the resolver as a last-resort server so
	// those loads work for direct AttachResult / GetOrInitCall users whose
	// context carries no other usable server; normal server resolution is
	// unaffected.
	if srv, ok := resolver.(*Server); ok && srv != nil {
		ctx = context.WithValue(ctx, attachResolverCtx{}, srv)
	}
	self := Result[Typed]{shared: parent}
	var attachedSelf AnyResult = self
	parentState := parent.loadPayloadState()
	if parentState.hasValue && parentState.isObject {
		objSelf, err := wrapSharedResultWithResolver(ctx, parent, false, resolver)
		if err != nil {
			return fmt.Errorf("attach dependency results: reconstruct attached self: %w", err)
		}
		attachedSelf = objSelf
	}
	attach := func(child AnyResult) (AnyResult, error) {
		return c.attachResult(ctx, sessionID, resolver, child)
	}
	var deps []DependencyResult
	if hasKinds {
		var err error
		deps, err = withKinds.AttachDependencyResultsKinds(ctx, attachedSelf, attach)
		if err != nil {
			return err
		}
	} else {
		attached, err := withDeps.AttachDependencyResults(ctx, attachedSelf, attach)
		if err != nil {
			return err
		}
		// Default: a value implementing only HasDependencyResults treats every
		// returned dep as owned (failure attribution propagates).
		deps = make([]DependencyResult, 0, len(attached))
		for _, a := range attached {
			deps = append(deps, DependencyResult{Result: a, Owned: true})
		}
	}
	if len(deps) == 0 || parent.id == 0 {
		return nil
	}

	seen := make(map[sharedResultID]bool, len(deps))
	edges := make([]AnyResult, 0, len(deps))
	var owned []AnyResult
	for _, dep := range deps {
		if dep.Result == nil {
			continue
		}
		attachedDepRes := dep.Result.cacheSharedResult()
		if attachedDepRes == nil || attachedDepRes.id == 0 {
			return fmt.Errorf("attach dependency result %T: unexpected detached result", dep.Result)
		}
		if attachedDepRes.id == parent.id {
			continue
		}
		if alreadyOwned, ok := seen[attachedDepRes.id]; ok {
			// Already linked. If the previous edge was non-owned and this one is
			// owned, propagate the install span too; otherwise nothing to do.
			if !alreadyOwned && dep.Owned {
				owned = append(owned, dep.Result)
				seen[attachedDepRes.id] = true
			}
			continue
		}
		seen[attachedDepRes.id] = dep.Owned
		edges = append(edges, dep.Result)
		if dep.Owned {
			owned = append(owned, dep.Result)
		}
	}
	if err := c.addExplicitDependencies(ctx, attachedSelf, edges, "attached_dependency_result"); err != nil {
		return err
	}
	// Owned deps inherit the parent's install span — failures in their
	// lazy work will mark the parent's API span caused-failed via the
	// resume span's cause links. Liveness-only deps (e.g. lazy parents
	// in receiver chains) keep their original install spans only.
	for _, dep := range owned {
		c.captureSessionResultInstallSpan(ctx, sessionID, dep)
	}

	return nil
}

// retainBorrowedHeldResults adds the explicit dependency edges of a row that
// borrows its value from its host's inline value (inlineBorrow). The host ran
// the value's attach hook and owns what it returned, so the hook does not run
// for the row. The row's record names the results its value holds, though, and
// a record may name only direct dependencies of its row, so the row depends on
// each result the value reports (HasHeldResults). A borrowed value that does not
// report any holds nothing the row has to depend on. The row of a present
// optional item is the item's own row seen through its optional, so the report
// is the item's.
func (c *Cache) retainBorrowedHeldResults(ctx context.Context, row *sharedResult, val AnyResult) error {
	if row.id == 0 {
		return nil
	}
	item, present := val.DerefValue()
	if !present || item == nil {
		return nil
	}
	held, ok := UnwrapAs[HasHeldResults](item)
	if !ok {
		return nil
	}
	deps := held.HeldResults()
	if len(deps) == 0 {
		return nil
	}
	if err := c.addExplicitDependencies(ctx, Result[Typed]{shared: row}, deps, "borrowed_held_result"); err != nil {
		return fmt.Errorf("retain the results held by borrowed row %d: %w", row.id, err)
	}
	return nil
}

func sortedResultIDs(ids resultIDSet) []uint64 {
	out := make([]uint64, len(ids))
	for i, id := range ids {
		out[i] = uint64(id)
	}
	return out
}

// candidateExpiryUnix is the expiry the call's result gets from its TTL and
// its resolver's ExpireBy.
func (oc *ongoingCall) candidateExpiryUnix(nowUnix int64) int64 {
	return mergeSharedResultExpiryUnix(candidateSharedResultExpiryUnix(nowUnix, oc.ttlSeconds), oc.expiryLimit.load())
}

func candidateSharedResultExpiryUnix(nowUnix, ttlSeconds int64) int64 {
	if ttlSeconds <= 0 {
		return 0
	}
	return nowUnix + ttlSeconds
}

func mergeSharedResultExpiryUnix(existingExpiresAtUnix, candidateExpiresAtUnix int64) int64 {
	switch {
	case existingExpiresAtUnix == 0 && candidateExpiresAtUnix == 0:
		return 0
	case existingExpiresAtUnix == 0:
		return candidateExpiresAtUnix
	case candidateExpiresAtUnix == 0:
		return existingExpiresAtUnix
	case candidateExpiresAtUnix < existingExpiresAtUnix:
		return candidateExpiresAtUnix
	default:
		return existingExpiresAtUnix
	}
}

func cacheUsageSizeBytesFromSelf(ctx context.Context, sizeProvider CacheUsageSizeProvider, self Typed, identity string) (int64, bool, error) {
	if self == nil {
		return 0, false, nil
	}
	sizer, ok := any(self).(cacheUsageSizer)
	if !ok {
		return 0, false, nil
	}
	return sizer.CacheUsageSize(ctx, sizeProvider, identity)
}

func cacheUsageSizeBytesFromSnapshotLink(ctx context.Context, sizeProvider CacheUsageSizeProvider, identity string) (int64, bool, error) {
	if sizeProvider == nil || identity == "" {
		return 0, false, nil
	}
	sizeBytes, err := sizeProvider.SnapshotSize(ctx, identity)
	if err != nil {
		return 0, false, err
	}
	return sizeBytes, true, nil
}

func cacheUsageRecordTypeFromSnapshotMetadata(ctx context.Context, snapshotManager bkcache.SnapshotManager, identity string) (string, bool, error) {
	if snapshotManager == nil || identity == "" {
		return "", false, nil
	}
	md, ok, err := snapshotManager.SnapshotRecordMetadata(ctx, identity)
	if err != nil || !ok || md.RecordType == "" {
		return "", ok, err
	}
	return string(md.RecordType), true, nil
}

// cacheUsageIdentityProvider reports whether self has identities to read,
// whether through the checked or the plain interface.
func cacheUsageIdentityProvider(self Typed) bool {
	if self == nil {
		return false
	}
	if _, ok := any(self).(hasCheckedCacheUsageIdentity); ok {
		return true
	}
	_, ok := any(self).(hasCacheUsageIdentity)
	return ok
}

// cacheUsageIdentitiesFromSelf reads self's identities. It returns an error
// only when a checked provider cannot read them now, because an evaluation is
// mutating the value.
func cacheUsageIdentitiesFromSelf(self Typed) ([]string, error) {
	if self == nil {
		return nil, nil
	}
	var ids []string
	switch provider := any(self).(type) {
	case hasCheckedCacheUsageIdentity:
		checked, err := provider.CacheUsageIdentitiesChecked()
		if err != nil {
			return nil, err
		}
		ids = append(ids, checked...)
	case hasCacheUsageIdentity:
		ids = append(ids, provider.CacheUsageIdentities()...)
	default:
		return nil, nil
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

func cacheUsageIdentitiesFromSnapshotLinks(links []PersistedSnapshotRefLink) []string {
	if len(links) == 0 {
		return nil
	}
	ids := make([]string, 0, len(links))
	for _, link := range links {
		if link.RefKey == "" {
			continue
		}
		ids = append(ids, link.RefKey)
	}
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func cacheUsageSizeMayChangeFromSelf(self Typed) bool {
	if self == nil {
		return false
	}
	mutableSizer, ok := any(self).(cacheUsageMayChange)
	if !ok {
		return false
	}
	return mutableSizer.CacheUsageMayChange()
}
