package engine

import "github.com/dagger/dagger/engine/distconsts"

const (
	EngineImageRepo = "registry.dagger.io/engine"
	Package         = "github.com/dagger/dagger"

	DefaultEngineSockAddr = distconsts.DefaultEngineSockAddr

	DaggerNameEnv = "_EXPERIMENTAL_DAGGER_ENGINE_NAME"

	DaggerVersionEnv        = "_EXPERIMENTAL_DAGGER_VERSION"
	DaggerTagEnv            = "_EXPERIMENTAL_DAGGER_TAG"
	DaggerMinimumVersionEnv = "_EXPERIMENTAL_DAGGER_MIN_VERSION"

	CloudRunnerHostPrefix  = "dagger-cloud://"
	DefaultCloudRunnerHost = CloudRunnerHostPrefix + "default-engine-config.dagger.cloud"
)

const (
	StdinPrefix  = "\x00,"
	StdoutPrefix = "\x01,"
	StderrPrefix = "\x02,"
	ResizePrefix = "resize,"
	ExitPrefix   = "exit,"
)

const (
	HTTPProxyEnvName  = "HTTP_PROXY"
	HTTPSProxyEnvName = "HTTPS_PROXY"
	FTPProxyEnvName   = "FTP_PROXY"
	NoProxyEnvName    = "NO_PROXY"
	AllProxyEnvName   = "ALL_PROXY"

	SessionAttachablesEndpoint = "/sessionAttachables"

	// NestedClientIDEnv carries the exec-created identity used by the injected
	// /.init helper's attachables connection. Logical clients created by the
	// nested process use their independently generated request client IDs.
	NestedClientIDEnv = "_DAGGER_NESTED_CLIENT_ID"
	InitEndpoint      = "/init"
	QueryEndpoint     = "/query"
	ShutdownEndpoint  = "/shutdown"
	LLMConfigEndpoint = "/llm-config"

	// StreamPathPrefix starts the path of each gRPC stream that a client opens
	// on the session port. Like QueryEndpoint, each call runs in the context
	// of the requesting client.
	StreamPathPrefix = "/dagger.stream.v1."

	// InterruptEndpoint asks the engine to stop a session's work gracefully:
	// its services and the execs its cancelled requests leave get SIGTERM,
	// then SIGKILL after InterruptStopTimeoutParam, or at once when
	// InterruptForceParam is set.
	InterruptEndpoint         = "/interrupt"
	InterruptStopTimeoutParam = "stopTimeout"
	InterruptForceParam       = "force"

	// NestedClientAttachablesEnv is set beside NestedClientIDEnv, to the
	// exec's session port, by engines that let a logical nested client of that
	// port serve attachables of its own, e.g. an interactive CLI's prompts, by
	// sending SessionAttachablesEndpoint as its first request. Older engines
	// bind every logical client to the exec's bootstrap attachables, and so do
	// session proxies a process in the exec serves on other ports.
	NestedClientAttachablesEnv = "_DAGGER_NESTED_CLIENT_ATTACHABLES"

	// Buildkit-interpreted session keys, can't change
	SessionIDMetaKey         = "X-Docker-Expose-Session-Uuid"
	SessionNameMetaKey       = "X-Docker-Expose-Session-Name"
	SessionSharedKeyMetaKey  = "X-Docker-Expose-Session-Sharedkey"
	SessionMethodNameMetaKey = "X-Docker-Expose-Session-Grpc-Method"
)

const (
	OTelTraceParentEnv      = "TRACEPARENT"
	OTelTracesExporterEnv   = "OTEL_TRACES_EXPORTER"
	OTelExporterProtocolEnv = "OTEL_EXPORTER_OTLP_PROTOCOL"
	OTelExporterEndpointEnv = "OTEL_EXPORTER_OTLP_ENDPOINT"
	OTelTracesProtocolEnv   = "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL"
	OTelTracesEndpointEnv   = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
	OTelTracesLiveEnv       = "OTEL_EXPORTER_OTLP_TRACES_LIVE"
	OTelLogsProtocolEnv     = "OTEL_EXPORTER_OTLP_LOGS_PROTOCOL"
	OTelLogsEndpointEnv     = "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"
	OTelMetricsProtocolEnv  = "OTEL_EXPORTER_OTLP_METRICS_PROTOCOL"
	OTelMetricsEndpointEnv  = "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"
)

var ProxyEnvNames = []string{
	HTTPProxyEnvName,
	HTTPSProxyEnvName,
	FTPProxyEnvName,
	NoProxyEnvName,
	AllProxyEnvName,
}
