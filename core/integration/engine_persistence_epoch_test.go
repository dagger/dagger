package core

// A publish with sourceDateEpoch rewrites every layer's file times. This covers
// the reuse of rewritten layers across sessions and engine restarts.

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	engineconfig "github.com/dagger/dagger/engine/config"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (CachePersistenceSuite) TestEpochRewriteReuseAcrossRestart(ctx context.Context, t *testctx.T) {
	const epoch = 1700000000
	c := connect(ctx, t)
	q := core.NewQuery(c)

	// The engines reach the registry as registryHost, and this test through a
	// tunnel.
	registrySvc := q.Container().From("registry:3").
		WithExposedPort(5000, core.ContainerWithExposedPortOpts{Protocol: core.NetworkProtocolTcp}).
		AsService()
	registryTunnel, registryAddr, err := startTunnelURL(ctx, q, registrySvc, 0, "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = registryTunnel.Stop(ctx) })

	stateKey := "epoch-rewrite-" + rand.Text()
	startEngine := func() (endpoint string, stop func()) {
		engineCtr := devEngineContainerWithStateKey(c, stateKey,
			func(ctr *core.Container) *core.Container {
				return ctr.WithServiceBinding("registry", registrySvc)
			},
			engineWithConfig(ctx, t,
				engineConfigWithEnabled(true),
				engineConfigWithGC("1000000000000000", "0", "1000000000000000", "0"),
				func(_ context.Context, _ *testctx.T, cfg engineconfig.Config) engineconfig.Config {
					cfg.Registries = map[string]engineconfig.RegistryConfig{registryHost: {PlainHTTP: ptr(true)}}
					return cfg
				},
			),
		)
		engineSvc := devEngineContainerAsService(engineCtr)
		tunnel, endpoint, err := startTunnelURL(ctx, q, engineSvc, 0, "tcp")
		require.NoError(t, err)
		stop = sync.OnceFunc(func() {
			_, err := engineSvc.Stop(ctx)
			assert.NoError(t, err, "stop nested engine")
			assert.NoError(t, tunnel.Stop(ctx), "stop nested engine tunnel")
		})
		t.Cleanup(stop)
		return endpoint, stop
	}

	connectEngine := func(endpoint string, opts ...dagger.ClientOpt) (*dagger.Client, func()) {
		client, err := dagger.Connect(ctx, append(opts,
			dagger.WithRunnerHost(endpoint),
			dagger.WithLogOutput(testutil.ClientLogOutput(t)))...)
		require.NoError(t, err)
		closeClient := sync.OnceFunc(func() { assert.NoError(t, client.Close()) })
		t.Cleanup(closeClient)
		return client, closeClient
	}

	// publish publishes the two-platform image under tag, in a session of its
	// own. It returns the image's digest, and how many layers the publish
	// rewrote and how many it reused.
	publish := func(endpoint, tag string, sourceDateEpoch int) (digest string, rewritten, reused int64) {
		sink := newAgentTraceSink(t)
		client, closeClient := connectEngine(endpoint, sink.clientOpts()...)
		var variants []*core.Container
		for _, platform := range []core.Platform{"linux/amd64", "linux/arm64"} {
			variants = append(variants, core.NewQuery(client).
				Container(core.ContainerOpts{Platform: platform}).
				From(alpineImage).
				WithNewFile("/platform", string(platform)))
		}
		ref, err := core.NewQuery(client).Container().Publish(ctx, registryHost+"/epoch-rewrite:"+tag,
			core.ContainerPublishOpts{PlatformVariants: variants, SourceDateEpoch: sourceDateEpoch})
		require.NoError(t, err)
		// Closing the session flushes its telemetry to the sink.
		closeClient()
		_, digest, ok := strings.Cut(ref, "@")
		require.True(t, ok, "published ref %q has no digest", ref)
		rewritten, reused = sink.rewriteLayerCounts()
		t.Logf("publish %s: %s, %d layers rewritten, %d reused", tag, digest, rewritten, reused)
		return digest, rewritten, reused
	}

	publishedIndex := func(digest string) v1.ImageIndex {
		ref, err := name.NewDigest(registryAddr+"/epoch-rewrite@"+digest, name.Insecure)
		require.NoError(t, err)
		index, err := remote.Index(ref)
		require.NoError(t, err)
		return index
	}
	// layerDigests returns each platform's layer digests in the published image.
	layerDigests := func(digest string) (platforms [][]v1.Hash) {
		index := publishedIndex(digest)
		manifest, err := index.IndexManifest()
		require.NoError(t, err)
		for _, desc := range manifest.Manifests {
			img, err := index.Image(desc.Digest)
			require.NoError(t, err)
			imageManifest, err := img.Manifest()
			require.NoError(t, err)
			var layers []v1.Hash
			for _, layer := range imageManifest.Layers {
				layers = append(layers, layer.Digest)
			}
			platforms = append(platforms, layers)
		}
		return platforms
	}

	// latestFileTimes returns the latest file time in each platform's layers of
	// the published image.
	latestFileTimes := func(digest string) []time.Time {
		index := publishedIndex(digest)
		manifest, err := index.IndexManifest()
		require.NoError(t, err)
		require.Len(t, manifest.Manifests, 2)
		var latest []time.Time
		for _, desc := range manifest.Manifests {
			img, err := index.Image(desc.Digest)
			require.NoError(t, err)
			layers, err := img.Layers()
			require.NoError(t, err)
			var platformLatest time.Time
			for _, layer := range layers {
				rc, err := layer.Uncompressed()
				require.NoError(t, err)
				reader := tar.NewReader(rc)
				for {
					hdr, err := reader.Next()
					if errors.Is(err, io.EOF) {
						break
					}
					require.NoError(t, err)
					if hdr.ModTime.After(platformLatest) {
						platformLatest = hdr.ModTime
					}
				}
				require.NoError(t, rc.Close())
			}
			latest = append(latest, platformLatest)
		}
		return latest
	}

	endpoint, stop := startEngine()

	// Two platforms of two layers each.
	first, rewritten, reused := publish(endpoint, "first", epoch)
	assert.EqualValues(t, 4, rewritten, "the first publish rewrites every layer")
	assert.EqualValues(t, 0, reused)
	for _, latest := range latestFileTimes(first) {
		require.False(t, latest.After(time.Unix(epoch, 0)), "a file is newer than the epoch: %s", latest)
	}

	second, rewritten, reused := publish(endpoint, "second", epoch)
	require.Equal(t, first, second)
	assert.EqualValues(t, 0, rewritten, "a second tag reuses the rewritten layers")
	assert.EqualValues(t, 4, reused)

	stop()
	endpoint, _ = startEngine()

	third, rewritten, reused := publish(endpoint, "third", epoch)
	// The layers are compared, not the images: a restart replaces the layer
	// descriptions that the image config's history records.
	require.Equal(t, layerDigests(first), layerDigests(third))
	assert.EqualValues(t, 0, rewritten, "the rewritten layers outlive a restart")
	assert.EqualValues(t, 4, reused)

	plain, _, _ := publish(endpoint, "plain", 0)
	require.NotEqual(t, first, plain)
	for _, latest := range latestFileTimes(plain) {
		require.True(t, latest.After(time.Unix(epoch, 0)), "a publish without an epoch has clamped file times: %s", latest)
	}

	client, closeClient := connectEngine(endpoint)
	require.NoError(t, core.NewQuery(client).Engine().LocalCache().Prune(ctx))
	closeClient()

	pruned, rewritten, _ := publish(endpoint, "pruned", epoch)
	require.Equal(t, layerDigests(first), layerDigests(pruned))
	assert.Positive(t, rewritten, "a prune collects the rewritten layers with their source layers")
}
