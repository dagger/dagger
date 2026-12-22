package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/charmbracelet/huh"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/client/drivers"
	"github.com/dagger/dagger/engine/session/prompt"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/internal/cloud"
	"github.com/stretchr/testify/require"
	"github.com/vito/go-sse/sse"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	logsv1 "go.opentelemetry.io/proto/otlp/logs/v1"
	"golang.org/x/net/http2"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestServeHTTPPreservesArchiveQueries(t *testing.T) {
	const query = "after=a%2Fb%2Bc&limit=3&unsealed=1"
	client := &Client{Params: Params{SecretToken: "session-secret"}, closeCtx: context.Background()}
	called := false
	client.httpClient = &httpClient{secretToken: "engine-secret", inner: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		called = true
		require.Equal(t, query, req.URL.RawQuery)
		require.Equal(t, "a/b+c", req.URL.Query().Get("after"))
		require.Equal(t, "1", req.URL.Query().Get("unsealed"))
		require.Equal(t, "27", req.Header.Get(enginetel.LiveCursorHeader))
		token, _, ok := req.BasicAuth()
		require.True(t, ok)
		require.Equal(t, "engine-secret", token)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("archive")), Request: req}, nil
	})}}
	req := httptest.NewRequest(http.MethodGet, "/v1/telemetry/archives/trace/logs?"+query, nil)
	req.Header.Set(enginetel.LiveCursorHeader, "27")
	req.SetBasicAuth("session-secret", "")
	response := httptest.NewRecorder()
	client.ServeHTTP(response, req)
	require.True(t, called)
	require.Equal(t, http.StatusOK, response.Code)
	require.Equal(t, "archive", response.Body.String())
}

func TestNestedClientServesItsOwnToken(t *testing.T) {
	var mu sync.Mutex
	var engineTokens []string
	exec := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, _, _ := r.BasicAuth()
		mu.Lock()
		engineTokens = append(engineTokens, token)
		mu.Unlock()
		if r.URL.Path == engine.QueryEndpoint {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"data":{"version":"test"}}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	exec.Config.Protocols = new(http.Protocols)
	exec.Config.Protocols.SetUnencryptedHTTP2(true)
	exec.Start()
	defer exec.Close()

	t.Setenv("DAGGER_SESSION_PORT", strconv.Itoa(exec.Listener.Addr().(*net.TCPAddr).Port))
	t.Setenv("DAGGER_SESSION_TOKEN", "exec-token")
	c, err := Connect(context.Background(), Params{SecretToken: "child-token"})
	require.NoError(t, err)
	defer c.Close()

	query := func(token string) int {
		req := httptest.NewRequest(http.MethodPost, "/query", strings.NewReader(`{"query":"{version}"}`))
		req.SetBasicAuth(token, "")
		rec := httptest.NewRecorder()
		c.ServeHTTP(rec, req)
		return rec.Code
	}
	require.Equal(t, http.StatusOK, query("child-token"))
	require.Equal(t, http.StatusUnauthorized, query("exec-token"))

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, engineTokens)
	for _, token := range engineTokens {
		require.Equal(t, "exec-token", token)
	}
}

func TestClientServesChildClients(t *testing.T) {
	var mu sync.Mutex
	var forwarded []http.Header
	exec := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == engine.QueryEndpoint {
			mu.Lock()
			forwarded = append(forwarded, r.Header.Clone())
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"data":{"version":"test"}}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	exec.Config.Protocols = new(http.Protocols)
	exec.Config.Protocols.SetUnencryptedHTTP2(true)
	exec.Start()
	defer exec.Close()

	t.Setenv("DAGGER_SESSION_PORT", strconv.Itoa(exec.Listener.Addr().(*net.TCPAddr).Port))
	t.Setenv("DAGGER_SESSION_TOKEN", "exec-token")
	c, err := Connect(context.Background(), Params{SecretToken: "parent-token"})
	require.NoError(t, err)
	defer c.Close()

	childMetadata := func(id string) string {
		return engine.ClientMetadata{ClientID: id}.AppendToHTTPHeaders(http.Header{}).Get(engine.ClientMetadataMetaKey)
	}
	query := func(header http.Header) http.Header {
		req := httptest.NewRequest(http.MethodPost, "/query", strings.NewReader(`{"query":"{version}"}`))
		maps.Copy(req.Header, header)
		req.SetBasicAuth("parent-token", "")
		rec := httptest.NewRecorder()
		c.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		mu.Lock()
		defer mu.Unlock()
		return forwarded[len(forwarded)-1]
	}
	requireFrom := func(t *testing.T, h http.Header, clientID string, children ...string) {
		t.Helper()
		md, err := engine.ClientMetadataFromHTTPHeaders(h)
		require.NoError(t, err)
		require.Equal(t, clientID, md.ClientID)
		require.Equal(t, children, h.Values(engine.ChildClientMetadataMetaKey))
	}

	// An SDK client sends no metadata and is served as this client.
	requireFrom(t, query(http.Header{}), c.ID)

	// A CLI child is passed on as this client's child.
	requireFrom(t, query(http.Header{
		engine.ClientMetadataMetaKey: {childMetadata("child")},
	}), c.ID, childMetadata("child"))

	// A child serving a child of its own passes it on behind itself.
	requireFrom(t, query(http.Header{
		engine.ClientMetadataMetaKey:      {childMetadata("child")},
		engine.ChildClientMetadataMetaKey: {childMetadata("grandchild")},
	}), c.ID, childMetadata("grandchild"), childMetadata("child"))
}

type nestedPromptHandler struct {
	boolPrompts int
	forms       int
}

func (h *nestedPromptHandler) HandlePrompt(_ context.Context, _, _ string, dest any) error {
	h.boolPrompts++
	*dest.(*bool) = false
	return nil
}

func (h *nestedPromptHandler) HandleForm(_ context.Context, _ *huh.Form) error {
	h.forms++
	return errors.New("user canceled selection")
}

func TestNestedClientServesLocalPromptsBeforeInit(t *testing.T) {
	// Exercise Connect and the HTTP-to-gRPC reverse connection, not just the
	// Prompt service in isolation. Init represents startup workspace capture.
	for _, failInit := range []bool{false, true} {
		t.Run(fmt.Sprintf("init failure=%t", failInit), func(t *testing.T) {
			handler := &nestedPromptHandler{}
			connections := make(chan *grpc.ClientConn, 1)
			initDone := make(chan struct{})
			var promptConn *grpc.ClientConn
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case engine.SessionAttachablesEndpoint:
					metadata, err := engine.ClientMetadataFromHTTPHeaders(r.Header)
					require.NoError(t, err)
					require.Equal(t, "interactive-cli", metadata.ClientID)
					require.Contains(t, r.Header.Values(engine.SessionMethodNameMetaKey), "/dagger.prompt.Prompt/PromptSelect")
					conn, _, err := w.(http.Hijacker).Hijack()
					require.NoError(t, err)
					_, err = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n")
					require.NoError(t, err)
					_, err = io.ReadFull(conn, make([]byte, 1))
					require.NoError(t, err)
					var dialed bool
					cc, err := grpc.NewClient("passthrough:///nested-prompts",
						grpc.WithTransportCredentials(insecure.NewCredentials()),
						grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
							if dialed {
								return nil, errors.New("attachable channel closed")
							}
							dialed = true
							return conn, nil
						}))
					require.NoError(t, err)
					connections <- cc
				case engine.InitEndpoint:
					defer close(initDone)
					select {
					case promptConn = <-connections:
					case <-r.Context().Done():
						return
					}
					prompts := prompt.NewPromptClient(promptConn)
					answer, err := prompts.PromptBool(r.Context(), &prompt.BoolRequest{Prompt: "Include untracked files?", Default: true})
					require.NoError(t, err)
					require.False(t, answer.Response, "the CLI's No must override the default")
					_, err = prompts.PromptSelect(r.Context(), &prompt.SelectRequest{
						Prompt: "Include untracked files?", DefaultChoice: "skip",
						Choices: []*prompt.SelectChoice{{Id: "include", Label: "Include"}, {Id: "skip", Label: "Skip"}},
					})
					require.ErrorContains(t, err, "user canceled selection")
					if failInit {
						panic(http.ErrAbortHandler)
					}
				case engine.ShutdownEndpoint:
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
				}
			}))
			server.Config.Protocols = new(http.Protocols)
			server.Config.Protocols.SetHTTP1(true)
			server.Config.Protocols.SetUnencryptedHTTP2(true)
			server.Start()
			defer server.Close()
			port := strconv.Itoa(server.Listener.Addr().(*net.TCPAddr).Port)
			t.Setenv("DAGGER_SESSION_PORT", port)
			t.Setenv("DAGGER_SESSION_TOKEN", "nested-token")
			t.Setenv(engine.NestedClientIDEnv, "bootstrap")
			t.Setenv(engine.NestedClientAttachablesEnv, port)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			c, err := Connect(ctx, Params{ID: "interactive-cli", PromptHandler: handler})
			if failInit {
				require.ErrorContains(t, err, "initialize nested client")
			} else {
				require.NoError(t, err)
				require.NoError(t, c.Close())
			}
			select {
			case <-initDone:
			case <-ctx.Done():
				t.Fatal("init did not reach the nested prompt channel")
			}
			require.NotNil(t, promptConn)
			defer promptConn.Close()
			require.Eventually(t, func() bool { return promptConn.GetState() != connectivity.Ready }, time.Second, time.Millisecond,
				"both close and failed Connect must stop the reverse attachable channel")
			require.Equal(t, 1, handler.boolPrompts)
			require.Equal(t, 1, handler.forms)
		})
	}
}

func TestNestedClientPreservesBootstrapWithoutLocalPrompt(t *testing.T) {
	const execPort = "(the exec's port)"
	for _, test := range []struct {
		name        string
		execID      string
		attachables string
		handler     prompt.PromptHandler
	}{
		{name: "headless exec", execID: "bootstrap", attachables: execPort},
		{name: "dagger run", attachables: execPort, handler: &nestedPromptHandler{}},
		// A proxy started in the exec (`dagger session`, `dagger listen`)
		// serves its own port, and binds its children to its own channel.
		{name: "session proxy", execID: "bootstrap", attachables: "1", handler: &nestedPromptHandler{}},
		// An engine predating client-owned attachables would not bind them.
		{name: "older engine", execID: "bootstrap", handler: &nestedPromptHandler{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case engine.InitEndpoint, engine.ShutdownEndpoint:
				default:
					t.Errorf("must retain outer attachables, got %s", r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			server.Config.Protocols = new(http.Protocols)
			server.Config.Protocols.SetHTTP1(true)
			server.Config.Protocols.SetUnencryptedHTTP2(true)
			server.Start()
			defer server.Close()
			port := strconv.Itoa(server.Listener.Addr().(*net.TCPAddr).Port)
			t.Setenv("DAGGER_SESSION_PORT", port)
			t.Setenv(engine.NestedClientIDEnv, test.execID)
			attachables := test.attachables
			if attachables == execPort {
				attachables = port
			}
			t.Setenv(engine.NestedClientAttachablesEnv, attachables)
			c, err := Connect(t.Context(), Params{PromptHandler: test.handler})
			require.NoError(t, err)
			require.Nil(t, c.sessionSrv)
			require.NoError(t, c.Close())
		})
	}
}

func TestTelemetryContextUsesClientLifetime(t *testing.T) {
	t.Parallel()

	internalCtx, cancelInternal := context.WithCancelCause(context.Background())
	client := &Client{internalCtx: internalCtx}
	requestCtx, cancelRequest := context.WithCancel(context.Background())
	telemetryCtx, cancelTelemetry := client.telemetryContext(requestCtx)
	defer cancelTelemetry(context.Canceled)

	cancelRequest()
	select {
	case <-telemetryCtx.Done():
		t.Fatal("request cancellation interrupted client telemetry drain")
	case <-time.After(10 * time.Millisecond):
	}

	clientClosed := errors.New("client initialization failed")
	cancelInternal(clientClosed)
	select {
	case <-telemetryCtx.Done():
		require.ErrorIs(t, context.Cause(telemetryCtx), clientClosed)
	case <-time.After(time.Second):
		t.Fatal("client lifetime cancellation did not stop telemetry")
	}
}

func TestOTLPConsumerStopsOnContextCancellation(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	reader, writer := io.Pipe()
	defer writer.Close()
	body := &observedReadCloser{
		ReadCloser:  reader,
		readStarted: make(chan struct{}),
	}
	defer body.Close()

	httpClient := &httpClient{
		inner: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						"Content-Type": []string{enginetel.LiveContentType},
					},
					Body:    body,
					Request: req,
				}, nil
			}),
		},
	}
	telemetry := new(errgroup.Group)
	consumer := &otlpConsumer{
		httpClient: httpClient,
		path:       "/v1/traces",
		eg:         telemetry,
	}

	require.NoError(t, consumer.Consume(ctx, func([]byte, liveTelemetryEncoding) error {
		return errors.New("unexpected telemetry event")
	}))

	select {
	case <-body.readStarted:
	case <-time.After(time.Second):
		t.Fatal("telemetry consumer did not start reading")
	}

	cancel()
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- telemetry.Wait()
	}()

	select {
	case err := <-waitDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("telemetry consumer did not stop after context cancellation")
	}
}

func TestClientMetadataReportsCloudEngine(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name       string
		runnerHost string
		want       bool
	}{
		{name: "cloud", runnerHost: engine.DefaultCloudRunnerHost, want: true},
		{name: "local", runnerHost: "unix:///var/run/dagger.sock", want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			client := &Client{Params: Params{RunnerHost: test.runnerHost}}
			require.Equal(t, test.want, client.clientMetadata().CloudEngine)
		})
	}
}

// A client sends the Dagger Cloud claim it connects under: its Cloud
// connector's, from the engine assignment's claim_id, or else the one its
// launcher gave it in DAGGER_CLOUD_CLAIM_ID.
func TestClientMetadataCarriesTheCloudClaim(t *testing.T) {
	t.Setenv(cloudClaimIDEnvName, "claim-from-launcher")
	require.Equal(t, "claim-from-launcher", (&Client{}).clientMetadata().CloudClaimID)

	var spec cloud.EngineSpec
	require.NoError(t, json.Unmarshal([]byte(`{"instance_id":"engine-1","claim_id":"claim-from-assignment"}`), &spec))
	connected := &Client{connector: &drivers.DaggerCloudConnector{EngineSpec: spec}}
	md := connected.clientMetadata()
	require.Equal(t, "claim-from-assignment", md.CloudClaimID)
	require.Equal(t, "engine-1", md.CloudScaleOutEngineID)
}

func TestOTLPConsumerReconnectsFromLastCursor(t *testing.T) {
	t.Parallel()

	var requests int
	httpClient := &httpClient{
		inner: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				var stream bytes.Buffer
				switch requests {
				case 1:
					if cursor := req.Header.Get(enginetel.LiveCursorHeader); cursor != "" {
						return nil, fmt.Errorf("initial cursor = %q", cursor)
					}
					if err := enginetel.WriteLiveHello(&stream, 0); err != nil {
						return nil, err
					}
					if err := enginetel.WriteLiveFrame(&stream, 7, []byte("batch one")); err != nil {
						return nil, err
					}
				case 2:
					if cursor := req.Header.Get(enginetel.LiveCursorHeader); cursor != "7" {
						return nil, fmt.Errorf("resume cursor = %q, want 7", cursor)
					}
					if cursor := req.Header.Get(enginetel.LegacyLiveCursorHeader); cursor != "7" {
						return nil, fmt.Errorf("legacy resume cursor = %q, want 7", cursor)
					}
					if cursor := req.Header.Get("Last-Event-ID"); cursor != "7" {
						return nil, fmt.Errorf("standard SSE resume cursor = %q, want 7", cursor)
					}
					// The hello echoes the resume cursor, which must not trip the
					// client's non-increasing cursor check.
					if err := enginetel.WriteLiveHello(&stream, 7); err != nil {
						return nil, err
					}
					if err := enginetel.WriteLiveFrame(&stream, 9, []byte("batch two")); err != nil {
						return nil, err
					}
					if err := enginetel.WriteLiveTerminal(&stream, 9); err != nil {
						return nil, err
					}
				default:
					return nil, fmt.Errorf("unexpected request %d", requests)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						"Content-Type": []string{enginetel.LiveContentType},
					},
					Body:    io.NopCloser(bytes.NewReader(stream.Bytes())),
					Request: req,
				}, nil
			}),
		},
	}

	telemetryGroup := new(errgroup.Group)
	consumer := &otlpConsumer{
		httpClient: httpClient,
		path:       "/v1/traces",
		eg:         telemetryGroup,
	}
	var batches [][]byte
	require.NoError(t, consumer.Consume(context.Background(), func(payload []byte, _ liveTelemetryEncoding) error {
		batches = append(batches, bytes.Clone(payload))
		return nil
	}))

	waitDone := make(chan error, 1)
	go func() { waitDone <- telemetryGroup.Wait() }()
	select {
	case err := <-waitDone:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("telemetry consumer did not finish after terminal frame")
	}
	require.Equal(t, [][]byte{[]byte("batch one"), []byte("batch two")}, batches)
	require.Equal(t, 2, requests)
}

// The engine announces a row it had to skip (one too large for any frame) as
// an empty data frame, so the client's cursor must advance on it and the
// terminal cursor must then match.
func TestOTLPConsumerAdvancesCursorOnEmptyFrame(t *testing.T) {
	t.Parallel()

	var stream bytes.Buffer
	require.NoError(t, enginetel.WriteLiveHello(&stream, 0))
	require.NoError(t, enginetel.WriteLiveFrame(&stream, 3, []byte("batch one")))
	require.NoError(t, enginetel.WriteLiveFrame(&stream, 4, nil))
	require.NoError(t, enginetel.WriteLiveTerminal(&stream, 4))

	var requests int
	httpClient := &httpClient{
		inner: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				return &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						"Content-Type": []string{enginetel.LiveContentType},
					},
					Body:    io.NopCloser(bytes.NewReader(stream.Bytes())),
					Request: req,
				}, nil
			}),
		},
	}

	telemetryGroup := new(errgroup.Group)
	consumer := &otlpConsumer{
		httpClient: httpClient,
		path:       "/v1/logs",
		eg:         telemetryGroup,
	}
	var batches [][]byte
	require.NoError(t, consumer.Consume(context.Background(), func(payload []byte, _ liveTelemetryEncoding) error {
		batches = append(batches, bytes.Clone(payload))
		return nil
	}))
	require.NoError(t, telemetryGroup.Wait())
	require.Equal(t, [][]byte{[]byte("batch one"), {}}, batches)
	require.Equal(t, 1, requests, "the terminal cursor matched, so no reconnect")
}

func TestOTLPConsumerDecodesLegacySSEProtoJSON(t *testing.T) {
	t.Parallel()

	rawBody := []byte{0, 1, 2, 0xff}
	batch := &collogspb.ExportLogsServiceRequest{
		ResourceLogs: []*logsv1.ResourceLogs{{
			ScopeLogs: []*logsv1.ScopeLogs{{
				LogRecords: []*logsv1.LogRecord{{
					Body: &commonv1.AnyValue{Value: &commonv1.AnyValue_BytesValue{BytesValue: rawBody}},
				}},
			}},
		}},
	}
	payload, err := protojson.Marshal(batch)
	require.NoError(t, err)
	var stream bytes.Buffer
	require.NoError(t, (sse.Event{Name: "subscribed"}).Write(&stream))
	require.NoError(t, (sse.Event{Name: "logs", ID: "4", Data: payload}).Write(&stream))

	httpClient := &httpClient{
		inner: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				accept := req.Header.Get("Accept")
				if !strings.Contains(accept, enginetel.LiveContentType) || !strings.Contains(accept, enginetel.LegacyLiveContentType) {
					return nil, fmt.Errorf("Accept = %q", accept)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						"Content-Type": []string{enginetel.LegacyLiveContentType + "; charset=utf-8"},
					},
					Body:    io.NopCloser(bytes.NewReader(stream.Bytes())),
					Request: req,
				}, nil
			}),
		},
	}

	telemetryGroup := new(errgroup.Group)
	consumer := &otlpConsumer{
		httpClient: httpClient,
		path:       "/v1/logs",
		eg:         telemetryGroup,
	}
	var got collogspb.ExportLogsServiceRequest
	var gotEncoding liveTelemetryEncoding
	var decodeErr error
	require.NoError(t, consumer.Consume(context.Background(), func(data []byte, encoding liveTelemetryEncoding) error {
		gotEncoding = encoding
		decodeErr = unmarshalLiveTelemetry(data, encoding, &got)
		return decodeErr
	}))
	require.NoError(t, telemetryGroup.Wait())
	require.NoError(t, decodeErr)
	require.Equal(t, liveTelemetryProtoJSON, gotEncoding)
	require.Equal(t, rawBody, got.ResourceLogs[0].ScopeLogs[0].LogRecords[0].Body.GetBytesValue())
}

func TestOTLPConsumerDoesNotReconnectStreamErrors(t *testing.T) {
	t.Parallel()

	var requests int
	httpClient := &httpClient{
		inner: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				var stream bytes.Buffer
				if err := enginetel.WriteLiveHello(&stream, 0); err != nil {
					return nil, err
				}
				if err := enginetel.WriteLiveError(&stream, 0, errors.New("oversized telemetry row")); err != nil {
					return nil, err
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						"Content-Type": []string{enginetel.LiveContentType},
					},
					Body:    io.NopCloser(bytes.NewReader(stream.Bytes())),
					Request: req,
				}, nil
			}),
		},
	}

	telemetryGroup := new(errgroup.Group)
	consumer := &otlpConsumer{
		httpClient: httpClient,
		path:       "/v1/traces",
		eg:         telemetryGroup,
	}
	require.NoError(t, consumer.Consume(context.Background(), func([]byte, liveTelemetryEncoding) error {
		return errors.New("unexpected telemetry event")
	}))

	waitDone := make(chan error, 1)
	go func() { waitDone <- telemetryGroup.Wait() }()
	select {
	case err := <-waitDone:
		require.ErrorIs(t, err, enginetel.ErrLiveStream)
	case <-time.After(time.Second):
		t.Fatal("telemetry consumer retried a non-reconnectable stream error")
	}
	require.Equal(t, 1, requests)
}

func TestClientMetadataUsesExplicitModuleInsteadOfWorkspaceModules(t *testing.T) {
	t.Parallel()

	client := &Client{
		Params: Params{
			ID:                   "client",
			SessionID:            "session",
			SecretToken:          "secret",
			Module:               "./explicit",
			LoadWorkspaceModules: true,
		},
	}

	md := client.clientMetadata()

	require.False(t, md.LoadWorkspaceModules)
	require.Equal(t, []engine.ExtraModule{{
		Ref:  "./explicit",
		Main: true,
	}}, md.ExtraModules)
}

func TestClientMetadataForwardsWorkspaceModuleScopeOnlyWithWorkspaceModules(t *testing.T) {
	t.Parallel()

	client := &Client{
		Params: Params{
			ID:                   "client",
			SessionID:            "session",
			SecretToken:          "secret",
			LoadWorkspaceModules: true,
			WorkspaceModuleScope: "good-mod",
		},
	}

	md := client.clientMetadata()
	require.True(t, md.LoadWorkspaceModules)
	require.Equal(t, "good-mod", md.WorkspaceModuleScope)

	// With an explicit -m module there are no pending workspace modules to
	// narrow, so the scope must not travel.
	client.Params.Module = "./explicit"
	md = client.clientMetadata()
	require.False(t, md.LoadWorkspaceModules)
	require.Empty(t, md.WorkspaceModuleScope)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type observedReadCloser struct {
	io.ReadCloser
	readStarted chan struct{}
	readOnce    sync.Once
}

func (body *observedReadCloser) Read(p []byte) (int, error) {
	body.readOnce.Do(func() {
		close(body.readStarted)
	})
	return body.ReadCloser.Read(p)
}

// listen accepts connections and hands each to handle, like an engine or a
// tunnel in front of one.
func listen(t *testing.T, handle func(net.Conn)) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		l.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range conns {
			conn.Close()
		}
	})
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
			go handle(conn)
		}
	}()
	return l.Addr().String()
}

func dial(t *testing.T, addr string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	return conn
}

// noDeadlineConn ignores deadlines, like the command-backed conns of the
// docker, ssh and kube-pod drivers.
type noDeadlineConn struct {
	net.Conn
}

func (noDeadlineConn) SetDeadline(time.Time) error      { return nil }
func (noDeadlineConn) SetReadDeadline(time.Time) error  { return nil }
func (noDeadlineConn) SetWriteDeadline(time.Time) error { return nil }

// stalledConns are conns to a server that accepts connections but never
// delivers them to the engine.
func stalledConns(t *testing.T) map[string]func(*testing.T) net.Conn {
	addr := listen(t, func(net.Conn) {})
	return map[string]func(*testing.T) net.Conn{
		"tcp": func(t *testing.T) net.Conn {
			return dial(t, addr)
		},
		"without deadlines": func(t *testing.T) net.Conn {
			return noDeadlineConn{dial(t, addr)}
		},
	}
}

// connectSessionAttachables runs the handshake on conn and fails the test if
// it doesn't return within a bound, instead of hanging the test.
func connectSessionAttachables(ctx context.Context, t *testing.T, conn net.Conn) (*SessionAttachablesServer, error) {
	t.Helper()
	type result struct {
		srv *SessionAttachablesServer
		err error
	}
	resCh := make(chan result, 1)
	go func() {
		srv, err := ConnectSessionAttachables(ctx, conn, http.Header{})
		resCh <- result{srv, err}
	}()
	select {
	case res := <-resCh:
		return res.srv, res.err
	case <-time.After(10 * time.Second):
		t.Fatal("ConnectSessionAttachables did not return")
		return nil, nil
	}
}

func withHandshakeTimeout(t *testing.T, timeout time.Duration) {
	orig := sessionAttachablesHandshakeTimeout
	sessionAttachablesHandshakeTimeout = timeout
	t.Cleanup(func() { sessionAttachablesHandshakeTimeout = orig })
}

func TestConnectSessionAttachablesTimesOutWhenEngineNeverAnswers(t *testing.T) {
	withHandshakeTimeout(t, 100*time.Millisecond)
	for name, conn := range stalledConns(t) {
		t.Run(name, func(t *testing.T) {
			_, err := connectSessionAttachables(t.Context(), t, conn(t))
			require.ErrorContains(t, err, "engine did not answer within 100ms")
		})
	}
}

func TestConnectSessionAttachablesStopsWhenContextIsCanceled(t *testing.T) {
	for name, conn := range stalledConns(t) {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			time.AfterFunc(100*time.Millisecond, cancel)
			_, err := connectSessionAttachables(ctx, t, conn(t))
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

func TestConnectSessionAttachablesConnOutlivesHandshake(t *testing.T) {
	withHandshakeTimeout(t, 100*time.Millisecond)
	addr := listen(t, func(conn net.Conn) {
		if !acceptSessionAttachables(conn) {
			return
		}
		// the session lives on long after the handshake
		time.Sleep(300 * time.Millisecond)
		conn.Write([]byte("x"))
	})

	ctx, cancel := context.WithCancel(t.Context())
	srv, err := connectSessionAttachables(ctx, t, dial(t, addr))
	require.NoError(t, err)
	// neither the handshake's timeout nor its context may close the session's conn
	cancel()
	buf := make([]byte, 1)
	_, err = io.ReadFull(srv.Conn, buf)
	require.NoError(t, err)
	require.Equal(t, "x", string(buf))
}

// acceptSessionAttachables answers a session attachables handshake on conn as
// the engine does, and reports whether the client completed it.
func acceptSessionAttachables(conn net.Conn) bool {
	req, err := http.ReadRequest(bufio.NewReader(conn))
	if err != nil || req.URL.Path != engine.SessionAttachablesEndpoint {
		conn.Close()
		return false
	}
	resp := &http.Response{
		StatusCode: http.StatusSwitchingProtocols,
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     http.Header{},
	}
	if err := resp.Write(conn); err != nil {
		return false
	}
	_, err = io.ReadFull(conn, make([]byte, 1))
	return err == nil
}

// serveSessionAttachablesTo connects session attachables to an engine
// stand-in and serves them. Once the handshake is done, engine runs on the
// stand-in's end of the connection; its result is returned.
func serveSessionAttachablesTo(t *testing.T, engine func(net.Conn) error) error {
	t.Helper()
	checked := make(chan error, 1)
	addr := listen(t, func(conn net.Conn) {
		if acceptSessionAttachables(conn) {
			checked <- engine(conn)
		}
	})

	srv, err := connectSessionAttachables(t.Context(), t, dial(t, addr))
	require.NoError(t, err)
	go srv.Run(t.Context())
	select {
	case err := <-checked:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("the engine's health check did not return")
		return nil
	}
}

// checkSessionAttachablesHealth calls the health check of the session
// attachables on the other end of conn, as the engine does.
func checkSessionAttachablesHealth(conn net.Conn) error {
	cc, err := grpc.NewClient("passthrough:engine",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return conn, nil
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		return err
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = grpc_health_v1.NewHealthClient(cc).Check(ctx, &grpc_health_v1.HealthCheckRequest{})
	return err
}

// An engine under load can take a while after the handshake to start the
// gRPC client that calls the attachables. The session waits for it.
func TestSessionAttachablesWaitForASlowEngine(t *testing.T) {
	t.Parallel()
	err := serveSessionAttachablesTo(t, func(conn net.Conn) error {
		// Longer than the 10s that x/net's HTTP/2 server allows for a
		// client's preface.
		time.Sleep(11 * time.Second)
		return checkSessionAttachablesHealth(conn)
	})
	require.NoError(t, err)
}

// slowSettingsConn writes the HTTP/2 client preface at once, and holds back
// what follows it, the client's first SETTINGS frame, for delay.
type slowSettingsConn struct {
	net.Conn
	mu      sync.Mutex
	written int
	delay   time.Duration
}

func (c *slowSettingsConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.written >= len(http2.ClientPreface) {
		time.Sleep(c.delay)
		c.delay = 0
	}
	n, err := c.Conn.Write(p)
	c.written += n
	return n, err
}

// The engine can also be slow between its preface and its first SETTINGS
// frame. The session waits for that too.
func TestSessionAttachablesWaitForSlowEngineSettings(t *testing.T) {
	t.Parallel()
	err := serveSessionAttachablesTo(t, func(conn net.Conn) error {
		// Longer than the 2s that x/net's HTTP/2 server allows for a
		// client's first SETTINGS frame.
		return checkSessionAttachablesHealth(&slowSettingsConn{Conn: conn, delay: 3 * time.Second})
	})
	require.NoError(t, err)
}
