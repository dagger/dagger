package snapshots

import (
	"context"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
)

type ExportLayer struct {
	Descriptor  ocispecs.Descriptor
	Description string
	CreatedAt   *time.Time
	// Computed is set when the export computed the layer's blob: it diffed
	// and compressed the layer's snapshot, or converted the snapshot's
	// stored blob to the export's compression. It is clear when the export
	// used a blob that already existed, such as a pulled image layer's or
	// one an earlier export computed.
	Computed bool
}

type ExportChain struct {
	Layers []ExportLayer
	// Prefixes maps each snapshot the export walked, from the root to the
	// exported one, to the number of Layers that rebuild it: the layers
	// emitted up to and including it. A snapshot that added no layer maps to
	// the prefix before it, and a scratch root to none.
	Prefixes map[string]int
	Provider content.InfoReaderProvider
	// Await, when set, is how the blobs of ImportChain's layers arrive, with
	// no Provider: each layer the engine hasn't imported yet waits for Await
	// to return before taking its blob from the content store, and nothing
	// is downloaded ahead. Await returns once the blob is in the content
	// store. A layer that waits holds no import lock, and stops waiting, its
	// Await's context canceled, once another import has imported it.
	Await func(ctx context.Context, desc ocispecs.Descriptor) error
	// Timing, when set, receives where ImportChain's time went.
	Timing *ImportTiming
	// Applied, when set, is told of each layer ImportChain applies itself,
	// with the snapshot it committed, while it still holds the layer's
	// import lock: before any other import can reuse the snapshot.
	Applied func(ctx context.Context, desc ocispecs.Descriptor, snapshotID string)
	// Stats are what exporting the chain took.
	Stats ExportStats
	pin   *resourcePin
	// layerSnapshots is the snapshot each of Layers was exported from, set
	// with pin.
	layerSnapshots []string
	// packNeeds is the blobs of each pack that its import needs, set when
	// ImportChain starts.
	packNeeds *chainPackNeeds
}

// ExportStats sum what exporting chains took, over their layers.
type ExportStats struct {
	// Layers counts the layers emitted, and Listings those of them that are
	// listings, which the export of listings (config.RefConfig.Listings)
	// emits for the layers it computes. Contents counts the content blobs
	// emitted before the listings, each once a chain.
	Layers   int
	Listings int
	Contents int
	// LayersReused counts the layers whose blob already existed, and
	// LayersDiffed those whose blob was computed.
	LayersReused int
	LayersDiffed int
	// FilesBuilt counts the Files' chains whose own snapshot ExportFileChain
	// built, copying the file out of the snapshot it is in, and FilesReused
	// those it exported from a copy an earlier export made.
	FilesBuilt  int
	FilesReused int
	// RawBytes is the on-disk usage of the diffed layers' snapshots, and
	// BlobBytes the size of the blobs computed from them.
	RawBytes  int64
	BlobBytes int64
	// RecompressedContents counts the content blobs the diffed layers'
	// splits compressed whose blob the store already held when they
	// committed it: the compression made the stored blob again and the
	// commit kept the stored one. RecompressedBlobBytes is those blobs' size
	// and RecompressedRawBytes the size of the files they hold, which is what
	// the compression read. A file that a layer holds twice counts once for
	// its second copy.
	RecompressedContents  int
	RecompressedBlobBytes int64
	RecompressedRawBytes  int64
	// MemoHitContents counts the content blobs the diffed layers' splits
	// took from the content memo without compressing the file: the engine
	// held the blob already. MemoHitBlobBytes is those blobs' size and
	// MemoHitRawBytes the size of the files, the compression avoided.
	// MemoUnopened counts the streamed files that could not be hashed from
	// their snapshot before they were compressed. MemoChecked counts those
	// that were compressed after they were, and MemoMismatch those of them
	// whose digest, taken as they were compressed, was not the one taken from
	// the snapshot.
	MemoHitContents  int
	MemoHitBlobBytes int64
	MemoHitRawBytes  int64
	MemoUnopened     int
	MemoChecked      int
	MemoMismatch     int
	// DiffTime is computing the diffed layers' blobs: reading the mounts,
	// archiving, compressing and writing the content. Layers that build at
	// once each add their own, so it can exceed the export's wall time.
	DiffTime time.Duration
	// CompressTime is the part of DiffTime spent in the compressor: every
	// write of a layer's archive into the compressor's writer and its close,
	// compressing and writing the blob, waits for the compressor's own
	// frames included. DiffTime less CompressTime is the rest of the diff:
	// reading the mounts and archiving them, hashing the archive (its
	// uncompressed digest is taken beside the compressor), and flushing,
	// committing and finalizing the blob once the compressor has closed. It
	// adds as DiffTime does.
	CompressTime time.Duration
	// LockWait is the wait for the per-snapshot export lock, held by another
	// export of the same layer, and for the lock on a file's chain, held by
	// another export of the same file of one snapshot (ExportFileChain).
	LockWait time.Duration
	// BuildWait is the wait for a build slot, shared with other exports, to
	// build the diffed layers' blobs.
	BuildWait time.Duration
	// LayersMerged counts the diffed layers whose snapshot carries the
	// merge-usage label: a merge, a diff application, or a copy committed with
	// its usage (CommitWithUsage). The Merged sums are their share of
	// RawBytes, BlobBytes and DiffTime.
	LayersMerged    int
	MergedRawBytes  int64
	MergedBlobBytes int64
	MergedDiffTime  time.Duration
}

// Add adds o to s.
func (s *ExportStats) Add(o ExportStats) {
	s.Layers += o.Layers
	s.Listings += o.Listings
	s.Contents += o.Contents
	s.LayersReused += o.LayersReused
	s.LayersDiffed += o.LayersDiffed
	s.FilesBuilt += o.FilesBuilt
	s.FilesReused += o.FilesReused
	s.RawBytes += o.RawBytes
	s.BlobBytes += o.BlobBytes
	s.RecompressedContents += o.RecompressedContents
	s.RecompressedBlobBytes += o.RecompressedBlobBytes
	s.RecompressedRawBytes += o.RecompressedRawBytes
	s.MemoHitContents += o.MemoHitContents
	s.MemoHitBlobBytes += o.MemoHitBlobBytes
	s.MemoHitRawBytes += o.MemoHitRawBytes
	s.MemoUnopened += o.MemoUnopened
	s.MemoChecked += o.MemoChecked
	s.MemoMismatch += o.MemoMismatch
	s.DiffTime += o.DiffTime
	s.CompressTime += o.CompressTime
	s.LockWait += o.LockWait
	s.BuildWait += o.BuildWait
	s.LayersMerged += o.LayersMerged
	s.MergedRawBytes += o.MergedRawBytes
	s.MergedBlobBytes += o.MergedBlobBytes
	s.MergedDiffTime += o.MergedDiffTime
}

// ImportTiming sums where a chain import's time went, over its layers. Each
// layer is fetched whole before it is applied. With fetching ahead, the next
// layers' blobs download while a layer applies. On a snapshotter that
// applies a chain's layers at once (overlayfs), the layers' fetches and
// applies overlap one another, so the sums can exceed the import's time; a
// chain applied in order spends them one after another, on its own path
// (Fetch is its wait for the blob, not the download's duration), and they
// never exceed it.
type ImportTiming struct {
	// LayerWait is the wait for the per-layer import lock, held by another
	// import of the same layer onto the same parent, or of the same layers.
	LayerWait time.Duration
	// SlotWait is the wait for one of the engine's decode slots (decodeSlots),
	// taken by each layer for its apply and by each listing read to name its
	// contents: the time layers spend waiting because as many layers as the
	// slots are decoding already, on every import of the engine.
	SlotWait time.Duration
	// Fetch is getting blobs into the content store: reading them, writing
	// and verifying them, and committing them. A reused layer adds nothing.
	Fetch time.Duration
	// Apply is applying the fetched blobs to their snapshots.
	Apply time.Duration
	// Ahead counts the blobs whose download started early, while the layer
	// before them applied, and Joined the layers whose blob came from a
	// download another import had in progress.
	Ahead  int
	Joined int
	// Packed counts the layers whose blob the import got with its pack's:
	// read, joined, or held from an earlier read.
	Packed int
	// Files counts the regular files of the listings the import applied, and
	// FileBytes their bytes: what applying them created, counted as each
	// listing's tar is rebuilt. A layer applied from its own tar counts none.
	Files     int64
	FileBytes int64
	// Reapplied counts the layers applied apart that the import applied again
	// onto their parents, in order, because the directories their entries
	// made, with nothing below them, differ from those the apply onto the
	// parent makes.
	Reapplied int
}

// add adds o to t.
func (t *ImportTiming) add(o ImportTiming) {
	t.LayerWait += o.LayerWait
	t.SlotWait += o.SlotWait
	t.Fetch += o.Fetch
	t.Apply += o.Apply
	t.Ahead += o.Ahead
	t.Joined += o.Joined
	t.Packed += o.Packed
	t.Files += o.Files
	t.FileBytes += o.FileBytes
	t.Reapplied += o.Reapplied
}

// Release ends provider consumption. Copies of a locally exported chain share
// the same ownership, so Release is safe to call more than once.
func (c *ExportChain) Release(ctx context.Context) error {
	if c == nil {
		return nil
	}
	return c.pin.release(ctx)
}
