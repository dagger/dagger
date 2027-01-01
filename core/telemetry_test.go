package core

import (
	"context"
	"net/http"
	"os"
	"testing"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/dagger/dagger/auth"
	"github.com/dagger/dagger/core/gitref"
	workspacepkg "github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	engineclient "github.com/dagger/dagger/engine/client"
	"github.com/dagger/dagger/engine/clientdb"
	"github.com/dagger/dagger/engine/engineutil"
	serverresolver "github.com/dagger/dagger/engine/server/resolver"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/internal/buildkit/executor/oci"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/dagger/dagger/util/gitutil/gitutiltest"
	telemetry "github.com/dagger/otel-go"
	"github.com/moby/locker"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
)

func testResultCall(field string, typ dagql.Typed, receiver *dagql.ResultCall) *dagql.ResultCall {
	var ref *dagql.ResultCallRef
	if receiver != nil {
		ref = &dagql.ResultCallRef{Call: receiver}
	}
	return &dagql.ResultCall{
		Kind:     dagql.ResultCallKindField,
		Field:    field,
		Type:     dagql.NewResultCallType(typ.Type()),
		Receiver: ref,
	}
}

type mockServer struct {
	moduleSource   *ModuleSource
	functionCall   *FunctionCall
	clientMetadata *engine.ClientMetadata
	attachables    map[string]*grpc.ClientConn
	workspaceLock  *workspacepkg.Lock
	lockWritable   bool
}

func (*mockServer) CurrentClientModules(context.Context) ([]WorkspaceClientModule, error) {
	return nil, nil
}

func (*mockServer) AuthorizeGitPush(context.Context, string, string, bool, string, bool) (*GitPushAuthorization, error) {
	panic("unexpected AuthorizeGitPush")
}

func (*mockServer) AuthorizeGitRead(context.Context, string) (*engine.ClientMetadata, error) {
	panic("unexpected AuthorizeGitRead")
}

func (*mockServer) AuthorizeSecret(context.Context, string) (*engine.ClientMetadata, error) {
	return nil, nil
}

func (*mockServer) AuthorizeHostSocket(context.Context, string) (*engine.ClientMetadata, error) {
	return nil, nil
}

func (*mockServer) AuthorizeHostNetwork(context.Context, string) (*engine.ClientMetadata, error) {
	return nil, nil
}

func (*mockServer) AuthorizeSSHAgent(context.Context, string) (*SSHAgentAuthorization, error) {
	return nil, nil
}

func (*mockServer) AuthorizeGitIdentity(context.Context) (GitIdentity, error) {
	panic("unexpected AuthorizeGitIdentity")
}

func (*mockServer) AuthorizeLLM(context.Context, string) error {
	panic("unexpected AuthorizeLLM")
}

func (*mockServer) Prompt(context.Context, *PromptRequest) (*PromptAnswer, error) {
	panic("unexpected Prompt")
}

func (ms *mockServer) RegisterNestedClientTransport(context.Context, *engine.ClientMetadata, string) (*engine.NestedClientTransport, error) {
	return engine.NewNestedClientTransport(nil), nil
}

func (ms *mockServer) ServeHTTPToNestedClient(http.ResponseWriter, *http.Request, *engine.NestedClientTransport, *engine.ClientMetadata, string, bool, dagql.AnyObjectResult, dagql.Typed) {
}

func (*mockServer) WithHostlessClient(context.Context, func(context.Context) error) error {
	panic("unexpected WithHostlessClient")
}

func (*mockServer) OpenReplayClient(context.Context, dagql.ObjectResult[*Module]) (func(context.Context) (context.Context, error), func() error, error) {
	panic("unexpected OpenReplayClient")
}

func (*mockServer) SharedCloudArtifactClient(context.Context, string) (*engineclient.Client, error) {
	panic("unexpected SharedCloudArtifactClient")
}

func (ms *mockServer) ServeModule(ctx context.Context, mod dagql.ObjectResult[*Module], includeDependencies bool, main bool) error {
	return nil
}

func (ms *mockServer) EnsureWorkspaceModules(context.Context, []string, ModuleLoadMode) ([]ModuleLoadFailure, error) {
	return nil, nil
}

func (ms *mockServer) CurrentModule(_ context.Context) (dagql.ObjectResult[*Module], error) {
	var zero dagql.ObjectResult[*Module]
	if ms.moduleSource == nil {
		return zero, nil
	}
	// This helper only builds test-only module results. Keep using
	// context.Background here: passing the caller ctx would not change
	// behavior, because dagql.NewServer ignores its context today and this
	// path does not use the dagql cache.
	dag, err := dagql.NewServer(context.Background(), &Query{})
	if err != nil {
		panic(err)
	}
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*ModuleSource]{Typed: &ModuleSource{}}))
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*Module]{Typed: &Module{}}))

	sourceRes, err := dagql.NewObjectResultForCall(ms.moduleSource, dag, &dagql.ResultCall{
		Kind:        dagql.ResultCallKindSynthetic,
		SyntheticOp: "mock_module_source",
		Type:        dagql.NewResultCallType(ms.moduleSource.Type()),
	})
	if err != nil {
		panic(err)
	}

	dn := dagql.Nullable[dagql.ObjectResult[*ModuleSource]]{
		Valid: true,
		Value: sourceRes,
	}
	return dagql.NewObjectResultForCall(&Module{
		Source: dn,
	}, dag, &dagql.ResultCall{
		Kind:        dagql.ResultCallKindSynthetic,
		SyntheticOp: "mock_current_module",
		Type:        dagql.NewResultCallType((&Module{}).Type()),
	})
}

func (ms *mockServer) ModuleParent(context.Context) (dagql.ObjectResult[*Module], error) {
	return dagql.ObjectResult[*Module]{}, nil
}

func (ms *mockServer) CurrentFunctionCall(context.Context) (*FunctionCall, error) {
	if ms.functionCall == nil {
		return nil, ErrNoCurrentFunctionCall
	}
	return ms.functionCall, nil
}

func (ms *mockServer) EnclosingFunctionCall(ctx context.Context) (*FunctionCall, error) {
	return ms.CurrentFunctionCall(ctx)
}

func (ms *mockServer) CurrentServedDeps(context.Context) (*SchemaBuilder, error) {
	return NewSchemaBuilder(nil, nil), nil
}

func (ms *mockServer) MainClientCallerMetadata(context.Context) (*engine.ClientMetadata, error) {
	if ms.clientMetadata != nil {
		return ms.clientMetadata, nil
	}
	return &engine.ClientMetadata{}, nil
}

func (ms *mockServer) SpecificClientMetadata(context.Context, string) (*engine.ClientMetadata, error) {
	return nil, nil
}

func (ms *mockServer) CurrentWorkspace(context.Context) (*Workspace, error) {
	return nil, nil
}

func (ms *mockServer) SpecificClientAttachableConn(_ context.Context, clientID string, opts SpecificClientAttachableConnOpts) (*grpc.ClientConn, bool, error) {
	conn := ms.attachables[clientID]
	if conn == nil && !opts.IfAvailable {
		return nil, false, nil
	}
	return conn, conn != nil, nil
}

func (ms *mockServer) CurrentWorkspaceLock(_ context.Context, requireWritable bool) (*workspacepkg.Lock, bool, error) {
	if requireWritable && !ms.lockWritable {
		return nil, false, nil
	}
	return ms.workspaceLock, ms.workspaceLock != nil, nil
}

func (ms *mockServer) CurrentWorkspaceLockDigest(context.Context) (string, error) {
	if ms.workspaceLock == nil {
		return "", nil
	}
	return ms.workspaceLock.Digest()
}

func (ms *mockServer) SetCurrentWorkspaceLookup(_ context.Context, namespace, operation string, inputs []any, value string) error {
	if ms.workspaceLock == nil {
		return nil
	}
	return ms.workspaceLock.SetLookup(namespace, operation, inputs, value)
}

func (ms *mockServer) GetOrSetCurrentWorkspaceLookup(_ context.Context, namespace, operation string, inputs []any, value string) (string, error) {
	if ms.workspaceLock == nil {
		return value, nil
	}
	return ms.workspaceLock.GetOrSetLookup(namespace, operation, inputs, value)
}

func (ms *mockServer) NonModuleParentClientMetadata(context.Context) (*engine.ClientMetadata, error) {
	return nil, nil
}
func (ms *mockServer) ModuleParentHostClientMetadata(context.Context) (*engine.ClientMetadata, error) {
	return nil, nil
}
func (ms *mockServer) DefaultDeps(context.Context) (*SchemaBuilder, error) { return nil, nil }
func (ms *mockServer) SchemaBuilderMemo(context.Context) (*SchemaBuilderMemo, error) {
	return nil, nil
}
func (ms *mockServer) SessionSchemaBuilderMemo(context.Context) (*SchemaBuilderMemo, error) {
	return nil, nil
}
func (ms *mockServer) Cache(context.Context) (*dagql.Cache, error) { return nil, nil }
func (ms *mockServer) TelemetrySeenKeyStore(context.Context) (dagql.TelemetrySeenKeyStore, error) {
	return nil, nil
}
func (ms *mockServer) CallPayloadSeenKeyStore(context.Context) (dagql.CallPayloadSeenKeyStore, error) {
	return nil, nil
}
func (ms *mockServer) Server(context.Context) (*dagql.Server, error)           { return nil, nil }
func (ms *mockServer) MuxEndpoint(context.Context, string, http.Handler) error { return nil }

func (ms *mockServer) Auth(context.Context) (*auth.RegistryAuthProvider, error) { return nil, nil }

func (ms *mockServer) Engine(context.Context) (*engineutil.Client, error) { return nil, nil }

func (ms *mockServer) RegistryResolver(context.Context) (*serverresolver.Resolver, error) {
	return nil, nil
}

func (ms *mockServer) Services(context.Context) (*Services, error) { return nil, nil }

func (ms *mockServer) Agents(context.Context) (*AgentRuntimes, error) { return nil, nil }

func (ms *mockServer) MCPSessions(context.Context) (*MCPSessions, error) { return nil, nil }

func (ms *mockServer) Platform() Platform                  { return Platform{} }
func (ms *mockServer) OCIStore() content.Store             { return nil }
func (ms *mockServer) DNS() *oci.DNSConfig                 { return nil }
func (ms *mockServer) LeaseManager() *bkcache.LeaseManager { return nil }
func (ms *mockServer) EngineLocalCacheEntries(context.Context) (*EngineCacheEntrySet, error) {
	return nil, nil
}

func (ms *mockServer) PruneEngineLocalCacheEntries(context.Context, EngineCachePruneOptions) (*EngineCacheEntrySet, error) {
	return nil, nil
}
func (ms *mockServer) EngineLocalCachePolicy() *dagql.CachePrunePolicy { return nil }
func (ms *mockServer) SnapshotManager() bkcache.SnapshotManager        { return nil }
func (ms *mockServer) Locker() *locker.Locker                          { return nil }
func (ms *mockServer) SecretSalt() []byte                              { return nil }
func (ms *mockServer) EngineVolumeState() EngineVolumeState            { return EngineVolumeState{} }
func (ms *mockServer) FlushSessionTracesAndLogs(context.Context) error { return nil }
func (ms *mockServer) SetSessionTitle(context.Context, string) error   { return nil }
func (ms *mockServer) SessionScopedContext(ctx context.Context) (context.Context, error) {
	return context.WithoutCancel(ctx), nil
}
func (ms *mockServer) ClientTelemetry(ctc context.Context, sessID, clientID string) (*clientdb.DB, error) {
	return nil, nil
}
func (ms *mockServer) EngineName() string { return "mockEngine" }
func (ms *mockServer) Clients() []string  { return []string{} }

func (ms *mockServer) CloudEngineClient(context.Context, string, string, []string) (*engineclient.Client, bool, error) {
	return nil, false, nil
}

func (ms *mockServer) CleanMountNS() *os.File { return nil }

func (ms *mockServer) GitConfiner() gitutil.Confiner { return gitutiltest.HostConfiner{} }

func TestParseCallerCalleeRefs(t *testing.T) {
	call := &dagql.ResultCall{
		Kind:  dagql.ResultCallKindField,
		Field: "VersionedGitSSH.hello",
		Type:  dagql.NewResultCallType((&Void{}).Type()),
		Module: &dagql.ResultCallModule{
			Name: "versioned_git_ssh",
			Ref:  "git@github.com:dagger/dagger-test-modules/versioned@main",
			Pin:  "0cabe03cc0a9079e738c92b2c589d81fd560011f",
		},
	}

	// Set up mock server with Git source for the caller
	mockSrv := &mockServer{
		moduleSource: &ModuleSource{
			Kind: ModuleSourceKindGit,
			Git: &GitModuleSource{
				CloneRef: "git@github.com:dagger/dagger-test-modules/caller",
				Version:  "v1.0.0",
			},
		},
		functionCall: &FunctionCall{
			Name: "callerFunction",
		},
	}

	callerRef, calleeRef := parseCallerCalleeRefs(t.Context(), &Query{Server: mockSrv}, call)

	require.NotNil(t, callerRef)
	require.Equal(t, "github.com/dagger/dagger-test-modules/caller", callerRef.ref)
	require.Equal(t, "v1.0.0", callerRef.version)
	require.Equal(t, "callerFunction", callerRef.functionName)

	require.NotNil(t, calleeRef)
	require.Equal(t, "github.com/dagger/dagger-test-modules/versioned", calleeRef.ref)
	require.Equal(t, "0cabe03cc0a9079e738c92b2c589d81fd560011f", calleeRef.version)
	require.Equal(t, "VersionedGitSSH.hello", calleeRef.functionName)

	// Literal Git URL selectors serialize with #ref:subpath rather than @ref.
	// Telemetry reads the structured source fields so both forms are safe.
	mockSrv.moduleSource.SourceRootSubpath = "ruff"
	mockSrv.moduleSource.Git.CloneRef = "https://github.com/dagger/python"
	mockSrv.moduleSource.Git.Selector = gitref.GitRefSelector
	mockSrv.moduleSource.Git.Version = "v1.2"

	callerRef, _ = parseCallerCalleeRefs(t.Context(), &Query{Server: mockSrv}, call)
	require.NotNil(t, callerRef)
	require.Equal(t, "https://github.com/dagger/python/ruff", callerRef.ref)
	require.Equal(t, "v1.2", callerRef.version)
}

func TestAroundFuncMarksIntrospectionRootAsSkipped(t *testing.T) {
	req := &dagql.CallRequest{
		ResultCall: testResultCall("currentTypeDefs", dagql.String(""), nil),
	}

	ctx, _ := AroundFunc(t.Context(), req)
	require.True(t, dagql.IsSkipped(ctx))
}

func TestAroundFuncSkipsIntrospectionDescendantsViaContext(t *testing.T) {
	rootReq := &dagql.CallRequest{
		ResultCall: testResultCall("currentTypeDefs", dagql.String(""), nil),
	}
	rootCtx, _ := AroundFunc(t.Context(), rootReq)
	require.True(t, dagql.IsSkipped(rootCtx))

	childReq := &dagql.CallRequest{
		ResultCall: testResultCall(
			"name",
			dagql.String(""),
			rootReq.ResultCall,
		),
	}
	childCtx, _ := AroundFunc(rootCtx, childReq)
	require.True(t, dagql.IsSkipped(childCtx))
}

// A module reading its own source through currentModule does real work that
// later calls build on, so the remote cache must learn it from telemetry. Its
// calls are emitted, marked internal so the UI keeps them out of sight.
func TestAroundFuncEmitsCurrentModuleCallsAsInternal(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	defer tp.Shutdown(t.Context())
	ctx, root := tp.Tracer("current-module-test").Start(t.Context(), "root")
	defer root.End()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, cache)

	curMod := testResultCall("currentModule", &CurrentModule{}, nil)
	source := testResultCall("source", &Directory{}, curMod)
	dir := testResultCall("directory", &Directory{}, source)
	plain := testResultCall("directory", &Directory{}, nil)

	internal := map[string]bool{}
	for _, req := range []*dagql.CallRequest{
		{ResultCall: curMod, ReceiverTypeName: "Query"},
		{ResultCall: source, ReceiverTypeName: "CurrentModule"},
		{ResultCall: dir, ReceiverTypeName: "Directory"},
		{ResultCall: plain, ReceiverTypeName: "Query"},
	} {
		callCtx, done := AroundFunc(ctx, req)
		require.False(t, dagql.IsSkipped(callCtx), "%s must not hide its descendants", req.Field)
		var callErr error
		done(nil, false, &callErr)

		ended := sr.Ended()
		require.NotEmpty(t, ended)
		span := ended[len(ended)-1]
		digest, err := req.ResultCall.RecipeDigest(ctx)
		require.NoError(t, err)
		attrs := map[string]attribute.Value{}
		for _, kv := range span.Attributes() {
			attrs[string(kv.Key)] = kv.Value
		}
		require.Equal(t, digest.String(), attrs[telemetry.DagDigestAttr].AsString(), "%s must have its own span", req.Field)
		internal[span.Name()] = attrs[telemetry.UIInternalAttr].AsBool()
	}
	require.Equal(t, map[string]bool{
		"Query.currentModule":  true,
		"CurrentModule.source": true,
		"Directory.directory":  true,
		"Query.directory":      false,
	}, internal)

	// Profiling is unchanged: the root stays skipped, the calls under it don't.
	require.True(t, curMod.ProfileSkip)
	require.False(t, source.ProfileSkip)
	require.False(t, dir.ProfileSkip)
}

func TestIsIntrospectionPreservesClassification(t *testing.T) {
	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)
	ctx := dagql.ContextWithCache(t.Context(), cache)

	functionFrame := testResultCall("function", dagql.String(""), nil)
	functionFrame.Type = dagql.NewResultCallType((&Function{}).Type())

	tests := []struct {
		name  string
		frame *dagql.ResultCall
		want  bool
	}{
		{
			name:  "root currentTypeDefs",
			frame: testResultCall("currentTypeDefs", dagql.String(""), nil),
			want:  true,
		},
		{
			name:  "root plain field",
			frame: testResultCall("plain", dagql.String(""), nil),
			want:  false,
		},
		{
			name:  "function builder field",
			frame: testResultCall("withArg", dagql.String(""), functionFrame),
			want:  true,
		},
		{
			name:  "descendant of introspection root",
			frame: testResultCall("name", dagql.String(""), testResultCall("currentTypeDefs", dagql.String(""), nil)),
			want:  true,
		},
		{
			name:  "root __type",
			frame: testResultCall("__type", dagql.String(""), nil),
			want:  true,
		},
		{
			// __type(name: $type) { fields { name } }: a field of one of the
			// type's fields, selected as a list element
			name: "list element descendant of __type",
			frame: testResultCall("name", dagql.String(""), func() *dagql.ResultCall {
				field := testResultCall("fields", dagql.String(""), testResultCall("__type", dagql.String(""), nil))
				field.Nth = 2
				return field
			}()),
			want: true,
		},
		{
			name:  "descendant of plain root",
			frame: testResultCall("name", dagql.String(""), testResultCall("plain", dagql.String(""), nil)),
			want:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isIntrospection(ctx, tc.frame))
		})
	}
}

// A call is meta when it or a receiver on its chain returns Error, up to the
// first frame with no type.
func TestCallChainInfoReturnsError(t *testing.T) {
	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)
	ctx := dagql.ContextWithCache(t.Context(), cache)

	errorCall := func(field string, receiver *dagql.ResultCall) *dagql.ResultCall {
		frame := testResultCall(field, dagql.String(""), receiver)
		frame.Type = dagql.NewResultCallType(&ast.Type{NamedType: "Error", NonNull: true})
		return frame
	}
	untyped := testResultCall("untyped", dagql.String(""), errorCall("error", nil))
	untyped.Type = nil

	tests := []struct {
		name  string
		frame *dagql.ResultCall
		want  bool
	}{
		{
			name:  "plain chain",
			frame: testResultCall("name", dagql.String(""), testResultCall("plain", dagql.String(""), nil)),
			want:  false,
		},
		{
			name:  "returns Error",
			frame: errorCall("error", testResultCall("plain", dagql.String(""), nil)),
			want:  true,
		},
		{
			name:  "receiver returns Error",
			frame: testResultCall("message", dagql.String(""), testResultCall("plain", dagql.String(""), errorCall("error", nil))),
			want:  true,
		},
		{
			name:  "Error beyond an untyped frame",
			frame: testResultCall("message", dagql.String(""), untyped),
			want:  false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			introspection, _, _, returnsError := callChainInfo(ctx, tc.frame)
			require.False(t, introspection)
			require.Equal(t, tc.want, returnsError)
			require.Equal(t, tc.want, isMeta(tc.frame, returnsError))
		})
	}
}

type telemetryTestNoopResolver struct{}

func (telemetryTestNoopResolver) ObjectType(string) (dagql.ObjectType, bool) { return nil, false }
func (telemetryTestNoopResolver) ScalarType(string) (dagql.ScalarType, bool) { return nil, false }

type telemetryTestSpan struct {
	trace.Span
	attrs []attribute.KeyValue
}

func (s *telemetryTestSpan) End(...trace.SpanEndOption)              {}
func (s *telemetryTestSpan) AddEvent(string, ...trace.EventOption)   {}
func (s *telemetryTestSpan) AddLink(trace.Link)                      {}
func (s *telemetryTestSpan) IsRecording() bool                       { return true }
func (s *telemetryTestSpan) RecordError(error, ...trace.EventOption) {}
func (s *telemetryTestSpan) SpanContext() trace.SpanContext          { return trace.SpanContext{} }
func (s *telemetryTestSpan) SetStatus(codes.Code, string)            {}
func (s *telemetryTestSpan) SetName(string)                          {}
func (s *telemetryTestSpan) SetAttributes(attrs ...attribute.KeyValue) {
	s.attrs = append(s.attrs, attrs...)
}
func (s *telemetryTestSpan) TracerProvider() trace.TracerProvider {
	return noop.NewTracerProvider()
}

type telemetryTestLazyString struct {
	dagql.String
}

func (telemetryTestLazyString) Type() *ast.Type {
	return dagql.String("").Type()
}

func (telemetryTestLazyString) LazyEvalFunc() dagql.LazyEvalFunc {
	return func(context.Context) error { return nil }
}

func TestRecordStatusDoesNotMarkPendingLazyResultCached(t *testing.T) {
	ctx := t.Context()
	cacheIface, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, cacheIface)

	reqCall := &dagql.ResultCall{
		Kind:  dagql.ResultCallKindField,
		Field: "withExec",
		Type:  dagql.NewResultCallType(dagql.String("").Type()),
	}
	req := &dagql.CallRequest{ResultCall: reqCall}

	res, err := cacheIface.GetOrInitCall(ctx, "test-session", telemetryTestNoopResolver{}, req, func(ctx context.Context) (dagql.AnyResult, error) {
		return dagql.NewResultForCurrentCall(ctx, telemetryTestLazyString{String: dagql.String("lazy")})
	})
	require.NoError(t, err)
	require.True(t, dagql.HasPendingLazyEvaluation(res))

	span := &telemetryTestSpan{}
	span.SetAttributes(appendStatusAttrs(ctx, nil, res, true, reqCall)...)

	for _, attr := range span.attrs {
		require.NotEqual(t, telemetry.CachedAttr, string(attr.Key))
	}
}
