package dagql

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/pkg/labels"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
	"github.com/dagger/dagger/internal/buildkit/util/converter/tarconverter"
	"github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
)

// The engine image's entries carry their parts' layers as files in the image:
// an image directory holds the bundle and, under blobs/<algorithm>/<encoded>,
// each layer's blob. An offer of the image names a blob by imageBlobScheme
// and its digest, never by a path, and the content source reads it from the
// image directory it was given, through a root that confines every read to
// that directory.

// imageBlobScheme is the scheme of the addresses of an image's offers.
const imageBlobScheme = "dagger-image"

// ImageBlobAddress is the address an image's offer gives the blob d.
func ImageBlobAddress(d digest.Digest) BlobAddress {
	return BlobAddress{URL: imageBlobPrefix + d.String()}
}

// ImageBlobPath is where an image directory holds the blob d.
func ImageBlobPath(d digest.Digest) string {
	return path.Join("blobs", d.Algorithm().String(), d.Encoded())
}

const imageBlobPrefix = imageBlobScheme + ":"

func isImageBlobAddress(address BlobAddress) bool {
	return strings.HasPrefix(address.URL, imageBlobPrefix)
}

// imageOfferLayers reports whether every layer of offer is addressed in the
// engine's image, at its own digest. Such an offer is the image's, and nothing
// else's is. It allocates nothing: Available calls it on every ranking.
func imageOfferLayers(offer *PersistedPartOffer) bool {
	if len(offer.Chain.Layers) == 0 {
		return false
	}
	for _, layer := range offer.Chain.Layers {
		if !imageBlobAddressed(offer.Chain.Addresses, layer.Descriptor.Digest) {
			return false
		}
	}
	return true
}

// imageLayers reports whether every layer of the offer the cache holds is
// addressed in the engine's image, as imageOfferLayers does of an offer. It
// allocates nothing.
func (p layeredOffer) imageLayers() bool {
	if len(p.layers) == 0 {
		return false
	}
	for _, layer := range p.layers {
		if !imageBlobAddressed(p.held.Chain.Addresses, layer.layer.Descriptor.Digest) {
			return false
		}
	}
	return true
}

// imageBlobAddressed reports whether addresses has the blob in the engine's
// image, at its own digest.
func imageBlobAddressed(addresses map[digest.Digest]BlobAddress, blob digest.Digest) bool {
	address, ok := addresses[blob]
	return ok && isImageBlobAddress(address) && address.URL[len(imageBlobPrefix):] == string(blob)
}

// checkSenderAddresses refuses a bundle whose addresses don't belong to its
// sender: the engine image's bundle addresses every blob in the image, and a
// bundle from the Cloud addresses none there.
func checkSenderAddresses(from CacheID, bundle ValueBundle) error {
	check := func(address BlobAddress) error {
		image := isImageBlobAddress(address)
		switch {
		case from == imageCacheID && !image:
			return fmt.Errorf("merge values: the image's bundle addresses a blob outside the image: %q", address.URL)
		case from != imageCacheID && image:
			return fmt.Errorf("merge values: a bundle from %q addresses a blob in the engine image", from)
		}
		return nil
	}
	checkChain := func(chain *OfferedChain) error {
		if chain == nil {
			return nil
		}
		if from == imageCacheID && chain.RenewalKey != "" {
			return errors.New("merge values: the image's bundle has a renewal key")
		}
		for _, address := range chain.Addresses {
			if err := check(address); err != nil {
				return err
			}
		}
		return nil
	}
	for _, address := range bundle.Addresses {
		if err := check(address); err != nil {
			return err
		}
	}
	for _, output := range bundle.Outputs {
		if err := checkChain(output.Chain); err != nil {
			return err
		}
	}
	for _, value := range bundle.Rows {
		for i := range value.Record.Envelope.PendingOffers {
			if err := checkChain(&value.Record.Envelope.PendingOffers[i].Chain); err != nil {
				return err
			}
		}
	}
	return nil
}

// SetImageContent gives the cache's content source the engine image's
// directory, which supplies the parts the image's offers name. It is set once,
// at start, before the image's bundle merges.
func (c *Cache) SetImageContent(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("engine image content: %w", err)
	}
	if !c.partContentSource.image.CompareAndSwap(nil, root) {
		root.Close()
		return errors.New("engine image content is already set")
	}
	return nil
}

func (s *PartContentSource) imageRoot() *os.Root {
	if s == nil {
		return nil
	}
	return s.image.Load()
}

// imageAvailable reports whether the image supplies offer: it is the image's,
// and the cache has the image's directory. It reads no blob.
func (s *PartContentSource) imageAvailable(offer *PersistedPartOffer) bool {
	return imageOfferLayers(offer) && s.imageRoot() != nil
}

// imagePartProvider reads an image offer's blobs from the image directory.
type imagePartProvider struct {
	root   *os.Root
	layers []imageLayer
}

// imageLayer is one layer an image offer names: its blob and size.
type imageLayer struct {
	Digest digest.Digest
	Size   int64
}

func newImagePartProvider(root *os.Root, offer PersistedPartOffer) *imagePartProvider {
	p := &imagePartProvider{root: root}
	for _, layer := range offer.Chain.Layers {
		p.layers = append(p.layers, imageLayer{Digest: layer.Descriptor.Digest, Size: layer.Descriptor.Size})
	}
	return p
}

func (p *imagePartProvider) layer(d digest.Digest) (imageLayer, bool) {
	for _, layer := range p.layers {
		if layer.Digest == d {
			return layer, true
		}
	}
	return imageLayer{}, false
}

func (p *imagePartProvider) Info(_ context.Context, d digest.Digest) (content.Info, error) {
	layer, ok := p.layer(d)
	if !ok {
		return content.Info{}, fmt.Errorf("image blob %s is outside the offered chain", d)
	}
	return content.Info{Digest: d, Size: layer.Size}, nil
}

func (p *imagePartProvider) ReaderAt(ctx context.Context, desc ocispecs.Descriptor) (content.ReaderAt, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	layer, ok := p.layer(desc.Digest)
	switch {
	case !ok:
		return nil, fmt.Errorf("image blob %s is outside the offered chain", desc.Digest)
	case layer.Size != desc.Size:
		return nil, fmt.Errorf("image blob %s: size %d, offered %d", desc.Digest, desc.Size, layer.Size)
	}
	if err := desc.Digest.Validate(); err != nil {
		return nil, err
	}
	file, err := p.root.Open(ImageBlobPath(desc.Digest))
	if err != nil {
		return nil, fmt.Errorf("image blob %s: %w", desc.Digest, err)
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	if info.Size() != desc.Size {
		file.Close()
		return nil, fmt.Errorf("image blob %s: the image holds %d bytes, offered %d", desc.Digest, info.Size(), desc.Size)
	}
	return imageBlobReader{File: file, size: info.Size()}, nil
}

type imageBlobReader struct {
	*os.File
	size int64
}

func (r imageBlobReader) Size() int64 { return r.size }

// ErrFromImage refuses to export an entry the engine image ships: every engine
// built from the image has its record, so the Cloud carries only what engines
// made. Its parts are never exported either, whether or not the image ships
// them (ImageEntries).
var ErrFromImage = errors.New("the engine image ships this entry")

// FromImage reports whether the engine image ships result: the image's merge
// gave its entry an image holding.
func (c *Cache) FromImage(result AnyResult) bool {
	if result == nil {
		return false
	}
	res := result.cacheSharedResult()
	if res == nil {
		return false
	}
	read := c.readGraphAs(workUpkeep)
	defer read.Unlock()
	return fromImageLocked(res)
}

// fromImageLocked is FromImage for res. Requires egraphMu.
func fromImageLocked(res *sharedResult) bool {
	return res.imageHoldingLocked() != nil
}

// ImageEntries returns the numbers of the entries the engine image ships,
// sorted: every entry the image's merge gave an image holding. None is ever
// exported (FromImage). One whose parts the image supplies takes no Cloud
// part, offered or merged (imageSuppliesLocked); a record the image ships
// without a part takes the Cloud's as any entry does. Only the image's merge
// at start makes image holdings, so the set changes no more once the cache
// serves.
func (c *Cache) ImageEntries() []uint64 {
	read := c.readGraphAs(workOther)
	defer read.Unlock()
	var numbers []uint64
	for id, res := range c.resultsByID {
		if fromImageLocked(res) {
			numbers = append(numbers, uint64(id))
		}
	}
	slices.Sort(numbers)
	return numbers
}

// ImageEntryByContent returns the number of an entry the engine image ships
// whose value is of type typeName and whose content digest is contentDigest,
// or ErrUnknownEntry when the image ships none. Only the image's entries
// answer: a content digest isn't secret, and the image's entries are already
// every client's, while another client's result is not.
func (c *Cache) ImageEntryByContent(contentDigest digest.Digest, typeName string) (uint64, error) {
	if contentDigest == "" {
		return 0, errors.New("image entry by content: no digest")
	}
	read := c.readGraphAs(workOther)
	defer read.Unlock()
	for _, res := range c.foundByDigestsLocked(c.clockNow().Unix(), contentDigest) {
		if res.imageHoldingLocked() == nil {
			continue
		}
		frame := res.loadResultCall()
		if frame == nil || frame.Type == nil || frame.Type.NamedType != typeName {
			continue
		}
		if frame.ContentDigest() != contentDigest {
			continue
		}
		return uint64(res.id), nil
	}
	if cause := c.imageEntriesCause.Load(); cause != nil {
		return 0, fmt.Errorf("image entry of type %s with content %s: %w: %s", typeName, contentDigest, ErrUnknownEntry, *cause)
	}
	return 0, fmt.Errorf("image entry of type %s with content %s: %w", typeName, contentDigest, ErrUnknownEntry)
}

// SetImageEntriesCause records why some of the entries the engine image
// ships aren't in the cache, such as the start's merge failing: a lookup that
// finds no image entry (ImageEntryByContent) names it, since the start that
// knows it is long past.
func (c *Cache) SetImageEntriesCause(cause string) {
	c.imageEntriesCause.Store(&cause)
}

// ImageBundleWriter receives an engine image's bundle as ExportImageBundle
// makes it: the bundle, then each blob its offers name, once each, by digest,
// as r reads it.
type ImageBundleWriter interface {
	WriteBundle(context.Context, ValueBundle) error
	WriteBlob(ctx context.Context, d digest.Digest, r io.Reader) error
}

// imageBundle is an engine image's bundle as a file holds it. The image can be
// of another release than the engine that reads it, so the version comes first.
type imageBundle struct {
	Version int `json:"version"`
	ValueBundle
}

// EncodeImageBundle returns the file of an engine image's bundle.
func EncodeImageBundle(bundle ValueBundle) ([]byte, error) {
	return json.Marshal(imageBundle{Version: ValueBundleVersion, ValueBundle: bundle})
}

// DecodeImageBundle returns the bundle of an engine image's file. It refuses one
// of another version than an engine of this source writes (ValueBundleVersion).
func DecodeImageBundle(file []byte) (ValueBundle, error) {
	var bundle imageBundle
	err := json.Unmarshal(file, &bundle)
	// What another version's file has can fail to decode for that alone.
	if bundle.Version != ValueBundleVersion && (err == nil || bundle.Version != 0) {
		return ValueBundle{}, fmt.Errorf("unsupported value bundle version %d", bundle.Version)
	}
	return bundle.ValueBundle, err
}

// ExportImageBundle exports results for an engine image to ship: each
// output's result, with its record and its closure's, and the output's part,
// whose blobs the image holds (ImageBlobAddress). An engine built from the image merges the
// bundle at start (MergeValues from imageCacheID). Every result must be
// captured. The engine it runs on may be busy with other work: a capture
// there, such as the remote cache's, can hold a row of the closure for a
// moment, and a capture never waits for a row (WithExportedValues). So when
// a result's closure reaches a row that's busy now, the export lets go of
// the capture, waits, and captures again, until every result is captured or
// ctx ends. A result refused for any other reason, or one whose row stays
// busy until a later evaluation (BusyBookkeeping), fails the export. With an
// epoch, every blob it writes has each entry's times clamped to the epoch
// (clampTimes), and the bundle names the clamped blobs: two builds of the
// same files then ship the same bytes, whenever each wrote its files. It is
// built for the image's build, and nothing in the engine's runtime calls it.
func (c *Cache) ExportImageBundle(ctx context.Context, outputs []SelectedValueOutput, cfg config.RefConfig, epoch *time.Time, w ImageBundleWriter) error {
	if len(outputs) == 0 {
		return errors.New("export image bundle: no results")
	}
	// Each result is one root, though several of its parts are outputs.
	var results []AnyResult
	seen := map[*sharedResult]bool{}
	for _, output := range outputs {
		res := output.Result.cacheSharedResult()
		if res == nil || seen[res] {
			continue
		}
		seen[res] = true
		results = append(results, output.Result)
	}
	selection := ValueSelection{Roots: results, Outputs: outputs, EveryRoot: true}
	// Each wait is logged, and so is the capture after them, with the time
	// from the first busy capture to the one that captured every result:
	// the log is where this export meeting another capture shows.
	var waits int
	var waitStart time.Time
	for pause := imageBundleBusyPause; ; pause = min(2*pause, maxImageBundleBusyPause) {
		passStart := time.Now()
		err := c.WithExportedValues(ctx, selection, cfg, func(ctx context.Context, values *ExportedValues) error {
			return writeImageBundle(ctx, values, epoch, w)
		})
		left := leftOutOnly(err)
		if left == nil {
			if err == nil && waits > 0 {
				slog.Info("export image bundle: every result captured after waiting for busy ones", "results", len(results), "waits", waits, "waited", passStart.Sub(waitStart))
			}
			return err
		}
		first := left.Roots[0]
		err = fmt.Errorf("export image bundle: %d of %d results left out, the first (row %d): %w", len(left.Roots), len(results), first.Row, first.Err)
		if !busyForNow(left.Roots) {
			return err
		}
		if waits == 0 {
			waitStart = time.Now()
		}
		waits++
		slog.Info("export image bundle: results busy, capturing again", "left_out", len(left.Roots), "results", len(results), "row", first.Row, "kind", first.Kind, "error", first.Err, "pause", pause)
		select {
		case <-ctx.Done():
			return errors.Join(context.Cause(ctx), err)
		case <-time.After(pause):
		}
	}
}

// The export's first pause after a busy capture, and its longest: a busy
// row is mostly another capture's, held for well under a second.
const (
	imageBundleBusyPause    = 10 * time.Millisecond
	maxImageBundleBusyPause = time.Second
)

// leftOutOnly is the RootsLeftOutError err is when it is nothing more, such
// as joined with the capture's release error: nil otherwise.
func leftOutOnly(err error) *RootsLeftOutError {
	for {
		switch e := err.(type) {
		case *RootsLeftOutError:
			return e
		case interface{ Unwrap() []error }:
			errs := e.Unwrap()
			if len(errs) != 1 {
				return nil
			}
			err = errs[0]
		default:
			return nil
		}
	}
}

// busyForNow reports whether every root left out is busy with something
// that ends on its own: no busy row it reaches waits for a later
// evaluation.
func busyForNow(roots []LeftOutRoot) bool {
	for _, root := range roots {
		if !errors.Is(root.Err, ErrPersistStateNotReady) || root.Kind == BusyBookkeeping {
			return false
		}
		for _, busy := range root.Busy {
			if busy.Kind == BusyBookkeeping {
				return false
			}
		}
	}
	return true
}

// writeImageBundle writes an image's bundle from values, every root
// captured, and then each blob its outputs' chains name, once each; with an
// epoch, each blob with its entries' times clamped to it, under the digest of
// those bytes, which the bundle names in place of the layer's own.
func writeImageBundle(ctx context.Context, values *ExportedValues, epoch *time.Time, w ImageBundleWriter) error {
	bundle := values.Bundle
	var clamped map[digest.Digest]ocispecs.Descriptor
	if epoch != nil {
		var err error
		if clamped, err = clampedLayers(ctx, values.Chains, *epoch); err != nil {
			return err
		}
		bundle = clampedBundle(bundle, clamped, *epoch)
	}
	address := func(addresses map[digest.Digest]BlobAddress, layers []snapshots.ExportLayer) map[digest.Digest]BlobAddress {
		if addresses == nil {
			addresses = map[digest.Digest]BlobAddress{}
		}
		for _, layer := range layers {
			addresses[layer.Descriptor.Digest] = ImageBlobAddress(layer.Descriptor.Digest)
		}
		return addresses
	}
	if len(bundle.Layers) > 0 {
		layers := make([]snapshots.ExportLayer, len(bundle.Layers))
		for i, listed := range bundle.Layers {
			layers[i] = listed.Layer
		}
		bundle.Addresses = address(bundle.Addresses, layers)
	}
	for i := range bundle.Outputs {
		if chain := bundle.Outputs[i].Chain; chain != nil && len(chain.Layers) > 0 {
			chain.Addresses = address(chain.Addresses, chain.Layers)
		}
	}
	if err := w.WriteBundle(ctx, bundle); err != nil {
		return err
	}
	written := map[digest.Digest]bool{}
	for _, entry := range values.Chains.Entries {
		for _, layer := range entry.Layers {
			d := layer.Descriptor.Digest
			name := d
			if epoch != nil {
				// Two layers can clamp to the same bytes.
				name = clamped[d].Digest
			}
			if written[name] {
				continue
			}
			written[name] = true
			if err := d.Validate(); err != nil {
				return err
			}
			ra, err := entry.Provider.ReaderAt(ctx, layer.Descriptor)
			if err != nil {
				return fmt.Errorf("export image bundle: blob %s: %w", d, err)
			}
			var r io.Reader = io.NewSectionReader(ra, 0, ra.Size())
			var clamping io.ReadCloser
			if epoch != nil {
				clamping = clampTimes(r, *epoch)
				r = clamping
			}
			err = w.WriteBlob(ctx, name, r)
			if clamping != nil {
				clamping.Close()
			}
			if closeErr := ra.Close(); err == nil {
				err = closeErr
			}
			if err != nil {
				return fmt.Errorf("export image bundle: blob %s: %w", d, err)
			}
		}
	}
	return nil
}

// clampedLayers is, for each layer the chains name, the layer as its blob
// reads with its entries' times clamped to epoch (clampTimes): an uncompressed
// layer, as an image's bundle exports them, whose digest is that of the
// clamped bytes, which are also its uncompressed digest.
func clampedLayers(ctx context.Context, chains *SelectedChains, epoch time.Time) (map[digest.Digest]ocispecs.Descriptor, error) {
	clamped := map[digest.Digest]ocispecs.Descriptor{}
	for _, entry := range chains.Entries {
		for _, layer := range entry.Layers {
			desc := layer.Descriptor
			if _, ok := clamped[desc.Digest]; ok {
				continue
			}
			if kind, err := compression.FromMediaType(desc.MediaType); err != nil || kind != compression.Uncompressed {
				return nil, fmt.Errorf("export image bundle: blob %s is %s, and only an uncompressed layer's times can be clamped", desc.Digest, desc.MediaType)
			}
			ra, err := entry.Provider.ReaderAt(ctx, desc)
			if err != nil {
				return nil, fmt.Errorf("export image bundle: blob %s: %w", desc.Digest, err)
			}
			rc := clampTimes(io.NewSectionReader(ra, 0, ra.Size()), epoch)
			digester := digest.Canonical.Digester()
			n, err := io.Copy(digester.Hash(), rc)
			rc.Close()
			if closeErr := ra.Close(); err == nil {
				err = closeErr
			}
			if err != nil {
				return nil, fmt.Errorf("export image bundle: clamp blob %s: %w", desc.Digest, err)
			}
			out := desc
			out.Digest, out.Size = digester.Digest(), n
			out.Annotations = maps.Clone(desc.Annotations)
			if out.Annotations == nil {
				out.Annotations = map[string]string{}
			}
			out.Annotations[labels.LabelUncompressed] = out.Digest.String()
			clamped[desc.Digest] = out
		}
	}
	return clamped, nil
}

// clampedBundle is bundle naming each layer of clamped by its clamped
// descriptor, and dating each layer's creation no later than epoch.
func clampedBundle(bundle ValueBundle, clamped map[digest.Digest]ocispecs.Descriptor, epoch time.Time) ValueBundle {
	clamp := func(layers []snapshots.ExportLayer) []snapshots.ExportLayer {
		layers = slices.Clone(layers)
		for i, layer := range layers {
			if desc, ok := clamped[layer.Descriptor.Digest]; ok {
				layers[i].Descriptor = desc
			}
			if layer.CreatedAt != nil && layer.CreatedAt.After(epoch) {
				layers[i].CreatedAt = &epoch
			}
		}
		return layers
	}
	bundle.Layers = slices.Clone(bundle.Layers)
	for i := range bundle.Layers {
		bundle.Layers[i].Layer = clamp([]snapshots.ExportLayer{bundle.Layers[i].Layer})[0]
	}
	bundle.Outputs = slices.Clone(bundle.Outputs)
	for i, output := range bundle.Outputs {
		if output.Chain == nil {
			continue
		}
		chain := *output.Chain
		chain.Layers = clamp(chain.Layers)
		chain.Addresses = nil
		bundle.Outputs[i].Chain = &chain
	}
	bundle.Addresses = nil
	return bundle
}

// clampTimes is r, an uncompressed layer's tar, with every entry's
// modification, access and change times clamped to epoch, as
// Container.publish(sourceDateEpoch:) clamps an image's layers.
func clampTimes(r io.Reader, epoch time.Time) io.ReadCloser {
	return tarconverter.NewReader(r, func(hdr *tar.Header) {
		for _, t := range []*time.Time{&hdr.ModTime, &hdr.AccessTime, &hdr.ChangeTime} {
			if t.After(epoch) {
				*t = epoch
			}
		}
	})
}
