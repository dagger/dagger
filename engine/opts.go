package engine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	controlapi "github.com/dagger/dagger/internal/buildkit/api/services/control"
	"github.com/dagger/dagger/internal/cloud/auth"
	"google.golang.org/grpc/metadata"
)

const (
	EngineVersionMetaKey = "X-Dagger-Engine"

	ClientMetadataMetaKey = "X-Dagger-Client-Metadata"
	// ChildClientMetadataMetaKey carries the client metadata of a Dagger client
	// that another client serves to its own child processes, as `dagger api
	// with-session` does. Each client between the child and the engine appends
	// the metadata of the client it serves, so the last value is the direct
	// child of the client the request's own metadata names.
	ChildClientMetadataMetaKey = "X-Dagger-Child-Client-Metadata"

	localImportOptsMetaKey = "X-Dagger-Local-Import-Opts"
	localExportOptsMetaKey = "X-Dagger-Local-Export-Opts"

	// local dir import (set by buildkit, can't change)
	localDirImportDirNameMetaKey         = "dir-name"
	localDirImportIncludePatternsMetaKey = "include-patterns"
	localDirImportExcludePatternsMetaKey = "exclude-patterns"
	localDirImportFollowPathsMetaKey     = "followpaths"

	localDirImportGitIgnoreMetaKey = "dagger.gitignore"
	// GitIgnoreOverridesHeader acknowledges client-side rule overrides.
	GitIgnoreOverridesHeader = "dagger-gitignore-overrides"

	// socket session attachable keys
	SocketURLEncodedKey = "X-Dagger-Socket-URLEncoded"

	// SuppressTelemetryHeader opts a single /query request out of telemetry
	// when set to "true": no per-request wrapper span, and no dagql call
	// spans/logs for the request's whole selection. Intended for read-only
	// "observer" queries (e.g. the CLI's context visualizer polling the LLM
	// conversation) whose telemetry is pure noise and, worse, unbounded: an
	// observer re-reading ever-growing state emits volume quadratic in that
	// state's size, bloating the engine-side telemetry stores.
	SuppressTelemetryHeader = "X-Dagger-Suppress-Telemetry"

	// ResultScopeHeader names, for a single /query request, who holds the
	// results the request obtains from the engine's cache: a scope of the
	// client's own naming instead of its session, which keeps every result
	// a client obtains until the session ends. The client lets go of a
	// scope's results with ReleaseResultScopeHeader. Intended for reads a
	// long-lived client repeats and whose results it soon has no use for
	// (e.g. the CLI repainting its status line from an agent's conversation
	// at every step).
	//
	// The IDs such a request returns name those results: once the scope is
	// released, an ID of a result that nothing else holds can no longer be
	// loaded. A client releases a scope only when it has dropped every ID
	// it obtained under it. A scope never released lasts as long as the
	// session, as if the header had not been sent.
	//
	// A client that runs a module function call already holds what it
	// obtains under a scope of its own, and the headers do nothing for it.
	ResultScopeHeader = "X-Dagger-Result-Scope"

	// ReleaseResultScopeHeader names a scope of the client's, as given in
	// ResultScopeHeader by its earlier requests, to release once this
	// request is served, and once every request still running under that
	// scope is. It may be repeated. A name the client never used, or
	// already released, is ignored.
	ReleaseResultScopeHeader = "X-Dagger-Release-Result-Scope"
)

// ExtraModule specifies a module to load at connect time in addition to
// (or instead of) workspace modules.
type ExtraModule struct {
	Ref  string `json:"ref"`
	Name string `json:"name,omitempty"`
	Main bool   `json:"main,omitempty"`
	// Entrypoint is the deprecated source-level alias for Main.
	Entrypoint bool `json:"-"`
}

func (m ExtraModule) IsMain() bool {
	return m.Main || m.Entrypoint
}

func (m ExtraModule) MarshalJSON() ([]byte, error) {
	// Send both keys while clients and engines can be version-skewed. Older
	// engines read entrypoint; current engines use main.
	type wireExtraModule struct {
		Ref        string `json:"ref"`
		Name       string `json:"name,omitempty"`
		Main       bool   `json:"main,omitempty"`
		Entrypoint bool   `json:"entrypoint,omitempty"`
	}
	main := m.IsMain()
	return json.Marshal(wireExtraModule{
		Ref: m.Ref, Name: m.Name, Main: main, Entrypoint: main,
	})
}

func (m *ExtraModule) UnmarshalJSON(data []byte) error {
	type wireExtraModule struct {
		Ref        string `json:"ref"`
		Name       string `json:"name,omitempty"`
		Main       *bool  `json:"main,omitempty"`
		Entrypoint *bool  `json:"entrypoint,omitempty"`
	}
	var wire wireExtraModule
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Main != nil && wire.Entrypoint != nil && *wire.Main != *wire.Entrypoint {
		return fmt.Errorf("extra module cannot set conflicting main and deprecated entrypoint values")
	}
	m.Ref, m.Name = wire.Ref, wire.Name
	switch {
	case wire.Main != nil:
		m.Main = *wire.Main
	case wire.Entrypoint != nil:
		m.Main = *wire.Entrypoint
	default:
		m.Main = false
	}
	m.Entrypoint = false
	return nil
}

type ClientMetadata struct {
	// ClientID is unique to each client, randomly generated each time a client initializes.
	// It's also used as the *buildkit* session ID (as opposed to the dagger session ID), which
	// is created for each client.
	ClientID string `json:"client_id"`

	// ClientSecretToken is a secret token that is unique to every client.
	// Every request w/ that client ID must also include the same token.
	ClientSecretToken string `json:"client_secret_token"`

	// SessionID is the id of the dagger session that a client and any of its nested
	// module clients connect to
	SessionID string `json:"session_id"`

	// ClientHostname is the hostname of the client that made the request. It's
	// used to help identify clients in the logs more clearly; nothing functional.
	ClientHostname string `json:"client_hostname"`

	// ClientStableID is an ID that's persisted in a client's XDG state directory.
	// It's currently used to identify clients that are executing on the same host in order to
	// tell buildkit which filesync cache ref to re-use when syncing dirs+files to the engine.
	ClientStableID string `json:"client_stable_id"`

	// ClientVersion is the version string of the client that make the request.
	ClientVersion         string `json:"client_version"`
	ClientVersionDeclared bool   `json:"-"`

	// (Optional) Pipeline labels for e.g. vcs info like branch, commit, etc.
	Labels map[string]string `json:"labels"`

	// PrimaryTraceID and PrimarySpanID (hex) identify the client-side span
	// that represents this client's session, e.g. the CLI's command span. The
	// engine attributes session-level telemetry to it, such as the span-name
	// record published by Query.setSessionTitle. Only meaningful for a
	// session's main client.
	PrimaryTraceID string `json:"primary_trace_id,omitempty"`
	PrimarySpanID  string `json:"primary_span_id,omitempty"`

	// Interactive mode
	Interactive bool `json:"interactive"`

	// InteractiveCommand changes the command that is run in interactive mode.
	InteractiveCommand []string `json:"interactive_command"`

	// Import configuration for Buildkit's remote cache
	UpstreamCacheImportConfig []*controlapi.CacheOptionsEntry `json:"upstream_cache_import_config"`

	// Export configuration for Buildkit's remote cache
	UpstreamCacheExportConfig []*controlapi.CacheOptionsEntry `json:"upstream_cache_export_config"`

	// Dagger Cloud Org
	CloudOrg string `json:"cloud_org"`

	// CloudEngine reports that this client is connected to a Dagger Cloud Engine.
	CloudEngine bool `json:"cloud_engine,omitempty"`

	// Disable analytics
	DoNotTrack bool `json:"do_not_track"`

	// SSH auth socket path
	SSHAuthSocketPath string `json:"ssh_auth_socket_path"`

	// Modules permitted to access LLM APIs or "all" to allow every loaded module.
	AllowedLLMModules []string `json:"allowed_llm_modules"`

	// Disable lazy loading on module runtime.
	EagerRuntime bool `json:"eager_runtime"`

	// If set, the auth for cloud requests; used for PARC and scale-out
	CloudAuth *auth.Cloud `json:"cloud_auth,omitempty"`

	// If set, the Dagger Cloud API URL the client is configured with, so the
	// engine publishes the session's telemetry to the same endpoint.
	CloudURL string `json:"cloud_url,omitempty"`

	// Path to the Dagger Cloud credentials file on the client's filesystem.
	// The engine writes a refreshed OAuth token back to it.
	CredentialsPath string `json:"config_path,omitempty"`

	// CloudTelemetryPublisher, set to CloudTelemetryPublisherEngine by a main
	// client, asks the engine to publish the session's telemetry to Dagger
	// Cloud itself, with CloudAuth, instead of the client forwarding it.
	CloudTelemetryPublisher string `json:"cloud_telemetry_publisher,omitempty"`

	// If true, this client enables scaling checks out to cloud engines
	EnableCloudScaleOut bool `json:"enable_cloud_scale_out,omitempty"`

	// if set, this client is another engine scaling out to the current one, and the current
	// one has this ID. Should be included in OTEL span sttrs so we can correlate spans to engine.
	// TODO: This is a bit convoluted; it would be nicer if an engine could figure out its own ID
	// rather than being told what it is by the client connecting to it.
	CloudScaleOutEngineID string `json:"cloud_scale_out_engine_id,omitempty"`

	// CloudClaimID is the identifier Dagger Cloud issued with the engine
	// assignment this client connects under. The engine reports it with the
	// client once the client's sessions have ended, so Cloud closes exactly
	// that claim. It is opaque to the engine.
	CloudClaimID string `json:"cloud_claim_id,omitempty"`

	// ExtraModules specifies additional modules to load at connect time.
	// When Main is true, the module's main-object methods are proxied onto
	// the Query root in addition to its namespaced constructor.
	ExtraModules []ExtraModule `json:"extra_modules,omitempty"`

	// LoadWorkspaceModules opts this client into loading workspace modules.
	// When false, only the core API is exposed by default.
	LoadWorkspaceModules bool `json:"load_workspace_modules,omitempty"`

	// SingleQuery declares that this client will send at most one GraphQL query
	// request before disconnecting. The engine may use the query document to
	// optimize session initialization.
	SingleQuery bool `json:"single_query,omitempty"`

	// SkipWorkspaceModules is a legacy compatibility input. New clients should
	// use LoadWorkspaceModules instead.
	SkipWorkspaceModules bool `json:"skip_workspace_modules,omitempty"`

	// SuppressCompatWorkspaceWarning disables the user-facing warning emitted
	// when a legacy dagger.json is projected into a compat workspace.
	SuppressCompatWorkspaceWarning bool `json:"suppress_compat_workspace_warning,omitempty"`

	// Workspace explicitly declares the workspace binding for this client.
	// When unset, the engine applies default workspace binding behavior.
	Workspace *string `json:"workspace,omitempty"`

	// WorkspaceEnv explicitly selects the workspace environment overlay for
	// this client. When unset, no environment overlay is applied.
	WorkspaceEnv *string `json:"workspace_env,omitempty"`

	// UserConfigPath is the caller-host path to the user-level Dagger config
	// file (~/.config/dagger/config.toml). The engine reads it through the
	// caller host session to apply user-level workspace overrides. When unset,
	// no user-level config is consulted.
	UserConfigPath string `json:"user_config_path,omitempty"`

	// LLMConfig is this client's LLM routing configuration, assembled by the
	// client from its config file, environment and .env. Credentials in it
	// are secret URIs resolved against this client's session. See
	// hack/designs/llm-config-transport.md.
	LLMConfig *LLMConfig `json:"llm_config,omitempty"`

	// WorkspaceModuleScope hints at the workspace module this client's first
	// schema introspection targets: the leading CLI command token, unresolved
	// (it may name a module, a workspace-main-proxied function, or a typo). The
	// engine may use it to defer loading unrelated workspace modules for the
	// first request whose only full-schema demand is currentTypeDefs. An
	// unrecognized token falls back to the workspace main module when one is
	// configured, else to loading everything; deferred modules load on demand
	// from later requests.
	WorkspaceModuleScope string `json:"workspace_module_scope,omitempty"`

	// PromptQueue opts this client into answering the prompts it owns from
	// the engine's prompt queue (GET /v1/prompts, POST /v1/prompts/{id}; see
	// engine/server/prompt_queue.go) instead of its Prompt attachable, for a
	// headless client such as `dagger session --prompt-queue`. Only a root
	// client opts in: the engine never reads it for a nested client, and it
	// is sealed with the rest of the metadata when the client registers.
	PromptQueue bool `json:"prompt_queue,omitempty"`

	// UseRecipeIDsByDefault asks id() to return recipe-form IDs unless the
	// request explicitly passes a recipe argument. This is engine-internal
	// nested-client state and must not be forwarded through client headers.
	UseRecipeIDsByDefault bool `json:"-"`

	// SDKEntrypoint marks the nested client that evaluates a module
	// entrypoint. Its cache volumes default to a namespace every module
	// entrypoint shares, so SDK build caches stay warm for every module.
	// Engine-internal: never read from client headers, and not inherited by
	// the processes the entrypoint starts.
	SDKEntrypoint bool `json:"-"`

	// LineageAgent is the handle of the agent on whose behalf the exec or
	// service that started this nested client ran. Agents the client
	// spawns record it as their parent when nothing nearer claims them (see
	// core's inheritedAgentHandle): lineage only, never message provenance.
	// Engine-internal: never read from client headers, so a client cannot
	// claim an agent it does not run for.
	LineageAgent string `json:"-"`

	// EngineWork marks the nested client of a process that does the engine's
	// own work, such as one an SDK starts to build a module's runtime. Its
	// calls are internal in telemetry. Engine-internal: never read from
	// client headers.
	EngineWork bool `json:"-"`

	// ServedDeps, set on an in-engine nested client (such as a DangEval
	// snippet's), is a *core.SchemaBuilder of what it serves. Without a
	// module, it serves it instead of the core API alone: the API of the
	// conversation the snippet runs for, installed modules included. With
	// one, its modules are served beside the module's own API (the
	// conversation's bound tool objects'). It is opaque here, since this
	// package can't name core's types. Engine-internal: never read from
	// client headers.
	ServedDeps any `json:"-"`

	// CallerAgent, set on an in-engine nested client (such as a DangEval
	// snippet's), is the *core.Agent result whose turn the client acts for:
	// what core.CallerAgent resolves for its calls, as a module function's
	// calls resolve their FunctionCall's, for message provenance and the
	// waits-for guard. It is opaque here, like ServedDeps. Engine-internal:
	// never read from client headers.
	CallerAgent any `json:"-"`

	// InertAttachables marks an in-engine nested client the server denies
	// every host session attachable (see ServeHTTPToNestedClient), so
	// operations that read the caller's host, such as finding its outer
	// .env, know there is none. Set by the server, never read from client
	// headers.
	InertAttachables bool `json:"-"`

	// NoSecretPlaintext, set on a DangEval snippet's nested client, refuses
	// its Secret.plaintext selections, so a snippet can't read a secret
	// into the open (a file, its output) by accident. Passing the Secret
	// itself (withSecretVariable, withMountedSecret, ...) still works: the
	// engine reads those plaintexts internally, not through the API field.
	// Engine-internal: never read from client headers.
	NoSecretPlaintext bool `json:"-"`

	// Profile enables engine wall-clock profiling (wcprof) for the duration
	// of this client's work. Experimental; the recorded events are retrieved
	// via the engine debug endpoints.
	Profile bool `json:"profile,omitempty"`
	// ProfileEBPF names the eBPF programs a profiled session asks for (see
	// engine/ebpf/wcbpf), loaded while it lasts.
	ProfileEBPF []string `json:"profile_ebpf,omitempty"`
}

type suppressTelemetryCtxKey struct{}

// ContextWithTelemetrySuppression marks the context so that HTTP requests
// made with it carry SuppressTelemetryHeader, opting the request out of
// engine-side telemetry. See SuppressTelemetryHeader for when this is
// appropriate.
func ContextWithTelemetrySuppression(ctx context.Context) context.Context {
	return context.WithValue(ctx, suppressTelemetryCtxKey{}, true)
}

// TelemetrySuppressedFromContext reports whether the context was marked with
// ContextWithTelemetrySuppression.
func TelemetrySuppressedFromContext(ctx context.Context) bool {
	val, _ := ctx.Value(suppressTelemetryCtxKey{}).(bool)
	return val
}

type resultScopeCtxKey struct{}

// RequestResultScope is what a request says of the scope that holds its
// results: see ResultScopeHeader and ReleaseResultScopeHeader.
type RequestResultScope struct {
	// Claim names the scope that holds what the request obtains; empty
	// leaves it to the session.
	Claim string
	// Release names the scopes to release once the request is served.
	Release []string
}

// ContextWithResultScope marks the context so that HTTP requests made with
// it carry ResultScopeHeader: what they obtain is held by the client's scope
// of that name, until the client releases it.
func ContextWithResultScope(ctx context.Context, name string) context.Context {
	scope := RequestResultScopeFromContext(ctx)
	scope.Claim = name
	return context.WithValue(ctx, resultScopeCtxKey{}, scope)
}

// ContextWithResultScopeRelease marks the context so that HTTP requests made
// with it carry ReleaseResultScopeHeader for each name. Every request made
// with it asks, and the first one served releases: mark only requests that
// come after the last use of an ID obtained under those scopes, not a request
// that reads such an ID for a later one to use.
func ContextWithResultScopeRelease(ctx context.Context, names ...string) context.Context {
	scope := RequestResultScopeFromContext(ctx)
	scope.Release = append(slices.Clone(scope.Release), names...)
	return context.WithValue(ctx, resultScopeCtxKey{}, scope)
}

// ContextWithRequestResultScope marks the context with scope as a whole, in
// place of what it was marked with.
func ContextWithRequestResultScope(ctx context.Context, scope RequestResultScope) context.Context {
	return context.WithValue(ctx, resultScopeCtxKey{}, scope)
}

// RequestResultScopeFromContext returns what the context was marked with by
// ContextWithResultScope and ContextWithResultScopeRelease.
func RequestResultScopeFromContext(ctx context.Context) RequestResultScope {
	scope, _ := ctx.Value(resultScopeCtxKey{}).(RequestResultScope)
	return scope
}

type clientMetadataCtxKey struct{}

func ContextWithClientMetadata(ctx context.Context, clientMetadata *ClientMetadata) context.Context {
	return context.WithValue(ctx, clientMetadataCtxKey{}, clientMetadata)
}

func ClientMetadataFromContext(ctx context.Context) (*ClientMetadata, error) {
	md, ok := ctx.Value(clientMetadataCtxKey{}).(*ClientMetadata)
	if !ok {
		return nil, fmt.Errorf("failed to get client metadata from context")
	}

	return md, nil
}

func ClientMetadataFromHTTPHeaders(h http.Header) (*ClientMetadata, error) {
	bs, err := base64.StdEncoding.DecodeString(h.Get(ClientMetadataMetaKey))
	if err != nil {
		return nil, fmt.Errorf("failed to base64-decode %s: %w", ClientMetadataMetaKey, err)
	}

	m := &ClientMetadata{}
	if err := json.Unmarshal(bs, m); err != nil {
		return nil, fmt.Errorf("failed to JSON-unmarshal %s: %w", ClientMetadataMetaKey, err)
	}

	if m.ClientVersion == "" {
		// fallback for old clients that don't send a client version!
		m.ClientVersion = m.Labels["dagger.io/client.version"]
	}
	if err := m.normalizeWorkspaceModuleLoading(); err != nil {
		return nil, err
	}

	return m, nil
}

const (
	// CloudTelemetryPublisherEngine is the ClientMetadata.CloudTelemetryPublisher
	// value that asks the engine to publish the session's telemetry to Cloud.
	CloudTelemetryPublisherEngine = "engine"

	// CloudTelemetryPublisherHeader, set to CloudTelemetryPublisherEngine on a
	// telemetry stream's response, confirms that the engine publishes the
	// session's telemetry to Cloud, so the client must not forward it there.
	// An engine decides once per session, before any stream opens, and answers
	// every stream of the session alike, reconnects included.
	CloudTelemetryPublisherHeader = "X-Dagger-Cloud-Telemetry-Publisher"

	// ClientTelemetryIngestHeader, set to ClientTelemetryIngestStore on a
	// telemetry stream's response, confirms that the engine stores the
	// telemetry a client posts about itself over its session connection
	// (POST /v1/traces, /v1/logs and /v1/metrics) in that client's telemetry
	// store, publishes it to Cloud with the rest of the store, and leaves it
	// out of the client's own telemetry streams, since the client has it
	// already.
	ClientTelemetryIngestHeader = "X-Dagger-Client-Telemetry-Ingest"
	ClientTelemetryIngestStore  = "store"
)

func (m ClientMetadata) AppendToHTTPHeaders(h http.Header) http.Header {
	h = h.Clone()

	if err := (&m).normalizeWorkspaceModuleLoading(); err != nil {
		panic(err)
	}

	bs, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	h.Set(ClientMetadataMetaKey, base64.StdEncoding.EncodeToString(bs))

	return h
}

func (m *ClientMetadata) normalizeWorkspaceModuleLoading() error {
	loadWorkspaceModules, err := normalizeWorkspaceModuleLoading(
		m.LoadWorkspaceModules,
		m.SkipWorkspaceModules,
	)
	if err != nil {
		return err
	}

	m.LoadWorkspaceModules = loadWorkspaceModules
	m.SkipWorkspaceModules = false

	return nil
}

func normalizeWorkspaceModuleLoading(loadWorkspaceModules, skipWorkspaceModules bool) (bool, error) {
	if loadWorkspaceModules && skipWorkspaceModules {
		return false, fmt.Errorf("load_workspace_modules and skip_workspace_modules are mutually exclusive")
	}
	if skipWorkspaceModules {
		return false, nil
	}
	return loadWorkspaceModules, nil
}

type LocalImportOpts struct {
	Path               string            `json:"path"`
	UseGitIgnore       bool              `json:"use_gitignore"`
	GitIgnoreOverrides map[string]string `json:"gitignore_overrides,omitempty"`
	IncludePatterns    []string          `json:"include_patterns"`
	ExcludePatterns    []string          `json:"exclude_patterns"`
	FollowPaths        []string          `json:"follow_paths"`
	ReadSingleFileOnly bool              `json:"read_single_file_only"`
	MaxFileSize        int64             `json:"max_file_size"`
	StatPathOnly       bool              `json:"stat_path_only"`
	StatReturnAbsPath  bool              `json:"stat_return_abs_path"`
	StatResolvePath    bool              `json:"stat_resolve_path"`
	GetAbsPathOnly     bool              `json:"get_abs_path_only"`
	GlobPattern        string            `json:"glob_pattern"`
	SearchOpts         *LocalSearchOpts  `json:"search_opts,omitempty"`
}

func (o LocalImportOpts) ToGRPCMD() metadata.MD {
	o.Path = filepath.ToSlash(o.Path)
	md := encodeMeta(localImportOptsMetaKey, o)
	md[localDirImportDirNameMetaKey] = []string{o.Path}
	md[localDirImportGitIgnoreMetaKey] = []string{strconv.FormatBool(o.UseGitIgnore)}
	// The patterns travel only inside localImportOptsMetaKey, which
	// FromGRPCMD reads first. As one header value each, a long list goes
	// over the HTTP/2 server's limit on header values (500 by default
	// since Go 1.27), which closes the whole session connection.
	return encodeOpts(md)
}

func (o *LocalImportOpts) FromGRPCMD(md metadata.MD) error {
	if v := md.Get(localImportOptsMetaKey); v != nil {
		err := decodeMeta(md, localImportOptsMetaKey, o)
		if err != nil {
			return err
		}
	} else {
		// otherwise, this is coming from buildkit directly
		dirNameVals := md.Get(localDirImportDirNameMetaKey)
		if len(dirNameVals) != 1 {
			return fmt.Errorf("expected exactly one %s, got %d", localDirImportDirNameMetaKey, len(dirNameVals))
		}
		o.Path = dirNameVals[0]
		o.IncludePatterns = md[localDirImportIncludePatternsMetaKey]
		o.ExcludePatterns = md[localDirImportExcludePatternsMetaKey]
		o.FollowPaths = md[localDirImportFollowPathsMetaKey]
		if v, ok := md[localDirImportGitIgnoreMetaKey]; ok && len(v) > 0 {
			o.UseGitIgnore, _ = strconv.ParseBool(v[0])
		}
	}
	o.Path = filepath.FromSlash(o.Path)
	return nil
}

func (o LocalImportOpts) AppendToOutgoingContext(ctx context.Context) context.Context {
	md, ok := metadata.FromOutgoingContext(ctx)
	if !ok {
		md = make(metadata.MD)
	}
	for k, v := range o.ToGRPCMD() {
		md[k] = append(md[k], v...)
	}
	return metadata.NewOutgoingContext(ctx, md)
}

func LocalImportOptsFromContext(ctx context.Context) (*LocalImportOpts, error) {
	incomingMD, incomingOk := metadata.FromIncomingContext(ctx)
	outgoingMD, outgoingOk := metadata.FromOutgoingContext(ctx)
	if !incomingOk && !outgoingOk {
		return nil, fmt.Errorf("failed to get metadata from context")
	}
	md := decodeOpts(metadata.Join(incomingMD, outgoingMD))

	opts := &LocalImportOpts{}
	if err := opts.FromGRPCMD(md); err != nil {
		return nil, err
	}
	return opts, nil
}

// LocalSearchResult is a search match returned from a client-side search.
type LocalSearchResult struct {
	FilePath       string                `json:"file_path"`
	LineNumber     int                   `json:"line_number"`
	AbsoluteOffset int                   `json:"absolute_offset"`
	MatchedLines   string                `json:"matched_lines"`
	Submatches     []LocalSearchSubmatch `json:"submatches,omitempty"`
}

// LocalSearchSubmatch is a sub-match within a search result.
type LocalSearchSubmatch struct {
	Text  string `json:"text"`
	Start int    `json:"start"`
	End   int    `json:"end"`
}

// LocalSearchOpts configures a client-side search (ripgrep/grep).
type LocalSearchOpts struct {
	Pattern     string   `json:"pattern"`
	Literal     bool     `json:"literal,omitempty"`
	Multiline   bool     `json:"multiline,omitempty"`
	Dotall      bool     `json:"dotall,omitempty"`
	Insensitive bool     `json:"insensitive,omitempty"`
	SkipIgnored bool     `json:"skip_ignored,omitempty"`
	SkipHidden  bool     `json:"skip_hidden,omitempty"`
	FilesOnly   bool     `json:"files_only,omitempty"`
	Limit       *int     `json:"limit,omitempty"`
	Paths       []string `json:"paths,omitempty"`
	Globs       []string `json:"globs,omitempty"`
}

// RipgrepNoFilesSearched reports whether ripgrep's stderr says it exited only
// because every candidate file was excluded by a filter (globs, ignore rules,
// hidden-file rules), rather than because something actually went wrong.
//
// ripgrep exits 2 with "No files were searched, which means ripgrep probably
// applied a filter you didn't expect." even though "the filter matched nothing"
// is a perfectly ordinary outcome of a search - e.g. a --glob naming a file
// that doesn't exist in the tree being searched. Since search results from one
// tree get merged with results from others (workspace overlays, cache mounts),
// treating this as fatal loses matches that do exist in the other trees.
func RipgrepNoFilesSearched(stderr string) bool {
	return strings.Contains(stderr, "No files were searched")
}

type LocalExportOpts struct {
	Path               string      `json:"path"`
	IsFileStream       bool        `json:"is_file_stream"`
	FileOriginalName   string      `json:"file_original_name"`
	AllowParentDirPath bool        `json:"allow_parent_dir_path"`
	FileMode           os.FileMode `json:"file_mode"`
	// whether to just merge in contents of a directory to the target on the host
	// or to replace the target entirely such that it matches the source directory,
	// which includes deleting any files that are not in the source directory
	Merge       bool
	RemovePaths []string `json:"remove_paths"`
	// ReplaceAtomically, for a file stream, writes a temporary file beside
	// the destination and renames it into place, so a concurrent reader or
	// writer of the file never sees a partial or interleaved one.
	ReplaceAtomically bool `json:"replace_atomically,omitempty"`
}

func (o LocalExportOpts) ToGRPCMD() metadata.MD {
	o.Path = filepath.ToSlash(o.Path)
	return encodeMeta(localExportOptsMetaKey, o)
}

func (o *LocalExportOpts) FromGRPCMD(md metadata.MD) error {
	if err := decodeMeta(md, localExportOptsMetaKey, o); err != nil {
		return err
	}
	o.Path = filepath.FromSlash(o.Path)
	return nil
}

func (o LocalExportOpts) AppendToOutgoingContext(ctx context.Context) context.Context {
	md, ok := metadata.FromOutgoingContext(ctx)
	if !ok {
		md = make(metadata.MD)
	}
	for k, v := range o.ToGRPCMD() {
		md[k] = append(md[k], v...)
	}
	return metadata.NewOutgoingContext(ctx, md)
}

func LocalExportOptsFromContext(ctx context.Context) (*LocalExportOpts, error) {
	incomingMD, incomingOk := metadata.FromIncomingContext(ctx)
	outgoingMD, outgoingOk := metadata.FromOutgoingContext(ctx)
	if !incomingOk && !outgoingOk {
		return nil, fmt.Errorf("failed to get metadata from context")
	}
	md := metadata.Join(incomingMD, outgoingMD)

	opts := &LocalExportOpts{}
	if err := opts.FromGRPCMD(md); err != nil {
		return nil, err
	}
	return opts, nil
}

func encodeMeta(key string, v any) metadata.MD {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return metadata.Pairs(key, base64.StdEncoding.EncodeToString(b))
}

func decodeMeta(md metadata.MD, key string, dest any) error {
	vals := md.Get(key)
	if len(vals) != 1 {
		return fmt.Errorf("expected exactly one %s value, got %d", key, len(vals))
	}
	jsonPayload, err := base64.StdEncoding.DecodeString(vals[0])
	if err != nil {
		return fmt.Errorf("failed to base64-decode %s: %w", key, err)
	}
	if err := json.Unmarshal(jsonPayload, dest); err != nil {
		return fmt.Errorf("failed to JSON-unmarshal %s: %w", key, err)
	}
	return nil
}

// encodeOpts preserves the existing filesync metadata header encoding.
func encodeOpts(opts map[string][]string) map[string][]string {
	md := make(map[string][]string, len(opts))
	for k, v := range opts {
		out, encoded := encodeStringForHeader(v)
		md[k] = out
		if encoded {
			md[k+"-encoded"] = []string{"1"}
		}
	}
	return md
}

// decodeOpts preserves the existing filesync metadata header decoding.
func decodeOpts(opts map[string][]string) map[string][]string {
	md := make(map[string][]string, len(opts))
	for k, v := range opts {
		out := make([]string, len(v))
		var isEncoded bool
		if v, ok := opts[k+"-encoded"]; ok && len(v) > 0 {
			if b, _ := strconv.ParseBool(v[0]); b {
				isEncoded = true
			}
		}
		if isEncoded {
			for i, s := range v {
				out[i], _ = url.QueryUnescape(s)
			}
		} else {
			copy(out, v)
		}
		md[k] = out
	}
	return md
}

// encodeStringForHeader encodes a string value so it can be used in grpc header. This encoding
// is backwards compatible and avoids encoding ASCII characters.
//
// encodeStringForHeader preserves the existing filesync metadata header encoding.
func encodeStringForHeader(inputs []string) ([]string, bool) {
	var encode bool
loop:
	for _, input := range inputs {
		for _, runeVal := range input {
			// Only encode non-ASCII characters, and characters that have special
			// meaning during decoding.
			if runeVal > unicode.MaxASCII {
				encode = true
				break loop
			}
		}
	}
	if !encode {
		return inputs, false
	}
	for i, input := range inputs {
		inputs[i] = url.QueryEscape(input)
	}
	return inputs, true
}
