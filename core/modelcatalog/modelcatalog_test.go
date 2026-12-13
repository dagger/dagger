package modelcatalog_test

import (
	"testing"

	"charm.land/catwalk/v3/pkg/catwalk"
	"charm.land/catwalk/v3/pkg/embedded"
	"github.com/dagger/dagger/core/modelcatalog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCopilotCatalog(t *testing.T) {
	var found bool
	for _, provider := range embedded.GetAll() {
		if provider.ID != catwalk.InferenceProviderCopilot {
			continue
		}
		found = true
		for _, want := range provider.Models {
			got, ok := modelcatalog.Lookup("github-copilot", want.ID)
			require.True(t, ok, want.ID)
			assert.Equal(t, want.ContextWindow, got.ContextWindow, want.ID)
			wantCost := want.Pricing.Input + want.Pricing.Output + want.Pricing.CacheHit + want.Pricing.CacheCreate
			assert.InDelta(t, wantCost, modelcatalog.Cost("github-copilot", want.ID, 1_000_000, 1_000_000, 1_000_000, 1_000_000), 1e-9)
		}
		small, ok := modelcatalog.DefaultSmallModel("github-copilot")
		require.True(t, ok)
		assert.Equal(t, "claude-haiku-5.5", small)
	}
	require.True(t, found, "the pinned Catwalk version has a Copilot catalog")
	// These vendor spellings have metadata in their own catalogs, but not in
	// Copilot's. Never borrow their windows for an unknown Copilot model.
	for provider, model := range map[string]string{
		"anthropic": "claude-sonnet-4-6", "openai": "gpt-5.5-pro", "google": "gemini-2.5-flash",
	} {
		_, ok := modelcatalog.Lookup(provider, model)
		require.True(t, ok, model)
		got, ok := modelcatalog.Lookup("github-copilot", model)
		assert.False(t, ok, model)
		assert.Zero(t, got.ContextWindow)
	}
	assert.Zero(t, modelcatalog.Cost("github-copilot", "unknown", 1, 1, 1, 1))
}

func TestNormalizeModelID(t *testing.T) {
	for input, want := range map[string]string{
		"claude-sonnet-4-5":           "claude-sonnet-4-5",
		"claude-sonnet-4-5-20250929":  "claude-sonnet-4-5",
		"anthropic/claude-sonnet-4-5": "claude-sonnet-4-5",
		"claude-fable-5[1m]":          "claude-fable-5",
		"claude-3-5-sonnet-latest":    "claude-3-5-sonnet",
		"openai/gpt-5.6-sol":          "gpt-5.6-sol",
	} {
		assert.Equal(t, want, modelcatalog.NormalizeModelID(input), "NormalizeModelID(%q)", input)
	}
}

func TestLookup(t *testing.T) {
	// Known catalogued model, in a few equivalent spellings.
	for _, id := range []string{
		"claude-haiku-4-5",
		"claude-haiku-4-5-20251001",
		"anthropic/claude-haiku-4-5",
	} {
		m, ok := modelcatalog.Lookup("anthropic", id)
		require.True(t, ok, "expected %q to resolve", id)
		assert.Equal(t, int64(200000), m.ContextWindow)
	}

	// openai-codex shares the OpenAI catalog.
	_, ok := modelcatalog.Lookup("openai-codex", "gpt-5.6-sol")
	assert.True(t, ok)

	// gpt-6.3-astra is catalogued for both OpenAI providers.
	for _, provider := range []string{"openai", "openai-codex"} {
		m, ok := modelcatalog.Lookup(provider, "gpt-6.3-astra")
		require.True(t, ok, provider)
		assert.Equal(t, int64(1050000), m.ContextWindow, provider)
		assert.Equal(t, int64(128000), m.DefaultMaxTokens, provider)
	}

	// Unknown provider and unknown model both miss.
	_, ok = modelcatalog.Lookup("local", "qwen3")
	assert.False(t, ok)
	_, ok = modelcatalog.Lookup("anthropic", "totally-unknown-model")
	assert.False(t, ok)
}

func TestEndpointType(t *testing.T) {
	for _, tc := range []struct {
		provider, model string
		want            catwalk.Type
	}{
		{"github-copilot", "albatross", catwalk.TypeResponses},
		{"github-copilot", "claude-sonnet-5.5", catwalk.TypeCompletions},
		{"github-copilot", "gpt-6-luna-decisions", catwalk.TypeCompletions},
		{"openai", "gpt-6.2-sol", catwalk.TypeResponses},
		{"openai", "gpt-6.3-astra", catwalk.TypeResponses},
		{"anthropic", "claude-sonnet-5-5", catwalk.TypeMessages},
		{"github-copilot", "unknown", ""},
		{"unknown", "gpt-6.2-sol", ""},
		{"local", "gpt-6.2-sol", ""},
	} {
		t.Run(tc.provider+"/"+tc.model, func(t *testing.T) {
			got, ok := modelcatalog.EndpointType(tc.provider, tc.model)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.want != "", ok)
		})
	}
}

func TestRetainedModels(t *testing.T) {
	// Models the pinned catwalk dropped keep their metadata, pricing and
	// request shape.
	for provider, models := range map[string][]string{
		"anthropic":      {"claude-sonnet-4-5", "claude-sonnet-4-5-20250929"},
		"google":         {"gemini-4-argon"},
		"github-copilot": {"claude-opus-4.8-fast", "eagle-bald"},
	} {
		for _, model := range models {
			m, ok := modelcatalog.Lookup(provider, model)
			require.True(t, ok, "%s/%s", provider, model)
			assert.Positive(t, m.ContextWindow, "%s/%s", provider, model)
			assert.Positive(t, m.DefaultMaxTokens, "%s/%s", provider, model)
		}
	}

	sonnet, _ := modelcatalog.Lookup("anthropic", "claude-sonnet-4-5")
	assert.True(t, sonnet.CanReason())
	assert.Empty(t, sonnet.Reasoning.EffortLevels, "Sonnet 4.5 takes a thinking budget, not an effort level")
	assert.InDelta(t, 3+15+0.30+3.75, modelcatalog.Cost("anthropic", "claude-sonnet-4-5", 1_000_000, 1_000_000, 1_000_000, 1_000_000), 1e-9)

	endpointType, ok := modelcatalog.EndpointType("github-copilot", "eagle-bald")
	require.True(t, ok)
	assert.Equal(t, catwalk.TypeResponses, endpointType)

	// Retained entries stay with their own provider.
	_, ok = modelcatalog.Lookup("github-copilot", "claude-sonnet-4-5")
	assert.False(t, ok)
}

func TestDefaultSmallModel(t *testing.T) {
	for provider, want := range map[string]string{
		"anthropic":      "claude-haiku-5-5",
		"openai":         "gpt-6-luna",
		"openai-codex":   "gpt-6-luna",
		"google":         "gemini-3.8-flash",
		"github-copilot": "claude-haiku-5.5",
		"openrouter":     "anthropic/claude-haiku-5.5",
	} {
		got, ok := modelcatalog.DefaultSmallModel(provider)
		require.True(t, ok, "expected %q to have a small-model default", provider)
		assert.Equal(t, want, got)
		metadata, ok := modelcatalog.Lookup(provider, got)
		require.True(t, ok, "small model %s/%s must be catalogued", provider, got)
		assert.Positive(t, metadata.ContextWindow)
		assert.Positive(t, metadata.DefaultMaxTokens)
	}

	for _, provider := range []string{"local", "other", "unknown"} {
		model, ok := modelcatalog.DefaultSmallModel(provider)
		assert.False(t, ok)
		assert.Empty(t, model)
	}
}

func TestCost(t *testing.T) {
	// claude-sonnet-4-6: $3/1M in, $15/1M out, $3.75/1M cache-write, $0.30/1M
	// cache-read. 1M of each exercises the per-field mapping directly.
	const M = 1_000_000
	got := modelcatalog.Cost("anthropic", "claude-sonnet-4-6", M, M, M, M)
	// 3 (in) + 15 (out) + 0.30 (cache read) + 3.75 (cache write)
	assert.InDelta(t, 3+15+0.30+3.75, got, 1e-9)

	// Cache reads are far cheaper than cache writes: swapping them changes the
	// total, proving the read/write fields aren't transposed.
	readHeavy := modelcatalog.Cost("anthropic", "claude-sonnet-4-6", 0, 0, M, 0)
	writeHeavy := modelcatalog.Cost("anthropic", "claude-sonnet-4-6", 0, 0, 0, M)
	assert.InDelta(t, 0.30, readHeavy, 1e-9)
	assert.InDelta(t, 3.75, writeHeavy, 1e-9)
	assert.Less(t, readHeavy, writeHeavy)

	// Uncatalogued model / unknown provider costs nothing.
	assert.Zero(t, modelcatalog.Cost("local", "qwen3", M, M, M, M))
}
