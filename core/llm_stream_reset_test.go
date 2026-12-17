package core

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
)

// Use a failing body reader so the real SDK reads the event before seeing
// the reset, but the entire retry budget can run on synctest's clock.
func TestCodexStreamResetBackoff(t *testing.T) {
	reset := http2.StreamError{StreamID: 1, Code: http2.ErrCodeInternal, Cause: errors.New("received from peer")}
	const delta = `data: {"type":"response.output_text.delta","delta":"partial"}` + "\n\n"
	for _, tc := range []struct {
		name    string
		body    string
		readErr error
		status  int
		cancel  bool
		retry   bool
		wantErr string
	}{
		{name: "persistent", body: delta, readErr: fmt.Errorf("read: %w", reset), retry: true},
		{name: "cancel during backoff", body: delta, readErr: reset, cancel: true},
		{name: "same text but not transport", body: delta, readErr: errors.New(reset.Error())},
		{name: "reset reading a rejected request", status: http.StatusBadRequest, readErr: reset},
		{name: "other reset", body: delta, readErr: http2.StreamError{StreamID: 1, Code: http2.ErrCodeCancel, Cause: reset.Cause}},
		{name: "local error", body: delta, readErr: http2.StreamError{StreamID: 1, Code: http2.ErrCodeInternal}},
		{name: "explicit failure", body: `data: {"type":"response.failed","response":{"status":"failed"}}` + "\n\n", readErr: reset, wantErr: "model finished: failed"},
		{name: "explicit incomplete", body: `data: {"type":"response.incomplete","response":{"status":"incomplete"}}` + "\n\n", readErr: reset, wantErr: "model finished: incomplete"},
		{name: "provider error", body: `data: {"type":"error","message":"INTERNAL_ERROR"}` + "\n\n", readErr: reset, wantErr: "Responses error: INTERNAL_ERROR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _ := newLLMEndpointTestCtx(t)
			query, err := CurrentQuery(ctx)
			require.NoError(t, err)
			llm, err := query.NewLLM(ctx, "claude-sonnet-4-5", "anthropic")
			require.NoError(t, err)
			ep, err := llm.Endpoint(ctx)
			require.NoError(t, err)
			var requests int
			ep.Client = newOpenAICodexClient(&LLMEndpoint{
				Model: "gpt-5", Provider: OpenAICodex, AuthToken: "test", BaseURL: "https://example.invalid",
				httpTransport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					requests++
					return &http.Response{
						Request: req, StatusCode: cmp.Or(tc.status, http.StatusOK),
						Header: http.Header{"Content-Type": {"text/event-stream"}},
						Body:   io.NopCloser(io.MultiReader(strings.NewReader(tc.body), iotest.ErrReader(tc.readErr))),
					}, nil
				}),
			})
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(ctx)
				defer cancel()
				if tc.cancel {
					time.AfterFunc(time.Millisecond, cancel)
				}
				start := time.Now()
				res, err := llm.sendQueryWithRetry(ctx, nil, llmTestHistory(), nil, "", 0)
				require.Nil(t, res)
				if tc.retry {
					require.Greater(t, requests, 1)
					require.LessOrEqual(t, time.Since(start), 2*time.Minute)
					require.ErrorContains(t, err, "stream reset before completion")
					require.ErrorIs(t, err, reset)
					return
				}
				require.Equal(t, 1, requests)
				switch {
				case tc.cancel:
					require.ErrorIs(t, err, context.Canceled)
					require.Equal(t, time.Millisecond, time.Since(start))
				case tc.wantErr != "":
					require.ErrorContains(t, err, tc.wantErr)
				default:
					require.ErrorIs(t, err, tc.readErr)
				}
			})
		})
	}
}
