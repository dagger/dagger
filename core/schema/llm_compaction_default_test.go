package schema

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/stretchr/testify/require"
)

const compactionModel = "claude-sonnet-4-6"

// firstRequest is long enough for a handoff to replace.
var firstRequest = "first request" + strings.Repeat(" detail", 10_000)

// defaultCompactionSession is a session whose client uses view, against a
// provider that fills the context past the default threshold at every reply.
// Nothing here sets a compaction policy.
func defaultCompactionSession(t *testing.T, view call.View) (context.Context, *dagql.Server, *core.AgentRuntimes, func() (handoffs int, tasks []string)) {
	t.Helper()
	var requests func() []string
	config, env, requests := compactionProvider(t, func(n int, w http.ResponseWriter, _ *http.Request) {
		switch {
		case n > 10:
			http.Error(w, "too many requests", http.StatusBadRequest)
		case isHandoff(requests()[n-1]):
			compactionReply(w, "the handoff", "")
		default:
			providerReply{text: "answer", input: 170_000, output: 1}.write(w)
		}
	})
	config.DefaultProvider, config.DefaultModel = "anthropic", compactionModel
	ctx, srv, agents, _ := compactionSession(t, config, env)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	t.Cleanup(cancel)
	srv.View = view
	return ctx, srv, agents, func() (handoffs int, tasks []string) {
		for _, request := range requests() {
			if isHandoff(request) {
				handoffs++
			} else {
				tasks = append(tasks, request)
			}
		}
		return handoffs, tasks
	}
}

func llmSelector(model string, args ...dagql.NamedInput) dagql.Selector {
	if model != "" {
		args = append(args, dagql.NamedInput{Name: "model", Value: dagql.Opt(dagql.String(model))})
	}
	return dagql.Selector{Field: "llm", Args: args}
}

// otherClient serves the session to a client using view.
func otherClient(t *testing.T, ctx context.Context, view call.View) *dagql.Server {
	t.Helper()
	query, err := core.CurrentQuery(ctx)
	require.NoError(t, err)
	base, err := NewCoreSchemaBase(ctx, query.Server)
	require.NoError(t, err)
	srv, err := base.Fork(ctx, query, view)
	require.NoError(t, err)
	return srv
}

// Clients before v1.0.1 can neither read what a compaction replaced nor turn
// it off, so their conversations keep every message by default.
func TestAutoCompactionDefault(t *testing.T) {
	for view, compacts := range map[call.View]bool{
		"v0.21.5": false, "v1.0.0-beta.33": false, "v1.0.0": false, "v1.0.1": true, "v1.1.0": true,
	} {
		for _, model := range []string{"", compactionModel} {
			for _, op := range []string{"step", "loop", "spawn"} {
				if view == "v0.21.5" && op == "spawn" {
					continue // it has no agents
				}
				t.Run(fmt.Sprintf("%s/model=%s/%s", view, model, op), func(t *testing.T) {
					ctx, srv, agents, count := defaultCompactionSession(t, view)
					var llm dagql.ObjectResult[*core.LLM]
					require.NoError(t, srv.Select(ctx, srv.Root(), &llm, llmSelector(model)))
					if op == "spawn" {
						agent, err := spawnIdentityAgent(ctx, srv, llm)
						require.NoError(t, err)
						for _, prompt := range []string{firstRequest, "second request"} {
							msg, err := agents.Send(ctx, agent, prompt, "")
							require.NoError(t, err)
							_, err = agents.MessageResponse(ctx, msg)
							require.NoError(t, err)
						}
						rt, err := agents.Require(ctx, agent)
						require.NoError(t, err)
						llm = rt.Snapshot()
					} else {
						run := dagql.Selector{Field: op}
						require.NoError(t, srv.Select(ctx, llm, &llm, promptSelector(firstRequest), run, promptSelector("second request"), run))
					}

					handoffs, tasks := count()
					require.Len(t, tasks, 2)
					history := []core.LLMMessageRole{"USER", "ASSISTANT", "USER", "ASSISTANT"}
					if compacts {
						require.Equal(t, 1, handoffs)
						require.NotContains(t, tasks[1], "first request")
						require.Contains(t, tasks[1], "the handoff")
						history = []core.LLMMessageRole{"USER", "ASSISTANT", "USER", "SUMMARY", "ASSISTANT"}
					} else {
						require.Zero(t, handoffs)
						require.Contains(t, tasks[1], "first request")
					}
					var roles []core.LLMMessageRole
					for _, msg := range llm.Self().MessageHistory(true) {
						roles = append(roles, msg.Role)
					}
					require.Equal(t, history, roles)
					if view == "v0.21.5" {
						return // it has no messages field
					}
					var msgs dagql.Array[*core.LLMMessage]
					read := dagql.Selector{Field: "messages", View: view}
					if compacts {
						read.Args = []dagql.NamedInput{{Name: "includeCompacted", Value: dagql.Boolean(true)}}
					}
					require.NoError(t, srv.Select(ctx, llm, &msgs, read))
					require.Len(t, msgs, len(history), "the client reads all of it")
				})
			}
		}
	}
}

// How the default is recorded isn't API: callers use withAutoCompaction.
func TestAutoCompactionDefaultArgIsHidden(t *testing.T) {
	for _, view := range []call.View{"v0.21.5", "v1.0.0", "v1.0.1"} {
		_, srv := newNestingTestServer(t, view)
		llm := srv.SchemaForView(view).Query.Fields.ForName("llm")
		require.NotNil(t, llm.Arguments.ForName("model"), view)
		require.Nil(t, llm.Arguments.ForName("autoCompaction"), view)
	}
}

// The default belongs to the conversation. Whoever runs, reads or restores it
// from another view doesn't change it.
func TestAutoCompactionDefaultStaysWithConversation(t *testing.T) {
	const legacy, modern call.View = "v1.0.0", "v1.0.1"
	step := dagql.Selector{Field: "step"}
	for _, tc := range []struct {
		creator, other call.View
		handoffs       int
	}{{legacy, modern, 0}, {modern, legacy, 1}} {
		for _, model := range []string{"", compactionModel} {
			t.Run(fmt.Sprintf("%s/model=%s/replay", tc.creator, model), func(t *testing.T) {
				ctx, srv, _, _ := defaultCompactionSession(t, tc.creator)
				var llm dagql.ObjectResult[*core.LLM]
				require.NoError(t, srv.Select(ctx, srv.Root(), &llm, llmSelector(model), promptSelector(firstRequest)))
				recipe, err := llm.RecipeID(ctx)
				require.NoError(t, err)

				ctx, srv, _, count := defaultCompactionSession(t, tc.other)
				loaded, err := srv.Load(ctx, recipe)
				require.NoError(t, err)
				require.NoError(t, srv.Select(ctx, loaded, &llm, step, promptSelector("second request"), step))
				handoffs, tasks := count()
				require.Len(t, tasks, 2)
				require.Equal(t, tc.handoffs, handoffs)
			})
			t.Run(fmt.Sprintf("%s/model=%s/agent", tc.creator, model), func(t *testing.T) {
				ctx, srv, agents, count := defaultCompactionSession(t, tc.creator)
				other := otherClient(t, ctx, tc.other)
				var llm dagql.ObjectResult[*core.LLM]
				require.NoError(t, srv.Select(ctx, srv.Root(), &llm, llmSelector(model)))
				agent, err := spawnIdentityAgent(ctx, srv, llm)
				require.NoError(t, err)
				id, err := agent.ID()
				require.NoError(t, err)
				observed, err := dagql.NewID[*core.Agent](id).Load(ctx, other)
				require.NoError(t, err)
				// The other client starts the loop, and prompts it again.
				for _, prompt := range []string{firstRequest, "second request"} {
					var sent core.AgentMessageID
					require.NoError(t, other.Select(ctx, observed, &sent, dagql.Selector{
						Field: "send", View: tc.other, Args: []dagql.NamedInput{{Name: "message", Value: dagql.String(prompt)}},
					}))
					msg, err := sent.Load(ctx, other)
					require.NoError(t, err)
					_, err = agents.MessageResponse(ctx, msg.Self())
					require.NoError(t, err)
				}
				handoffs, tasks := count()
				require.Len(t, tasks, 2)
				require.Equal(t, tc.handoffs, handoffs)
				if tc.handoffs == 0 {
					return
				}
				// A summary from a newer client still reads as a labeled note.
				var msgs []dagql.ObjectResult[*core.LLMMessage]
				require.NoError(t, other.Select(ctx, observed, &msgs, dagql.Selector{Field: "messages", View: legacy}))
				var role core.LLMMessageRole
				require.NoError(t, other.Select(ctx, msgs[0], &role, dagql.Selector{Field: "role", View: legacy}))
				require.Equal(t, core.LLMMessageRoleUser, role)
			})
		}
	}

	// Two clients of a session ask for the same conversation, in either order.
	for _, first := range []call.View{legacy, modern} {
		t.Run("shared cache/"+string(first)+" first", func(t *testing.T) {
			ctx, srv, _, _ := defaultCompactionSession(t, legacy)
			clients := map[call.View]*dagql.Server{legacy: srv, modern: otherClient(t, ctx, modern)}
			second := legacy
			if first == legacy {
				second = modern
			}
			for _, view := range []call.View{first, second, first} {
				for _, model := range []string{"", compactionModel} {
					var llm dagql.ObjectResult[*core.LLM]
					require.NoError(t, clients[view].Select(ctx, clients[view].Root(), &llm, llmSelector(model)))
					require.Equal(t, view == modern, llm.Self().AutoCompactionEnabled())
				}
			}
		})
	}
}

// An explicit setting overrides either default.
func TestAutoCompactionExplicitSetting(t *testing.T) {
	for _, view := range []call.View{"v1.0.0-beta.33", "v1.0.0", "v1.0.1"} {
		for _, enabled := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/%t", view, enabled), func(t *testing.T) {
				ctx, srv, _, count := defaultCompactionSession(t, view)
				loop := dagql.Selector{Field: "loop"}
				var llm dagql.ObjectResult[*core.LLM]
				require.NoError(t, srv.Select(ctx, srv.Root(), &llm, llmSelector(""),
					// The legacy views don't have this field: a newer client set it.
					dagql.Selector{Field: "withAutoCompaction", Args: []dagql.NamedInput{{Name: "enabled", Value: dagql.Boolean(enabled)}}},
					promptSelector(firstRequest), loop, promptSelector("second request"), loop))
				handoffs, tasks := count()
				require.Len(t, tasks, 2)
				require.Equal(t, enabled, handoffs == 1)
			})
		}
	}
}

// By default, a legacy call limit is spent on the task alone.
func TestLegacyCallLimitWithoutCompaction(t *testing.T) {
	for _, model := range []string{"", compactionModel} {
		var requests func() []string
		config, env, requests := compactionProvider(t, func(n int, w http.ResponseWriter, _ *http.Request) {
			reply := providerReply{input: 170_000, output: 1}
			if n < 5 {
				reply.toolID = fmt.Sprintf("tool-%d", n)
			} else {
				reply.text = "done"
			}
			reply.write(w)
		})
		config.DefaultProvider, config.DefaultModel = "anthropic", compactionModel
		ctx, srv, _, _ := compactionSession(t, config, env)
		srv.View = "v0.21.5"
		arg := `maxAPICalls: 5`
		if model != "" {
			arg += fmt.Sprintf(`, model: %q`, model)
		}
		res, err := srv.Query(ctx, `{llm(`+arg+`) {withPrompt(prompt: "task") {loop {lastReply}}}}`, nil)
		require.NoError(t, err)
		require.Contains(t, fmt.Sprint(res), "done")
		require.Len(t, requests(), 5)
		require.False(t, strings.Contains(strings.Join(requests(), ""), "CONTEXT CHECKPOINT COMPACTION"))
	}
}
