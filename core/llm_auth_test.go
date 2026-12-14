package core

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/internal/buildkit/session/secrets"
)

// llmEndpointTestServer is the minimal Query.Server an LLM.Endpoint()
// resolution needs: session attachables to resolve credential URIs against,
// and one client identity to load config from (so loadLLMRouter's
// main-client/parent-client layering collapses to a single load).
type llmEndpointTestServer struct {
	*mockServer
	md *engine.ClientMetadata
}

func (*llmEndpointTestServer) CurrentModule(context.Context) (dagql.ObjectResult[*Module], error) {
	return dagql.ObjectResult[*Module]{}, ErrNoCurrentModule
}

func (s *llmEndpointTestServer) MainClientCallerMetadata(context.Context) (*engine.ClientMetadata, error) {
	return s.md, nil
}

func (s *llmEndpointTestServer) NonModuleParentClientMetadata(context.Context) (*engine.ClientMetadata, error) {
	return s.md, nil
}

// llmEnv is a mutable stand-in for the client's secret provider, so a test can
// rotate ANTHROPIC_AUTH_TOKEN mid-"session" the way the CLI's llmconfig://
// resolver does when the OAuth access token expires. anthropic is the
// provider config the client sent, mutable until the endpoint is routed.
type llmEnv struct {
	mu   sync.Mutex
	vars map[string]string
	// reads counts secret lookups, i.e. how often the engine actually went
	// back to the client for a value.
	reads map[string]int

	anthropic *engine.LLMProviderConfig
}

func (e *llmEnv) get(uri string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.reads[uri]++
	return e.vars[uri]
}

func (e *llmEnv) set(uri, val string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.vars[uri] = val
}

func (e *llmEnv) readCount(uri string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.reads[uri]
}

// llmEnvSecretsServer serves a client's secrets attachable from an llmEnv,
// one GetSecret RPC per lookup, like the real client's secret provider.
type llmEnvSecretsServer struct {
	secrets.UnimplementedSecretsServer
	resolve func(ctx context.Context, uri string) (string, error)
}

func (s *llmEnvSecretsServer) GetSecret(ctx context.Context, req *secrets.GetSecretRequest) (*secrets.GetSecretResponse, error) {
	v, err := s.resolve(ctx, req.ID)
	if err != nil {
		return nil, err
	}
	return &secrets.GetSecretResponse{Data: []byte(v)}, nil
}

func newLLMEnvAttachable(t *testing.T, resolve func(ctx context.Context, uri string) (string, error)) *grpc.ClientConn {
	t.Helper()
	return newTestAttachableConn(t, func(server *grpc.Server) {
		secrets.RegisterSecretsServer(server, &llmEnvSecretsServer{resolve: resolve})
	})
}

// newLLMEndpointTestCtx wires a context in which (*LLM).Endpoint resolves for
// real: it routes through loadLLMRouter -> the client's LLMConfig -> credential
// URIs resolved over the client's secrets attachable, reading from the
// returned llmEnv.
func newLLMEndpointTestCtx(t *testing.T) (context.Context, *llmEnv) {
	t.Helper()
	return newLLMEndpointTestClientCtx(t, &engine.ClientMetadata{ClientID: "llm-test-client", SessionID: "llm-test-session"})
}

func newLLMEndpointTestClientCtx(t *testing.T, md *engine.ClientMetadata) (context.Context, *llmEnv) {
	t.Helper()

	env := &llmEnv{
		vars: map[string]string{
			"env://ANTHROPIC_AUTH_TOKEN": "token-v1",
		},
		reads: map[string]int{},
		anthropic: &engine.LLMProviderConfig{
			AuthToken:          "env://ANTHROPIC_AUTH_TOKEN",
			AuthTokenExpiresAt: "env://ANTHROPIC_AUTH_TOKEN_EXPIRES_AT",
			Model:              "claude-sonnet-4-5",
		},
	}
	md.LLMConfig = &engine.LLMConfig{Providers: map[string]*engine.LLMProviderConfig{
		"anthropic": env.anthropic,
	}}

	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)

	query := &Query{Server: &llmEndpointTestServer{
		mockServer: &mockServer{
			clientMetadata: md,
			attachables: map[string]*grpc.ClientConn{
				md.ClientID: newLLMEnvAttachable(t, func(_ context.Context, uri string) (string, error) {
					return env.get(uri), nil
				}),
			},
		},
		md: md,
	}}

	ctx := dagql.ContextWithCache(engine.ContextWithClientMetadata(t.Context(), md), cache)
	return ContextWithQuery(ctx, query), env
}

// anthropic401Server is a stand-in provider that rejects everything, recording
// the credential each request carried. A 401 body is all the SDK needs to
// produce a typed API error, and it keeps the tests off the streaming happy
// path — what is under test is which token went out, not what came back.
func anthropic401Server(t *testing.T, onRequest func(auth string)) *httptest.Server {
	t.Helper()
	return anthropicErrorServer(t, http.StatusUnauthorized, onRequest)
}

func anthropicErrorServer(t *testing.T, status int, onRequest func(auth string)) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		onRequest(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		//nolint:errcheck
		w.Write([]byte(`{"type":"error","error":{"type":"authentication_error","message":"OAuth token has expired"}}`))
	}))
	t.Cleanup(ts.Close)
	return ts
}

func llmTestHistory() []*LLMMessage {
	return []*LLMMessage{{
		Role:    LLMMessageRoleUser,
		Content: []*LLMContentBlock{{Kind: LLMContentText, Text: "hi"}},
	}}
}

// Switching models must discard the old endpoint and resolve credentials for
// the newly selected backend, including bare GPT names on a Codex subscription.
func TestLLMWithModelSwitchesProviderCredentials(t *testing.T) {
	for _, openaiProvider := range []LLMProvider{OpenAI, OpenAICodex} {
		for _, anthropicOAuth := range []bool{false, true} {
			name := string(openaiProvider) + "/anthropic-api-key"
			if anthropicOAuth {
				name = string(openaiProvider) + "/anthropic-oauth"
			}
			t.Run(name, func(t *testing.T) {
				ctx, env := newLLMEndpointTestCtx(t)
				md, err := engine.ClientMetadataFromContext(ctx)
				require.NoError(t, err)
				md.LLMConfig.DefaultProvider = "anthropic"
				md.LLMConfig.DefaultModel = "claude-opus-5-5"
				if !anthropicOAuth {
					env.anthropic.AuthToken = ""
					env.anthropic.AuthTokenExpiresAt = ""
					env.anthropic.APIKey = "env://ANTHROPIC_API_KEY"
					env.set("env://ANTHROPIC_API_KEY", "anthropic-key")
				}
				cfg := &engine.LLMProviderConfig{APIKey: "env://OPENAI_API_KEY"}
				env.set("env://OPENAI_API_KEY", "openai-key")
				if openaiProvider == OpenAICodex {
					cfg = &engine.LLMProviderConfig{AuthToken: "env://CODEX_TOKEN"}
					env.set("env://CODEX_TOKEN", "codex-token")
				}
				md.LLMConfig.Providers[string(openaiProvider)] = cfg
				query, err := CurrentQuery(ctx)
				require.NoError(t, err)
				llm, err := query.NewLLM(ctx, "claude-opus-5-5", "anthropic")
				require.NoError(t, err)
				for _, model := range []string{"claude-opus-5-5", "gpt-6-astra", "claude-opus-5-5", "gpt-6-astra"} {
					llm = llm.WithModel(model, "")
					ep, err := llm.Endpoint(ctx)
					require.NoError(t, err)
					if model == "gpt-6-astra" {
						require.Equal(t, openaiProvider, ep.Provider)
						if openaiProvider == OpenAICodex {
							assert.Equal(t, "codex-token", ep.AuthToken)
							assert.Equal(t, "https://chatgpt.com/backend-api", ep.BaseURL)
							assert.Empty(t, ep.Key)
							assert.NotNil(t, ep.AuthTokenSource)
						} else {
							assert.Equal(t, "openai-key", ep.Key)
							assert.Empty(t, ep.AuthToken)
						}
					} else {
						require.Equal(t, Anthropic, ep.Provider)
						if anthropicOAuth {
							assert.Equal(t, "token-v1", ep.AuthToken)
							assert.Empty(t, ep.Key)
						} else {
							assert.Equal(t, "anthropic-key", ep.Key)
							assert.Empty(t, ep.AuthToken)
						}
					}
				}
			})
		}
	}
}

func TestLLMEndpointCredentialOutlivesRoutingScope(t *testing.T) {
	ctx, env := newLLMEndpointTestCtx(t)
	var mu sync.Mutex
	var seen []string
	ts := anthropic401Server(t, func(auth string) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, auth)
	})
	env.anthropic.BaseURL = ts.URL
	md, err := engine.ClientMetadataFromContext(ctx)
	require.NoError(t, err)
	var held atomic.Int64
	var newLease func(engine.ClientLeaseKind, string) *engine.ClientLifecycleLease
	newLease = func(kind engine.ClientLeaseKind, owner string) *engine.ClientLifecycleLease {
		held.Add(1)
		return engine.NewClientLifecycleLease(kind, owner, func() { held.Add(-1) }, func(kind engine.ClientLeaseKind, owner string) (*engine.ClientLifecycleLease, error) {
			return newLease(kind, owner), nil
		})
	}
	withScope := func(owner string) (context.Context, *engine.ClientLifecycleLease) {
		lease := newLease(engine.ClientLeaseRequest, owner)
		t.Cleanup(lease.Release)
		scope, err := engine.NewClientScope(md, lease)
		require.NoError(t, err)
		scoped, err := engine.ContextWithClientScope(ctx, scope)
		require.NoError(t, err)
		return scoped, lease
	}
	routingCtx, routingLease := withScope("routing")
	query, err := CurrentQuery(routingCtx)
	require.NoError(t, err)
	llm, err := query.NewLLM(routingCtx, "claude-sonnet-4-5", "")
	require.NoError(t, err)
	ep, err := llm.Endpoint(routingCtx)
	require.NoError(t, err)
	clk := newTestClock()
	ep.AuthTokenSource.now = clk.Now
	_, err = ep.Client.SendQuery(routingCtx, llmTestHistory(), nil, &LLMCallOpts{})
	require.Error(t, err) // The fixture responds with an authentication error.
	routingLease.Release()
	require.Zero(t, held.Load(), "memoizing an endpoint must not retain the routing client")

	requestCtx, requestLease := withScope("agent-turn")
	for _, token := range []string{"token-v2", "token-v3"} {
		env.set("env://ANTHROPIC_AUTH_TOKEN", token)
		clk.Advance(credentialRefreshTTL + time.Second)
		_, err := ep.Client.SendQuery(requestCtx, llmTestHistory(), nil, &LLMCallOpts{})
		require.Error(t, err)
		require.EqualValues(t, 1, held.Load(), "credential lookup must release its temporary scope")
	}
	mu.Lock()
	require.Equal(t, []string{"Bearer token-v1", "Bearer token-v2", "Bearer token-v3"}, seen)
	mu.Unlock()
	again, err := llm.Endpoint(requestCtx)
	require.NoError(t, err)
	require.Same(t, ep, again, "refresh must preserve the memoized endpoint")
	requestLease.Release()
	require.Zero(t, held.Load())
	ep.AuthTokenSource.Invalidate()
	_, err = ep.AuthTokenSource.Credential(requestCtx)
	require.ErrorContains(t, err, "client scope lease is not held")
}

func TestLLMEndpointCredentialsStayInSession(t *testing.T) {
	for name, invalidate := range map[string]bool{"warm": false, "refresh": true} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var seen []string
			ts := anthropicErrorServer(t, http.StatusBadRequest, func(auth string) {
				mu.Lock()
				defer mu.Unlock()
				seen = append(seen, auth)
			})
			newSession := func(id string) context.Context {
				md := &engine.ClientMetadata{ClientID: "client-" + id, SessionID: id}
				ctx, env := newLLMEndpointTestClientCtx(t, md)
				env.anthropic.BaseURL = ts.URL
				env.set("env://ANTHROPIC_AUTH_TOKEN", "token-"+id)
				var newLease func(engine.ClientLeaseKind, string) *engine.ClientLifecycleLease
				newLease = func(kind engine.ClientLeaseKind, owner string) *engine.ClientLifecycleLease {
					return engine.NewClientLifecycleLease(kind, owner, func() {}, func(kind engine.ClientLeaseKind, owner string) (*engine.ClientLifecycleLease, error) {
						return newLease(kind, owner), nil
					})
				}
				lease := newLease(engine.ClientLeaseRequest, id)
				t.Cleanup(lease.Release)
				scope, err := engine.NewClientScope(md, lease)
				require.NoError(t, err)
				ctx, err = engine.ContextWithClientScope(ctx, scope)
				require.NoError(t, err)
				return ctx
			}
			ctxA, ctxB := newSession("a"), newSession("b")
			query, err := CurrentQuery(ctxA)
			require.NoError(t, err)
			llm, err := query.NewLLM(ctxA, "claude-sonnet-4-5", "")
			require.NoError(t, err)
			send := func(ctx context.Context, llm *LLM) *LLMEndpoint {
				ep, err := llm.Endpoint(ctx)
				require.NoError(t, err)
				_, err = ep.Client.SendQuery(ctx, llmTestHistory(), nil, &LLMCallOpts{})
				require.ErrorContains(t, err, "400 Bad Request", "the request must reach the provider")
				return ep
			}
			epA := send(ctxA, llm)
			// A restored/cached value and its clones may still carry A's endpoint.
			clone := llm.WithPrompt("continued")
			cloneA := llm.Clone()
			if invalidate {
				epA.AuthTokenSource.Invalidate()
			}
			epB := send(ctxB, llm)
			require.NotSame(t, epA, epB)
			require.Same(t, epB, send(ctxB, llm), "same-session requests keep their endpoint")
			send(ctxB, clone)
			require.Same(t, epA, send(ctxA, cloneA), "rerouting the original must not change its clone")
			epB.AuthTokenSource.Invalidate()
			send(ctxB, llm)
			send(ctxA, llm)
			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, []string{
				"Bearer token-a", "Bearer token-b", "Bearer token-b",
				"Bearer token-b", "Bearer token-a", "Bearer token-b", "Bearer token-a",
			}, seen)
		})
	}
}

// TestLLMEndpointResolvesCredentialPerRequest is the core of the fix. The
// endpoint stays memoized — re-routing costs a full config load, ~21 variables
// at two client round-trips each — but the credential is no longer part of
// what gets memoized: the endpoint's transport asks its source per request, so
// a token the client rotated mid-session reaches the provider without anything
// rebuilding the endpoint or the SDK client.
func TestLLMEndpointResolvesCredentialPerRequest(t *testing.T) {
	ctx, env := newLLMEndpointTestCtx(t)
	query, err := CurrentQuery(ctx)
	require.NoError(t, err)

	var mu sync.Mutex
	var seen []string
	ts := anthropic401Server(t, func(auth string) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, auth)
	})
	env.anthropic.BaseURL = ts.URL

	llm, err := query.NewLLM(ctx, "claude-sonnet-4-5", "")
	require.NoError(t, err)

	ep, err := llm.Endpoint(ctx)
	require.NoError(t, err)
	require.Equal(t, Anthropic, ep.Provider)
	require.True(t, ep.IsOAuth)
	require.NotNil(t, ep.AuthTokenSource)
	assert.Equal(t, "token-v1", ep.AuthToken, "the snapshot observed at routing time")

	clk := newTestClock()
	ep.AuthTokenSource.now = clk.Now

	_, err = ep.Client.SendQuery(ctx, llmTestHistory(), nil, &LLMCallOpts{})
	require.Error(t, err)

	// The client refreshes the expired access token behind its llmconfig://
	// resolver (internal/cmd/dagger/llmconfig).
	env.set("env://ANTHROPIC_AUTH_TOKEN", "token-v2")
	clk.Advance(credentialRefreshTTL + time.Second)

	_, err = ep.Client.SendQuery(ctx, llmTestHistory(), nil, &LLMCallOpts{})
	require.Error(t, err)

	mu.Lock()
	require.Equal(t, []string{"Bearer token-v1", "Bearer token-v2"}, seen)
	mu.Unlock()

	// The memo is intact — that is deliberate, and no longer costs freshness.
	again, err := llm.Endpoint(ctx)
	require.NoError(t, err)
	assert.Same(t, ep, again)
	assert.Equal(t, "token-v1", again.AuthToken,
		"the routing-time snapshot is unchanged; only the transport is live")

	// Clone() copies the endpoint pointer, and every LLM transition —
	// withPrompt, withResponse, withToolResult, step, loop, fork — goes
	// through it, so the whole conversation shares the one live source.
	t.Run("clones share the live credential", func(t *testing.T) {
		next := llm.WithPrompt("hello").
			WithResponse([]*LLMContentBlock{{Kind: LLMContentText, Text: "hi"}}, LLMTokenUsage{}).
			WithToolResult("call_1", "ok", false).
			Clone()
		epNext, err := next.Endpoint(ctx)
		require.NoError(t, err)
		assert.Same(t, ep, epNext)

		env.set("env://ANTHROPIC_AUTH_TOKEN", "token-v3")
		clk.Advance(credentialRefreshTTL + time.Second)
		_, err = epNext.Client.SendQuery(ctx, llmTestHistory(), nil, &LLMCallOpts{})
		require.Error(t, err)

		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, "Bearer token-v3", seen[len(seen)-1])
	})

	// withModel/withReasoningEffort still drop the memo (the route itself
	// changes), and re-derive against the current environment.
	t.Run("withModel re-routes", func(t *testing.T) {
		ep, err := llm.WithModel("claude-sonnet-4-5", "").Endpoint(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-v3", ep.AuthToken)
	})
}

// TestLLMEndpointHonorsReportedExpiry runs the *_EXPIRES_AT contract
// end-to-end: the client exports the token's true expiry beside it, and the
// engine holds the credential until one margin before that instant — far past
// the blind 30s TTL, which is all it can do when the expiry is unknown.
func TestLLMEndpointHonorsReportedExpiry(t *testing.T) {
	ctx, env := newLLMEndpointTestCtx(t)
	query, err := CurrentQuery(ctx)
	require.NoError(t, err)

	var mu sync.Mutex
	var seen []string
	// A 401 intentionally bypasses the expiry horizon; use a non-auth error
	// to isolate the normal time-based refresh behavior.
	ts := anthropicErrorServer(t, http.StatusBadRequest, func(auth string) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, auth)
	})
	env.anthropic.BaseURL = ts.URL

	// The login has three minutes left on it: short of credentialMaxTTL, so
	// the reported expiry is what governs the horizon here.
	clk := newTestClock()
	const lifetime = 3 * time.Minute
	env.set("env://ANTHROPIC_AUTH_TOKEN_EXPIRES_AT",
		clk.Now().Add(lifetime).Format(time.RFC3339))

	llm, err := query.NewLLM(ctx, "claude-sonnet-4-5", "")
	require.NoError(t, err)
	ep, err := llm.Endpoint(ctx)
	require.NoError(t, err)
	ep.AuthTokenSource.now = clk.Now

	send := func() {
		_, err := ep.Client.SendQuery(ctx, llmTestHistory(), nil, &LLMCallOpts{})
		require.Error(t, err)
	}
	send()

	// A rotation nobody announced stays invisible until the cached credential
	// reaches its horizon, which is a whole margin before the expiry and many
	// TTLs after the resolution.
	env.set("env://ANTHROPIC_AUTH_TOKEN", "token-v2")
	clk.Advance(lifetime - credentialExpiryMargin - time.Second)
	send()
	clk.Advance(2 * time.Second)
	send()

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{
		"Bearer token-v1",
		"Bearer token-v1",
		"Bearer token-v2",
	}, seen)

	reads := env.readCount("env://ANTHROPIC_AUTH_TOKEN_EXPIRES_AT")
	assert.Positive(t, reads, "the expiry must be read alongside the token")
}

// TestLLMAuthFailureRetriesOnceWithFreshToken covers 401 recovery: the token
// died mid-conversation, the client already has its replacement, and the turn
// should survive. Exactly one retry — a login that is genuinely revoked must
// fail fast with something the user can act on, not spin the backoff for two
// minutes and then report "401 authentication_error".
func TestLLMAuthFailureRetriesOnceWithFreshToken(t *testing.T) {
	ctx, env := newLLMEndpointTestCtx(t)
	query, err := CurrentQuery(ctx)
	require.NoError(t, err)

	var mu sync.Mutex
	var seen []string
	ts := anthropic401Server(t, func(auth string) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, auth)
		// The CLI refreshed in the background; the engine is still holding
		// the token it cached before that happened.
		env.set("env://ANTHROPIC_AUTH_TOKEN", "token-v2")
	})
	env.anthropic.BaseURL = ts.URL

	llm, err := query.NewLLM(ctx, "claude-sonnet-4-5", "")
	require.NoError(t, err)

	_, err = llm.sendQueryWithRetry(ctx, nil, llmTestHistory(), nil, "", 0)
	require.Error(t, err)
	assert.ErrorContains(t, err, "/setup",
		"an expired subscription login must say what to do about it")
	assert.ErrorContains(t, err, string(Anthropic))

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"Bearer token-v1", "Bearer token-v2"}, seen,
		"the retry must carry the re-resolved token, and there must be only one")
}

// TestLLMAuthFailureWithoutSourceIsPermanent: with no credential source there
// is nothing to re-resolve, so a 401 fails immediately — an API-key setup and
// CI behave exactly as before.
func TestLLMAuthFailureWithoutSourceIsPermanent(t *testing.T) {
	var mu sync.Mutex
	var requests int
	ts := anthropic401Server(t, func(string) {
		mu.Lock()
		defer mu.Unlock()
		requests++
	})

	ctx, env := newLLMEndpointTestCtx(t)
	env.anthropic.AuthToken = ""
	env.anthropic.AuthTokenExpiresAt = ""
	env.anthropic.APIKey = "env://ANTHROPIC_API_KEY"
	env.anthropic.BaseURL = ts.URL
	env.set("env://ANTHROPIC_API_KEY", "sk-plain")
	query, err := CurrentQuery(ctx)
	require.NoError(t, err)
	llm, err := query.NewLLM(ctx, "claude-sonnet-4-5", "anthropic")
	require.NoError(t, err)
	_, err = llm.sendQueryWithRetry(ctx, nil, llmTestHistory(), nil, "", 0)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "/setup",
		"an API key is the user's own env var; don't send them to the OAuth flow")

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 1, requests)
}

// TestAnthropicClientWithoutSourceKeepsBakedToken is the invariant behind the
// whole design: an SDK client captures its credential at construction, so an
// endpoint without a source sends the token it was routed with forever, no
// matter what is assigned to LLMEndpoint.AuthToken afterwards.
func TestAnthropicClientWithoutSourceKeepsBakedToken(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	ts := anthropic401Server(t, func(auth string) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, auth)
	})

	endpoint := &LLMEndpoint{
		Model:     "claude-sonnet-4-5",
		BaseURL:   ts.URL,
		Provider:  Anthropic,
		AuthToken: "token-v1",
		IsOAuth:   true,
	}
	client := newAnthropicClient(endpoint)

	_, err := client.SendQuery(t.Context(), llmTestHistory(), nil, &LLMCallOpts{})
	require.Error(t, err)
	assert.True(t, isAuthFailure(err), "a 401 must be recognizable as such: %v", err)
	assert.False(t, client.IsRetryable(err),
		"resending is only worth it once the credential has been re-resolved")

	endpoint.AuthToken = "token-v2"
	_, err = client.SendQuery(t.Context(), llmTestHistory(), nil, &LLMCallOpts{})
	require.Error(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, seen, 2)
	assert.Equal(t, "Bearer token-v1", seen[0])
	assert.Equal(t, "Bearer token-v1", seen[1],
		"the bearer token is captured at client construction, not read per request")
}

// TestCodexClientRotatesAccountIDWithToken is the Codex (ChatGPT subscription)
// twin. Codex needs more than the header swapped: the required
// chatgpt-account-id header is derived from the token's own JWT claims, so it
// has to be recomputed whenever the token rotates.
func TestCodexClientRotatesAccountIDWithToken(t *testing.T) {
	type request struct{ auth, account string }
	var mu sync.Mutex
	var seen []request
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, request{
			auth:    r.Header.Get("Authorization"),
			account: r.Header.Get("chatgpt-account-id"),
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		//nolint:errcheck
		w.Write([]byte(`{"detail":"Your authentication token has expired."}`))
	}))
	t.Cleanup(ts.Close)

	tokenV1 := codexTestToken(t, "acct-old")
	tokenV2 := codexTestToken(t, "acct-new")

	var current atomic.Pointer[string]
	current.Store(&tokenV1)
	clk := newTestClock()
	endpoint := &LLMEndpoint{
		Model:     "gpt-5.5",
		BaseURL:   ts.URL,
		Provider:  OpenAICodex,
		AuthToken: tokenV1,
		IsOAuth:   true,
		AuthTokenSource: newTestCredentialSource(clk, func(context.Context) (Credential, error) {
			return Credential{Token: *current.Load()}, nil
		}),
	}
	client := newOpenAICodexClient(endpoint)

	_, err := client.SendQuery(t.Context(), llmTestHistory(), nil, &LLMCallOpts{})
	require.Error(t, err)
	assert.True(t, isAuthFailure(err),
		"the Codex error wrapper must keep the status classifiable: %v", err)

	current.Store(&tokenV2)
	clk.Advance(credentialRefreshTTL + time.Second)
	_, err = client.SendQuery(t.Context(), llmTestHistory(), nil, &LLMCallOpts{})
	require.Error(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, seen, 2)
	assert.Equal(t, "Bearer "+tokenV1, seen[0].auth)
	assert.Equal(t, "acct-old", seen[0].account)
	assert.Equal(t, "Bearer "+tokenV2, seen[1].auth)
	assert.Equal(t, "acct-new", seen[1].account,
		"the account id is derived from the token, so it must rotate with it")
}

// TestLLMCredentialResolvesAgainstLoadingClient guards the property that lets
// a nested `dagger agent` use the session's LLM auth without ever holding
// credentials: the reload runs against the client whose configuration supplied
// the token, whoever happens to be making the request.
func TestLLMCredentialResolvesAgainstLoadingClient(t *testing.T) {
	attachables := map[string]*grpc.ClientConn{}
	for _, id := range []string{"host", "nested-agent"} {
		attachables[id] = newLLMEnvAttachable(t, func(_ context.Context, uri string) (string, error) {
			if uri == "env://ANTHROPIC_AUTH_TOKEN" {
				return "token-of-" + id, nil
			}
			return "", nil
		})
	}
	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)
	query := &Query{Server: &mockServer{attachables: attachables}}
	withClient := func(id string) context.Context {
		ctx := ContextWithQuery(t.Context(), query)
		return dagql.ContextWithCache(engine.ContextWithClientMetadata(ctx,
			&engine.ClientMetadata{ClientID: id, SessionID: "llm-test-session"}), cache)
	}

	host := &engine.ClientMetadata{ClientID: "host", SessionID: "llm-test-session"}
	router := new(LLMRouter)
	require.NoError(t, router.Apply(&engine.LLMConfig{Providers: map[string]*engine.LLMProviderConfig{
		"anthropic": {AuthToken: "env://ANTHROPIC_AUTH_TOKEN"},
	}}, host))
	route := router.Providers[Anthropic]
	require.Same(t, host, route.client)

	// The request that needs the credential comes from a nested client, which
	// has no login of its own. Resolution must still land on the host's.
	reload := credentialReloader(route.resolveCredential, route.AuthToken, route.AuthTokenExpiresAt)
	cred, err := reload.detach(withClient("host"))(withClient("nested-agent"))
	require.NoError(t, err)
	assert.Equal(t, "token-of-host", cred.Token)

	// Routing the endpoint from the nested client resolves the host's token
	// into the routing-time snapshot too.
	ep, err := router.Endpoint(withClient("nested-agent"), "claude-sonnet-4-5", "")
	require.NoError(t, err)
	assert.Equal(t, "token-of-host", ep.AuthToken)
	assert.True(t, ep.IsOAuth)
}

// TestLLMEndpointConcurrentCloneAndResolve exercises the Clone()/Endpoint()
// pair the way a session actually does: a detached agent loop cloning per step
// while the CLI's status line resolves the model on the same persistent node.
// Worth little without -race, and worth a lot with it.
func TestLLMEndpointConcurrentCloneAndResolve(t *testing.T) {
	ctx, _ := newLLMEndpointTestCtx(t)
	query, err := CurrentQuery(ctx)
	require.NoError(t, err)

	llm, err := query.NewLLM(ctx, "claude-sonnet-4-5", "")
	require.NoError(t, err)

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := llm.Endpoint(ctx)
			assert.NoError(t, err)
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			clone := llm.Clone().WithPrompt("hi")
			_, err := clone.Endpoint(ctx)
			assert.NoError(t, err)
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = llm.WithModel("claude-sonnet-4-5", "")
		}()
	}
	wg.Wait()
}
