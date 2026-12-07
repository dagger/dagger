package mac_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"strings"
	"testing"
	"time"

	"dagger.io/dagger/core"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

type preloadedEngine struct {
	cli *core.Container
	ref string
	id  string
}

var engineExec = core.ContainerWithExecOpts{DisableDaggerInDagger: true}

func preloadEngine(ctx context.Context, dag *core.Query, service *core.Service, image string) (*preloadedEngine, error) {
	named, err := reference.ParseDockerRef(image)
	if err != nil {
		return nil, fmt.Errorf("parse engine image %s: %w", image, err)
	}

	// Keep the same Docker API available for the import, the SDK, and cleanup.
	service, err = service.Start(ctx)
	if err != nil {
		return nil, fmt.Errorf("start the Docker service: %w", err)
	}
	engine := &preloadedEngine{}
	engine.cli = dag.Container().From("docker:"+dockerVersion+"-cli").
		WithServiceBinding("docker", service).
		WithEnvVariable("DOCKER_HOST", fmt.Sprintf("tcp://docker:%d", dockerPort))
	platform, err := engine.run(ctx, "version", "--format", "{{.Server.Os}}/{{.Server.Arch}}")
	if err != nil {
		return nil, fmt.Errorf("get the Docker server platform: %w", err)
	}

	crane := dag.Container().From("gcr.io/go-containerregistry/crane:debug")
	raw, err := crane.WithEnvVariable("MAC_PROVISION_RESOLVE_IMAGE", rand.Text()).
		WithExec([]string{"/ko-app/crane", "manifest", "--platform", platform, named.String()}, engineExec).Stdout(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve engine image %s for %s: %w", image, platform, err)
	}
	var manifest oci.Manifest
	if err := json.Unmarshal([]byte(raw), &manifest); err != nil {
		return nil, fmt.Errorf("decode the engine manifest: %w", err)
	}
	if err := manifest.Config.Digest.Validate(); err != nil {
		return nil, fmt.Errorf("get the engine image configuration digest: %w", err)
	}
	for _, layer := range manifest.Layers {
		if err := layer.Digest.Validate(); err != nil {
			return nil, fmt.Errorf("get an engine image layer digest: %w", err)
		}
	}
	if manifest.MediaType == "" {
		manifest.MediaType = oci.MediaTypeImageManifest
	}
	manifestID := digest.FromString(raw)
	pinned, err := reference.WithDigest(reference.TrimNamed(named), manifestID)
	if err != nil {
		return nil, fmt.Errorf("pin engine image %s: %w", image, err)
	}
	engine.ref = "localhost/dagger-mac-provision-engine:" + manifestID.Encoded()

	// The classic store identifies images by config digest. The containerd
	// store identifies them by manifest digest, which also pins the config.
	matches := func(id string) bool {
		return id == manifest.Config.Digest.String() || id == manifestID.String()
	}
	list, err := engine.run(ctx, "image", "ls", "--all", "--no-trunc", "--format", "{{.ID}} {{.Repository}}:{{.Tag}}")
	if err != nil {
		return nil, fmt.Errorf("list Docker images: %w", err)
	}
	var existing string
	for line := range strings.SplitSeq(list, "\n") {
		id, ref, _ := strings.Cut(line, " ")
		if ref == engine.ref {
			if !matches(id) {
				return nil, fmt.Errorf("Docker image %s already points to %s", engine.ref, id)
			}
			engine.id = id
			return engine, nil
		}
		if matches(id) {
			existing = id
		}
	}

	if existing != "" {
		if _, err := engine.run(ctx, "image", "tag", existing, engine.ref); err != nil {
			return nil, fmt.Errorf("tag existing Docker image %s: %w", existing, err)
		}
	} else {
		archive := cachedEngineArchive(crane, pinned.String(), engine.ref, manifestID, int64(len(raw)), manifest)
		loader := *engine
		loader.cli = loader.cli.WithMountedFile("/engine.tar", archive)
		if _, err := loader.run(ctx, "image", "load", "--input", "/engine.tar"); err != nil {
			return nil, fmt.Errorf("load the cached engine image %s: %w", pinned, err)
		}
	}
	engine.id, err = engine.run(ctx, "image", "inspect", "--format", "{{.Id}}", engine.ref)
	if err != nil {
		return nil, fmt.Errorf("inspect the loaded engine image %s: %w", engine.ref, err)
	}
	if !matches(engine.id) {
		return nil, fmt.Errorf("loaded Docker image %s has unexpected ID %s", engine.ref, engine.id)
	}
	return engine, nil
}

func cachedEngineArchive(crane *core.Container, pinned, localRef string, manifestID digest.Digest, manifestSize int64, manifest oci.Manifest) *core.File {
	blobPath := func(id digest.Digest) string { return path.Join("blobs", id.Algorithm().String(), id.Encoded()) }
	layers := make([]string, 0, len(manifest.Layers))
	for _, layer := range manifest.Layers {
		layers = append(layers, blobPath(layer.Digest))
	}
	// Include both index formats, as docker save does. OCI keeps the original
	// registry manifest. The classic Docker store reads manifest.json instead.
	index, _ := json.Marshal(oci.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Manifests: []oci.Descriptor{{
			MediaType: manifest.MediaType,
			Digest:    manifestID,
			Size:      manifestSize,
			Annotations: map[string]string{
				"io.containerd.image.name": localRef,
				oci.AnnotationRefName:      manifestID.Encoded(),
			},
		}},
	})
	dockerManifest, _ := json.Marshal([]struct {
		Config   string
		RepoTags []string
		Layers   []string
	}{{blobPath(manifest.Config.Digest), []string{localRef}, layers}})
	return crane.WithExec([]string{"/ko-app/crane", "pull", "--format=oci", pinned, "/image"}, engineExec).
		WithNewFile("/image/index.json", string(index)).
		WithNewFile("/image/manifest.json", string(dockerManifest)).
		WithExec([]string{"tar", "-cf", "/engine.tar", "-C", "/image", "."}, engineExec).
		File("/engine.tar")
}

func (engine *preloadedEngine) run(ctx context.Context, args ...string) (string, error) {
	// The Docker API can change between calls with the same arguments.
	out, err := engine.cli.WithEnvVariable("MAC_PROVISION_DOCKER_CALL", rand.Text()).
		WithExec(append([]string{"docker"}, args...), engineExec).Stdout(ctx)
	return strings.TrimSpace(out), err
}

func prepareEngine(t *testing.T, ctx context.Context, engine *preloadedEngine) (string, func()) {
	t.Helper()

	runID := rand.Text()
	name := "mac-provision-" + runID
	owner := "DAGGER_MAC_PROVISION_RUN=" + runID
	find := func(ctx context.Context) (string, error) {
		return engine.run(ctx, "container", "ls", "--all", "--quiet", "--no-trunc", "--filter", "name=^/"+name+"$")
	}
	existing, err := find(ctx)
	require.NoError(t, err, "check for a Docker container named %s", name)
	require.Empty(t, existing, "Docker container already exists: %s", name)

	// Only return the image ID when the Docker driver set this run's marker.
	format := fmt.Sprintf(`{{range .Config.Env}}{{if eq . %q}}{{$.Image}}{{end}}{{end}}`, owner)
	inspect := func(ctx context.Context) (id, actualImage string, err error) {
		id, err = find(ctx)
		if err != nil || id == "" {
			return id, "", err
		}
		actualImage, err = engine.run(ctx, "container", "inspect", "--format", format, id)
		return id, actualImage, err
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		id, actualImage, err := inspect(ctx)
		if err != nil {
			t.Errorf("find the test's Docker container: %v", err)
			return
		}
		if actualImage != "" {
			// Docker removes the container and its anonymous volumes by ID.
			if _, err := engine.run(ctx, "rm", "-fv", id); err != nil {
				t.Errorf("remove the test's Docker container %s: %v", id, err)
			}
		}
	})

	query := url.Values{"container": {name}, "cleanup": {"false"}, "env": {owner}}
	return "docker-image://" + engine.ref + "?" + query.Encode(), func() {
		t.Helper()
		_, actualImage, err := inspect(ctx)
		require.NoError(t, err, "inspect the test's Docker container")
		require.Equal(t, engine.id, actualImage, "the test must start its Docker container with image %s", engine.ref)
	}
}
