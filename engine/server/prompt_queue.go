package server

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dagger/dagger/engine/session/prompt"
)

// The prompt queue lets a client answer the prompts it owns over HTTP, at its
// own pace, instead of through its Prompt attachable: for a long-running
// headless client, such as a service starting `dagger session
// --prompt-queue` and showing the questions in its own UI.
//
// A client opts in when it connects (engine.ClientMetadata.PromptQueue,
// sealed with the rest of its metadata, so a module cannot opt in). When the
// prompt broker resolves such a client as the owner of an approval
// (requestApproval) or a question (Server.Prompt), or a client its
// attachables serve (such as a CLI connecting through its session port), it
// queues the request for that client instead of calling its attachable. A
// queued prompt waits until it is answered or the call that asked is
// canceled, however long that takes. Clients that did not opt in are asked
// as before.
//
// The client reads and answers its own queue, beside its other /v1 session
// endpoints and with the same authentication (its session and client IDs and
// secret token, as `dagger session`'s proxy sends them):
//
//	GET  /v1/prompts       {"prompts": [<prompt>, ...]}, oldest first.
//	                       With "Accept: text/event-stream", an SSE stream
//	                       instead: an "added" event (data: <prompt>) for each
//	                       prompt pending when it starts, then one per prompt
//	                       queued, and a "removed" event (data: {"id",
//	                       "reason": "answered"|"canceled"}) for each prompt
//	                       answered or canceled. Comment lines keep it alive.
//	POST /v1/prompts/{id}  answers the prompt: 204 when accepted; 400 when the
//	                       body does not answer the question (it stays
//	                       pending); 404 for an unknown ID; 409 when it was
//	                       already answered or canceled (the first answer
//	                       wins).
//
// A <prompt> is:
//
//	{
//	  "id": "...",
//	  "type": "boolean" | "string" | "secret" | "choice" | "approval",
//	  "kind": what is asked about, e.g. "git-push", "llm", "prompt",
//	  "title": a brief title, possibly empty,
//	  "message": the question (Markdown for asks; for approvals, the text
//	             naming who asks),
//	  "requester": {"agentName", "agentHandle", "module", "moduleRef",
//	                "function"} as the engine resolved them,
//	  "traceId", "spanId": the call that asks,
//	  "persistentKey": set when an answer may be remembered beyond the
//	                   session, by the client, under this key,
//	  "createdAt": RFC 3339 time,
//	  and, for its type, one of:
//	  "boolean":  {"default": bool}
//	  "string":   {"default": "...", "multiline": bool}
//	  "secret":   {"multiline": bool}
//	  "choice":   {"choices": [{"id", "label", "description"}], "default",
//	               "recommended", "allowOther": bool, "allowNotes": bool}
//	  "approval": {"question", "subject", "danger": bool, "decisions":
//	               ["deny", "once", "session"(, "forever")]}
//	}
//
// An answer is a JSON object with the one field of the prompt's type:
//
//	{"boolean": true}
//	{"string": "..."}
//	{"secret": "..."}
//	{"choice": {"id": "...", "other": "...", "notes": "..."}}
//	{"approval": "deny" | "once" | "session" | "forever"}
//
// A choice answers either a choice ID or, if allowOther, other text; notes
// only if allowNotes. "forever" is only offered with a persistentKey: the
// engine grants it for the session, and remembering it beyond is the
// client's, under that key.

// promptQueuePath is the endpoint the prompt queue is served at.
const promptQueuePath = "/v1/prompts"

// promptQueueKeepAlive is how often an idle event stream gets a comment line,
// so that proxies keep a stream open while no prompt is asked for days.
var promptQueueKeepAlive = 30 * time.Second

// queuedPrompt is a prompt as a queue's client reads it (see above).
type queuedPrompt struct {
	ID            string                 `json:"id"`
	Type          string                 `json:"type"`
	Kind          string                 `json:"kind,omitempty"`
	Title         string                 `json:"title,omitempty"`
	Message       string                 `json:"message"`
	Requester     *queuedPromptRequester `json:"requester,omitempty"`
	TraceID       string                 `json:"traceId,omitempty"`
	SpanID        string                 `json:"spanId,omitempty"`
	PersistentKey string                 `json:"persistentKey,omitempty"`
	CreatedAt     time.Time              `json:"createdAt"`

	Boolean  *queuedBoolean  `json:"boolean,omitempty"`
	String   *queuedString   `json:"string,omitempty"`
	Secret   *queuedSecret   `json:"secret,omitempty"`
	Choice   *queuedChoice   `json:"choice,omitempty"`
	Approval *queuedApproval `json:"approval,omitempty"`
}

type queuedPromptRequester struct {
	AgentName   string `json:"agentName,omitempty"`
	AgentHandle string `json:"agentHandle,omitempty"`
	Module      string `json:"module,omitempty"`
	ModuleRef   string `json:"moduleRef,omitempty"`
	Function    string `json:"function,omitempty"`
}

type queuedBoolean struct {
	Default bool `json:"default"`
}

type queuedString struct {
	Default   string `json:"default"`
	Multiline bool   `json:"multiline"`
}

type queuedSecret struct {
	Multiline bool `json:"multiline"`
}

type queuedChoice struct {
	Choices     []queuedChoiceOption `json:"choices"`
	Default     string               `json:"default"`
	Recommended string               `json:"recommended,omitempty"`
	AllowOther  bool                 `json:"allowOther"`
	AllowNotes  bool                 `json:"allowNotes"`
}

type queuedChoiceOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type queuedApproval struct {
	Question  string   `json:"question,omitempty"`
	Subject   string   `json:"subject,omitempty"`
	Danger    bool     `json:"danger"`
	Decisions []string `json:"decisions"`
}

// queuedPromptAnswer is an answer as a queue's client posts it: exactly one
// field, of the prompt's type.
type queuedPromptAnswer struct {
	Boolean  *bool               `json:"boolean,omitempty"`
	String   *string             `json:"string,omitempty"`
	Secret   *string             `json:"secret,omitempty"`
	Choice   *queuedChoiceAnswer `json:"choice,omitempty"`
	Approval *string             `json:"approval,omitempty"`
}

type queuedChoiceAnswer struct {
	ID    string `json:"id"`
	Other string `json:"other"`
	Notes string `json:"notes"`
}

// queuedPromptRemoved is the data of a "removed" event.
type queuedPromptRemoved struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

const (
	promptRemovedAnswered = "answered"
	promptRemovedCanceled = "canceled"
)

var approvalDecisionNames = map[string]prompt.ApprovalDecision{
	"deny":    prompt.APPROVAL_DENY,
	"once":    prompt.APPROVAL_ALLOW_ONCE,
	"session": prompt.APPROVAL_ALLOW_SESSION,
	"forever": prompt.APPROVAL_ALLOW_FOREVER,
}

// promptQueueEntry is one pending prompt: what its client reads, the request
// it stands for, and where its answer goes.
type promptQueueEntry struct {
	prompt   queuedPrompt
	ask      *prompt.AskRequest
	approval *prompt.ApprovalRequest
	// answer receives the one accepted answer; buffered, so accepting never
	// blocks on the asker.
	answer chan promptQueueResult
}

type promptQueueResult struct {
	ask      *prompt.AskResponse
	decision prompt.ApprovalDecision
}

type promptQueueEvent struct {
	name string
	data any
}

// promptQueue is one client's pending prompts.
type promptQueue struct {
	mu      sync.Mutex
	pending map[string]*promptQueueEntry
	// done remembers why each prompt that left the queue did, so a late
	// answer gets a conflict rather than "not found".
	done map[string]string
	subs map[chan promptQueueEvent]struct{}
}

// promptQueues holds a session's prompt queues, per owning client ID.
type promptQueues struct {
	mu     sync.Mutex
	queues map[string]*promptQueue
}

func (qs *promptQueues) forClient(clientID string) *promptQueue {
	qs.mu.Lock()
	defer qs.mu.Unlock()
	if qs.queues == nil {
		qs.queues = make(map[string]*promptQueue)
	}
	q, ok := qs.queues[clientID]
	if !ok {
		q = &promptQueue{
			pending: make(map[string]*promptQueueEntry),
			done:    make(map[string]string),
			subs:    make(map[chan promptQueueEvent]struct{}),
		}
		qs.queues[clientID] = q
	}
	return q
}

// promptQueue is the queue client's prompts are answered through, or nil if
// they are asked of its attachables. A prompt goes where its attachable
// would: to the client whose attachables serve client's (as for a CLI
// connecting through `dagger session`'s port, served by the session's), which
// answers from its queue if it opted in to one (see
// engine.ClientMetadata.PromptQueue).
func (client *clientRuntime) promptQueue() *promptQueue {
	if client == nil || client.clientRecord == nil || client.daggerSession == nil {
		return nil
	}
	sess := client.daggerSession
	sess.scopeMu.Lock()
	inert := client.inertAttachables
	host := cmp.Or(client.attachablesClientID, client.clientID)
	sess.scopeMu.Unlock()
	if inert {
		return nil
	}
	record := client.clientRecord
	if host != client.clientID {
		sess.clientMu.RLock()
		record = sess.clientRecords[host]
		sess.clientMu.RUnlock()
		if record == nil {
			return nil
		}
	}
	sess.scopeMu.Lock()
	optedIn := record.clientMetadata != nil && record.clientMetadata.PromptQueue
	sess.scopeMu.Unlock()
	if !optedIn {
		return nil
	}
	return sess.promptQueues.forClient(host)
}

// ask queues req and waits for its answer.
func (q *promptQueue) ask(ctx context.Context, req *prompt.AskRequest) (*prompt.AskResponse, error) {
	p := queuedPrompt{
		Kind:          req.GetKind(),
		Title:         req.GetTitle(),
		Message:       req.GetMessage(),
		Requester:     queuedRequester(req.GetRequester()),
		TraceID:       req.GetTraceId(),
		SpanID:        req.GetSpanId(),
		PersistentKey: req.GetPersistentKey(),
	}
	switch input := req.GetInput().(type) {
	case *prompt.AskRequest_Boolean:
		p.Type = "boolean"
		p.Boolean = &queuedBoolean{Default: input.Boolean.GetDefault()}
	case *prompt.AskRequest_Text:
		p.Type = "string"
		p.String = &queuedString{Default: input.Text.GetDefault(), Multiline: input.Text.GetMultiline()}
	case *prompt.AskRequest_Secret:
		p.Type = "secret"
		p.Secret = &queuedSecret{Multiline: input.Secret.GetMultiline()}
		// Never remembered, whatever the request says.
		p.PersistentKey = ""
	case *prompt.AskRequest_Select:
		sel := input.Select
		p.Type = "choice"
		p.Choice = &queuedChoice{
			Default:     sel.GetDefaultChoice(),
			Recommended: sel.GetRecommended(),
			AllowOther:  sel.GetAllowOther(),
			AllowNotes:  sel.GetAllowNotes(),
		}
		for _, c := range sel.GetChoices() {
			p.Choice.Choices = append(p.Choice.Choices, queuedChoiceOption{
				ID:          c.GetId(),
				Label:       c.GetLabel(),
				Description: c.GetDescription(),
			})
		}
	default:
		return nil, fmt.Errorf("cannot queue a prompt without an input")
	}
	res, err := q.wait(ctx, &promptQueueEntry{prompt: p, ask: req})
	if err != nil {
		return nil, err
	}
	return res.ask, nil
}

// approve queues req and waits for the decision. A forever grant is the
// client's to remember: to the engine it lasts the session.
func (q *promptQueue) approve(ctx context.Context, req *prompt.ApprovalRequest) (prompt.ApprovalDecision, error) {
	decisions := []string{"deny", "once", "session"}
	if req.GetPersistentKey() != "" {
		decisions = append(decisions, "forever")
	}
	p := queuedPrompt{
		Type:          "approval",
		Kind:          req.GetKind(),
		Message:       req.GetPrompt(),
		Requester:     queuedRequester(req.GetRequester()),
		TraceID:       req.GetTraceId(),
		SpanID:        req.GetSpanId(),
		PersistentKey: req.GetPersistentKey(),
		Approval: &queuedApproval{
			Question:  req.GetQuestion(),
			Subject:   req.GetSubject(),
			Danger:    req.GetDanger(),
			Decisions: decisions,
		},
	}
	res, err := q.wait(ctx, &promptQueueEntry{prompt: p, approval: req})
	if err != nil {
		return prompt.APPROVAL_DENY, err
	}
	if res.decision == prompt.APPROVAL_ALLOW_FOREVER {
		return prompt.APPROVAL_ALLOW_SESSION, nil
	}
	return res.decision, nil
}

func queuedRequester(r *prompt.ApprovalRequester) *queuedPromptRequester {
	if r == nil {
		return nil
	}
	qr := &queuedPromptRequester{
		AgentName:   r.GetAgentName(),
		AgentHandle: r.GetAgentHandle(),
		Module:      r.GetModule(),
		ModuleRef:   r.GetModuleRef(),
		Function:    r.GetFunction(),
	}
	if *qr == (queuedPromptRequester{}) {
		return nil
	}
	return qr
}

// wait queues entry until it is answered or ctx is canceled, which takes it
// out of the queue.
func (q *promptQueue) wait(ctx context.Context, entry *promptQueueEntry) (promptQueueResult, error) {
	id, err := newPromptID()
	if err != nil {
		return promptQueueResult{}, err
	}
	entry.prompt.ID = id
	entry.prompt.CreatedAt = time.Now().UTC()
	entry.answer = make(chan promptQueueResult, 1)

	q.mu.Lock()
	if err := ctx.Err(); err != nil {
		q.mu.Unlock()
		return promptQueueResult{}, err
	}
	q.pending[id] = entry
	q.publishLocked(promptQueueEvent{name: "added", data: entry.prompt})
	q.mu.Unlock()

	select {
	case res := <-entry.answer:
		return res, nil
	case <-ctx.Done():
	}
	q.mu.Lock()
	if _, ok := q.pending[id]; ok {
		q.removeLocked(id, promptRemovedCanceled)
		q.mu.Unlock()
		return promptQueueResult{}, ctx.Err()
	}
	q.mu.Unlock()
	// Answered just as the asker gave up: the answer is already there.
	return <-entry.answer, nil
}

func newPromptID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// removeLocked takes id out of the queue. q.mu must be held.
func (q *promptQueue) removeLocked(id, reason string) {
	delete(q.pending, id)
	q.done[id] = reason
	q.publishLocked(promptQueueEvent{name: "removed", data: queuedPromptRemoved{ID: id, Reason: reason}})
}

// publishLocked sends ev to every subscriber. A subscriber too slow to keep
// up is dropped (its stream ends) rather than blocking the queue: it can
// reconnect, and starts again from what is pending. q.mu must be held.
func (q *promptQueue) publishLocked(ev promptQueueEvent) {
	for sub := range q.subs {
		select {
		case sub <- ev:
		default:
			delete(q.subs, sub)
			close(sub)
		}
	}
}

// list is what is pending, oldest first.
func (q *promptQueue) listLocked() []queuedPrompt {
	prompts := make([]queuedPrompt, 0, len(q.pending))
	for _, entry := range q.pending {
		prompts = append(prompts, entry.prompt)
	}
	slices.SortFunc(prompts, func(a, b queuedPrompt) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return prompts
}

func (q *promptQueue) list() []queuedPrompt {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.listLocked()
}

// subscribe returns what is pending and a channel of the events after it,
// until unsubscribe.
func (q *promptQueue) subscribe() ([]queuedPrompt, <-chan promptQueueEvent, func()) {
	ch := make(chan promptQueueEvent, 64)
	q.mu.Lock()
	defer q.mu.Unlock()
	q.subs[ch] = struct{}{}
	return q.listLocked(), ch, func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		if _, ok := q.subs[ch]; ok {
			delete(q.subs, ch)
			close(ch)
		}
	}
}

// errPromptAnswer is an answer that does not answer its prompt.
var errPromptAnswer = errors.New("invalid answer")

// answer answers prompt id, if it is still pending and ans answers it.
func (q *promptQueue) answer(id string, ans queuedPromptAnswer) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	entry, ok := q.pending[id]
	if !ok {
		if reason, ok := q.done[id]; ok {
			return http.StatusConflict, fmt.Errorf("prompt %s was already %s", id, reason)
		}
		return http.StatusNotFound, fmt.Errorf("no prompt %s", id)
	}
	res, err := entry.result(ans)
	if err != nil {
		return http.StatusBadRequest, err
	}
	entry.answer <- res
	q.removeLocked(id, promptRemovedAnswered)
	return http.StatusNoContent, nil
}

// result is ans as the answer to e's request, if it answers it.
func (e *promptQueueEntry) result(ans queuedPromptAnswer) (promptQueueResult, error) {
	fields := 0
	for _, set := range []bool{ans.Boolean != nil, ans.String != nil, ans.Secret != nil, ans.Choice != nil, ans.Approval != nil} {
		if set {
			fields++
		}
	}
	if fields != 1 {
		return promptQueueResult{}, fmt.Errorf("%w: an answer has exactly one field, %q", errPromptAnswer, e.prompt.Type)
	}
	if e.approval != nil {
		if ans.Approval == nil {
			return promptQueueResult{}, fmt.Errorf("%w: an approval is answered with \"approval\"", errPromptAnswer)
		}
		if !slices.Contains(e.prompt.Approval.Decisions, *ans.Approval) {
			return promptQueueResult{}, fmt.Errorf("%w: %q is not one of %q", errPromptAnswer, *ans.Approval, e.prompt.Approval.Decisions)
		}
		return promptQueueResult{decision: approvalDecisionNames[*ans.Approval]}, nil
	}
	var resp *prompt.AskResponse
	switch {
	case ans.Boolean != nil:
		resp = &prompt.AskResponse{Answer: &prompt.AskResponse_Boolean{Boolean: *ans.Boolean}}
	case ans.String != nil:
		resp = &prompt.AskResponse{Answer: &prompt.AskResponse_Text{Text: *ans.String}}
	case ans.Secret != nil:
		resp = &prompt.AskResponse{Answer: &prompt.AskResponse_Secret{Secret: []byte(*ans.Secret)}}
	case ans.Choice != nil:
		resp = &prompt.AskResponse{Answer: &prompt.AskResponse_ChoiceAnswer{ChoiceAnswer: &prompt.AskChoiceAnswer{
			Choice: ans.Choice.ID,
			Other:  ans.Choice.Other,
			Notes:  ans.Choice.Notes,
		}}}
	default:
		return promptQueueResult{}, fmt.Errorf("%w: a %s prompt is not an approval", errPromptAnswer, e.prompt.Type)
	}
	if err := prompt.ValidAskAnswer(e.ask, resp); err != nil {
		return promptQueueResult{}, fmt.Errorf("%w: %w for a %s prompt", errPromptAnswer, err, e.prompt.Type)
	}
	return promptQueueResult{ask: resp}, nil
}

// promptQueueRecord authenticates a prompt queue request like an archive
// request (its session and client IDs and secret token), for a client that
// opted in to the queue.
func (srv *Server) promptQueueRecord(clientID, sessionID, token string) (*clientRecord, error) {
	record, err := srv.clientRecordFromIDs(sessionID, clientID)
	if err != nil {
		return nil, httpErr(err, http.StatusUnauthorized)
	}
	record.daggerSession.scopeMu.Lock()
	var stored string
	var optedIn bool
	if md := record.clientMetadata; md != nil {
		stored = md.ClientSecretToken
		optedIn = md.PromptQueue
	}
	record.daggerSession.scopeMu.Unlock()
	if stored == "" || subtle.ConstantTimeCompare([]byte(stored), []byte(token)) != 1 {
		return nil, httpErr(errors.New("invalid client secret token"), http.StatusUnauthorized)
	}
	// Its metadata may not be sealed yet (it may have made no request
	// beyond registering), but only the client itself, with its token,
	// declares it: a nested client never does (nestedClientMetadataForRequest).
	if !optedIn {
		return nil, httpErr(errors.New("this client did not opt in to the prompt queue"), http.StatusForbidden)
	}
	return record, nil
}

// servePromptQueueHTTP serves record's prompt queue (see above).
func (srv *Server) servePromptQueueHTTP(w http.ResponseWriter, r *http.Request, record *clientRecord) error {
	q := record.daggerSession.promptQueues.forClient(record.clientID)
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, promptQueuePath), "/")
	switch {
	case id == "" && r.Method == http.MethodGet:
		if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			return streamPromptQueue(w, r, q)
		}
		w.Header().Set("Content-Type", "application/json")
		return json.NewEncoder(w).Encode(struct {
			Prompts []queuedPrompt `json:"prompts"`
		}{q.list()})
	case id != "" && !strings.Contains(id, "/") && r.Method == http.MethodPost:
		var ans queuedPromptAnswer
		dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&ans); err != nil {
			return httpErr(fmt.Errorf("%w: %w", errPromptAnswer, err), http.StatusBadRequest)
		}
		code, err := q.answer(id, ans)
		if err != nil {
			return httpErr(err, code)
		}
		w.WriteHeader(code)
		return nil
	case id == "" || !strings.Contains(id, "/"):
		w.Header().Set("Allow", allowedPromptQueueMethod(id))
		return httpErr(errors.New("method not allowed"), http.StatusMethodNotAllowed)
	default:
		return httpErr(errors.New("not found"), http.StatusNotFound)
	}
}

func allowedPromptQueueMethod(id string) string {
	if id == "" {
		return http.MethodGet
	}
	return http.MethodPost
}

// streamPromptQueue streams q's events as SSE until the request ends.
func streamPromptQueue(w http.ResponseWriter, r *http.Request, q *promptQueue) error {
	flusher, ok := w.(http.Flusher)
	if !ok {
		return httpErr(errors.New("streaming unsupported"), http.StatusNotImplemented)
	}
	pending, events, unsubscribe := q.subscribe()
	defer unsubscribe()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	write := func(ev promptQueueEvent) error {
		data, err := json.Marshal(ev.data)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.name, data); err != nil {
			return err
		}
		flusher.Flush()
		return nil
	}
	for _, p := range pending {
		if err := write(promptQueueEvent{name: "added", data: p}); err != nil {
			return nil
		}
	}
	// Commit the headers even with nothing pending, so the client knows it
	// is subscribed.
	flusher.Flush()

	keepAlive := time.NewTicker(promptQueueKeepAlive)
	defer keepAlive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return nil
		case <-keepAlive.C:
			if _, err := io.WriteString(w, ": keep-alive\n\n"); err != nil {
				return nil
			}
			flusher.Flush()
		case ev, ok := <-events:
			if !ok {
				// Dropped for falling behind: the client reconnects.
				return nil
			}
			if err := write(ev); err != nil {
				return nil
			}
		}
	}
}
