package schema

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	"github.com/dagger/dagger/engine/snapshots/testutil"
)

// A module source holds the .env lines its arguments' defaults come from
// (LoadUserDefaults): the module's own .env, and its caller's lines under
// the module's name. Any of them can be a secret, such as a plaintext
// default for a Secret argument, and the engine can't tell which when it
// reads them. So neither the bundle the engine sends the remote cache
// service of a module it loaded, nor the cache it saves on its own disk,
// holds the value of a line.
func TestModuleSourceDotEnvValueIsNotSaved(t *testing.T) {
	t.Parallel()
	const plaintext = "ghp_dotEnvPlaintextTheEngineMustNotSave"
	dbPath := filepath.Join(t.TempDir(), "cache.db")
	e := newTransferTestEngineAt(t, transferTestSalt(t), dbPath)
	ctx := e.session(t, "first")

	src := moduleSourceWithCallerDotEnv(t, e, ctx,
		moduleIdentityTestSource(t, e, ctx, "mymod"),
		"MYMOD_TOKEN="+plaintext+"\nUNRELATED=1\n")
	mod := moduleIdentityTestLoad(t, e, ctx, src)

	// What an engine sends the remote cache service of the module: the
	// bundle WithExportedValues hands the remote cache's export.
	bundle := e.export(t, ctx, mod)
	var sentSource bool
	for _, value := range bundle.Rows {
		if value.Record.Envelope.TypeName != "ModuleSource" {
			continue
		}
		sentSource = true
		assert.NotContains(t, string(value.Record.Envelope.ObjectJSON), plaintext,
			"the module source sent to the remote cache service holds no .env value")
	}
	require.True(t, sentSource, "the module's source is sent with it")
	sent, err := json.Marshal(bundle)
	require.NoError(t, err)
	assert.NotContains(t, string(sent), plaintext, "nothing sent to the remote cache service holds a .env value")

	// What the engine saves on its own disk as it stops.
	require.NoError(t, e.cache.ReleaseSession(e.base, "first-session"))
	require.NoError(t, e.cache.WaitSessionRelease(e.base, "first-session"))
	require.NoError(t, e.cache.Close(e.base))
	saved := savedCacheBytes(t, filepath.Dir(dbPath))
	require.Contains(t, saved, `"ModuleSource"`, "the module's source is saved with it")
	assert.NotContains(t, saved, plaintext, "nothing the engine saves holds a .env value")
}

// A module loaded on one engine from a source with .env lines is sent to
// another engine of the same organization. There, a session whose caller's
// .env holds the same lines loads nothing again, and one whose lines differ
// loads its own module: the source is shared by its lines' handle, which
// sessions with the same lines derive alike under the organization's salt.
func TestModuleWithDotEnvLinesIsSharedOnlyWithTheSameLines(t *testing.T) {
	t.Parallel()
	salt := transferTestSalt(t)
	a := newTransferTestEngine(t, salt)
	b := newTransferTestEngine(t, salt)
	load := func(e *transferTestEngine, ctx context.Context, envFile string) dagql.ObjectResult[*core.Module] {
		t.Helper()
		return moduleIdentityTestLoad(t, e, ctx, moduleSourceWithCallerDotEnv(t, e, ctx, moduleIdentityTestSource(t, e, ctx, "mymod"), envFile))
	}

	a1 := a.session(t, "a1")
	first := load(a, a1, "MYMOD_GREETING=hello\n")
	require.False(t, first.HitCache(), "the first load runs")
	require.True(t, load(a, a.session(t, "a2"), "MYMOD_GREETING=hello\n").HitCache(),
		"a second session on the same engine with the same lines loads nothing again")

	_, err := b.cache.MergeValues(b.session(t, "b0"), dagql.CloudCacheID, protocoltest.Download(a.export(t, a1, first)))
	require.NoError(t, err)
	same := load(b, b.session(t, "b1"), "MYMOD_GREETING=hello\n")
	require.True(t, same.HitCache(), "a session with the same lines on the other engine loads nothing again")
	other := load(b, b.session(t, "b2"), "MYMOD_GREETING=bonjour\n")
	require.False(t, other.HitCache(), "a session with other lines loads its own module")
}

// A module with .env lines that the engine saved as it stopped is loaded
// again after a restart by a session with the same lines, and its defaults
// are those lines: the session that reads them binds them to the handle the
// restored source holds. Module.userDefaults reads them as a function's
// default does (ModuleFunction.UserDefaults). A module that another engine
// sent is decoded as a restored one is.
func TestModuleUserDefaultsResolveAfterRestart(t *testing.T) {
	t.Parallel()
	salt := transferTestSalt(t)
	dbPath := filepath.Join(t.TempDir(), "cache.db")
	store := testutil.NewStore(t)
	load := func(e *transferTestEngine, ctx context.Context) dagql.ObjectResult[*core.Module] {
		t.Helper()
		return moduleIdentityTestLoad(t, e, ctx, moduleSourceWithCallerDotEnv(t, e, ctx, moduleIdentityTestSource(t, e, ctx, "mymod"), "MYMOD_GREETING=hello\n"))
	}

	before := newTransferTestEngineOn(t, salt, dbPath, store)
	load(before, before.session(t, "first"))
	require.NoError(t, before.cache.ReleaseSession(before.base, "first-session"))
	require.NoError(t, before.cache.WaitSessionRelease(before.base, "first-session"))
	require.NoError(t, before.cache.Close(before.base))
	store.Reload(t)

	after := newTransferTestEngineOn(t, salt, dbPath, store)
	later := after.session(t, "later")
	mod := load(after, later)
	require.True(t, mod.HitCache(), "the module the engine saved is loaded again")
	var greeting dagql.String
	require.NoError(t, after.dag.Select(later, mod, &greeting,
		dagql.Selector{Field: "userDefaults"},
		dagql.Selector{Field: "get", Args: []dagql.NamedInput{{Name: "name", Value: dagql.NewString("GREETING")}}}))
	require.Equal(t, "hello", greeting.String(), "the default is read from the session's lines")
}

// moduleSourceWithCallerDotEnv is src as LoadUserDefaults leaves it for a
// caller whose .env holds envFile: with the caller's lines under the
// module's name, and those they name, as its user defaults. It is attached
// as a result of its own, keyed by src and its defaults' handle and with
// its content identity, as withLegacyCallerEnvDefaults attaches a source
// that took on a caller's lines.
func moduleSourceWithCallerDotEnv(t *testing.T, e *transferTestEngine, ctx context.Context, src dagql.ObjectResult[*core.ModuleSource], envFile string) dagql.ObjectResult[*core.ModuleSource] {
	t.Helper()
	outer, err := core.NewEnvFile(true).WithContents(envFile)
	require.NoError(t, err)
	forName, err := outer.Namespace(ctx, src.Self().ModuleName)
	require.NoError(t, err)
	withDefaults := src.Self().Clone()
	require.NoError(t, withDefaults.SetUserDefaults(ctx, core.NewEnvFile(true).WithEnvFiles(forName).WithoutUnreferencedContext()))
	require.NotNil(t, withDefaults.UserDefaults.Self(), "the source holds the caller's line for the module")

	srcDigest, err := src.RecipeDigest(ctx)
	require.NoError(t, err)
	inst, err := dagql.NewObjectResultForCall(withDefaults, e.dag, &dagql.ResultCall{
		Kind:        dagql.ResultCallKindSynthetic,
		SyntheticOp: "test_caller_dot_env",
		Type:        dagql.NewResultCallType(withDefaults.Type()),
		Args: []*dagql.ResultCallArg{
			{Name: "source", Value: &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindString, StringValue: srcDigest.String()}},
			{Name: "userDefaults", Value: &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindString, StringValue: string(withDefaults.UserDefaults.Self().Handle)}},
		},
	})
	require.NoError(t, err)
	identity, ok, err := withDefaults.ContentIdentity(ctx, new(dagql.HeldDigests))
	require.NoError(t, err)
	require.True(t, ok)
	inst, err = inst.WithContentDigest(ctx, identity)
	require.NoError(t, err)
	md, err := engine.ClientMetadataFromContext(ctx)
	require.NoError(t, err)
	attached, err := e.cache.AttachResult(ctx, md.SessionID, e.dag, inst)
	require.NoError(t, err)
	typed, ok := attached.(dagql.ObjectResult[*core.ModuleSource])
	require.True(t, ok, "attached %T", attached)
	return typed
}

// savedCacheBytes is every file the cache saved in dir, its database and
// the database's journals, as one string.
func savedCacheBytes(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var saved strings.Builder
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		require.NoError(t, err)
		saved.Write(data)
	}
	return saved.String()
}
