package core

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// queueSession is a `dagger session --prompt-queue` started by the test, as
// a headless service such as fab starts one, which answers its prompts over
// the session port (/v1/prompts).
type queueSession struct {
	t     *testctx.T
	port  int
	token string
}

func startQueueSession(ctx context.Context, t *testctx.T, workdir string) *queueSession {
	t.Helper()
	cmd := hostDaggerCommand(ctx, t, workdir, "session", "--prompt-queue")
	// A session of its own, as on a host: not nested in the test's.
	cmd.Env = nil
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if key == "DAGGER_SESSION_PORT" || key == "DAGGER_SESSION_TOKEN" {
			continue
		}
		cmd.Env = append(cmd.Env, entry)
	}
	// The session lives until its stdin closes, at the end of the test.
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = stdin.Close() })
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	var stderr safeBuffer
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Start())
	line, err := bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err, "session params; stderr: %s", stderr.String())
	var params struct {
		Port         int    `json:"port"`
		SessionToken string `json:"session_token"`
	}
	require.NoError(t, json.Unmarshal([]byte(line), &params))
	return &queueSession{t: t, port: params.Port, token: params.SessionToken}
}

// Do, Host and Close make the session an engine connection for a client.
func (s *queueSession) Do(r *http.Request) (*http.Response, error) {
	r.SetBasicAuth(s.token, "")
	return http.DefaultClient.Do(r)
}

func (s *queueSession) Host() string { return fmt.Sprintf("127.0.0.1:%d", s.port) }

func (s *queueSession) Close() error { return nil }

func (s *queueSession) request(ctx context.Context, method, path, body string) *http.Response {
	s.t.Helper()
	req, err := http.NewRequestWithContext(ctx, method, "http://"+s.Host()+path, strings.NewReader(body))
	require.NoError(s.t, err)
	resp, err := s.Do(req)
	require.NoError(s.t, err)
	return resp
}

// awaitPrompt waits for a pending prompt of type typ, and returns it.
func (s *queueSession) awaitPrompt(ctx context.Context, typ string) map[string]any {
	s.t.Helper()
	var found map[string]any
	require.Eventually(s.t, func() bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+s.Host()+"/v1/prompts", nil)
		if err != nil {
			return false
		}
		resp, err := s.Do(req)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		var list struct {
			Prompts []map[string]any `json:"prompts"`
		}
		if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&list) != nil {
			return false
		}
		for _, p := range list.Prompts {
			if p["type"] == typ {
				found = p
				return true
			}
		}
		return false
	}, 5*time.Minute, 100*time.Millisecond, "no %s prompt queued", typ)
	return found
}

func (s *queueSession) answer(ctx context.Context, id any, body string) int {
	s.t.Helper()
	resp := s.request(ctx, http.MethodPost, fmt.Sprintf("/v1/prompts/%s", id), body)
	defer resp.Body.Close()
	msg, _ := io.ReadAll(resp.Body)
	s.t.Logf("answer %s: %d %s", body, resp.StatusCode, msg)
	return resp.StatusCode
}

func (PromptSuite) TestQueue(ctx context.Context, t *testctx.T) {
	s := startQueueSession(ctx, t, t.TempDir())
	c := connect(ctx, t, dagger.WithConn(s))

	t.Run("choice", func(ctx context.Context, t *testctx.T) {
		// Through the session port, as a stream of events.
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+s.Host()+"/v1/prompts", nil)
		require.NoError(t, err)
		req.Header.Set("Accept", "text/event-stream")
		stream, err := s.Do(req)
		require.NoError(t, err)
		defer stream.Body.Close()
		require.Equal(t, http.StatusOK, stream.StatusCode)
		lines := bufio.NewScanner(stream.Body)
		nextEvent := func() (string, map[string]any) {
			var name string
			var data map[string]any
			for lines.Scan() {
				line := lines.Text()
				switch {
				case strings.HasPrefix(line, "event: "):
					name = strings.TrimPrefix(line, "event: ")
				case strings.HasPrefix(line, "data: "):
					require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &data))
				case line == "" && name != "":
					return name, data
				}
			}
			t.Fatalf("event stream ended: %v", lines.Err())
			return "", nil
		}

		type answer struct {
			Prompt struct {
				WithChoice struct {
					WithChoice struct {
						Choice struct{ Choice, Notes string }
					}
				}
			}
		}
		asked := make(chan error, 1)
		var got answer
		go func() {
			asked <- c.Do(ctx, &dagger.Request{
				Query: `{ prompt(message: "Which database?") { withChoice(id: "pg", label: "Postgres") {
					withChoice(id: "sqlite", label: "SQLite", recommended: true) { choice(allowNotes: true) { choice notes } } } } }`,
			}, &dagger.Response{Data: &got})
		}()
		name, p := nextEvent()
		require.Equal(t, "added", name)
		require.Equal(t, "choice", p["type"])
		require.Equal(t, "Which database?", p["message"])
		choice := p["choice"].(map[string]any)
		require.Equal(t, "sqlite", choice["recommended"])
		require.Len(t, choice["choices"], 2)

		require.Equal(t, http.StatusBadRequest, s.answer(ctx, p["id"], `{"choice":{"id":"mysql"}}`))
		require.Equal(t, http.StatusNoContent, s.answer(ctx, p["id"], `{"choice":{"id":"pg","notes":"we run it"}}`))
		require.Equal(t, http.StatusConflict, s.answer(ctx, p["id"], `{"choice":{"id":"sqlite"}}`))
		name, removed := nextEvent()
		require.Equal(t, "removed", name)
		require.Equal(t, map[string]any{"id": p["id"], "reason": "answered"}, removed)
		require.NoError(t, <-asked)
		require.Equal(t, "pg", got.Prompt.WithChoice.WithChoice.Choice.Choice)
		require.Equal(t, "we run it", got.Prompt.WithChoice.WithChoice.Choice.Notes)
	})

	t.Run("delegated git push", func(ctx context.Context, t *testctx.T) {
		service, url := gitService(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("base", "base"))
		_, err := service.Start(ctx)
		require.NoError(t, err)
		source := core.NewQuery(c).Git(url, core.GitOpts{ExperimentalServiceHost: service}).Branch("main")
		sha, err := source.CommitSHA(ctx)
		require.NoError(t, err)
		sourceID, err := source.ID(ctx)
		require.NoError(t, err)
		mod := core.NewQuery(c).Directory().
			WithNewFile("dagger.json", `{"name":"pusher","sdk":"go","engineVersion":"v1.0.0-0"}`).
			WithNewFile("main.go", `package main
import (
  "context"
  "dagger/pusher/internal/dagger/core"
)
type Pusher struct{}
func (m *Pusher) Push(ctx context.Context, source *core.GitRef, remote, branch string) (string, error) {
  return source.Push(core.GitRefPushOpts{To: dag.Git(remote), Branch: branch}).Sha(ctx)
}
`)
		require.NoError(t, mod.AsModule().Serve(ctx))
		push := func(branch string) <-chan error {
			done := make(chan error, 1)
			go func() {
				var response any
				done <- c.Do(ctx, &dagger.Request{
					Query:     `query($source: ID!, $remote: String!, $branch: String!) { pusher { push(source:$source, remote:$remote, branch:$branch) } }`,
					Variables: map[string]any{"source": sourceID, "remote": url, "branch": branch},
				}, &dagger.Response{Data: &response})
			}()
			return done
		}

		// A tag always asks: the session's owner answers from its queue.
		pushed := push("refs/tags/approved")
		p := s.awaitPrompt(ctx, "approval")
		require.True(t, strings.HasPrefix(p["kind"].(string), "git-"), "kind: %v", p["kind"])
		require.Contains(t, p["message"], "refs/tags/approved")
		require.Equal(t, "pusher", p["requester"].(map[string]any)["module"])
		require.Equal(t, http.StatusNoContent, s.answer(ctx, p["id"], `{"approval":"once"}`))
		require.NoError(t, <-pushed)
		require.Equal(t, sha, pushRemoteSHA(ctx, t, c, service, url, "refs/tags/approved"))

		denied := push("refs/tags/denied")
		p = s.awaitPrompt(ctx, "approval")
		require.Contains(t, p["message"], "refs/tags/denied")
		require.Equal(t, http.StatusNoContent, s.answer(ctx, p["id"], `{"approval":"deny"}`))
		require.ErrorContains(t, <-denied, "permission denied")
		require.Empty(t, pushRemoteSHA(ctx, t, c, service, url, "refs/tags/denied"))
	})
}
