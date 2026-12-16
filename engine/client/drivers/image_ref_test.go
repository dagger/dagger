package drivers

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine"
)

func TestDefaultImageRef(t *testing.T) {
	orig := engine.Tag
	t.Cleanup(func() { engine.Tag = orig })

	engine.Tag = "v1.2.3"
	// --engine=image:// or --engine=image+kubectl://?namespace=ci
	require.Equal(t, "registry.dagger.io/engine:v1.2.3", defaultImageRef(""))
	// a given ref is left alone, tag or not
	require.Equal(t, "my-mirror.io/dagger-engine", defaultImageRef("my-mirror.io/dagger-engine"))
	require.Equal(t, "registry.dagger.io/engine", defaultImageRef("registry.dagger.io/engine"))
	require.Equal(t, "registry.dagger.io/engine:v0.21.7", defaultImageRef("registry.dagger.io/engine:v0.21.7"))
	require.Equal(t, "example.com/engine@sha256:abc", defaultImageRef("example.com/engine@sha256:abc"))

	id, err := resolveImageID(defaultImageRef(""))
	require.NoError(t, err)
	require.Equal(t, "v1.2.3", id)

	// with GPU support, the -gpu variant, as when no engine is selected
	t.Setenv(EnvGPUSupport, "1")
	require.Equal(t, "registry.dagger.io/engine:v1.2.3-gpu", defaultImageRef(""))
	require.Equal(t, "my-mirror.io/dagger-engine", defaultImageRef("my-mirror.io/dagger-engine"))
	t.Setenv(EnvGPUSupport, "")

	// naive dev builds have no tag
	engine.Tag = ""
	require.Equal(t, "registry.dagger.io/engine", defaultImageRef(""))

	id, err = resolveImageID(defaultImageRef(""))
	require.NoError(t, err)
	require.Equal(t, "latest", id)
}
