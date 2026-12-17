package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/session/prompt"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// unaskedPromptServer is an owner's attachable that must not be asked: its
// prompts go to the queue.
type unaskedPromptServer struct {
	prompt.UnimplementedPromptServer
	t *testing.T
}

func (p unaskedPromptServer) PromptAsk(context.Context, *prompt.AskRequest) (*prompt.AskResponse, error) {
	p.t.Error("the attachable of a client answering from its queue was asked")
	return nil, context.Canceled
}

func (p unaskedPromptServer) PromptApproval(context.Context, *prompt.ApprovalRequest) (*prompt.ApprovalResponse, error) {
	p.t.Error("the attachable of a client answering from its queue was asked")
	return nil, context.Canceled
}

// newPromptQueueTestSession is a session whose owner opted in to the prompt
// queue.
func newPromptQueueTestSession(t *testing.T) (*approvalTestSession, *promptQueue) {
	t.Helper()
	s := newApprovalTestSession(t, func(srv *grpc.Server) { prompt.RegisterPromptServer(srv, &unaskedPromptServer{t: t}) })
	s.owner.clientMetadata.PromptQueue = true
	s.owner.clientMetadata.ClientSecretToken = "owner-token"
	return s, s.owner.promptQueue()
}

// awaitPrompts waits for n prompts to be pending, and returns them.
func awaitPrompts(t *testing.T, q *promptQueue, n int) []queuedPrompt {
	t.Helper()
	var prompts []queuedPrompt
	require.Eventually(t, func() bool {
		prompts = q.list()
		return len(prompts) == n
	}, 10*time.Second, 5*time.Millisecond)
	return prompts
}

// answerPrompt posts body as the answer to prompt id, as the owner.
func answerPrompt(t *testing.T, s *approvalTestSession, id, body string) (int, string) {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, promptQueuePath+"/"+id, strings.NewReader(body))
	httpHandlerFunc(s.srv.servePromptQueueHTTP, s.owner.clientRecord).ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

type promptResult[T any] struct {
	value T
	err   error
}

// async runs fn, returning where its result arrives.
func async[T any](fn func() (T, error)) <-chan promptResult[T] {
	ch := make(chan promptResult[T], 1)
	go func() {
		v, err := fn()
		ch <- promptResult[T]{v, err}
	}()
	return ch
}

func TestPromptQueueApproval(t *testing.T) {
	s, q := newPromptQueueTestSession(t)
	staff := sessionTestModuleResultWithGitSource(t, "staff", "https://github.com/org/staff", testStaffPin)
	module := s.client("module", staff, &core.FunctionCall{ParentName: "Staff", Name: "gh"}, "owner")
	ctx := core.AgentToContext(s.ctx(module), testAgent(t, "agent-1", "worker"))

	push := approvalSpec{Kind: "test-push", Subject: "remote @ ref", Question: "Allow push to remote @ ref", Action: "Push to remote @ ref", Danger: true}
	result := async(func() (bool, error) { return s.request(ctx, module, push) })
	p := awaitPrompts(t, q, 1)[0]
	require.Equal(t, "approval", p.Type)
	require.Equal(t, "test-push", p.Kind)
	require.Equal(t, `Allow push to remote @ ref (requested by agent "worker", module "staff", function "Staff.gh")?`, p.Message)
	require.Equal(t, &queuedPromptRequester{
		AgentName: "worker", AgentHandle: "agent-1",
		Module: "staff", ModuleRef: "https://github.com/org/staff@" + testStaffPin,
		Function: "Staff.gh",
	}, p.Requester)
	require.Equal(t, &queuedApproval{Question: "Push to remote @ ref?", Subject: "remote @ ref", Danger: true,
		Decisions: []string{"deny", "once", "session"}}, p.Approval, "a dangerous operation is never offered forever")
	require.Empty(t, p.PersistentKey)
	require.False(t, p.CreatedAt.IsZero())

	code, body := answerPrompt(t, s, p.ID, `{"approval":"forever"}`)
	require.Equal(t, http.StatusBadRequest, code, body)
	code, body = answerPrompt(t, s, p.ID, `{"boolean":true}`)
	require.Equal(t, http.StatusBadRequest, code, body)
	require.Len(t, q.list(), 1, "an invalid answer leaves the prompt pending")

	code, body = answerPrompt(t, s, p.ID, `{"approval":"deny"}`)
	require.Equal(t, http.StatusNoContent, code, body)
	res := <-result
	require.NoError(t, res.err)
	require.False(t, res.value, "denied")
	require.Empty(t, q.list())

	code, _ = answerPrompt(t, s, p.ID, `{"approval":"once"}`)
	require.Equal(t, http.StatusConflict, code, "the first answer wins")
	code, _ = answerPrompt(t, s, "nope", `{"approval":"once"}`)
	require.Equal(t, http.StatusNotFound, code)

	// A denial is not remembered: asking again queues again.
	result = async(func() (bool, error) { return s.request(ctx, module, push) })
	p = awaitPrompts(t, q, 1)[0]
	code, body = answerPrompt(t, s, p.ID, `{"approval":"once"}`)
	require.Equal(t, http.StatusNoContent, code, body)
	res = <-result
	require.NoError(t, res.err)
	require.True(t, res.value)
}

func TestPromptQueueApprovalForever(t *testing.T) {
	s, q := newPromptQueueTestSession(t)
	module := s.client("module", sessionTestModuleResultWithGitSource(t, "staff", "https://github.com/org/staff", testStaffPin), nil, "owner")
	ctx := s.ctx(module)
	read := testReadSpec("thing")
	result := async(func() (bool, error) { return s.request(ctx, module, read) })
	p := awaitPrompts(t, q, 1)[0]
	require.Equal(t, `approval:v2:"test-read":"https://github.com/org/staff|staff":"thing"`, p.PersistentKey)
	require.Equal(t, []string{"deny", "once", "session", "forever"}, p.Approval.Decisions)
	code, body := answerPrompt(t, s, p.ID, `{"approval":"forever"}`)
	require.Equal(t, http.StatusNoContent, code, body)
	res := <-result
	require.NoError(t, res.err)
	require.True(t, res.value)

	// The engine holds it as a session grant: not asked again this session.
	allowed, err := s.request(ctx, module, read)
	require.NoError(t, err)
	require.True(t, allowed)
	require.Empty(t, q.list())

	// And the queue itself hands the broker a session grant.
	decision := async(func() (prompt.ApprovalDecision, error) {
		return q.approve(t.Context(), &prompt.ApprovalRequest{Kind: "k", Prompt: "ok?", PersistentKey: "key"})
	})
	p = awaitPrompts(t, q, 1)[0]
	code, body = answerPrompt(t, s, p.ID, `{"approval":"forever"}`)
	require.Equal(t, http.StatusNoContent, code, body)
	d := <-decision
	require.NoError(t, d.err)
	require.Equal(t, prompt.APPROVAL_ALLOW_SESSION, d.value)
}

func TestPromptQueueAsks(t *testing.T) {
	for _, tc := range []struct {
		name    string
		req     *core.PromptRequest
		check   func(*testing.T, queuedPrompt)
		invalid []string
		answer  string
		want    *core.PromptAnswer
	}{
		{
			name: "boolean",
			req:  &core.PromptRequest{Kind: "test", Title: "Proceed?", Message: "Shall **we**?", Boolean: &core.PromptBoolean{Default: true}},
			check: func(t *testing.T, p queuedPrompt) {
				require.Equal(t, "Proceed?", p.Title)
				require.Equal(t, "Shall **we**?", p.Message)
				require.Equal(t, &queuedBoolean{Default: true}, p.Boolean)
			},
			invalid: []string{`{"string":"yes"}`, `{"boolean":"yes"}`, `{}`, `{"boolean":true,"string":""}`, `{"boolean":true,"extra":1}`, `not json`},
			answer:  `{"boolean":false}`,
			want:    &core.PromptAnswer{Boolean: false},
		},
		{
			name: "string",
			req:  &core.PromptRequest{Message: "Name?", Text: &core.PromptText{Default: "x", Multiline: true}},
			check: func(t *testing.T, p queuedPrompt) {
				require.Equal(t, &queuedString{Default: "x", Multiline: true}, p.String)
			},
			invalid: []string{`{"secret":"x"}`, `{"approval":"once"}`},
			answer:  `{"string":"line 1\nline 2"}`,
			want:    &core.PromptAnswer{Text: "line 1\nline 2"},
		},
		{
			name: "secret",
			req:  &core.PromptRequest{Message: "Token?", Secret: &core.PromptSecret{}},
			check: func(t *testing.T, p queuedPrompt) {
				require.Equal(t, &queuedSecret{}, p.Secret)
				require.Empty(t, p.PersistentKey)
			},
			invalid: []string{`{"string":"s3cr3t"}`},
			answer:  `{"secret":"s3cr3t"}`,
			want:    &core.PromptAnswer{Secret: []byte("s3cr3t")},
		},
		{
			name: "choice",
			req:  testChoicePrompt(),
			check: func(t *testing.T, p queuedPrompt) {
				require.Equal(t, &queuedChoice{
					Choices: []queuedChoiceOption{
						{ID: "pg", Label: `Postgres\x1b[2J`, Description: "Relational.\nBattle-tested\\u202e"},
						{ID: "sqlite", Label: "SQLite", Description: "Embedded."},
					},
					Default: "sqlite", Recommended: "sqlite", AllowOther: true, AllowNotes: true,
				}, p.Choice, "the request as the broker escaped it")
			},
			invalid: []string{`{"choice":{"id":"mysql"}}`, `{"choice":{"id":"pg","other":"MySQL"}}`, `{"choice":{}}`, `{"choice":"pg"}`},
			answer:  `{"choice":{"id":"pg","notes":"we know it"}}`,
			want:    &core.PromptAnswer{Choice: "pg", Notes: "we know it"},
		},
		{
			name: "choice without other or notes",
			req:  testSelectPrompt(),
			check: func(t *testing.T, p queuedPrompt) {
				require.False(t, p.Choice.AllowOther)
				require.False(t, p.Choice.AllowNotes)
			},
			invalid: []string{`{"choice":{"other":"d"}}`, `{"choice":{"id":"a","notes":"n"}}`},
			answer:  `{"choice":{"id":"b"}}`,
			want:    &core.PromptAnswer{Choice: "b"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, q := newPromptQueueTestSession(t)
			result := async(func() (*core.PromptAnswer, error) { return s.srv.Prompt(s.ctx(s.owner), tc.req) })
			p := awaitPrompts(t, q, 1)[0]
			require.Equal(t, strings.Fields(tc.name)[0], p.Type)
			tc.check(t, p)
			for _, body := range tc.invalid {
				code, msg := answerPrompt(t, s, p.ID, body)
				require.Equal(t, http.StatusBadRequest, code, "%s: %s", body, msg)
			}
			code, msg := answerPrompt(t, s, p.ID, tc.answer)
			require.Equal(t, http.StatusNoContent, code, msg)
			res := <-result
			require.NoError(t, res.err)
			require.Equal(t, tc.want, res.value)
		})
	}
}

func TestPromptQueueCanceled(t *testing.T) {
	s, q := newPromptQueueTestSession(t)
	_, events, unsubscribe := q.subscribe()
	defer unsubscribe()

	ctx, cancel := context.WithCancel(s.ctx(s.owner))
	result := async(func() (*core.PromptAnswer, error) {
		return s.srv.Prompt(ctx, &core.PromptRequest{Message: "ok?", Boolean: &core.PromptBoolean{}})
	})
	p := awaitPrompts(t, q, 1)[0]
	require.Equal(t, "added", (<-events).name)
	cancel()
	res := <-result
	require.ErrorIs(t, res.err, context.Canceled)
	require.NotErrorIs(t, res.err, core.ErrPromptNotInteractive)
	require.Empty(t, q.list(), "a canceled prompt leaves the queue")
	ev := <-events
	require.Equal(t, promptQueueEvent{name: "removed", data: queuedPromptRemoved{ID: p.ID, Reason: "canceled"}}, ev)
	code, _ := answerPrompt(t, s, p.ID, `{"boolean":true}`)
	require.Equal(t, http.StatusConflict, code)
}

// Requests for the same grant share one prompt; the first asker giving up
// does not fail the others, which are asked again.
func TestPromptQueueApprovalFirstAskerCanceled(t *testing.T) {
	s, q := newPromptQueueTestSession(t)
	module := s.client("module", sessionTestModuleResultWithGitSource(t, "staff", "https://github.com/org/staff", testStaffPin), nil, "owner")
	first, cancel := context.WithCancel(s.ctx(module))
	a := async(func() (bool, error) { return s.request(first, module, testReadSpec("thing")) })
	p := awaitPrompts(t, q, 1)[0]
	b := async(func() (bool, error) { return s.request(s.ctx(module), module, testReadSpec("thing")) })
	cancel()
	require.ErrorIs(t, (<-a).err, context.Canceled)
	var again queuedPrompt
	require.Eventually(t, func() bool {
		prompts := q.list()
		if len(prompts) != 1 || prompts[0].ID == p.ID {
			return false
		}
		again = prompts[0]
		return true
	}, 10*time.Second, 5*time.Millisecond, "the second asker is asked again")
	code, body := answerPrompt(t, s, again.ID, `{"approval":"session"}`)
	require.Equal(t, http.StatusNoContent, code, body)
	res := <-b
	require.NoError(t, res.err)
	require.True(t, res.value)
}

func TestPromptQueueOptIn(t *testing.T) {
	asked := &approvalPromptServer{decide: func(*prompt.ApprovalRequest) prompt.ApprovalDecision { return prompt.APPROVAL_ALLOW_ONCE }}
	s := newApprovalTestSession(t, func(srv *grpc.Server) { prompt.RegisterPromptServer(srv, asked) })
	require.Nil(t, s.owner.promptQueue(), "not opted in")
	allowed, err := s.request(s.ctx(s.owner), s.owner, testReadSpec("thing"))
	require.NoError(t, err)
	require.True(t, allowed)
	require.Len(t, asked.asked(), 1, "a client that did not opt in is asked as before")

	s.owner.clientMetadata.ClientSecretToken = "owner-token"
	_, err = s.srv.promptQueueRecord("owner", "session", "owner-token")
	require.Equal(t, http.StatusForbidden, err.(httpError).code)
	s.owner.clientMetadata.PromptQueue = true
	_, err = s.srv.promptQueueRecord("owner", "session", "wrong")
	require.Equal(t, http.StatusUnauthorized, err.(httpError).code)
	record, err := s.srv.promptQueueRecord("owner", "session", "owner-token")
	require.NoError(t, err)
	require.Equal(t, "owner", record.clientID)

	// A nested client never opts in, whatever it or its base says.
	h := (&engine.ClientMetadata{ClientID: "nested", PromptQueue: true}).AppendToHTTPHeaders(http.Header{})
	md := nestedClientMetadataForRequest(h, &engine.ClientMetadata{ClientID: "nested", PromptQueue: true})
	require.False(t, md.PromptQueue)

	// Once the owner opts in, a module's request is queued for it.
	module := s.client("module", sessionTestModuleResultWithGitSource(t, "staff", "https://github.com/org/staff", testStaffPin), nil, "owner")
	result := async(func() (bool, error) { return s.request(s.ctx(module), module, testReadSpec("other")) })
	p := awaitPrompts(t, s.owner.promptQueue(), 1)[0]
	require.Empty(t, s.sess.promptQueues.forClient("module").list())
	require.Len(t, asked.asked(), 1, "the attachable is not asked once the owner opted in")
	code, body := answerPrompt(t, s, p.ID, `{"approval":"once"}`)
	require.Equal(t, http.StatusNoContent, code, body)
	require.NoError(t, (<-result).err)
}

// A CLI connecting through the opted-in session's port is a child the
// session's attachables serve: its prompts, and its modules', go to the
// session's queue, as they would go to the session's attachable.
func TestPromptQueueChildCLI(t *testing.T) {
	s, q := newPromptQueueTestSession(t)
	cli := s.client("cli", dagql.ObjectResult[*core.Module]{}, nil, "owner")
	cli.attachablesClientID = "owner"
	module := s.client("module", sessionTestModuleResultWithGitSource(t, "staff", "https://github.com/org/staff", testStaffPin), nil, "owner", "cli")
	result := async(func() (*core.PromptAnswer, error) {
		return s.srv.Prompt(s.ctx(module), &core.PromptRequest{Message: "ok?", Boolean: &core.PromptBoolean{}})
	})
	p := awaitPrompts(t, q, 1)[0]
	require.Equal(t, "staff", p.Requester.Module)
	require.Empty(t, s.sess.promptQueues.forClient("cli").list())
	code, body := answerPrompt(t, s, p.ID, `{"boolean":true}`)
	require.Equal(t, http.StatusNoContent, code, body)
	res := <-result
	require.NoError(t, res.err)
	require.True(t, res.value.Boolean)
}

func TestPromptQueueList(t *testing.T) {
	s, q := newPromptQueueTestSession(t)
	for i, msg := range []string{"first?", "second?"} {
		_ = async(func() (*core.PromptAnswer, error) {
			return s.srv.Prompt(s.ctx(s.owner), &core.PromptRequest{Message: msg, Boolean: &core.PromptBoolean{}})
		})
		// Each pass waits for its own prompt before it asks the next, so
		// i+1 prompts are pending. The count must not come from the queue:
		// the prompt may already be queued when it is read.
		awaitPrompts(t, q, i+1)
	}
	w := httptest.NewRecorder()
	httpHandlerFunc(s.srv.servePromptQueueHTTP, s.owner.clientRecord).ServeHTTP(w, httptest.NewRequest(http.MethodGet, promptQueuePath, nil))
	require.Equal(t, http.StatusOK, w.Code)
	var list struct {
		Prompts []map[string]any `json:"prompts"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list))
	require.Len(t, list.Prompts, 2)
	require.Equal(t, "first?", list.Prompts[0]["message"], "oldest first")
	require.Equal(t, "second?", list.Prompts[1]["message"])
	require.Equal(t, map[string]any{"default": false}, list.Prompts[0]["boolean"])
	for _, key := range []string{"id", "type", "createdAt"} {
		require.Contains(t, list.Prompts[0], key)
	}

	w = httptest.NewRecorder()
	httpHandlerFunc(s.srv.servePromptQueueHTTP, s.owner.clientRecord).ServeHTTP(w, httptest.NewRequest(http.MethodDelete, promptQueuePath, nil))
	require.Equal(t, http.StatusMethodNotAllowed, w.Code)
}

func TestPromptQueueEvents(t *testing.T) {
	s, q := newPromptQueueTestSession(t)
	first := async(func() (*core.PromptAnswer, error) {
		return s.srv.Prompt(s.ctx(s.owner), &core.PromptRequest{Message: "first?", Boolean: &core.PromptBoolean{}})
	})
	pending := awaitPrompts(t, q, 1)[0]

	ts := httptest.NewServer(httpHandlerFunc(s.srv.servePromptQueueHTTP, s.owner.clientRecord))
	defer ts.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+promptQueuePath, nil)
	require.NoError(t, err)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := ts.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))

	lines := bufio.NewScanner(resp.Body)
	next := func() (string, map[string]any) {
		t.Helper()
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
		require.NoError(t, lines.Err())
		t.Fatal("stream ended")
		return "", nil
	}

	name, data := next()
	require.Equal(t, "added", name, "the stream starts with what is pending")
	require.Equal(t, pending.ID, data["id"])

	second := async(func() (*core.PromptAnswer, error) {
		return s.srv.Prompt(s.ctx(s.owner), &core.PromptRequest{Message: "second?", Text: &core.PromptText{}})
	})
	name, data = next()
	require.Equal(t, "added", name)
	require.Equal(t, "second?", data["message"])
	require.Equal(t, "string", data["type"])
	secondID := data["id"].(string)

	code, body := answerPrompt(t, s, pending.ID, `{"boolean":true}`)
	require.Equal(t, http.StatusNoContent, code, body)
	name, data = next()
	require.Equal(t, "removed", name)
	require.Equal(t, map[string]any{"id": pending.ID, "reason": "answered"}, data)
	res := <-first
	require.NoError(t, res.err)
	require.True(t, res.value.Boolean)

	code, body = answerPrompt(t, s, secondID, `{"string":"hi"}`)
	require.Equal(t, http.StatusNoContent, code, body)
	name, data = next()
	require.Equal(t, "removed", name)
	require.Equal(t, secondID, data["id"])
	require.Equal(t, "hi", (<-second).value.Text)
}
