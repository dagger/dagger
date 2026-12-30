package core

import (
	"runtime"
	"testing"
	"time"
	"weak"

	"github.com/stretchr/testify/require"
)

// Each call of a module's function asks for the module's static implementation
// digest, which is made of its source once, and kept no longer than the module.
func TestAModulesStaticImplementationDigestIsKeptWithIt(t *testing.T) {
	// not parallel, since it counts allocations
	r := newRebindFixture(t)
	installed := map[string]bool{}
	mod := r.moduleOf("holder", "one", installed)
	first, err := mod.Self().StaticImplementationDigest(r.ctx)
	require.NoError(t, err)
	require.Zero(t, testing.AllocsPerRun(100, func() {
		again, err := mod.Self().StaticImplementationDigest(r.ctx)
		if err != nil || again != first {
			t.Errorf("the module's digest is %q, and was %q: %v", again, first, err)
		}
	}), "the source is not read again")

	// Another module has a digest of its own, a copy of the first included.
	changed, err := r.moduleOf("holder", "two", installed).Self().StaticImplementationDigest(r.ctx)
	require.NoError(t, err)
	require.NotEqual(t, first, changed)
	renamed := mod.Self().Clone()
	renamed.NameField = "renamed"
	ofRenamed, err := renamed.StaticImplementationDigest(r.ctx)
	require.NoError(t, err)
	require.NotEqual(t, first, ofRenamed)

	key := weak.Make(renamed)
	_, kept := staticImplementations.Load(key)
	require.True(t, kept)
	runtime.KeepAlive(renamed)
	renamed = nil
	require.Eventually(t, func() bool {
		runtime.GC()
		_, kept := staticImplementations.Load(key)
		return !kept
	}, 30*time.Second, 10*time.Millisecond, "the digest goes with its module")
}

// No call of a module that is being debugged is answered from the cache, so it
// has another static implementation digest each time.
func TestAModuleBeingDebuggedHasNoKeptStaticImplementationDigest(t *testing.T) {
	t.Parallel()
	r := newRebindFixture(t)
	mod := r.moduleOf("holder", "one", map[string]bool{})
	mod.Self().Source.Value.Self().SDK = &SDKConfig{Source: "go", Debug: true}
	first, err := mod.Self().StaticImplementationDigest(r.ctx)
	require.NoError(t, err)
	second, err := mod.Self().StaticImplementationDigest(r.ctx)
	require.NoError(t, err)
	require.NotEqual(t, first, second)
}
