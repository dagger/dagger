package config

import (
	"encoding/json"
	"fmt"
	"strings"

	bkconfig "github.com/dagger/dagger/internal/buildkit/cmd/buildkitd/config"
	"github.com/dagger/dagger/internal/buildkit/util/disk"
	"github.com/invopop/jsonschema"
	"github.com/sirupsen/logrus"

	"github.com/dagger/dagger/engine/slog"
)

// NOTE: when modifying the config struct:
// - try and keep the top-level clean, and group related configs together
// - avoid unnecessary breaking changes, but prefer a neat config structure
//   and good docs over supporting legacy configs
// - prefer creating new keys instead of modifying the behavior of existing keys
// - add explicit error messages if a key is no longer supported

type Config struct {
	// LogLevel defines the engine's logging level.
	LogLevel LogLevel `json:"logLevel,omitempty" jsonschema:"enum=error,enum=warn,enum=info,enum=debug,enum=debugextra,enum=trace"`

	// Telemetry configures the engine's own telemetry, separate from client telemetry.
	Telemetry TelemetryConfig `json:"telemetry,omitempty"`

	// RemoteCache connects the engine's cache to a remote cache service.
	RemoteCache *RemoteCacheConfig `json:"remoteCache,omitempty"`

	// GC configures the engine's garbage collector.
	GC GCConfig `json:"gc,omitempty"`

	// Security allows configuring various security settings for the engine.
	Security *Security `json:"security,omitempty"`

	// Registries configures custom registry mirrors, root CAs, and
	// insecure/HTTP access.
	Registries map[string]RegistryConfig `json:"registries,omitempty"`

	// Shutdown configures how the engine stops.
	Shutdown ShutdownConfig `json:"shutdown,omitempty"`

	// CacheVolumes configures where the engine keeps cache volumes.
	CacheVolumes CacheVolumesConfig `json:"cacheVolumes,omitempty"`

	// State describes what becomes of the engine's state directory.
	State StateConfig `json:"state,omitempty"`

	// DNS configures the DNS server that the engine runs for its containers.
	DNS *DNSConfig `json:"dns,omitempty"`
}

type DNSConfig struct {
	// StrictOrder makes the engine's DNS server query the upstream name
	// servers one at a time, in the order the engine's /etc/resolv.conf
	// lists them, instead of preferring whichever answers fastest. It is
	// enabled by default. Disable it where the first name server is slow or
	// unreliable and the others can answer the same queries.
	StrictOrder *bool `json:"strictOrder,omitempty" jsonschema:"default=true"`
}

// DNSStrictOrder reports whether the engine's DNS server queries its
// upstream name servers in order.
func (cfg Config) DNSStrictOrder() bool {
	if cfg.DNS == nil || cfg.DNS.StrictOrder == nil {
		return true
	}
	return *cfg.DNS.StrictOrder
}

type StateConfig struct {
	// Discarded reports that the engine's state directory doesn't outlive
	// the engine: it's destroyed when the engine stops, as a machine's own
	// disk is destroyed with the machine, and no later engine reads it. The
	// engine's stop then does only what outlives it: it finishes its remote
	// cache exports, flushes its telemetry, and collects and closes the cache
	// volume directory. It skips what only a later start on the same state
	// would use: garbage collection, saving its cache, closing its databases
	// and releasing its network namespaces. Its exports then leave 10s of
	// the stop budget to the rest of the stop, not 30s, and each final
	// telemetry flush gets at most 10s. Set it where the deployment decides
	// that the state isn't kept.
	Discarded bool `json:"discarded,omitempty"`
}

type CacheVolumesConfig struct {
	// Dir, when set, keeps every cache volume as a plain directory under this
	// absolute path, apart from the engine's snapshots, instead of as a
	// snapshot. Another engine given the same directory later reuses its
	// volumes. One engine uses the directory at a time: an engine that finds
	// it in use keeps cache volumes as snapshots. It must not be inside the
	// engine's worker state directory.
	Dir string `json:"dir,omitempty"`

	// CapacityBytes is the provisioned size, in bytes, of the storage that
	// holds Dir, such as a cache volume created at a given size. Set it when
	// the filesystem's own size isn't the limit to keep to. Garbage collection
	// keeps the directory's volumes within 80% of it, removing the least
	// recently used first. When unset, the directory's own filesystem sets the
	// limits, as the engine's defaults do for its state.
	CapacityBytes int64 `json:"capacityBytes,omitempty"`
}

type ShutdownConfig struct {
	// GracefulStopTimeout bounds the engine's whole stop, from the first
	// SIGTERM or SIGINT to process exit. The final telemetry flushes get what
	// remains of it, at most 30s each. Set it below the grace period of
	// whatever supervises the engine, so that the engine exits on its own
	// rather than being killed. Defaults to 5m; when set, it must be positive.
	GracefulStopTimeout *Duration `json:"gracefulStopTimeout,omitempty"`
}

type TelemetryConfig struct {
	// WorkloadExport enables the internal workload export, configured with
	// standard OTLP environment settings. It does not replace Cloud/UI export
	// or the existing engine-wide resource export.
	WorkloadExport bool `json:"workloadExport,omitempty" jsonschema:"-"`

	// ResourceMetrics enables cgroup v2 resource metrics for the engine process.
	// It is disabled by default. Export requires OTEL_EXPORTER_OTLP_METRICS_ENDPOINT
	// in the engine environment. Other OTLP settings use the standard environment variables.
	// This does not change client or execution metric collection and export.
	ResourceMetrics bool `json:"resourceMetrics,omitempty" jsonschema:"default=false"`

	// EngineEvents enables the export of the engine's cache events to Dagger
	// Cloud: its cache's start, prunes, part reports and stop. It is
	// disabled by default. Export requires DAGGER_CLOUD_TOKEN in the engine
	// environment, the credential it is sent under. The
	// _EXPERIMENTAL_DAGGER_ENGINE_EVENTS environment variable enables it too.
	EngineEvents bool `json:"engineEvents,omitempty" jsonschema:"default=false"`
}

type RemoteCacheConfig struct {
	// URL is the remote cache service's URL. The engine connects to it when
	// DAGGER_CLOUD_TOKEN holds an engine token, and then exports its cache
	// events too. The _EXPERIMENTAL_DAGGER_REMOTE_CACHE_URL environment
	// variable sets it too, and wins.
	URL string `json:"url,omitempty"`
}

type LogLevel string

const (
	LevelError      LogLevel = "error"
	LevelWarn       LogLevel = "warn"
	LevelInfo       LogLevel = "info"
	LevelDebug      LogLevel = "debug"
	LevelExtraDebug LogLevel = "debugextra"
	LevelTrace      LogLevel = "trace"
)

func (ll LogLevel) ToSlogLevel() (slog.Level, error) {
	ll = LogLevel(strings.ToLower(string(ll)))
	switch ll {
	case LevelError:
		return slog.LevelError, nil
	case LevelWarn:
		return slog.LevelWarn, nil
	case LevelInfo:
		return slog.LevelInfo, nil
	case LevelDebug:
		return slog.LevelDebug, nil
	case LevelExtraDebug:
		return slog.LevelExtraDebug, nil
	case LevelTrace:
		return slog.LevelTrace, nil
	}
	return slog.Level(0), fmt.Errorf("unknown log level %q", ll)
}

func (ll LogLevel) ToLogrusLevel() (logrus.Level, error) {
	ll = LogLevel(strings.ToLower(string(ll)))
	switch ll {
	case LevelError:
		return logrus.ErrorLevel, nil
	case LevelWarn:
		return logrus.WarnLevel, nil
	case LevelInfo:
		return logrus.InfoLevel, nil
	case LevelDebug, LevelExtraDebug:
		return logrus.DebugLevel, nil
	case LevelTrace:
		return logrus.TraceLevel, nil
	}
	return logrus.Level(0), fmt.Errorf("unknown log level %q", ll)
}

type RegistryConfig struct {
	Mirrors   []string `json:"mirrors"`
	PlainHTTP *bool    `json:"http"`
	Insecure  *bool    `json:"insecure"`
	RootCAs   []string `json:"ca"`
}

type GCConfig struct {
	// Enabled controls whether the garbage collector is enabled - it is
	// switched on by default (and generally shouldn't be turned off, except
	// for very short-lived dagger instances).
	Enabled *bool `json:"enabled,omitempty"`

	// DagqlCache configures structural memory pruning for the in-memory DAGQL
	// cache independently of physical cache disk usage.
	DagqlCache DagqlCacheGCConfig `json:"dagqlCache,omitempty"`

	// GCSpace is the amount of space to allow for the entire dagger engine,
	// only used in computing the default Policies.
	GCSpace

	// Policies are a list of manually configured policies - if not specified,
	// an automatic default will be generated from the top-level disk space
	// parameters.
	Policies []GCPolicy `json:"policies,omitempty"`
}

type DagqlCacheGCConfig struct {
	// MaxEstimatedBytes triggers structural DAGQL cache pruning when the coarse
	// metadata estimate exceeds this absolute number of bytes. Zero uses the
	// built-in default.
	MaxEstimatedBytes int64 `json:"maxEstimatedBytes,omitempty"`

	// TargetEstimatedBytes is the lower structural estimate a pruning pass
	// attempts to reach. Zero uses the built-in default.
	TargetEstimatedBytes int64 `json:"targetEstimatedBytes,omitempty"`
}

type GCPolicy struct {
	// All matches every cache record.
	All bool `json:"all,omitempty"`

	// Filters are a list of containerd filters to match specific cache
	// records. The available filters are: "id", "parents", "description",
	// "inuse", "mutable", "immutable", "type", "shared", and "private".
	Filters []string `json:"filters,omitempty"`

	// KeepDuration specifies the minimum amount of time to keep records in
	// this policy.
	KeepDuration Duration `json:"keepDuration,omitempty"`

	// GCSpace is the amount of space to allow for this policy.
	GCSpace
}

type GCSpace struct {
	// ReservedSpace is the amount of disk space this policy keeps when pruning for MaxUsedSpace.
	// Pruning for MinFreeSpace can reclaim usage below this threshold.
	ReservedSpace DiskSpace `json:"reservedSpace,omitempty"`

	// MaxUsedSpace is the maximum amount of disk space this policy is allowed to use.
	// Any usage exceeding this limit will be cleaned up during a garbage collection sweep.
	MaxUsedSpace DiskSpace `json:"maxUsedSpace,omitempty"`

	// MinFreeSpace is the target amount of free disk space the garbage collector will attempt to leave.
	// To reach it, the garbage collector can reclaim usage below ReservedSpace.
	MinFreeSpace DiskSpace `json:"minFreeSpace,omitempty"`

	// SweepSize is the minimum amount of space to sweep during a single gc pass.
	// Either an absolute number of bytes, or a percentage of the "allowed
	// space" between reserved and max.
	SweepSize DiskSpace `json:"sweepSize,omitempty"`
}

func (space *GCSpace) IsUnset() bool {
	return space.ReservedSpace == DiskSpace{} &&
		space.MaxUsedSpace == DiskSpace{} &&
		space.MinFreeSpace == DiskSpace{} &&
		space.SweepSize == DiskSpace{}
}

type DiskSpace bkconfig.DiskSpace

func (space DiskSpace) MarshalJSON() ([]byte, error) {
	if space.Bytes != 0 {
		return fmt.Appendf(nil, `%d`, space.Bytes), nil
	}
	if space.Percentage != 0 {
		return fmt.Appendf(nil, `"%d%%"`, space.Percentage), nil
	}
	return []byte("0"), nil
}

func (space *DiskSpace) UnmarshalJSON(data []byte) error {
	return (*bkconfig.DiskSpace)(space).UnmarshalText(data)
}

func (space DiskSpace) JSONSchema() *jsonschema.Schema {
	return &jsonschema.Schema{
		Description: `DiskSpace is either an integer number of bytes (e.g. 512000000), a string with a byte unit suffix (e.g. "512MB"), or a string percentage of the total disk space (e.g. "10%").`,
		AnyOf: []*jsonschema.Schema{
			{
				// human-readable bytes representation
				Type:    "string",
				Pattern: `^[0-9][0-9.]*([kKmMgGtTpP][iI]?)?[bB]?$`,
			},
			{
				// percentage
				Type:    "string",
				Pattern: `^[0-9]+%$`,
			},
			{
				// standalone number
				Type: "number",
			},
		},
	}
}

func (space DiskSpace) AsBytes(dstat disk.DiskStat) int64 {
	return (bkconfig.DiskSpace)(space).AsBytes(dstat)
}

type Duration bkconfig.Duration

func (duration Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(duration.Duration)
}

func (duration *Duration) UnmarshalJSON(data []byte) error {
	return (*bkconfig.Duration)(duration).UnmarshalText(data)
}

func (duration Duration) JSONSchema() *jsonschema.Schema {
	return &jsonschema.Schema{
		Description: `Duration is either an integer number of seconds (e.g. 3600), or a string representation of the time (e.g. "1h30m").`,
		AnyOf: []*jsonschema.Schema{
			{
				Type:    "string",
				Pattern: `^([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$`,
			},
			{
				// standalone number of seconds (as a string)
				Type:    "string",
				Pattern: `^[0-9]+$`,
			},
			{
				// standalone number of seconds
				Type: "number",
			},
		},
	}
}

type Security struct {
	// InsecureRootCapabilities controls whether the argument of the same name
	// is permitted in Container.withExec - it is allowed by default.
	// Disabling this option ensures that dagger build containers do not run as
	// privileged, and is a basic form of security hardening.
	InsecureRootCapabilities *bool `json:"insecureRootCapabilities,omitempty"`

	// Seccomp configures the seccomp profile of containers that run without
	// insecureRootCapabilities.
	Seccomp *SeccompConfig `json:"seccomp,omitempty"`
}

type SeccompConfig struct {
	// AllowSyscalls lists system calls to allow in addition to those that
	// the default seccomp profile allows, e.g. the NUMA memory policy calls
	// ["get_mempolicy", "set_mempolicy", "mbind"] that numactl uses. The
	// default profile is unchanged when it is empty.
	AllowSyscalls []string `json:"allowSyscalls,omitempty"`
}
