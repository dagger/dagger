package schema

import (
	"context"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/util/gitutil"
)

// A call that every session finds by its key, as a module function's is, runs again
// in another session if what it called reads something that can have changed, and
// not if its arguments name it. A read that failed counts, and what the call made of
// the failure, unless nothing outside was asked.
func TestACallRunsAgainForWhatItsCallsReadOfTheWorld(t *testing.T) {
	t.Parallel()
	checksum := httpChecksumArg(digest.FromString(httpChecksumBody).String())
	atCommit := dagql.NamedInput{Name: "commit", Value: dagql.String(strings.Repeat("a", 40))}

	for name, tc := range map[string]struct {
		// read is what the call does, and returns.
		read func(ctx context.Context, e *transferTestEngine, origin *httpChecksumOrigin) (string, error)
		// down is whether the origin is, in the first session.
		down        bool
		first, then string
		again       bool
	}{
		"a URL": {
			read: func(ctx context.Context, e *transferTestEngine, origin *httpChecksumOrigin) (string, error) {
				_, err := httpSelect(e, ctx, origin.url)
				return "body", err
			},
			first: "body", then: "body", again: true,
		},
		"a URL whose checksum names the body": {
			read: func(ctx context.Context, e *transferTestEngine, origin *httpChecksumOrigin) (string, error) {
				_, err := httpSelect(e, ctx, origin.url, checksum)
				return "body", err
			},
			first: "body", then: "body",
		},
		"a URL that can be signed, with a checksum": {
			read: func(ctx context.Context, e *transferTestEngine, origin *httpChecksumOrigin) (string, error) {
				_, err := httpSelect(e, ctx, origin.url+"?signature=valid", checksum)
				return "body", err
			},
			first: "body", then: "body", again: true,
		},
		"a URL whose checksum names the body, when it can't be had": {
			read: func(ctx context.Context, e *transferTestEngine, origin *httpChecksumOrigin) (string, error) {
				if _, err := httpSelect(e, ctx, origin.url, checksum); err != nil {
					return "fallback", nil //nolint:nilerr // the run makes do without
				}
				return "body", nil
			},
			down:  true,
			first: "fallback", then: "body", again: true,
		},
		"a checksum that is none": {
			read: func(ctx context.Context, e *transferTestEngine, origin *httpChecksumOrigin) (string, error) {
				if _, err := httpSelect(e, ctx, origin.url, httpChecksumArg("not a digest")); err != nil {
					return "fallback", nil //nolint:nilerr // the run makes do without
				}
				return "body", nil
			},
			first: "fallback", then: "fallback",
		},
		"a Git URL with no scheme": {
			read:  gitWithNoScheme(answeredGitURL),
			first: "repository", then: "repository", again: true,
		},
		"a Git URL with no scheme, at a commit": {
			read:  gitWithNoScheme(answeredGitURL, atCommit),
			first: "repository", then: "repository", again: true,
		},
		"a Git URL with no scheme, which no remote answers": {
			read:  gitWithNoScheme("127.0.0.1:1/owner/repo"),
			first: "fallback", then: "fallback", again: true,
		},
		"a Git URL with no scheme, at a commit, which no remote answers": {
			read:  gitWithNoScheme("127.0.0.1:1/owner/repo", atCommit),
			first: "fallback", then: "fallback", again: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newTransferTestEngine(t, transferTestSalt(t))
			origin := newHTTPChecksumOrigin(t)
			origin.down.Store(tc.down)
			runs := 0
			dagql.Fields[*core.Query]{
				dagql.Func("readsTheWorld", func(ctx context.Context, _ *core.Query, _ struct{}) (dagql.String, error) {
					runs++
					out, err := tc.read(ctx, e, origin)
					return dagql.String(out), err
				}),
			}.Install(e.dag)
			call := func(ctx context.Context) string {
				var out dagql.String
				require.NoError(t, e.dag.Select(ctx, e.dag.Root(), &out, dagql.Selector{Field: "readsTheWorld"}))
				return out.String()
			}

			a := httpSession(t, e, "a")
			require.Equal(t, tc.first, call(a))
			origin.down.Store(false)
			require.Equal(t, tc.first, call(a), "its session has seen it")
			require.Equal(t, 1, runs)
			require.Equal(t, tc.then, call(httpSession(t, e, "b")))
			if tc.again {
				require.Equal(t, 2, runs, "another session looks for itself")
			} else {
				require.Equal(t, 1, runs, "another session is answered with it")
			}
		})
	}
}

// answeredGitURL is a Git URL with no scheme, whose first candidate each session of
// gitWithNoScheme has a listing of.
const answeredGitURL = "example.com/owner/repo"

// gitWithNoScheme makes a repository of the URL.
func gitWithNoScheme(url string, args ...dagql.NamedInput) func(context.Context, *transferTestEngine, *httpChecksumOrigin) (string, error) {
	return func(ctx context.Context, e *transferTestEngine, _ *httpChecksumOrigin) (string, error) {
		answered, err := gitutil.ParseURL("https://" + answeredGitURL)
		if err != nil {
			return "", err
		}
		listing := &gitutil.Remote{Refs: []*gitutil.Ref{{Name: "HEAD", SHA: strings.Repeat("b", 40)}}}
		if err := (&core.RemoteGitRepository{URL: answered}).PrimeRemote(ctx, listing); err != nil {
			return "", err
		}
		var repo dagql.ObjectResult[*core.GitRepository]
		if err := e.dag.Select(ctx, e.dag.Root(), &repo, dagql.Selector{
			Field: "git",
			Args:  append([]dagql.NamedInput{{Name: "url", Value: dagql.String(url)}}, args...),
		}); err != nil {
			return "fallback", nil //nolint:nilerr // the run makes do without
		}
		return "repository", nil
	}
}

// A call that reads what an agent is at runs again whenever it is made, in the same
// session too.
func TestACallThatReadsAnAgentRunsAgain(t *testing.T) {
	t.Parallel()
	for name, read := range map[string]func(ctx context.Context, srv *dagql.Server, agent dagql.ObjectResult[*core.Agent]) error{
		"its state": func(ctx context.Context, srv *dagql.Server, agent dagql.ObjectResult[*core.Agent]) error {
			var state core.AgentState
			return srv.Select(ctx, agent, &state, dagql.Selector{Field: "state"})
		},
		"its conversation, which keys the read": func(ctx context.Context, srv *dagql.Server, agent dagql.ObjectResult[*core.Agent]) error {
			var usage dagql.ObjectResult[*core.LLMTokenUsage]
			return srv.Select(ctx, agent, &usage, dagql.Selector{Field: "tokenUsage"})
		},
		"an agent that is gone": func(ctx context.Context, srv *dagql.Server, _ dagql.ObjectResult[*core.Agent]) error {
			var agent dagql.ObjectResult[*core.Agent]
			require.Error(t, srv.Select(ctx, srv.Root(), &agent, dagql.Selector{
				Field: "agent",
				Args:  []dagql.NamedInput{{Name: "handle", Value: dagql.String("gone")}},
			}))
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cache, err := dagql.NewCache(t.Context(), "", nil, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
			ctx, srv, _ := agentIdentitySession(t, cache, "agent-session")
			agent, err := spawnIdentityAgent(ctx, srv, agentIdentityLLM(t, ctx, srv), dagql.NamedInput{Name: "name", Value: dagql.Opt(dagql.String("worker"))})
			require.NoError(t, err)

			runs := 0
			dagql.Fields[*core.Query]{
				dagql.Func("readsAnAgent", func(ctx context.Context, _ *core.Query, _ struct{}) (dagql.Boolean, error) {
					runs++
					return true, read(ctx, srv, agent)
				}),
			}.Install(srv)
			for i := range 2 {
				var out dagql.Boolean
				require.NoError(t, srv.Select(ctx, srv.Root(), &out, dagql.Selector{Field: "readsAnAgent"}))
				require.Equal(t, i+1, runs)
			}
		})
	}
}
