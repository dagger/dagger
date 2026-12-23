package imageexport

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/diff/apply"
	"github.com/containerd/containerd/v2/plugins/diff/walking"
	cache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"
)

// conversions watches the content writes of layer conversions.
type conversions struct {
	content.Store
	// begin, when set, runs as each conversion starts to write.
	begin                  func(context.Context) error
	total, running, atOnce atomic.Int64
}

func (c *conversions) Writer(ctx context.Context, opts ...content.WriterOpt) (content.Writer, error) {
	var writer content.WriterOpts
	for _, opt := range opts {
		if err := opt(&writer); err != nil {
			return nil, err
		}
	}
	if !strings.HasPrefix(writer.Ref, "convert-from-") {
		return c.Store.Writer(ctx, opts...)
	}
	c.total.Add(1)
	running := c.running.Add(1)
	done := sync.OnceFunc(func() { c.running.Add(-1) })
	for peak := c.atOnce.Load(); running > peak && !c.atOnce.CompareAndSwap(peak, running); peak = c.atOnce.Load() {
	}
	if c.begin != nil {
		if err := c.begin(ctx); err != nil {
			done()
			return nil, err
		}
	}
	w, err := c.Store.Writer(ctx, opts...)
	if err != nil {
		done()
		return nil, err
	}
	return &conversionWriter{Writer: w, done: done}, nil
}

type conversionWriter struct {
	content.Writer
	done func()
}

func (w *conversionWriter) Close() error {
	defer w.done()
	return w.Writer.Close()
}

type exporter struct {
	store   *testutil.Store
	writer  *Writer
	watched *conversions
}

func newExporter(t *testing.T) *exporter {
	t.Helper()
	store := testutil.NewStore(t)
	watched := &conversions{Store: store.Content}
	writer, err := NewWriter(WriterOpt{Snapshotter: store.Snapshots, ContentStore: watched, LeaseManager: store.Leases,
		Applier: apply.NewFileSystemApplier(store.Content), Differ: walking.NewWalkingDiff(store.Content)})
	require.NoError(t, err)
	return &exporter{store: store, writer: writer, watched: watched}
}

func (e *exporter) layer(t *testing.T, name string) cache.ImmutableRef {
	t.Helper()
	ref, _ := e.store.Build(t, nil, name, name+" bytes")
	return ref
}

type exportedImage struct {
	root digest.Digest
	// layers and diffIDs are of each platform's image, in order.
	layers  [][]digest.Digest
	diffIDs [][]digest.Digest
}

// export assembles an image with a platform for each of refs, and releases it.
func (e *exporter) export(ctx context.Context, t *testing.T, comp compression.Config, epoch *time.Time, refs ...cache.ImmutableRef) exportedImage {
	t.Helper()
	architectures := []string{"amd64", "arm64"}
	request := &ExportRequest{}
	for i, ref := range refs {
		platform := ocispecs.Platform{OS: "linux", Architecture: architectures[i]}
		request.Platforms = append(request.Platforms, PlatformExportInput{Key: "linux/" + architectures[i], Platform: platform, Ref: ref,
			Config: dockerspec.DockerOCIImage{Image: ocispecs.Image{Platform: platform}}})
	}
	image, err := e.writer.Assemble(ctx, request, CommitOpts{OCITypes: true, RefCfg: config.RefConfig{Compression: comp}, Epoch: epoch, RewriteTimestamp: epoch != nil})
	require.NoError(t, err)
	defer func() { require.NoError(t, image.Release(ctx)) }()

	read := func(desc ocispecs.Descriptor, into any) {
		data, err := content.ReadBlob(ctx, image.Provider, desc)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(data, into))
	}
	manifests := []ocispecs.Descriptor{image.RootDesc}
	if len(refs) > 1 {
		var index ocispecs.Index
		read(image.RootDesc, &index)
		manifests = index.Manifests
	}
	out := exportedImage{root: image.RootDesc.Digest}
	for _, desc := range manifests {
		var manifest ocispecs.Manifest
		read(desc, &manifest)
		var imageConfig ocispecs.Image
		read(manifest.Config, &imageConfig)
		var layers []digest.Digest
		for _, layer := range manifest.Layers {
			_, err := content.ReadBlob(ctx, image.Provider, layer)
			require.NoError(t, err)
			layers = append(layers, layer.Digest)
		}
		out.layers = append(out.layers, layers)
		out.diffIDs = append(out.diffIDs, imageConfig.RootFS.DiffIDs)
	}
	return out
}

var (
	gzip = compression.New(compression.Gzip)
	// The layers' files have testutil.FileTime, which this epoch precedes.
	clampingEpoch = time.Unix(1600000000, 0).UTC()
)

func TestEpochRewriteReuse(t *testing.T) {
	ctx := context.Background()
	e := newExporter(t)
	amd, arm := e.layer(t, "amd.txt"), e.layer(t, "arm.txt")

	first := e.export(ctx, t, gzip, &clampingEpoch, amd, arm)
	require.EqualValues(t, 2, e.watched.total.Load())
	second := e.export(ctx, t, gzip, &clampingEpoch, amd, arm)
	require.EqualValues(t, 2, e.watched.total.Load(), "a second export converts nothing")
	require.Equal(t, first, second)

	plain := e.export(ctx, t, gzip, nil, amd, arm)
	require.NotEqual(t, first.diffIDs, plain.diffIDs, "an export without an epoch is not given clamped layers")
	forced := e.export(ctx, t, compression.New(compression.Zstd).SetForce(true), nil, amd, arm)
	require.Equal(t, plain.diffIDs, forced.diffIDs, "nor is one converting the layers")

	converted := e.watched.total.Load()
	otherEpoch := clampingEpoch.Add(time.Second)
	e.export(ctx, t, gzip, &otherEpoch, amd, arm)
	require.Equal(t, converted+2, e.watched.total.Load(), "another epoch rewrites again")
	zstd := e.export(ctx, t, compression.New(compression.Zstd), &clampingEpoch, amd, arm)
	require.Equal(t, converted+4, e.watched.total.Load(), "another compression rewrites again")
	require.Equal(t, first.diffIDs, zstd.diffIDs)
	require.NotEqual(t, first.layers, zstd.layers)
	e.export(ctx, t, gzip, &clampingEpoch, e.layer(t, "other.txt"))
	require.Equal(t, converted+5, e.watched.total.Load(), "another layer is rewritten")
}

func TestEpochRewriteOfAnUnchangedLayer(t *testing.T) {
	ctx := context.Background()
	e := newExporter(t)
	ref := e.layer(t, "a.txt")
	comp := compression.New(compression.Uncompressed)
	afterEveryFile := time.Unix(4000000000, 0).UTC()

	plain := e.export(ctx, t, comp, nil, ref)
	first := e.export(ctx, t, comp, &afterEveryFile, ref)
	require.Equal(t, plain.layers, first.layers, "the layer rewrites to its own bytes")
	converted := e.watched.total.Load()
	second := e.export(ctx, t, comp, &afterEveryFile, ref)
	require.Equal(t, converted, e.watched.total.Load())
	require.Equal(t, first, second)
}

func TestEpochRewritesPlatformsAtOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	e := newExporter(t)
	amd, arm := e.layer(t, "amd.txt"), e.layer(t, "arm.txt")
	e.writer.rewriteSlots = semaphore.NewWeighted(2)
	// Neither platform's conversion goes on until both have started.
	var started atomic.Int64
	both := make(chan struct{})
	e.watched.begin = func(ctx context.Context) error {
		if started.Add(1) == 2 {
			close(both)
		}
		select {
		case <-both:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	e.export(ctx, t, gzip, &clampingEpoch, amd, arm)
	require.EqualValues(t, 2, e.watched.atOnce.Load())
}

func TestEpochRewritesWaitForASlot(t *testing.T) {
	ctx := context.Background()
	e := newExporter(t)
	amd, arm := e.layer(t, "amd.txt"), e.layer(t, "arm.txt")
	e.writer.rewriteSlots = semaphore.NewWeighted(1)
	// Each conversion stays a while, for another to start beside it.
	e.watched.begin = func(context.Context) error {
		time.Sleep(100 * time.Millisecond)
		return nil
	}
	e.export(ctx, t, gzip, &clampingEpoch, amd, arm)
	require.EqualValues(t, 2, e.watched.total.Load())
	require.EqualValues(t, 1, e.watched.atOnce.Load())
}
