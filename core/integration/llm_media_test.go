package core

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// Most tests inspect queued histories only: no provider credentials or LLM
// requests are needed, including when reconstructing a portable conversation.
// The continuation test runs the loop against a canned recording instead.
const mediaPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII="
const mediaWAV = "UklGRiQAAABXQVZFZm10IBAAAAABAAEAQB8AAEAfAAABAAgAZGF0YQAAAAA="
const mediaPDF = "%PDF-1.4\n1 0 obj<</Type/Catalog>>endobj\n%%EOF\n"

const mediaMessagesSelection = `messages { role content {
	kind text data mimeType callId errored
	content { kind text data mimeType }
} }`

type mediaBlock struct {
	Kind     string       `json:"kind"`
	Text     string       `json:"text"`
	Data     string       `json:"data"`
	MIMEType string       `json:"mimeType"`
	CallID   string       `json:"callId"`
	Errored  bool         `json:"errored"`
	Content  []mediaBlock `json:"content"`
}

type mediaMessage struct {
	Role    string       `json:"role"`
	Content []mediaBlock `json:"content"`
}

func mediaHistory(t *testctx.T, c *dagger.Client, llm *core.LLM) []mediaMessage {
	t.Helper()
	id, err := llm.ID(t.Context())
	require.NoError(t, err)
	res, err := testutil.QueryWithClient[struct {
		Node struct {
			Messages []mediaMessage `json:"messages"`
		} `json:"node"`
	}](c, t, `query($id: ID!) { node(id: $id) { ... on LLM { `+mediaMessagesSelection+` } } }`,
		&testutil.QueryOptions{Variables: map[string]any{"id": id}})
	require.NoError(t, err)
	return res.Node.Messages
}

func (LLMSuite) TestMediaContentFiles(ctx context.Context, t *testctx.T) {
	c, sink := connectWithTrace(ctx, t)
	png := core.NewQuery(c).Container().From(alpineImage).
		WithNewFile("/image.b64", mediaPNG).
		WithExec([]string{"sh", "-c", "base64 -d /image.b64 > /image.png"}).File("/image.png")
	pdf := core.NewQuery(c).Directory().WithNewFile("document.pdf", mediaPDF).File("document.pdf")

	for _, tc := range []struct {
		name, kind, mime, data string
		file                   *core.File
	}{
		{"image", "IMAGE", "image/png", mediaPNG, png},
		{"document", "DOCUMENT", "application/pdf", base64.StdEncoding.EncodeToString([]byte(mediaPDF)), pdf},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			llm := core.NewQuery(c).LLM().WithContentFile(tc.file)
			messages := mediaHistory(t, c, llm)
			require.Len(t, messages, 1)
			require.Equal(t, "USER", messages[0].Role)
			require.Len(t, messages[0].Content, 1)
			block := messages[0].Content[0]
			require.Equal(t, tc.kind, block.Kind)
			require.Equal(t, tc.mime, block.MIMEType)
			require.Equal(t, tc.data, block.Data)
			fromBlock := core.NewQuery(c).LLM().WithContent([]core.LLMContentBlockInput{{
				Kind: core.LLMContentBlockKind(tc.kind), File: tc.file,
			}})
			require.Equal(t, messages, mediaHistory(t, c, fromBlock))

			transcript, err := llm.Transcript(ctx)
			require.NoError(t, err)
			require.Contains(t, transcript, tc.mime)
			require.NotContains(t, transcript, tc.data)

			// Reconstruct the committed call chain, retaining file dependencies.
			id, err := sink.captureLLMRecipe(ctx, t, c, llm)
			require.NoError(t, err)
			reloaded := core.Ref[*core.LLM](core.NewQuery(c), id)
			require.Equal(t, messages, mediaHistory(t, c, reloaded))
		})
	}

	// The existing text API must not start interpreting PDF-looking prompts as
	// documents. Binary media is explicitly opt-in through withContentFile.
	messages := mediaHistory(t, c, core.NewQuery(c).LLM().WithPromptFile(pdf))
	require.Len(t, messages, 1)
	require.Len(t, messages[0].Content, 1)
	require.Equal(t, "TEXT", messages[0].Content[0].Kind)
	require.Equal(t, mediaPDF, messages[0].Content[0].Text)
	require.Empty(t, messages[0].Content[0].Data)
}

func (LLMSuite) TestMediaContentBlocks(ctx context.Context, t *testctx.T) {
	c, sink := connectWithTrace(ctx, t)
	pdf := core.Bytes(base64.StdEncoding.EncodeToString([]byte(mediaPDF)))
	llm := core.NewQuery(c).LLM().WithContent([]core.LLMContentBlockInput{
		{Kind: core.LLMContentBlockKindText, Text: "Compare these:"},
		{Kind: core.LLMContentBlockKindImage, Data: mediaPNG, MimeType: "image/png"},
		{Kind: core.LLMContentBlockKindText, Text: "with this document"},
		{Kind: core.LLMContentBlockKindDocument, Data: pdf, MimeType: "application/pdf"},
		{Kind: core.LLMContentBlockKindAudio, Data: mediaWAV, MimeType: "audio/wav"},
	})
	messages := mediaHistory(t, c, llm)
	require.Len(t, messages, 1)
	blocks := messages[0].Content
	require.Len(t, blocks, 5)
	require.Equal(t, []string{"TEXT", "IMAGE", "TEXT", "DOCUMENT", "AUDIO"}, []string{
		blocks[0].Kind, blocks[1].Kind, blocks[2].Kind, blocks[3].Kind, blocks[4].Kind,
	})
	require.Equal(t, "Compare these:", blocks[0].Text)
	require.Equal(t, mediaPNG, blocks[1].Data)
	require.Equal(t, "with this document", blocks[2].Text)
	require.Equal(t, string(pdf), blocks[3].Data)
	require.Equal(t, mediaWAV, blocks[4].Data)
	require.Equal(t, "audio/wav", blocks[4].MIMEType)

	transcript, err := llm.Transcript(ctx)
	require.NoError(t, err)
	require.Contains(t, transcript, "Compare these:")
	require.Contains(t, transcript, "with this document")
	require.NotContains(t, transcript, mediaPNG)
	require.NotContains(t, transcript, string(pdf))
	require.NotContains(t, transcript, mediaWAV)

	id, err := sink.captureLLMRecipe(ctx, t, c, llm)
	require.NoError(t, err)
	require.Equal(t, messages, mediaHistory(t, c, core.Ref[*core.LLM](core.NewQuery(c), id)))

	// withResponse accepts the same recursive input type, so exported assistant
	// media can be reconstructed without a model request as well.
	response := core.NewQuery(c).LLM().WithResponse([]core.LLMContentBlockInput{
		{Kind: core.LLMContentBlockKindImage, Data: mediaPNG, MimeType: "image/png"},
	})
	responseMessages := mediaHistory(t, c, response)
	require.Len(t, responseMessages, 1)
	require.Equal(t, "ASSISTANT", responseMessages[0].Role)
	require.Equal(t, mediaPNG, responseMessages[0].Content[0].Data)
}

func (LLMSuite) TestMediaToolResultBlocks(ctx context.Context, t *testctx.T) {
	c, sink := connectWithTrace(ctx, t)
	llm := core.NewQuery(c).LLM().WithToolResult("media-call", "legacy text", false, core.LLMWithToolResultOpts{
		Blocks: []core.LLMContentBlockInput{
			{Kind: core.LLMContentBlockKindText, Text: "caption"},
			{Kind: core.LLMContentBlockKindImage, Data: mediaPNG, MimeType: "image/png"},
		},
	})
	messages := mediaHistory(t, c, llm)
	require.Len(t, messages, 1)
	require.Len(t, messages[0].Content, 1)
	result := messages[0].Content[0]
	require.Equal(t, "TOOL_RESULT", result.Kind)
	require.Equal(t, "media-call", result.CallID)
	require.False(t, result.Errored)
	require.Equal(t, "legacy text", result.Text)
	require.Len(t, result.Content, 2)
	require.Equal(t, "caption", result.Content[0].Text)
	require.Equal(t, mediaPNG, result.Content[1].Data)

	id, err := sink.captureLLMRecipe(ctx, t, c, llm)
	require.NoError(t, err)
	require.Equal(t, messages, mediaHistory(t, c, core.Ref[*core.LLM](core.NewQuery(c), id)))

	// Exercise recursive input decoding directly, not just the blocks argument.
	reconstructed := core.NewQuery(c).LLM().WithResponse([]core.LLMContentBlockInput{
		{Kind: core.LLMContentBlockKindToolResult, CallID: "media-call", Content: []core.LLMContentBlockInput{
			{Kind: core.LLMContentBlockKindImage, Data: mediaPNG, MimeType: "image/png"},
		}},
	})
	rebuilt := mediaHistory(t, c, reconstructed)
	require.Len(t, rebuilt, 1)
	require.Equal(t, mediaPNG, rebuilt[0].Content[0].Content[0].Data)
}

func (LLMSuite) TestMediaReturnedConversationDisplay(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	const prompt = "show the screenshot"
	const caption = "Screenshot from the browser"
	conversation := core.NewQuery(c).LLM().
		WithPrompt(prompt).
		WithResponse([]core.LLMContentBlockInput{{
			Kind: core.LLMContentBlockKindToolCall, CallID: "screenshot", ToolName: "viewScreenshot",
		}}).
		WithContent([]core.LLMContentBlockInput{
			{Kind: core.LLMContentBlockKindText, Text: caption},
			{Kind: core.LLMContentBlockKindImage, Data: mediaPNG, MimeType: "image/png"},
		}).
		WithToolResult("screenshot", "", false).
		WithResponse([]core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindText, Text: "done"}})
	id, err := conversation.ID(ctx)
	require.NoError(t, err)
	// Unlike the text-only cannedRecordingModel helper, preserve media bytes in
	// the recording: the provider checks the actual resumed conversation's image.
	recorded, err := testutil.QueryWithClient[struct {
		Node struct {
			Messages json.RawMessage `json:"messages"`
		} `json:"node"`
	}](c, t, `query($id: ID!) { node(id: $id) { ... on LLM {
		messages { role content { kind text callId toolName arguments data mimeType } }
	} } }`, &testutil.QueryOptions{Variables: map[string]any{"id": id}})
	require.NoError(t, err)
	model := "recording/" + base64.StdEncoding.EncodeToString(recorded.Node.Messages)

	// Return LLM!, not a media tool result. The loop appends a continuation
	// tool result AFTER withContent's user message, then takes another step.
	ctr := workspaceBase(t, c).
		WithNewFile("dagger.toml", "[modules.browser]\nsource = \"browser\"\n").
		WithNewFile("browser/dagger.json", `{"name":"browser","engineVersion":"v1.0.0-0","sdk":"dang"}`).
		WithNewFile("browser/main.dang", fmt.Sprintf(`
type Browser {
  viewScreenshot(llm: LLM!): LLM! {
    llm.withContent([
      LLMContentBlockInput(kind: LLMContentBlockKind.TEXT, text: %q),
      LLMContentBlockInput(kind: LLMContentBlockKind.IMAGE, data: %q, mimeType: "image/png")
    ])
  }
}
`, caption, mediaPNG)).
		WithExec([]string{"dagger", "--progress=plain", "-vv", "script"}, core.ContainerWithExecOpts{
			Stdin: fmt.Sprintf(`llm --model=%q | with-tools $(browser) | with-prompt %q | loop | last-reply`, model, prompt),
		})
	out, err := ctr.Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "done", strings.TrimSpace(out), "the loop must resume from the returned conversation")
	logs, err := ctr.Stderr(ctx)
	require.NoError(t, err)
	// Assert frontend output, NOT transcript: history already contained the
	// image when emitNewMessageSpans stopped scanning at the tool result.
	require.Contains(t, logs, caption+"[image: image/png]")
}

// strictAnthropicServer asks for two tool calls at once, and then, like the
// real API, rejects a request that doesn't answer them first. It serves the
// kinds of the blocks that followed the calls in each request.
const strictAnthropicServer = `
import json
from http.server import BaseHTTPRequestHandler, HTTPServer

CALLS = [("check", "runCheck"), ("shots", "viewScreenshots")]
seen = []

class Handler(BaseHTTPRequestHandler):
    def reply(self, status, content_type, body):
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.end_headers()
        self.wfile.write(body.encode())

    def do_GET(self):
        self.reply(200, "application/json", json.dumps(seen))

    def do_POST(self):
        messages = json.loads(self.rfile.read(int(self.headers["Content-Length"])))["messages"]
        calls = [i for i, m in enumerate(messages) if any(b["type"] == "tool_use" for b in m["content"])]
        blocks = [{"type": "text", "text": "done"}]
        if not calls:
            blocks = [{"type": "tool_use", "id": id, "name": name, "input": {}} for id, name in CALLS]
        else:
            answer = messages[calls[0] + 1]["content"]
            seen.append([b.get("tool_use_id", b["type"]) + (" failed" if b.get("is_error") else "") for b in answer])
            if [b.get("tool_use_id") for b in answer[:len(CALLS)]] != [id for id, _ in CALLS]:
                self.reply(400, "application/json", json.dumps({"type": "error", "error": {
                    "type": "invalid_request_error",
                    "message": "tool_use ids were found without tool_result blocks immediately after"}}))
                return
        events = [{"type": "message_start", "message": {"id": "m", "type": "message", "role": "assistant",
            "model": "claude-sonnet-4-6", "content": [], "usage": {"input_tokens": 1, "output_tokens": 0}}}]
        for i, block in enumerate(blocks):
            events += [{"type": "content_block_start", "index": i, "content_block": block},
                       {"type": "content_block_stop", "index": i}]
        events += [{"type": "message_delta", "delta": {"stop_reason": "end_turn" if calls else "tool_use"},
                    "usage": {"output_tokens": 1}}, {"type": "message_stop"}]
        self.reply(200, "text/event-stream",
                   "".join(f"event: {e['type']}\ndata: {json.dumps(e)}\n\n" for e in events))

HTTPServer(("0.0.0.0", 8000), Handler).serve_forever()
`

// Of two parallel calls, one fails and the other returns the conversation with
// four images added, which are thus recorded before both results.
func (LLMSuite) TestMediaReturnedConversationToolOrder(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	fake, err := core.NewQuery(c).Container().From("python:3.13-alpine").
		WithNewFile("/server.py", strictAnthropicServer).
		WithEnvVariable("TEST_INSTANCE", rand.Text()).
		WithDefaultArgs([]string{"python", "/server.py"}).
		WithExposedPort(8000).AsService().Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = fake.Stop(ctx) })
	devEngine, err := devEngineContainerAsService(devEngineContainer(c, func(ctr *core.Container) *core.Container {
		return ctr.WithServiceBinding("fake-anthropic", fake)
	})).Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = devEngine.Stop(ctx) })

	ran := engineClientContainer(ctx, t, c, devEngine).
		WithServiceBinding("fake-anthropic", fake).
		WithEnvVariable("DAGGER_CONFIG", "/config.toml").
		WithNewFile("/config.toml", `[llm.providers.anthropic]
enabled = true
api_key = "fake-key"
base_url = "http://fake-anthropic:8000"
`).
		WithWorkdir("/work").
		WithNewFile("dagger.toml", "[modules.browser]\nsource = \"browser\"\n").
		WithNewFile("browser/dagger.json", `{"name":"browser","engineVersion":"v1.0.0-0","sdk":"dang"}`).
		WithNewFile("browser/shot.b64", mediaPNG).
		WithExec([]string{"sh", "-c", "base64 -d browser/shot.b64 > browser/shot.png"}).
		WithNewFile("browser/main.dang", `
type Browser {
  viewScreenshots(llm: LLM!): LLM! {
    let shot = currentModule.source.file("shot.png")
    llm.withContentFile(shot).withContentFile(shot).withContentFile(shot).withContentFile(shot)
  }

  runCheck: String! {
    raise "check failed"
  }
}
`).
		WithExec([]string{"env", "-u", "DAGGER_SESSION_PORT", "-u", "DAGGER_SESSION_TOKEN", "dagger", "script"}, core.ContainerWithExecOpts{
			Stdin: `llm --model=claude-sonnet-4-6 | with-tools $(browser) | with-prompt "show me" | loop | with-prompt "go on" | loop | last-reply`,
		})
	out, err := ran.Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "done", strings.TrimSpace(out))
	seen, err := ran.WithExec([]string{"wget", "-qO-", "http://fake-anthropic:8000"}).Stdout(ctx)
	require.NoError(t, err)
	answered := `["check failed", "shots", "image", "image", "image", "image"]`
	require.JSONEq(t, "["+answered+","+answered+"]", seen)
}

// llmContentBlocks reads a built content's blocks.
func llmContentBlocks(t *testctx.T, c *dagger.Client, content *core.LLMContent) []mediaBlock {
	t.Helper()
	id, err := content.ID(t.Context())
	require.NoError(t, err)
	res, err := testutil.QueryWithClient[struct {
		Node struct {
			Blocks []mediaBlock `json:"blocks"`
		} `json:"node"`
	}](c, t, `query($id: ID!) { node(id: $id) { ... on LLMContent { blocks { kind text data mimeType } } } }`,
		&testutil.QueryOptions{Variables: map[string]any{"id": id}})
	require.NoError(t, err)
	return res.Node.Blocks
}

func (LLMSuite) TestMediaContentBuilder(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	png := core.NewQuery(c).Container().From(alpineImage).
		WithNewFile("/image.b64", mediaPNG).
		WithExec([]string{"sh", "-c", "base64 -d /image.b64 > /image.png"}).File("/image.png")
	pdf := base64.StdEncoding.EncodeToString([]byte(mediaPDF))

	// Blocks keep the order they were added in. A file resolves to inline
	// bytes with its kind and MIME type inferred; data takes its kind from the
	// given MIME type.
	content := core.NewQuery(c).LLMContent().
		WithText("caption").
		WithFile(png).
		WithData(core.Bytes(pdf), "application/pdf")
	require.Equal(t, []mediaBlock{
		{Kind: "TEXT", Text: "caption"},
		{Kind: "IMAGE", Data: mediaPNG, MIMEType: "image/png"},
		{Kind: "DOCUMENT", Data: pdf, MIMEType: "application/pdf"},
	}, llmContentBlocks(t, c, content))

	// Each step is a new value: the shorter run is unchanged.
	require.Len(t, llmContentBlocks(t, c, core.NewQuery(c).LLMContent().WithText("caption")), 1)
	require.Empty(t, llmContentBlocks(t, c, core.NewQuery(c).LLMContent()))

	for _, tc := range []struct {
		name    string
		content *core.LLMContent
	}{
		{"file of an unsupported type", core.NewQuery(c).LLMContent().WithFile(core.NewQuery(c).File("notes.txt", "plain text"))},
		{"data of an unsupported type", core.NewQuery(c).LLMContent().WithData(core.Bytes(mediaPNG), "text/plain")},
		{"empty data", core.NewQuery(c).LLMContent().WithData(core.Bytes(""), "image/png")},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			_, err := tc.content.ID(ctx)
			require.Error(t, err)
		})
	}
}

// A tool returns text and media as its own result by returning LLMContent,
// rather than appending a user message to a conversation it returns: the
// blocks land inside the tool result, in order, directly after the tool call.
func (LLMSuite) TestMediaToolReturnedContent(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	const prompt = "show the screenshots"
	const caption = "Screenshot from the browser"
	// All calls in one response, like the parallel calls that produced a user
	// message between a tool call and its result under the old pattern. The
	// third tool returns empty content, which reads as a void return.
	conversation := core.NewQuery(c).LLM().
		WithPrompt(prompt).
		WithResponse([]core.LLMContentBlockInput{
			{Kind: core.LLMContentBlockKindToolCall, CallID: "shots", ToolName: "screenshots"},
			{Kind: core.LLMContentBlockKindToolCall, CallID: "shot", ToolName: "screenshot"},
			{Kind: core.LLMContentBlockKindToolCall, CallID: "none", ToolName: "nothing"},
		}).
		WithToolResult("shots", "", false, core.LLMWithToolResultOpts{
			Blocks: []core.LLMContentBlockInput{
				{Kind: core.LLMContentBlockKindText, Text: caption},
				{Kind: core.LLMContentBlockKindImage, Data: mediaPNG, MimeType: "image/png"},
			},
		}).
		WithToolResult("shot", "", false, core.LLMWithToolResultOpts{
			Blocks: []core.LLMContentBlockInput{
				{Kind: core.LLMContentBlockKindImage, Data: mediaPNG, MimeType: "image/png"},
			},
		}).
		WithToolResult("none", "(done)", false).
		WithResponse([]core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindText, Text: "done"}})
	id, err := conversation.ID(ctx)
	require.NoError(t, err)
	// Keep nested tool-result media in the recording: the provider compares
	// each media block's position, so the loop must nest the tool's blocks
	// inside its result for the recording to match.
	recorded, err := testutil.QueryWithClient[struct {
		Node struct {
			Messages json.RawMessage `json:"messages"`
		} `json:"node"`
	}](c, t, `query($id: ID!) { node(id: $id) { ... on LLM {
		messages { role content { kind text callId toolName arguments errored data mimeType content { kind text data mimeType } } }
	} } }`, &testutil.QueryOptions{Variables: map[string]any{"id": id}})
	require.NoError(t, err)
	model := "recording/" + base64.StdEncoding.EncodeToString(recorded.Node.Messages)

	ctr := workspaceBase(t, c).
		WithNewFile("dagger.toml", "[modules.browser]\nsource = \"browser\"\n").
		WithNewFile("browser/dagger.json", `{"name":"browser","engineVersion":"v1.0.0-0","sdk":"dang"}`).
		WithNewFile("browser/main.dang", fmt.Sprintf(`
type Browser {
  screenshots: LLMContent! {
    llmContent
      .withText(%q)
      .withData(data: %q, mimeType: "image/png")
  }

  screenshot: LLMContent! {
    llmContent.withData(data: %q, mimeType: "image/png")
  }

  nothing: LLMContent! {
    llmContent
  }
}
`, caption, mediaPNG, mediaPNG)).
		WithExec([]string{"dagger", "--progress=plain", "-vv", "script"}, core.ContainerWithExecOpts{
			Stdin: fmt.Sprintf(`llm --model=%q | with-tools $(browser) | with-prompt %q | loop | last-reply`, model, prompt),
		})
	out, err := ctr.Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "done", strings.TrimSpace(out), "the tool results must carry the returned blocks")
}

func (LLMSuite) TestMediaInvalidContent(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	for _, tc := range []struct {
		name  string
		block map[string]any
	}{
		{"invalid base64", map[string]any{"kind": "IMAGE", "mimeType": "image/png", "data": "not base64!"}},
		{"missing data", map[string]any{"kind": "IMAGE", "mimeType": "image/png"}},
		{"wrong MIME kind", map[string]any{"kind": "IMAGE", "mimeType": "application/pdf", "data": mediaPNG}},
		{"unsupported MIME", map[string]any{"kind": "DOCUMENT", "mimeType": "application/octet-stream", "data": mediaPNG}},
		{"text carrying media", map[string]any{"kind": "TEXT", "text": "caption", "data": mediaPNG}},
		{"tool call as user content", map[string]any{"kind": "TOOL_CALL", "callId": "call", "toolName": "read"}},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			_, err := testutil.QueryWithClient[map[string]any](c, t,
				`query($content: [LLMContentBlockInput!]!) { llm { withContent(content: $content) { id } } }`,
				&testutil.QueryOptions{Variables: map[string]any{"content": []any{tc.block}}})
			require.Error(t, err)
		})
	}

	fileID, err := core.NewQuery(c).Directory().WithNewFile("document.pdf", mediaPDF).File("document.pdf").ID(ctx)
	require.NoError(t, err)
	_, err = testutil.QueryWithClient[map[string]any](c, t,
		`query($file: ID!) { llm { withContent(content: [{kind: DOCUMENT, file: $file, data: "cGRm", mimeType: "application/pdf"}]) { id } } }`,
		&testutil.QueryOptions{Variables: map[string]any{"file": fileID}})
	require.Error(t, err, "a media block cannot have both file and inline data")
}

func (LLMSuite) TestMediaContentSizeLimit(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	for _, tc := range []struct {
		name  string
		size  int
		count int
	}{
		{"one oversized file", 20*1024*1024 + 1, 1},
		{"aggregate message limit", 11 * 1024 * 1024, 2},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			file := core.NewQuery(c).Container().From(alpineImage).
				WithExec([]string{"sh", "-c", fmt.Sprintf("printf '%%%%PDF-1.4\\n' > /large.pdf; head -c %d /dev/zero >> /large.pdf", tc.size)}).
				File("/large.pdf")
			id, err := file.ID(ctx)
			require.NoError(t, err)
			blocks := make([]map[string]any, tc.count)
			for i := range blocks {
				blocks[i] = map[string]any{"kind": "DOCUMENT", "file": id}
			}
			_, err = testutil.QueryWithClient[map[string]any](c, t,
				`query($content: [LLMContentBlockInput!]!) { llm { withContent(content: $content) { id } } }`,
				&testutil.QueryOptions{Variables: map[string]any{"content": blocks}})
			require.Error(t, err)
			require.Contains(t, err.Error(), "20971520")
		})
	}
}
