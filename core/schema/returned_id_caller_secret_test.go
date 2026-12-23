package schema

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
)

// callerSecretURI is the one secret the callers of these tests serve. Each
// caller serves its own value for it, so a value says which caller's client it
// was read through.
const callerSecretURI = "env://RETURNED_ID_CALLER_SECRET"

// callerSession is a new session of the engine whose client serves
// callerSecretURI as plaintext, through a secrets service of its own that
// counts its reads. A real client serves its secrets the same way: the engine
// reads one with SpecificClientAttachableConn and GetSecret (core.Secret). The
// client has no module, as a main client has none.
func (e *returnedIDSecretEngine) callerSession(t *testing.T, name, plaintext string) (context.Context, *llmAuthSecrets) {
	t.Helper()
	ctx := e.session(t, name)
	service := &llmAuthSecrets{vars: map[string]string{callerSecretURI: plaintext}}
	e.srv.attachables[name+"-client"] = newLLMAuthAttachable(t, service)
	return ctx, service
}

// secretReads is how many times the engine read a secret through the service.
func secretReads(s *llmAuthSecrets) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads
}

// secretURIFrame is the call of secret(uri: callerSecretURI) as the engine
// records it, a frame a module can write without any call to the API.
func secretURIFrame() *call.ID {
	return call.New().Append((&core.Secret{}).Type(), "secret", call.WithArgs(
		call.NewArgument("uri", call.NewLiteralString(callerSecretURI), false),
	))
}

// secretHeadOverSecretURIRecipeID is the recipe-form ID of secretHead over
// secret(uri: callerSecretURI), which a module function can write without any
// call to the API.
func secretHeadOverSecretURIRecipeID(t *testing.T) string {
	t.Helper()
	recipe := call.New().Append((&core.Directory{}).Type(), "secretHead", call.WithArgs(
		call.NewArgument("secret", call.NewLiteralID(secretURIFrame()), false),
	))
	encoded, err := recipe.Encode()
	require.NoError(t, err)
	return encoded
}

// secretVariableContainerRecipeID is the recipe-form ID of
// container.withSecretVariable("T", secret(uri: callerSecretURI)).
func secretVariableContainerRecipeID(t *testing.T) string {
	t.Helper()
	containerType := (&core.Container{}).Type()
	recipe := call.New().Append(containerType, "container").Append(containerType, "withSecretVariable", call.WithArgs(
		call.NewArgument("name", call.NewLiteralString("T"), false),
		call.NewArgument("secret", call.NewLiteralID(secretURIFrame()), false),
	))
	encoded, err := recipe.Encode()
	require.NoError(t, err)
	return encoded
}

// An ID a module function returns loads only as a handle to an existing result
// (CoreModObject.ConvertFromSDKResult). A recipe-form ID that holds a
// secret(uri:) call is refused, so loading it reads no secret through the
// client of the call.
//
// Query.secret(uri:) reads a secret through the client of the call
// (core/schema/secret.go), and a module's client has no host to read from
// (Server.AuthorizeSecret). A module function runs in its caller's session,
// and the engine loads the ID it returns in the caller's context.
//
// Each subtest has an engine of its own, so that no result an earlier one made
// is served to a later one. The caller is a main client, as in
// TestReturnedIDWithSetSecretLoadsOnlyAsHandle.
func TestReturnedIDWithSecretURILoadsOnlyAsHandle(t *testing.T) {
	t.Parallel()

	t.Run("a call of the caller itself reads its secret through its own client", func(t *testing.T) {
		e := newReturnedIDSecretEngine(t)
		own, service := e.callerSession(t, "own", "own-plaintext")

		var secret dagql.ObjectResult[*core.Secret]
		require.NoError(t, e.dag.Select(own, e.dag.Root(), &secret, dagql.Selector{Field: "secret", Args: []dagql.NamedInput{
			{Name: "uri", Value: dagql.NewString(callerSecretURI)},
		}}))
		head := e.secretHead(t, own, secret)

		require.Greater(t, secretReads(service), 0, "the engine read the secret through the client that made the call")
		require.Equal(t, []string{"own-plaintext"}, e.plaintexts())
		require.Equal(t, []string{"own-plaintext"}, demandedDirectoryEntries(t, own, head))
	})

	t.Run("a recipe that holds secret(uri:) is refused", func(t *testing.T) {
		e := newReturnedIDSecretEngine(t)
		caller, service := e.callerSession(t, "caller", "caller-plaintext")
		obj := &CoreModObject{name: "Directory"}

		_, err := obj.ConvertFromSDKResult(caller, secretHeadOverSecretURIRecipeID(t))

		require.ErrorContains(t, err, "expected attached result ID")
		assert.Zero(t, secretReads(service), "no secret was read through the client of the call")
		assert.Empty(t, e.plaintexts(), "secretHead did not run")
	})

	t.Run("a container recipe that holds secret(uri:) as a secret variable is refused", func(t *testing.T) {
		e := newReturnedIDSecretEngine(t)
		caller, service := e.callerSession(t, "caller", "caller-plaintext")
		obj := &CoreModObject{name: "Container"}

		_, err := obj.ConvertFromSDKResult(caller, secretVariableContainerRecipeID(t))

		require.ErrorContains(t, err, "expected attached result ID")
		assert.Zero(t, secretReads(service), "no secret was read through the client of the call")
	})
}
