package schema

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	bkcache "github.com/dagger/dagger/engine/snapshots"
)

// returnedIDSecretName is the name every session of this test gives its
// secret. The handle of a setSecret derives from the name and the scope of the
// calling module, not from the plaintext or the client, so a main client's
// sessions all hold one handle for it.
const returnedIDSecretName = "returned-id-secret"

// returnedIDSecretEngine is an engine with Query.secretHead, a Directory
// whose call reads its secret argument's plaintext and returns one entry named
// by it, so that a served value says which plaintext made it. It stands for a
// cached call that reads a secret, as a Git checkout made with a token does.
// It records the plaintext each of its runs read.
type returnedIDSecretEngine struct {
	*transferTestEngine
	mu   sync.Mutex
	read []string
}

func newReturnedIDSecretEngine(t *testing.T) *returnedIDSecretEngine {
	t.Helper()
	e := &returnedIDSecretEngine{transferTestEngine: newTransferTestEngine(t, transferTestSalt(t))}
	dagql.Fields[*core.Query]{
		dagql.Func("secretHead", func(ctx context.Context, _ *core.Query, args returnedIDSecretHeadArgs) (*core.Directory, error) {
			secret, err := args.Secret.Load(ctx, e.dag)
			if err != nil {
				return nil, err
			}
			plaintext, err := secret.Self().Plaintext(ctx)
			if err != nil {
				return nil, err
			}
			e.mu.Lock()
			e.read = append(e.read, string(plaintext))
			e.mu.Unlock()
			ref, _ := e.store.Build(t, nil, string(plaintext), "made with the plaintext in its name\n")
			dir := &core.Directory{Platform: core.Platform{OS: "linux", Architecture: "amd64"}, Dir: new(core.LazyAccessor[string, *core.Directory]), Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory])}
			dir.SetPath("/")
			dir.SetSnapshot(ref)
			return dir, nil
		}),
	}.Install(e.dag)
	return e
}

type returnedIDSecretHeadArgs struct {
	Secret core.SecretID
}

// session is a new session of the engine whose context holds the engine's
// server, as the context of a client's call does.
func (e *returnedIDSecretEngine) session(t *testing.T, name string) context.Context {
	t.Helper()
	return dagql.ContextWithServer(e.transferTestEngine.session(t, name), e.dag)
}

// plaintexts is the plaintext each run of secretHead read, in order.
func (e *returnedIDSecretEngine) plaintexts() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.read...)
}

// setSecret is the real setSecret field, selected in the session of ctx.
func (e *returnedIDSecretEngine) setSecret(t *testing.T, ctx context.Context, plaintext string) dagql.ObjectResult[*core.Secret] {
	t.Helper()
	var secret dagql.ObjectResult[*core.Secret]
	require.NoError(t, e.dag.Select(ctx, e.dag.Root(), &secret, dagql.Selector{Field: "setSecret", Args: []dagql.NamedInput{
		{Name: "name", Value: dagql.NewString(returnedIDSecretName)},
		{Name: "plaintext", Value: dagql.NewString(plaintext)},
	}}))
	return secret
}

// secretHead is secretHead(secret:) selected in the session of ctx.
func (e *returnedIDSecretEngine) secretHead(t *testing.T, ctx context.Context, secret dagql.ObjectResult[*core.Secret]) dagql.ObjectResult[*core.Directory] {
	t.Helper()
	secretID, err := secret.ID()
	require.NoError(t, err)
	var head dagql.ObjectResult[*core.Directory]
	require.NoError(t, e.dag.Select(ctx, e.dag.Root(), &head, dagql.Selector{Field: "secretHead", Args: []dagql.NamedInput{
		{Name: "secret", Value: dagql.NewID[*core.Secret](secretID)},
	}}))
	return head
}

// secretHeadRecipeID is the recipe-form ID a module function can write
// without any call to the API: secretHead over a setSecret frame, as the
// engine records it for a secret set with setSecret, whose plaintext is masked
// as "***".
func secretHeadRecipeID(t *testing.T) string {
	t.Helper()
	setSecret := call.New().Append((&core.Secret{}).Type(), "setSecret", call.WithArgs(
		call.NewArgument("name", call.NewLiteralString(returnedIDSecretName), false),
		call.NewArgument("plaintext", call.NewLiteralString("***"), true),
	))
	recipe := call.New().Append((&core.Directory{}).Type(), "secretHead", call.WithArgs(
		call.NewArgument("secret", call.NewLiteralID(setSecret), false),
	))
	encoded, err := recipe.Encode()
	require.NoError(t, err)
	return encoded
}

// An ID a module function returns loads only as a handle to an existing result
// (CoreModObject.ConvertFromSDKResult). A recipe-form ID that holds a setSecret
// call is refused, so loading it neither binds the secret's handle to the
// session of the call nor runs secretHead.
//
// A session is served a cached result that depends on a secret only if it has
// bound the secret's handle (internal-docs/session_resources.md).
//
// Session a1 sets the secret and makes a cached result with it. Session b1
// never binds the handle. The test calls ConvertFromSDKResult in b1 as
// ModuleFunction.Call does for a caller that is a main client, which has no
// current module.
func TestReturnedIDWithSetSecretLoadsOnlyAsHandle(t *testing.T) {
	t.Parallel()
	e := newReturnedIDSecretEngine(t)
	obj := &CoreModObject{name: "Directory"}

	a1 := e.session(t, "a1")
	secret := e.setSecret(t, a1, "real-a")
	head := e.secretHead(t, a1, secret)
	handle := secret.Self().Handle
	require.NotEmpty(t, handle)
	require.Equal(t, []string{"real-a"}, e.plaintexts(), "a1's call read the plaintext its session set")

	b1 := e.session(t, "b1")
	boundInB1 := func() (string, bool) {
		bound, err := e.cache.ResolveSessionResource(b1, "b1-session", "b1-client", handle)
		if err != nil {
			return "", false
		}
		concrete, ok := bound.(*core.Secret)
		if !ok {
			return fmt.Sprintf("a %T", bound), true
		}
		return string(concrete.PlaintextVal), true
	}

	t.Run("a handle to a result the session has not bound is refused", func(t *testing.T) {
		id, err := head.ID()
		require.NoError(t, err)
		require.True(t, id.IsHandle())
		encoded, err := id.Encode()
		require.NoError(t, err)

		_, err = obj.ConvertFromSDKResult(b1, encoded)
		require.ErrorContains(t, err, "has not bound the session resources")
		_, ok := boundInB1()
		require.False(t, ok, "the refusal bound nothing to b1")
		require.Equal(t, []string{"real-a"}, e.plaintexts(), "nothing ran for b1")
	})

	t.Run("a session that holds the handle is served the result", func(t *testing.T) {
		b2 := e.session(t, "b2")
		own := e.setSecret(t, b2, "real-b")
		require.Equal(t, handle, own.Self().Handle, "the sessions of a main client hold one handle for a name")

		got := e.secretHead(t, b2, own)
		require.Equal(t, []string{"real-a"}, e.plaintexts(), "b2 is served a1's result, and secretHead does not run again")
		require.Equal(t, []string{"real-a"}, demandedDirectoryEntries(t, b2, got))
	})

	t.Run("a recipe that holds the setSecret call is refused", func(t *testing.T) {
		_, err := obj.ConvertFromSDKResult(b1, secretHeadRecipeID(t))

		require.ErrorContains(t, err, "expected attached result ID")
		assert.Equal(t, []string{"real-a"}, e.plaintexts(), "secretHead did not run for b1")
		if plaintext, ok := boundInB1(); ok {
			assert.Failf(t, "the load bound the handle to b1", "b1's session holds the handle, bound to the plaintext %q", plaintext)
		}
	})
}
