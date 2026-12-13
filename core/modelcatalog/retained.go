package modelcatalog

import "charm.land/catwalk/v3/pkg/catwalk"

// retainedModels keeps the entries of models that the pinned catwalk release
// dropped from the catalogs of providers Dagger routes natively, for users who
// still have them configured. Without an entry a model loses its output cap,
// context window and pricing, and requests can change shape too: Claude Sonnet
// 4.5 takes only a thinking budget (an uncatalogued Claude gets adaptive
// thinking, which budget-only models reject), and Copilot serves eagle-bald
// over the Responses API (an uncatalogued non-GPT name gets Chat Completions).
//
// The entries are copied verbatim from catwalk v3.4.4. An entry only applies
// while the embedded catalog lacks the model; remove one once its provider
// retires the model.
var retainedModels = map[catwalk.InferenceProvider][]catwalk.Model{
	catwalk.InferenceProviderAnthropic: {{
		ID:   "claude-sonnet-4-5-20250929",
		Name: "Claude Sonnet 4.5",
		Pricing: catwalk.Pricing{
			Input:       3,
			Output:      15,
			CacheCreate: 3.75,
			CacheHit:    0.3,
		},
		ContextWindow:    200000,
		DefaultMaxTokens: 64000,
		Reasoning:        catwalk.Reasoning{Thinking: catwalk.ThinkingToggleable},
		Capabilities:     catwalk.Capabilities{Vision: true},
		MaxAttachments:   100,
	}},
	catwalk.InferenceProviderGemini: {{
		ID:   "gemini-4-argon",
		Name: "Gemini 4 Argon",
		Pricing: catwalk.Pricing{
			Input:    2,
			Output:   10,
			CacheHit: 0.1,
		},
		ContextWindow:    1048576,
		DefaultMaxTokens: 65536,
		Reasoning: catwalk.Reasoning{
			Thinking:           catwalk.ThinkingToggleable,
			EffortLevels:       catwalk.NewEffortLevels("low", "medium", "high"),
			DefaultEffortLevel: "medium",
		},
		Capabilities:   catwalk.Capabilities{Vision: true},
		MaxAttachments: 10,
	}},
	catwalk.InferenceProviderCopilot: {{
		ID:               "claude-opus-4.8-fast",
		Name:             "Claude Opus 4.8 (fast mode)",
		ContextWindow:    264000,
		DefaultMaxTokens: 64000,
		Reasoning:        catwalk.Reasoning{Thinking: catwalk.ThinkingNever},
		Capabilities:     catwalk.Capabilities{Vision: true},
	}, {
		ID:               "eagle-bald",
		Type:             catwalk.TypeResponses,
		Name:             "Eagle",
		ContextWindow:    1050000,
		DefaultMaxTokens: 128000,
		Reasoning:        catwalk.Reasoning{Thinking: catwalk.ThinkingNever},
		Capabilities:     catwalk.Capabilities{Vision: true},
	}},
}
