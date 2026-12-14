package core

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

type liveLLMConfigTestServer struct {
	*llmEndpointTestServer
	config          *engine.LLMConfig
	revision        string
	sessionContexts atomic.Int64
}

func (s *liveLLMConfigTestServer) SessionScopedContext(ctx context.Context) (context.Context, error) {
	s.sessionContexts.Add(1)
	return s.llmEndpointTestServer.SessionScopedContext(ctx)
}

func (s *liveLLMConfigTestServer) LLMConfigMetadata(context.Context) (*engine.ClientMetadata, *engine.ClientMetadata, string, error) {
	md := *s.md
	md.LLMConfig = s.config.Clone()
	return &md, &md, s.revision, nil
}

// Fail the module lookup so any attempt to obtain live access fails closed,
// before resolving credentials or connecting to a provider.
type blockedLLMServer struct {
	*liveLLMConfigTestServer
	denied error
}

func (s *blockedLLMServer) CurrentModule(context.Context) (dagql.ObjectResult[*Module], error) {
	return dagql.ObjectResult[*Module]{}, s.denied
}

func TestLLMReplayDoesNotGrantLiveAccess(t *testing.T) {
	ctx, env := newLLMEndpointTestCtx(t)
	env.anthropic.BaseURL = anthropic401Server(t, func(string) { t.Error("unexpected live request") }).URL
	query, err := CurrentQuery(ctx)
	require.NoError(t, err)
	original := query.Server.(*llmEndpointTestServer)
	live := &liveLLMConfigTestServer{llmEndpointTestServer: original, config: original.md.LLMConfig.Clone(), revision: "0"}
	denied := errors.New("no live access")
	query.Server = &blockedLLMServer{live, denied}

	// Warm the endpoint as Step does. A change to the default between that
	// lookup and the actual send must not inherit the replay exemption.
	live.config.DefaultModel = "recording/W10="
	llm, err := query.NewLLM(ctx, "", "")
	require.NoError(t, err)
	var approval llmStepApproval
	ep, err := llm.endpointForStep(ctx, &approval)
	require.NoError(t, err)
	require.IsType(t, &RecordedResponseProvider{}, ep.Client)
	live.config.DefaultModel = ""
	live.revision = "1"
	_, err = llm.sendQueryWithRetry(ctx, &approval, llmTestHistory(), nil, "", 0)
	require.ErrorIs(t, err, denied)

	// An explicit provider also wins over a recording name, even on a clone.
	switched := llm.WithModel("recording/W10=", "anthropic")
	_, err = switched.Endpoint(ctx)
	require.ErrorIs(t, err, denied)
	require.Zero(t, env.readCount("env://ANTHROPIC_AUTH_TOKEN"))

	// An authorized caller's warm live client isn't a grant to this caller.
	query.Server = live
	_, err = switched.Endpoint(ctx)
	require.NoError(t, err)
	query.Server = &blockedLLMServer{live, denied}
	_, err = switched.Endpoint(ctx)
	require.ErrorIs(t, err, denied)
}

type liveConfigRetryClient struct {
	send func() (*LLMResponse, error)
}

func (c *liveConfigRetryClient) SendQuery(context.Context, []*LLMMessage, []LLMTool, *LLMCallOpts) (*LLMResponse, error) {
	return c.send()
}

func (*liveConfigRetryClient) IsRetryable(error) bool { return true }

func TestLLMStepApprovalScope(t *testing.T) {
	ctx, env := newLLMEndpointTestCtx(t)
	env.anthropic.BaseURL = anthropic401Server(t, func(string) { t.Error("unexpected live request") }).URL
	query, err := CurrentQuery(ctx)
	require.NoError(t, err)
	original := query.Server.(*llmEndpointTestServer)
	live := &liveLLMConfigTestServer{llmEndpointTestServer: original, config: original.md.LLMConfig.Clone(), revision: "0"}
	query.Server = live
	llm, err := query.NewLLM(ctx, "claude-sonnet-4-5", "anthropic")
	require.NoError(t, err)
	var approval llmStepApproval
	ep, err := llm.endpointForStep(ctx, &approval)
	require.NoError(t, err)

	// Only the first attempt on the same caller's unchanged route can use
	// warmup's approval. Deny every subsequent check, even for a memo hit.
	denied := errors.New("no more live access")
	query.Server = &blockedLLMServer{live, denied}
	other := engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{SessionID: original.md.SessionID, ClientID: "other"})
	otherApproval := approval
	_, err = llm.Clone().endpointForStep(other, &otherApproval)
	require.ErrorIs(t, err, denied)

	attempts := 0
	ep.Client = &liveConfigRetryClient{send: func() (*LLMResponse, error) {
		attempts++
		if attempts > 1 {
			return &LLMResponse{}, nil
		}
		return nil, errors.New("retryable failure")
	}}
	firstAttempt := approval
	_, err = llm.Clone().sendQueryWithRetry(ctx, &firstAttempt, llmTestHistory(), nil, "", 0)
	require.ErrorIs(t, err, denied)
	require.Equal(t, 1, attempts)

	live.revision = "1"
	_, err = llm.Clone().endpointForStep(ctx, &approval)
	require.ErrorIs(t, err, denied)
}

func TestLLMLiveConfigurationDuringRetry(t *testing.T) {
	ctx, _ := newLLMEndpointTestCtx(t)
	query, err := CurrentQuery(ctx)
	require.NoError(t, err)
	original := query.Server.(*llmEndpointTestServer)
	live := &liveLLMConfigTestServer{llmEndpointTestServer: original, config: original.md.LLMConfig.Clone(), revision: "0"}
	query.Server = live
	llm, err := query.NewLLM(ctx, "claude-sonnet-4-5", "anthropic")
	require.NoError(t, err)
	var approval llmStepApproval
	endpoint, err := llm.endpointForStep(ctx, &approval)
	require.NoError(t, err)
	var replacementRequests atomic.Int64
	ts := anthropic401Server(t, func(string) { replacementRequests.Add(1) })
	attempts := 0
	endpoint.Client = &liveConfigRetryClient{send: func() (*LLMResponse, error) {
		attempts++
		if attempts > 1 {
			return &LLMResponse{}, nil
		}
		// Remove the credential while changing the endpoint during a retryable
		// failure. The next attempt must use the replacement's empty auth.
		live.config = &engine.LLMConfig{Providers: map[string]*engine.LLMProviderConfig{
			"anthropic": {BaseURL: ts.URL},
		}}
		live.revision = "1"
		return nil, errors.New("retryable failure")
	}}
	_, err = llm.sendQueryWithRetry(ctx, &approval, llmTestHistory(), nil, "", 0)
	require.Error(t, err)
	require.Equal(t, 1, attempts)
	require.Zero(t, replacementRequests.Load(), "the SDK rejects the replacement's empty credentials before sending")
	require.Empty(t, llm.endpoint.AuthToken)
}

func TestLLMEndpointLiveConfiguration(t *testing.T) {
	ctx, env := newLLMEndpointTestCtx(t)
	query, err := CurrentQuery(ctx)
	require.NoError(t, err)
	original := query.Server.(*llmEndpointTestServer)
	live := &liveLLMConfigTestServer{llmEndpointTestServer: original, config: original.md.LLMConfig.Clone(), revision: "0"}
	query.Server = live
	llm, err := query.NewLLM(ctx, "claude-sonnet-4-5", "anthropic")
	require.NoError(t, err)
	first, err := llm.Endpoint(ctx)
	require.NoError(t, err)
	require.Equal(t, "token-v1", first.AuthToken)
	require.EqualValues(t, 1, live.sessionContexts.Load())
	for range 1000 {
		_, _, err := query.DefaultLLMRoute(ctx, "")
		require.NoError(t, err)
		cached, err := llm.Endpoint(ctx)
		require.NoError(t, err)
		require.Same(t, first, cached)
	}
	require.EqualValues(t, 1, live.sessionContexts.Load(), "cached endpoints and route inspection must not retain session cancellation watchers")

	// Removing a provider must discard the memo's credential source, not
	// overlay an empty configuration on the old route.
	live.config = nil
	live.revision = "1"
	removed, err := llm.Endpoint(ctx)
	require.NoError(t, err)
	require.NotSame(t, first, removed)
	require.Empty(t, removed.AuthToken)
	require.Nil(t, removed.AuthTokenSource)
	require.EqualValues(t, 1, live.sessionContexts.Load(), "an endpoint without a token source needs no credential lifetime")

	// Re-adding the same secret URI still rebuilds the endpoint and reads the
	// new key, rather than reviving a cached credential.
	env.set("env://ANTHROPIC_AUTH_TOKEN", "token-v2")
	live.config = original.md.LLMConfig.Clone()
	live.revision = "2"
	added, err := llm.Endpoint(ctx)
	require.NoError(t, err)
	require.Equal(t, "token-v2", added.AuthToken)
	require.EqualValues(t, 2, live.sessionContexts.Load())
	require.NotSame(t, first, added)
	require.NotSame(t, removed, added)
	require.Equal(t, "env://ANTHROPIC_AUTH_TOKEN", original.md.LLMConfig.Providers["anthropic"].AuthToken)
}
