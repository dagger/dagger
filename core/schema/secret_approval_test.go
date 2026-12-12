package schema

import (
	"context"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// approvedSecretServer approves reads of the owner's secrets whose URIs are in
// approved, as Server.AuthorizeSecret does once the owner says yes.
type approvedSecretServer struct {
	*llmAuthSchemaServer
	owner    *engine.ClientMetadata
	approved map[string]bool
}

func (s *approvedSecretServer) AuthorizeSecret(_ context.Context, uri string) (*engine.ClientMetadata, error) {
	if s.approved[uri] {
		return s.owner, nil
	}
	return nil, nil
}

// newApprovedSecretSchema serves the core schema to module, a client of the
// owner's session, with the owner's host holding secrets and approving reads
// of the URIs in approved.
func newApprovedSecretSchema(t *testing.T, module *engine.ClientMetadata, secrets map[string]string, approved ...string) (context.Context, *dagql.Server, *approvedSecretServer, *llmAuthSecrets) {
	t.Helper()
	owner := &engine.ClientMetadata{SessionID: module.SessionID, ClientID: "owner"}
	host := &llmAuthSecrets{vars: secrets}
	srv := &approvedSecretServer{
		llmAuthSchemaServer: &llmAuthSchemaServer{
			currentTypeDefsTestServer: &currentTypeDefsTestServer{mainClient: owner},
			parent:                    owner,
			attachables:               map[string]*grpc.ClientConn{owner.ClientID: newLLMAuthAttachable(t, host)},
		},
		owner:    owner,
		approved: map[string]bool{},
	}
	for _, uri := range approved {
		srv.approved[uri] = true
	}
	ctx := engine.ContextWithClientMetadata(t.Context(), module)
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	ctx = dagql.ContextWithCache(ctx, cache)
	root := core.NewRoot(srv)
	ctx = core.ContextWithQuery(ctx, root)
	base, err := NewCoreSchemaBase(ctx, srv)
	require.NoError(t, err)
	dag, err := base.Fork(ctx, root, "")
	require.NoError(t, err)
	srv.dag = dag
	return ctx, dag, srv, host
}

// An approved secret is read from the owner's host once, when it is minted,
// and its handle comes from its value even when the caller passes a cache
// key: a mint that was never approved cannot claim its handle.
func TestApprovedSecretReadsOnce(t *testing.T) {
	module := &engine.ClientMetadata{SessionID: "approved-secret-session", ClientID: "module"}
	const uri = "cmd://gh auth token"
	ctx, dag, srv, host := newApprovedSecretSchema(t, module, map[string]string{uri: "owner-token"}, uri)

	mint := func(uri string) dagql.ObjectResult[*core.Secret] {
		var secret dagql.ObjectResult[*core.Secret]
		require.NoError(t, dag.Select(ctx, dag.Root(), &secret, dagql.Selector{
			Field: "secret",
			Args: []dagql.NamedInput{
				{Name: "uri", Value: dagql.NewString(uri)},
				{Name: "cacheKey", Value: dagql.Opt(dagql.NewString("shared-key"))},
			},
		}))
		return secret
	}
	approved := mint(uri)
	for range 2 {
		var plaintext string
		require.NoError(t, dag.Select(ctx, approved, &plaintext, dagql.Selector{Field: "plaintext"}))
		require.Equal(t, "owner-token", plaintext)
	}
	host.mu.Lock()
	reads := host.reads
	host.mu.Unlock()
	require.Equal(t, 1, reads, "one approval reads the owner's host once")
	require.Equal(t, core.SecretHandleFromPlaintext(srv.SecretSalt(), []byte("owner-token")), approved.Self().Handle)

	unapproved := mint("env://UNAPPROVED")
	require.Equal(t, core.SecretHandleFromCacheKey("shared-key"), unapproved.Self().Handle)
	require.NotEqual(t, approved.Self().Handle, unapproved.Self().Handle,
		"a cache key cannot give an unapproved mint the approved secret's handle")
}

// A DangEval snippet's client (NoSecretPlaintext) is refused Secret.plaintext,
// even for a secret another client of the session reads, but can still pass
// the Secret along: the engine reads its plaintext itself.
func TestSecretPlaintextRefusedToDangEval(t *testing.T) {
	module := &engine.ClientMetadata{SessionID: "dang-eval-secret-session", ClientID: "module"}
	const uri = "env://TOKEN"
	ctx, dag, _, host := newApprovedSecretSchema(t, module, map[string]string{uri: "hunter2"}, uri)
	snippet := *module
	snippet.ClientID = "snippet"
	snippet.NoSecretPlaintext = true
	snippetCtx := engine.ContextWithClientMetadata(ctx, &snippet)

	var secret dagql.ObjectResult[*core.Secret]
	require.NoError(t, dag.Select(snippetCtx, dag.Root(), &secret, dagql.Selector{
		Field: "secret",
		Args:  []dagql.NamedInput{{Name: "uri", Value: dagql.NewString(uri)}},
	}), "a snippet may still mint and hold a Secret")

	// Twice: an uncached field, refused every time, before the client
	// without the flag reads it, and after.
	refused := func() {
		var plaintext string
		err := dag.Select(snippetCtx, secret, &plaintext, dagql.Selector{Field: "plaintext"})
		require.ErrorContains(t, err, "Secret.plaintext is not available to DangEval snippets: pass the Secret itself (e.g. Container.withSecretVariable or withMountedSecret)")
		require.Empty(t, plaintext)
	}
	refused()
	var plaintext string
	require.NoError(t, dag.Select(ctx, secret, &plaintext, dagql.Selector{Field: "plaintext"}),
		"a client without the flag still reads it")
	require.Equal(t, "hunter2", plaintext)
	refused()

	// Passing the Secret along is not refused...
	secretID, err := secret.ID()
	require.NoError(t, err)
	var ctr dagql.ObjectResult[*core.Container]
	require.NoError(t, dag.Select(snippetCtx, dag.Root(), &ctr,
		dagql.Selector{Field: "container", Args: []dagql.NamedInput{
			{Name: "platform", Value: dagql.Opt(core.Platform{OS: "linux", Architecture: "amd64"})},
		}},
		dagql.Selector{Field: "withSecretVariable", Args: []dagql.NamedInput{
			{Name: "name", Value: dagql.NewString("TOKEN")},
			{Name: "secret", Value: dagql.NewID[*core.Secret](secretID)},
		}},
	))
	require.Len(t, ctr.Self().Secrets, 1)
	require.Equal(t, "TOKEN", ctr.Self().Secrets[0].EnvName)
	// ...nor is the engine's own read of its plaintext, under the snippet's
	// client, as an exec with that variable does.
	value, err := secret.Self().Plaintext(snippetCtx)
	require.NoError(t, err)
	require.Equal(t, "hunter2", string(value))

	host.mu.Lock()
	reads := host.reads
	host.mu.Unlock()
	require.Equal(t, 1, reads, "the refusals never read the host")
}
