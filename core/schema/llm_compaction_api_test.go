package schema

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/dagger/dagger/dagql/call"
	"github.com/stretchr/testify/require"
)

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
