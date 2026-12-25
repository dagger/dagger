package schema

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/stretchr/testify/require"
)

// Recipes recorded in development, when turning compaction off and setting
// its threshold were arguments and withCompactionSummary had another name.
func TestCompactionReplaysDevelopmentRecipes(t *testing.T) {
	config, env, _ := compactionProvider(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unexpected request", http.StatusBadRequest)
	})
	ctx, srv, _, _ := compactionSession(t, config, env)
	str, num := call.NewLiteralString, call.NewLiteralInt
	recipe := func(field string, args ...*call.Argument) *call.ID {
		content := call.NewLiteralList(call.NewLiteralObject(
			call.NewArgument("kind", call.NewLiteralEnum("TEXT"), false), call.NewArgument("text", str("answer"), false)))
		llm := (&core.LLM{}).Type()
		return call.New().
			Append(llm, "llm", call.WithArgs(call.NewArgument("model", str("claude-not-in-catalog"), false))).
			Append(llm, "withPrompt", call.WithArgs(call.NewArgument("prompt", str("first"), false))).
			Append(llm, "withResponse", call.WithArgs(call.NewArgument("content", content, false))).
			Append(llm, "withPrompt", call.WithArgs(call.NewArgument("prompt", str("second"), false))).
			Append(llm, "withResponse", call.WithArgs(call.NewArgument("content", content, false))).
			Append(llm, field, call.WithArgs(args...))
	}
	load := func(id *call.ID) dagql.ObjectResult[*core.LLM] {
		t.Helper()
		loaded, err := srv.Load(ctx, id)
		require.NoError(t, err)
		return loaded.(dagql.ObjectResult[*core.LLM])
	}

	summary := call.NewArgument("summary", str("handoff"), false)
	require.Equal(t, "[Summary]: handoff", load(recipe("withCompaction", summary)).Self().Transcript(false))
	pinned := load(recipe("withCompaction", summary, call.NewArgument("boundary", num(2), false), call.NewArgument("totalTokens", num(99), false)))
	require.Len(t, pinned.Self().Messages, 3, "keeps what the recorded boundary kept")
	usage, err := pinned.Self().TokenUsage(ctx, srv)
	require.NoError(t, err)
	require.EqualValues(t, 99, usage.TotalTokens)
	discarded := load(recipe("withCompaction", call.NewArgument("summary", str(""), false), call.NewArgument("discard", call.NewLiteralBool(true), false)))
	require.Len(t, discarded.Self().Messages, 4)

	for _, enabled := range []bool{true, false} {
		toggle := call.NewArgument("enabled", call.NewLiteralBool(enabled), false)
		for tokens, want := range map[int64]int{1234: 1234, 0: 0} {
			llm := load(recipe("withAutoCompaction", toggle, call.NewArgument("threshold", num(tokens), false)))
			require.Equal(t, enabled, llm.Self().AutoCompactionEnabled())
			var threshold dagql.Nullable[dagql.Int]
			require.NoError(t, srv.Select(ctx, llm, &threshold, dagql.Selector{Field: "autoCompactionThreshold"}))
			require.Equal(t, want > 0, threshold.Valid)
			require.EqualValues(t, want, threshold.Value)
		}
	}
}

// None of that is part of the API.
func TestCompactionAPI(t *testing.T) {
	config, env, _ := compactionProvider(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unexpected request", http.StatusBadRequest)
	})
	ctx, srv, _, _ := compactionSession(t, config, env)
	added := map[string][]string{ // with their arguments
		"compact": nil, "withCompactionSummary": {"summary"},
		"withCompactionInstructions": {"instructions"}, "withoutCompactionInstructions": nil,
		"withAutoCompaction": nil, "withoutAutoCompaction": nil, "autoCompactionEnabled": nil,
		"withAutoCompactionThreshold": {"tokens"}, "withoutAutoCompactionThreshold": nil, "autoCompactionThreshold": nil,
	}
	const older, newer call.View = "v1.0.0", "v1.0.1"
	for _, view := range []call.View{older, newer} {
		types := srv.SchemaForView(view).Types
		llm := types["LLM"].Fields
		require.Nil(t, llm.ForName("withCompaction"), view)
		for name, args := range added {
			field := llm.ForName(name)
			if view == older {
				require.Nil(t, field, name)
				continue
			}
			require.NotNil(t, field, name)
			var public []string
			for _, arg := range field.Arguments {
				if arg.Directives.ForName("internal") == nil {
					public = append(public, arg.Name)
				}
			}
			require.Equal(t, args, public, name)
			require.Equal(t, name != "autoCompactionThreshold", field.Type.NonNull, name)
		}
		for _, typ := range []string{"LLM", "Agent"} {
			for _, name := range []string{"messages", "transcript"} {
				field := types[typ].Fields.ForName(name)
				require.Equal(t, view == newer, field.Arguments.ForName("includeCompacted") != nil, "%s.%s in %s", typ, name, view)
				if view == newer {
					require.Contains(t, field.Description, "The two orders differ on purpose")
				} else {
					require.NotContains(t, field.Description, "ompact")
				}
			}
		}
	}

	srv.View = newer
	for query, want := range map[string]string{
		`withCompaction(summary: "x") {model}`:             "Cannot query field",
		`withAutoCompaction(enabled: false) {model}`:       "internal argument",
		`withAutoCompaction(threshold: 1) {model}`:         "internal argument",
		`withAutoCompactionThreshold(tokens: 0) {model}`:   "must be positive",
		`withAutoCompactionThreshold(tokens: -1) {model}`:  "must be positive",
		`withCompactionSummary(summary: " ") {model}`:      "empty compaction summary",
		`withAutoCompactionThreshold {model}`:              "tokens",
		`withoutAutoCompaction(threshold: 1000) {model}`:   "Unknown argument",
		`withAutoCompactionThreshold(tokens: null){model}`: "found null",
	} {
		_, err := srv.Query(ctx, fmt.Sprintf(`{llm(model: %q) {%s}}`, compactionModel, query), nil)
		require.ErrorContains(t, err, want, query)
	}
}
