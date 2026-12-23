package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func TestMCPServerScrubsSessionSecrets(t *testing.T) {
	secrets := NewSessionSecrets()
	ctx := ContextWithQuery(t.Context(), &Query{Server: &mockServer{sessionSecrets: secrets}})
	// A quote is escaped in JSON: structured content must be scrubbed
	// decoded, not encoded.
	const secret = `hun"ter2`
	RecordSessionSecret(ctx, []byte(secret))
	s := mcpServer{env: newMCP()}
	call := func(ctx context.Context, result any, err error) (*mcp.CallToolResult, bool, error) {
		return s.callTool(ctx, LLMTool{Name: "leak", Call: func(context.Context, any) (any, error) {
			return result, err
		}}, nil)
	}
	texts := func(res *mcp.CallToolResult) string {
		var b strings.Builder
		for _, content := range res.Content {
			switch c := content.(type) {
			case mcp.TextContent:
				b.WriteString(c.Text + "\n")
			case mcp.EmbeddedResource:
				b.WriteString(c.Resource.(mcp.TextResourceContents).Text + "\n")
			}
		}
		return b.String()
	}

	t.Run("text", func(t *testing.T) {
		res, failed, err := call(ctx, "token: "+secret, nil)
		require.NoError(t, err)
		require.False(t, failed)
		require.Equal(t, "token: ***\n", texts(res))
	})

	t.Run("error", func(t *testing.T) {
		res, failed, err := call(ctx, nil, errors.New("boom: "+secret))
		require.NoError(t, err)
		require.True(t, failed)
		require.True(t, res.IsError)
		require.Equal(t, "boom: ***\n", texts(res))
	})

	t.Run("native result", func(t *testing.T) {
		native := &mcpsdk.CallToolResult{
			Content: []mcpsdk.Content{
				&mcpsdk.TextContent{Text: "a " + secret},
				&mcpsdk.EmbeddedResource{Resource: &mcpsdk.ResourceContents{URI: "file:///x", Text: "b " + secret}},
				&mcpsdk.ImageContent{MIMEType: "image/png", Data: []byte(secret)},
			},
			StructuredContent: map[string]any{"token": secret, "list": []any{"c " + secret, 1}},
		}
		res, failed, err := call(ctx, native, nil)
		require.NoError(t, err)
		require.False(t, failed)
		require.Equal(t, "a ***\nb ***\n", texts(res))
		data, err := json.Marshal(res.StructuredContent)
		require.NoError(t, err)
		require.JSONEq(t, `{"token":"***","list":["c ***",1]}`, string(data))
		// The native result itself is not mutated.
		require.Equal(t, secret, native.StructuredContent.(map[string]any)["token"])
	})

	t.Run("links, meta and JSON-escaped text", func(t *testing.T) {
		const key = "-----BEGIN KEY-----\nabc123\n-----END KEY-----"
		RecordSessionSecret(ctx, []byte(key))
		mirrored, err := json.Marshal(map[string]any{"key": key})
		require.NoError(t, err)
		native := &mcpsdk.CallToolResult{
			Meta: mcpsdk.Meta{"k": "m " + secret},
			Content: []mcpsdk.Content{
				// A native result's text usually mirrors its structured
				// content, JSON-encoded.
				&mcpsdk.TextContent{Text: string(mirrored)},
				&mcpsdk.ResourceLink{URI: "file:///" + secret, Name: "n " + secret, Description: "d " + secret},
			},
			StructuredContent: map[string]any{"key": key},
		}
		res, _, err := call(ctx, native, nil)
		require.NoError(t, err)
		require.Equal(t, `{"key":"***"}`+"\n", texts(res))
		link := res.Content[1].(mcp.ResourceLink)
		require.Equal(t, "file:///***", link.URI)
		require.Equal(t, "n ***", link.Name)
		require.Equal(t, "d ***", link.Description)
		meta, err := json.Marshal(res.Meta)
		require.NoError(t, err)
		require.JSONEq(t, `{"k":"m ***"}`, string(meta))
		structured, err := json.Marshal(res.StructuredContent)
		require.NoError(t, err)
		require.JSONEq(t, `{"key":"***"}`, string(structured))

		// A list a module function returns is JSON text.
		res, _, err = call(ctx, []string{"x", key}, nil)
		require.NoError(t, err)
		require.NotContains(t, texts(res), "abc123")
	})

	t.Run("a value never resolved is left alone", func(t *testing.T) {
		res, _, err := call(ctx, "other: never-resolved", nil)
		require.NoError(t, err)
		require.Equal(t, "other: never-resolved\n", texts(res))
	})

	t.Run("fails closed outside a session", func(t *testing.T) {
		_, _, err := call(t.Context(), "token: "+secret, nil)
		require.Error(t, err)
	})
}
