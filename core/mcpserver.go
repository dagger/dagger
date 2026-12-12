package core

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	stdlog "log"
	"strings"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/internal/buildkit/util/bklog"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func genMcpTool(tool LLMTool) (mcp.Tool, error) {
	schema, err := json.Marshal(tool.Schema)
	if err != nil {
		return mcp.Tool{}, fmt.Errorf("marshal schema for tool %q: %w", tool.Name, err)
	}
	return mcp.NewToolWithRawSchema(tool.Name, tool.Description, schema), nil
}

type mcpServer struct {
	*mcpserver.MCPServer
	dag  *dagql.Server
	env  *MCP
	pipe io.ReadWriteCloser
}

func (s mcpServer) genMcpToolHandler(tool LLMTool) mcpserver.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// should never happen
		if request.Method != "tools/call" {
			return nil, fmt.Errorf("[dagger] expected MCP request method \"tools/call\" but received %q", request.Method)
		}

		res, failed, err := s.callTool(ctx, tool, request.Params.Arguments)
		if err != nil || failed {
			return res, err
		}

		if err := s.setTools(ctx); err != nil {
			return nil, err
		}

		return res, nil
	}
}

// callTool runs a tool for an MCP client and converts its result, reporting
// whether the tool itself failed. The result is scrubbed of the session's
// resolved secrets, as a conversation's tool results are (see
// MCP.CallContent). Fails closed: without the set, nothing is returned.
func (s mcpServer) callTool(ctx context.Context, tool LLMTool, args any) (_ *mcp.CallToolResult, failed bool, _ error) {
	secrets, err := currentSessionSecrets(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("[dagger] session secrets: %w", err)
	}

	result, err := tool.Call(ctx, args)
	// TODO: differentiate user module's error from dagger error for better error message
	if err != nil {
		res := mcp.NewToolResultText(secrets.Scrub(s.env.toolErrorResponse(ctx, err)))
		res.IsError = true
		return res, true, nil
	}
	res, err := mcpToolResult(result)
	if err != nil {
		return nil, false, err
	}
	res, err = scrubMCPToolResult(res, secrets)
	if err != nil {
		return nil, false, err
	}
	return res, false, nil
}

// mcpToolResult preserves native MCP content crossing the client/server SDK
// boundary. Ordinary tool values keep their existing text/JSON representation.
func mcpToolResult(result any) (*mcp.CallToolResult, error) {
	switch result := result.(type) {
	case *mcpsdk.CallToolResult:
		if result == nil {
			return nil, fmt.Errorf("[dagger] nil MCP tool result")
		}
		// Both SDKs implement the MCP wire format. Transcoding the envelope
		// preserves media, annotations, structured content, and the error flag
		// rather than wrapping the entire result as one text content item.
		data, err := json.Marshal(result)
		if err != nil {
			return nil, fmt.Errorf("[dagger] marshal MCP tool result: %w", err)
		}
		// The server SDK's CallToolResult unmarshaler cannot decode the
		// ResourceContents interface inside embedded resources. Parse content
		// through its map-based decoder, which supports text and blob resources.
		var envelope struct {
			mcp.Result
			Content []map[string]any `json:"content"`
		}
		if err := json.Unmarshal(data, &envelope); err != nil {
			return nil, fmt.Errorf("[dagger] convert MCP tool result: %w", err)
		}
		converted := &mcp.CallToolResult{
			Result:            envelope.Result,
			Content:           []mcp.Content{},
			StructuredContent: result.StructuredContent,
			IsError:           result.IsError,
		}
		for i, content := range envelope.Content {
			part, err := mcp.ParseContent(content)
			if err != nil {
				return nil, fmt.Errorf("[dagger] convert MCP content %d: %w", i, err)
			}
			converted.Content = append(converted.Content, part)
		}
		return converted, nil
	case mcpsdk.CallToolResult:
		return mcpToolResult(&result)
	case *LLMContentBlock:
		return mcpContentResult([]*LLMContentBlock{result})
	case LLMContentBlock:
		return mcpContentResult([]*LLMContentBlock{&result})
	case []*LLMContentBlock:
		return mcpContentResult(result)
	case string:
		return mcp.NewToolResultText(result), nil
	default:
		data, err := json.Marshal(result)
		if err != nil {
			return nil, fmt.Errorf("[dagger] could not JSON marshal tool result: %w", err)
		}
		return mcp.NewToolResultText(string(data)), nil
	}
}

func mcpContentResult(blocks []*LLMContentBlock) (*mcp.CallToolResult, error) {
	if err := ValidateLLMContent(blocks); err != nil {
		return nil, fmt.Errorf("[dagger] invalid tool result: %w", err)
	}
	result := &mcp.CallToolResult{Content: []mcp.Content{}}
	var appendBlock func(*LLMContentBlock) error
	appendBlock = func(block *LLMContentBlock) error {
		switch block.Kind {
		case LLMContentText:
			result.Content = append(result.Content, mcp.NewTextContent(block.Text))
		case LLMContentImage:
			result.Content = append(result.Content, mcp.NewImageContent(base64.StdEncoding.EncodeToString(block.Data), block.MIMEType))
		case LLMContentAudio:
			result.Content = append(result.Content, mcp.NewAudioContent(base64.StdEncoding.EncodeToString(block.Data), block.MIMEType))
		case LLMContentDocument:
			// An embedded resource requires a URI even though the bytes are
			// inline. Use an opaque local identifier, never an external URL.
			result.Content = append(result.Content, mcp.NewEmbeddedResource(mcp.BlobResourceContents{
				URI:      fmt.Sprintf("urn:dagger:tool-result:%d", len(result.Content)),
				MIMEType: block.MIMEType,
				Blob:     base64.StdEncoding.EncodeToString(block.Data),
			}))
		case LLMContentToolResult:
			result.IsError = result.IsError || block.Errored
			if block.Text != "" {
				result.Content = append(result.Content, mcp.NewTextContent(block.Text))
			}
			for _, child := range block.Content {
				if err := appendBlock(child); err != nil {
					return err
				}
			}
		default:
			return fmt.Errorf("[dagger] unsupported tool result content kind %q", block.Kind)
		}
		return nil
	}
	for _, block := range blocks {
		if err := appendBlock(block); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// scrubMCPToolResult returns result with secrets scrubbed from its text: text
// content, embedded text resources and structured content. Media is left
// alone, as in a conversation's tool results. A nil set scrubs nothing.
func scrubMCPToolResult(result *mcp.CallToolResult, secrets *SessionSecrets) (*mcp.CallToolResult, error) {
	if secrets == nil || result == nil {
		return result, nil
	}
	scrubbed := *result
	scrubbed.Content = make([]mcp.Content, len(result.Content))
	for i, content := range result.Content {
		switch c := content.(type) {
		case mcp.TextContent:
			c.Text = secrets.Scrub(c.Text)
			content = c
		case *mcp.TextContent:
			cp := *c
			cp.Text = secrets.Scrub(cp.Text)
			content = &cp
		case mcp.EmbeddedResource:
			c.Resource = scrubMCPResourceContents(c.Resource, secrets)
			content = c
		case *mcp.EmbeddedResource:
			cp := *c
			cp.Resource = scrubMCPResourceContents(cp.Resource, secrets)
			content = &cp
		case mcp.ResourceLink:
			content = scrubMCPResourceLink(c, secrets)
		case *mcp.ResourceLink:
			cp := scrubMCPResourceLink(*c, secrets)
			content = &cp
		}
		scrubbed.Content[i] = content
	}
	if result.Meta != nil {
		data, err := json.Marshal(result.Meta)
		if err != nil {
			return nil, fmt.Errorf("[dagger] marshal tool result meta: %w", err)
		}
		var meta map[string]any
		if err := json.Unmarshal(data, &meta); err != nil {
			return nil, fmt.Errorf("[dagger] decode tool result meta: %w", err)
		}
		if clean, changed := scrubJSONStrings(meta, secrets); changed {
			scrubbed.Meta = mcp.NewMetaFromMap(clean.(map[string]any))
		}
	}
	if result.StructuredContent != nil {
		// Scrub the decoded strings, not the encoded JSON, where a secret
		// with a quote or a control character is escaped and wouldn't match.
		data, err := json.Marshal(result.StructuredContent)
		if err != nil {
			return nil, fmt.Errorf("[dagger] marshal structured tool result: %w", err)
		}
		var structured any
		if err := json.Unmarshal(data, &structured); err != nil {
			return nil, fmt.Errorf("[dagger] decode structured tool result: %w", err)
		}
		if clean, changed := scrubJSONStrings(structured, secrets); changed {
			scrubbed.StructuredContent = clean
		}
	}
	return &scrubbed, nil
}

// scrubJSONStrings scrubs secrets from every string, keys included, of a
// decoded JSON value, reporting whether anything changed.
func scrubJSONStrings(v any, secrets *SessionSecrets) (any, bool) {
	switch v := v.(type) {
	case string:
		clean := secrets.Scrub(v)
		return clean, clean != v
	case []any:
		changed := false
		out := make([]any, len(v))
		for i, item := range v {
			var c bool
			out[i], c = scrubJSONStrings(item, secrets)
			changed = changed || c
		}
		return out, changed
	case map[string]any:
		changed := false
		out := make(map[string]any, len(v))
		for key, item := range v {
			cleanKey := secrets.Scrub(key)
			cleanItem, c := scrubJSONStrings(item, secrets)
			out[cleanKey] = cleanItem
			changed = changed || c || cleanKey != key
		}
		return out, changed
	}
	return v, false
}

func scrubMCPResourceLink(link mcp.ResourceLink, secrets *SessionSecrets) mcp.ResourceLink {
	link.URI = secrets.Scrub(link.URI)
	link.Name = secrets.Scrub(link.Name)
	link.Description = secrets.Scrub(link.Description)
	return link
}

func scrubMCPResourceContents(resource mcp.ResourceContents, secrets *SessionSecrets) mcp.ResourceContents {
	switch r := resource.(type) {
	case mcp.TextResourceContents:
		r.Text = secrets.Scrub(r.Text)
		return r
	case *mcp.TextResourceContents:
		cp := *r
		cp.Text = secrets.Scrub(cp.Text)
		return &cp
	}
	return resource
}

func (s mcpServer) convertToMcpTools(llmTools []LLMTool) ([]mcpserver.ServerTool, error) {
	mcpTools := make([]mcpserver.ServerTool, 0, len(llmTools))
	for _, tool := range llmTools {
		// Skipping methods that return ID
		if strings.HasSuffix(tool.Name, "_id") {
			continue
		}

		mcpTool, err := genMcpTool(tool)
		if err != nil {
			return nil, err
		}
		mcpTools = append(mcpTools, mcpserver.ServerTool{Tool: mcpTool, Handler: s.genMcpToolHandler(tool)})
	}
	return mcpTools, nil
}

func (s mcpServer) setTools(ctx context.Context) error {
	tools, err := s.env.Tools(ctx)
	if err != nil {
		return fmt.Errorf("failed to get tools: %w", err)
	}
	mcpTools, err := s.convertToMcpTools(tools)
	if err != nil {
		return fmt.Errorf("failed to convert tools to MCP: %w", err)
	}
	s.SetTools(mcpTools...)
	return nil
}

func (s mcpServer) run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	if err := s.setTools(ctx); err != nil {
		return err
	}

	errCh := make(chan error)

	stdioSrv := mcpserver.NewStdioServer(s.MCPServer)

	// MCP library requires standard log package
	logger := stdlog.New(bklog.G(ctx).Writer(), "", 0)
	stdioSrv.SetErrorLogger(logger)

	// Start MCP server in a goroutine
	go func() {
		defer close(errCh)
		err := stdioSrv.Listen(ctx, s.pipe, s.pipe)
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, io.EOF) {
			select {
			case <-ctx.Done():
			case errCh <- fmt.Errorf("MCP server error: %w", err):
			}
		}
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-errCh:
		return err
	}
}

// MCP serves the conversation's tools over stdio. self is the conversation
// itself: tool-argument addresses resolve in its scope (LLM.artifacts).
func (llm *LLM) MCP(ctx context.Context, dag *dagql.Server, self dagql.ObjectResult[*LLM]) error {
	// Under the object-tools scheme the LLM only acts through explicitly
	// bound objects. `dagger mcp` exposes the workspace: when nothing was
	// bound, bind each workspace module's main object so its methods are the
	// served MCP tools.
	scopeBase := self
	if len(llm.mcp.boundTools) == 0 {
		wsBefore, err := llm.mcp.WorkspaceID()
		if err != nil {
			return err
		}
		bound, err := llm.mcp.bindWorkspaceModuleTools(ctx)
		if err != nil {
			return fmt.Errorf("bind workspace module tools: %w", err)
		}
		llm.mcp = bound
		// Record the bindings on the conversation, as step() records a
		// rebinding, so its scope has the tools and a real recipe.
		if sels := stateDeltaSelectors(bound, wsBefore, nil); len(sels) > 0 {
			canonical := dag.Canonical()
			for i := range sels {
				sels[i].View = canonical.View
			}
			if err := canonical.Select(ctx, self, &scopeBase, sels...); err != nil {
				return fmt.Errorf("record workspace module tools: %w", err)
			}
		}
	}

	// Get engine client
	query, err := CurrentQuery(ctx)
	if err != nil {
		return fmt.Errorf("failed to get current query: %w", err)
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return fmt.Errorf("engine client error: %w", err)
	}

	rwc, err := bk.OpenPipe(ctx)
	if err != nil {
		return fmt.Errorf("open pipe error: %w", err)
	}

	instructions, err := llm.mcp.DefaultSystemPrompt(ctx)
	if err != nil {
		return err
	}

	standalone := llm.mcp.Standalone()
	standalone.scopeBase = scopeBase
	s := mcpServer{
		mcpserver.NewMCPServer("Dagger", "0.0.1",
			mcpserver.WithInstructions(instructions)),
		dag,
		standalone,
		rwc,
	}

	return s.run(ctx)
}
