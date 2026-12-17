package server

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/core/diff/apply"
	ctdmetadata "github.com/containerd/containerd/v2/core/metadata"
	"github.com/containerd/containerd/v2/core/remotes/docker"
	ctdsnapshot "github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/core/snapshots/storage"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/sys"
	"github.com/containerd/containerd/v2/plugins/diff/walking"
	"github.com/containerd/go-runc"
	"github.com/containerd/platforms"
	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/schema"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/cachevolumedir"
	"github.com/dagger/dagger/engine/config"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/blobstore"
	containerdsnapshot "github.com/dagger/dagger/engine/snapshots/containerd"
	controlapi "github.com/dagger/dagger/internal/buildkit/api/services/control"
	apitypes "github.com/dagger/dagger/internal/buildkit/api/types"
	bkconfig "github.com/dagger/dagger/internal/buildkit/cmd/buildkitd/config"
	"github.com/dagger/dagger/internal/buildkit/executor/oci"
	"github.com/dagger/dagger/internal/buildkit/solver/pb"
	"github.com/dagger/dagger/internal/buildkit/util/archutil"
	"github.com/dagger/dagger/internal/buildkit/util/disk"
	"github.com/dagger/dagger/internal/buildkit/util/entitlements"
	"github.com/dagger/dagger/internal/buildkit/util/network"
	"github.com/dagger/dagger/internal/buildkit/util/network/cniprovider"
	"github.com/dagger/dagger/internal/buildkit/util/network/netproviders"
	resolverconfig "github.com/dagger/dagger/internal/buildkit/util/resolver/config"
	"github.com/dagger/dagger/internal/buildkit/util/throttle"
	"github.com/dagger/dagger/internal/buildkit/util/winlayers"
	wlabel "github.com/dagger/dagger/internal/buildkit/worker/label"
	"github.com/google/uuid"
	"github.com/moby/locker"
	"github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sirupsen/logrus"
	bolt "go.etcd.io/bbolt"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/archive"
	"github.com/dagger/dagger/engine/clientdb"
	"github.com/dagger/dagger/engine/distconsts"
	"github.com/dagger/dagger/engine/ebpf/nettracer"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/dagger/dagger/engine/server/resolver"
	"github.com/dagger/dagger/engine/slog"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/engine/wcprof"
)

type Server struct {
	controlapi.UnimplementedControlServer
	engineName string

	// newSessionGRPC serves the control API on new session endpoints that
	// execs get with daggerInDaggerNewSession; built on first use.
	newSessionGRPCOnce sync.Once
	newSessionGRPC     *grpc.Server
	// engineInstanceID names this engine process: a random ID created once at
	// startup, the service.instance.id of its telemetry.
	engineInstanceID string
	workloadExport   *enginetel.WorkloadExport
	// engineEvents reports the engine's cache events and engineEventExport
	// sends them; both nil when the engine reports none.
	// engineEventShutdownBudget bounds the events' whole shutdown.
	engineEvents              *engineEventEmitter
	engineEventExport         EngineEventExport
	engineEventShutdownBudget time.Duration
	// wipedCacheID is the identity of a dagql cache database this start
	// wiped, for engine.start.
	wipedCacheID string
	// sessionCloudFlushTimeout overrides sessionTelemetryFlushTimeout when
	// set, for tests.
	sessionCloudFlushTimeout time.Duration
	// cloudForwardTuning overrides the Cloud forwarders' limits when set, for
	// tests.
	cloudForwardTuning *cloudForwardTuning
	// cloudForwarders are the sessions' active store-to-Cloud forwarders,
	// some outliving their sessions; their stores are kept from collection.
	cloudForwarders cloudForwarders
	// cloudReach remembers whether this engine reaches the Cloud URLs clients
	// hand it, so each session need not probe.
	cloudReach cloudReachability
	// gitRemoteHead overrides core.GitRemoteHead when set, for tests.
	gitRemoteHead func(ctx context.Context, remote string) (string, error)

	// agentIndex is the engine-wide index of live agents by handle, shared by
	// every session's agent registry so any client holding a handle can
	// address the agent (Query.agent). Nil disables cross-session lookup.
	agentIndex *core.AgentIndex

	//
	// state directory/db paths
	//

	rootDir string

	workerRootDir         string
	snapshotterRootDir    string
	snapshotterDBPath     string
	contentStoreRootDir   string
	containerdMetaDBPath  string
	workerCacheMetaDBPath string
	buildkitMountPoolDir  string
	executorRootDir       string
	clientDBDir           string

	//
	// buildkit+containerd entities/DBs
	//

	engineUtilOpts        *engineutil.Opts
	workerCache           bkcache.SnapshotManager
	workerGCPolicies      []dagql.CachePrunePolicy
	workerDefaultGCPolicy *dagql.CachePrunePolicy

	containerdMetaBoltDB *bolt.DB
	containerdMetaDB     *ctdmetadata.DB
	snapshotGarbage      *snapshotGarbage
	localContentStore    content.Store
	contentStore         *containerdsnapshot.Store

	// cacheVolumeDir is the cache volume directory this engine owns, when
	// cache volumes are directories (cacheVolumes.dir, or the engine has the
	// remote cache); nil otherwise.
	cacheVolumeDir  *cachevolumedir.Store
	cacheVolumesCfg config.CacheVolumesConfig
	// cacheVolumeDirInState says the directory is the one the engine made in
	// its state root, because it has the remote cache and no directory was
	// configured.
	cacheVolumeDirInState bool
	// cacheVolumeDirDiskStat overrides disk.GetDiskStat for the cache volume
	// directory when set, for tests.
	cacheVolumeDirDiskStat func(string) (disk.DiskStat, error)

	snapshotter        ctdsnapshot.Snapshotter
	snapshotterMDStore *storage.MetaStore // only set for overlay snapshotter right now
	snapshotterName    string
	leaseManager       *bkcache.LeaseManager

	corruptDBReset bool

	//
	// worker/executor-specific config+state
	//

	runc                    *runc.Runc
	cgroupParent            string
	networkProviders        map[pb.NetMode]network.Provider
	processMode             oci.ProcessMode
	dns                     *oci.DNSConfig
	apparmorProfile         string
	selinux                 bool
	entitlements            entitlements.Set
	enabledPlatforms        []ocispecs.Platform
	defaultPlatform         ocispecs.Platform
	registryHosts           docker.RegistryHosts
	cleanMntNS              *os.File
	recursiveReadOnlyMounts bool
	execOOMScoreAdj         int

	//
	// telemetry config+state
	//

	telemetryPubSub *PubSub

	// wcprofSpanCount declares, per trace, how many engine spans the engine emitted
	// — the producer half of the wcprof completeness checksum, so the
	// loader can refuse a trace that silently dropped a leaf span. Each
	// session-owned tracer provider marks into it while wcprof records, so
	// nested-client spans count into the same trace.
	wcprofSpanCount *wcprofSpanCounter

	// armed is the CPU profile armed for a phase's next run, if any
	// (wcprof_phase.go).
	armedMu sync.Mutex
	armed   *armedProfile

	// cpuProfile is the process's one CPU profiler, shared by the engine
	// CPU sampler and wcprof's profiles (engine_cpu.go). engineCPUOn,
	// engineCPUWindowLen, engineCPUPoll and testEngineCPUWindow are tests'
	// stand-ins for wcprof recording, the window and poll lengths, and a
	// window's report.
	cpuProfile          cpuProfiler
	engineCPUOn         func() bool
	engineCPUWindowLen  time.Duration
	engineCPUPoll       time.Duration
	testEngineCPUWindow func(engineCPUWindow)

	// The session watch (wcprof_watch.go): its threshold in nanoseconds, 0
	// while it's off; the start of each watched session while it runs;
	// captureMu, which lets one capture run at a time; and the last few
	// captures.
	watchThreshold atomic.Int64
	watchMu        sync.Mutex
	watchStarted   map[string]time.Time
	captureMu      sync.Mutex
	capturesMu     sync.Mutex
	captures       []Capture

	coreSchemaBase   *schema.CoreSchemaBase
	coreSchemaBaseMu sync.Mutex

	//
	// gc related
	//
	throttledSessionGC             func()
	throttledLocalCachePressureGC  func()
	gcmu                           sync.Mutex
	localCacheGCEnabled            bool
	dagqlCacheMaxEstimatedBytes    int64
	dagqlCacheTargetEstimatedBytes int64
	metadataPruneMonitorBlocked    atomic.Bool
	memoryReturner                 memoryReturner

	shutdownCtx    context.Context
	shutdownCancel context.CancelCauseFunc
	shuttingDown   atomic.Bool
	// stateDiscarded is the config's state.discarded: the state directory
	// doesn't outlive the engine, so its stop skips the work on it.
	stateDiscarded bool

	//
	// dagql cache
	//
	engineCache *dagql.Cache
	// remoteCacheAdapter is nil unless an integration is configured.
	remoteCacheAdapter *RemoteCacheAdapter

	//
	// session+client state
	//
	daggerSessions map[string]*daggerSession // session id -> session state
	// sessionLedger counts the live root sessions by client and claim, for
	// the engine's status (ServeStatus).
	sessionLedger      sessionLedger
	releasedSessionIDs map[string]struct{}
	daggerSessionsMu   sync.RWMutex
	clientDBs          *clientdb.DBs
	archives           *archive.Manager

	locker *locker.Locker

	secretSalt []byte
}

type localCacheStateResetReason string

const (
	localCacheStateResetNone             localCacheStateResetReason = ""
	localCacheStateResetBoltDBInitFailed localCacheStateResetReason = "boltdb_init_failed"
	localCacheStateResetDagqlOpenFailed  localCacheStateResetReason = "dagql_open_failed"
)

type NewServerOpts struct {
	Name           string
	Config         *config.Config
	BuildkitConfig *bkconfig.Config
	// RemoteCacheIntegration is nil, and remote cache renewal off, by default.
	RemoteCacheIntegration *RemoteCacheIntegrationConfig
	// EngineInstanceID names this engine process. NewServer creates a random
	// one when it is empty.
	EngineInstanceID string
	// EngineEvents, when set, receives the engine's cache events as OTel log
	// records through its logger.
	EngineEvents EngineEventExport
	// WorkloadExport is engine-owned and independent of session Cloud export.
	WorkloadExport *enginetel.WorkloadExport
}

const (
	secretSaltEnvName = "DAGGER_SECRET_SALT"
	secretSaltSize    = 32

	// engineOOMScoreAdj is the lowest OOM score that leaves the engine
	// killable; -1000 would exempt it.
	engineOOMScoreAdj = -999
)

//nolint:gocyclo // engine setup is an intentionally linear sequence of steps.
func NewServer(ctx context.Context, opts *NewServerOpts) (*Server, error) {
	if err := validateRemoteCacheIntegration(opts.RemoteCacheIntegration); err != nil {
		return nil, err
	}
	cfg := opts.Config
	bkcfg := opts.BuildkitConfig
	ociCfg := bkcfg.Workers.OCI

	srv := &Server{
		engineName:       opts.Name,
		engineInstanceID: cmp.Or(opts.EngineInstanceID, uuid.NewString()),
		workloadExport:   opts.WorkloadExport,

		rootDir: bkcfg.Root,

		cgroupParent:    ociCfg.DefaultCgroupParent,
		processMode:     oci.ProcessSandbox,
		apparmorProfile: ociCfg.ApparmorProfile,
		selinux:         ociCfg.SELinux,
		entitlements:    entitlements.Set{},
		dns: &oci.DNSConfig{
			Nameservers:   bkcfg.DNS.Nameservers,
			Options:       bkcfg.DNS.Options,
			SearchDomains: bkcfg.DNS.SearchDomains,
		},

		daggerSessions:     make(map[string]*daggerSession),
		releasedSessionIDs: make(map[string]struct{}),

		stateDiscarded: cfg.State.Discarded,

		locker: locker.New(),

		agentIndex: core.NewAgentIndex(),
	}
	if opts.EngineEvents != nil {
		srv.engineEventExport = opts.EngineEvents
		srv.engineEvents = newEngineEventEmitter(opts.EngineEvents.Logger())
		srv.engineEventShutdownBudget = engineEventShutdownBudget(srv.stateDiscarded)
	}
	srv.shutdownCtx, srv.shutdownCancel = context.WithCancelCause(context.Background())

	var err error
	if err := srv.configureLocalCacheGC(cfg.GC, ociCfg.GCConfig, configureEngineMemory()); err != nil {
		return nil, err
	}

	// Let core (e.g. changeset export) drop this server's per-client workspace
	// cache after workspace config is written to the host. One engine = one
	// Server, so a process-global hook is sufficient.
	core.SetWorkspaceInvalidator(srv.invalidateClientWorkspace)

	// Let core scope and bump each client's "workspace read epoch", so a
	// long-lived session (e.g. `dagger agent`) can invalidate its cached host
	// reads once the workspace's on-disk content changes under it (export).
	core.SetWorkspaceReadEpochHooks(srv.currentWorkspaceReadEpoch, srv.bumpClientWorkspaceReadEpoch)

	// start the global namespace worker pool, which is used for running Go funcs
	// in container namespaces dynamically
	engineutil.GetGlobalNamespaceWorkerPool().Start()

	//
	// setup directories and paths
	//

	if err := srv.initStateLocations(cfg.CacheVolumes, opts.RemoteCacheIntegration != nil); err != nil {
		return nil, err
	}

	if err := srv.initLocalCacheState(ctx, *cfg, ociCfg); err != nil {
		return nil, err
	}
	srv.startEngineEvents()

	moveDiskTempMountsToTrash(srv.rootDir)
	// Sweep any worker state moved aside by a cache reset — this startup's or
	// an interrupted sweep from a previous one — in the background.
	srv.startLocalCacheTrashSweeper()

	//
	// clean up old hosts/resolv.conf file. ignore errors
	//
	os.RemoveAll(filepath.Join(srv.executorRootDir, "hosts"))
	os.RemoveAll(filepath.Join(srv.executorRootDir, "resolv.conf"))
	// and the files mounts of execs a previous run didn't finish
	os.RemoveAll(filepath.Join(srv.rootDir, core.FilesMountDir))
	// and git-remote-entire's discovery cache, which only grows while it lives
	os.RemoveAll(filepath.Join(srv.rootDir, core.GitRemoteEntireDir))

	//
	// set up client DBs, and the telemetry pub/sub which writes to it
	//

	if err := srv.initArchives(); err != nil {
		return nil, err
	}
	srv.telemetryPubSub = NewPubSub(srv)
	srv.wcprofSpanCount = newWcprofSpanCounter()

	//
	// setup config derived from engine config
	//

	if cfg.Security != nil {
		// prioritize out config first if it's set
		if cfg.Security.InsecureRootCapabilities == nil || *cfg.Security.InsecureRootCapabilities {
			srv.entitlements[entitlements.EntitlementSecurityInsecure] = struct{}{}
			srv.entitlements[entitlements.EntitlementNetworkHost] = struct{}{}
		}
	} else if bkcfg.Entitlements != nil {
		// fallback to the dagger config
		for _, entStr := range bkcfg.Entitlements {
			ent, err := entitlements.Parse(entStr)
			if err != nil {
				return nil, fmt.Errorf("failed to parse entitlement %s: %w", entStr, err)
			}
			srv.entitlements[ent] = struct{}{}
		}
	} else {
		// no config? apply dagger-specific defaults
		srv.entitlements[entitlements.EntitlementSecurityInsecure] = struct{}{}
		srv.entitlements[entitlements.EntitlementNetworkHost] = struct{}{}
	}

	srv.defaultPlatform = platforms.Normalize(platforms.DefaultSpec())
	if platformsStr := ociCfg.Platforms; len(platformsStr) != 0 {
		var err error
		srv.enabledPlatforms, err = parsePlatforms(platformsStr)
		if err != nil {
			return nil, fmt.Errorf("invalid platforms: %w", err)
		}
	}
	if len(srv.enabledPlatforms) == 0 {
		srv.enabledPlatforms = []ocispecs.Platform{srv.defaultPlatform}
	}

	registries := bkcfg.Registries
	if len(registries) == 0 {
		registries = map[string]resolverconfig.RegistryConfig{}
	}
	for k, v := range cfg.Registries {
		registries[k] = resolverconfig.RegistryConfig{
			Mirrors:   v.Mirrors,
			PlainHTTP: v.PlainHTTP,
			Insecure:  v.Insecure,
			RootCAs:   v.RootCAs,
		}
	}
	srv.registryHosts = newRegistryHosts(registries)

	//
	// setup worker+executor
	//

	srv.runc = &runc.Runc{
		Command:   distconsts.RuntimePath,
		Root:      distconsts.RuntimeStateRoot,
		Log:       filepath.Join(srv.executorRootDir, "runc-log.json"),
		LogFormat: runc.JSON,
		Setpgid:   true,
		// TODO: this isn't technically needed (and breaks obscure things around goroutines+namespaces) right now,
		// but could be if we support the engine running outside a container someday
		// PdeathSignal: syscall.SIGKILL,
	}

	var npResolvedMode string
	srv.networkProviders, npResolvedMode, err = netproviders.Providers(netproviders.Opt{
		Mode: bkcfg.Workers.OCI.NetworkConfig.Mode,
		CNI: cniprovider.Opt{
			Root:       srv.rootDir,
			ConfigPath: bkcfg.Workers.OCI.CNIConfigPath,
			BinaryDir:  bkcfg.Workers.OCI.CNIBinaryPath,
			PoolSize:   bkcfg.Workers.OCI.CNIPoolSize,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create network providers: %w", err)
	}
	attachWorkloadNetworkAccounting(srv.cgroupParent)

	// When memory runs out, the kernel must kill an exec before the engine,
	// whose death ends every session on it. The engine lowers its own score,
	// and execs drop any protection it was started with.
	startOOMScoreAdj, err := sys.GetOOMScoreAdj(os.Getpid())
	if err != nil {
		return nil, fmt.Errorf("failed to read engine OOM score: %w", err)
	}
	srv.execOOMScoreAdj = max(startOOMScoreAdj, 0)
	if startOOMScoreAdj > engineOOMScoreAdj {
		if err := sys.SetOOMScore(os.Getpid(), engineOOMScoreAdj); err != nil {
			slog.Warn("failed to lower engine OOM score", "error", err)
		}
	}

	baseLabels := map[string]string{
		wlabel.Executor:       "oci",
		wlabel.Snapshotter:    srv.snapshotterName,
		wlabel.Network:        npResolvedMode,
		wlabel.OCIProcessMode: srv.processMode.String(),
		wlabel.SELinuxEnabled: strconv.FormatBool(ociCfg.SELinux),
	}
	if ociCfg.ApparmorProfile != "" {
		baseLabels[wlabel.ApparmorProfile] = ociCfg.ApparmorProfile
	}
	if hostname, err := os.Hostname(); err != nil {
		baseLabels[wlabel.Hostname] = "unknown"
	} else {
		baseLabels[wlabel.Hostname] = hostname
	}
	maps.Copy(baseLabels, ociCfg.Labels)

	workerSnapshotter := containerdsnapshot.NewSnapshotter(
		srv.snapshotterName,
		srv.containerdMetaDB.Snapshotter(srv.snapshotterName),
		"dagger",
	)

	archutil.WarnIfUnsupported(srv.enabledPlatforms)

	srv.initRecursiveReadOnlyMounts(ctx)

	hostMntNS, err := os.OpenFile("/proc/self/ns/mnt", os.O_RDONLY, 0)
	if err != nil {
		return nil, fmt.Errorf("failed to open host mount namespace: %w", err)
	}

	var eg errgroup.Group
	eg.Go(func() error {
		runtime.LockOSThread()
		if err := unix.Unshare(unix.CLONE_NEWNS); err != nil {
			return fmt.Errorf("failed to create clean mount namespace: %w", err)
		}
		var err error
		srv.cleanMntNS, err = os.OpenFile("/proc/thread-self/ns/mnt", os.O_RDONLY, 0)
		if err != nil {
			return err
		}
		return nil
	})
	if err := eg.Wait(); err != nil {
		return nil, fmt.Errorf("failed to create clean mount namespace: %w", err)
	}

	var parallelismSem *semaphore.Weighted
	if ociCfg.MaxParallelism > 0 {
		parallelismSem = semaphore.NewWeighted(int64(ociCfg.MaxParallelism))
	}

	srv.engineUtilOpts, err = engineutil.NewOpts(engineutil.Opts{
		ID:               rand.Text(),
		Labels:           baseLabels,
		Platforms:        srv.enabledPlatforms,
		NetworkProviders: srv.networkProviders,
		Snapshotter:      workerSnapshotter,
		LeaseManager:     srv.leaseManager,
		ContentStore:     srv.contentStore,
		Applier:          winlayers.NewFileSystemApplierWithWindows(srv.contentStore, apply.NewFileSystemApplier(srv.contentStore)),
		Differ:           winlayers.NewWalkingDiffWithWindows(srv.contentStore, walking.NewWalkingDiff(srv.contentStore)),
		IdentityMapping:  nil, // no idmapping
		ExecutorRoot:     srv.executorRootDir,
		TelemetryPubSub:  srv.telemetryPubSub,
		SessionHandler:   srv,

		Runc:                srv.runc,
		DefaultCgroupParent: srv.cgroupParent,
		ProcessMode:         srv.processMode,
		DNSConfig:           srv.dns,
		ApparmorProfile:     srv.apparmorProfile,
		SELinux:             srv.selinux,
		Entitlements:        srv.entitlements,
		OOMScoreAdj:         srv.execOOMScoreAdj,
		ParallelismSem:      parallelismSem,

		HostMntNS:  hostMntNS,
		CleanMntNS: srv.cleanMntNS,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to initialize engine util opts: %w", err)
	}

	//
	// setup solver
	//

	srv.throttledSessionGC = throttle.After(localCacheSessionGCThrottle, srv.gcAfterSessionCompletion)
	srv.throttledLocalCachePressureGC = throttle.After(localCachePressureGCThrottle, srv.gcIfLocalCachePressure)
	defer func() {
		time.AfterFunc(time.Second, srv.gc)
	}()

	// garbage collect client DBs
	go srv.gcClientDBs()
	srv.startEngineCPU(srv.shutdownCtx)

	// initialize the secret salt
	srv.secretSalt, err = loadSecretSalt(srv.rootDir)
	if err != nil {
		return nil, err
	}

	// The image's entries join the cache before the server dispatches any
	// request, so the first module build already finds them. The start
	// doesn't depend on them: an image without the built-in SDKs' files it
	// names starts, and a module of a missing SDK fails when it loads, with
	// why they're missing.
	var sdkDigests []digest.Digest
	for _, name := range builtinSDKDigestEnvNames {
		sdkDigests = append(sdkDigests, digest.Digest(os.Getenv(name)))
	}
	srv.mergeImageEntries(ctx, distconsts.EngineContainerImageEntriesDir, sdkDigests)
	// A prune never deletes what the image ships, which it knows by the
	// image's merge: one that planned before the merge could still delete it.
	srv.startLocalCachePressureGCMonitor()

	// The integration attaches after local cache initialization and before
	// the server dispatches any request.
	if err := srv.startRemoteCacheIntegration(opts.RemoteCacheIntegration); err != nil {
		return nil, err
	}

	return srv, nil
}

// initStateLocations sets up where the engine keeps its state: the state root
// and its paths, and the cache volume directory when one is configured, or
// when the engine has the remote cache, which fills the directory's volumes
// from other engines' copies.
func (srv *Server) initStateLocations(cacheVolumes config.CacheVolumesConfig, remoteCache bool) error {
	if err := srv.initRootPaths(); err != nil {
		return err
	}
	logStateFilesystem(srv.rootDir)
	if remoteCache && cacheVolumes.Dir == "" {
		srv.initDefaultCacheVolumeDir(cacheVolumes)
		return nil
	}
	return srv.initCacheVolumeDir(cacheVolumes)
}

func (srv *Server) initRootPaths() error {
	var err error
	srv.rootDir, err = filepath.Abs(srv.rootDir)
	if err != nil {
		return err
	}
	srv.rootDir, err = filepath.EvalSymlinks(srv.rootDir)
	if err != nil {
		return err
	}

	srv.workerRootDir = filepath.Join(srv.rootDir, "worker")
	srv.snapshotterRootDir = filepath.Join(srv.workerRootDir, "snapshots")
	srv.snapshotterDBPath = filepath.Join(srv.snapshotterRootDir, "metadata.db")
	srv.contentStoreRootDir = filepath.Join(srv.workerRootDir, "content")
	srv.containerdMetaDBPath = filepath.Join(srv.workerRootDir, "containerdmeta.db")
	srv.workerCacheMetaDBPath = filepath.Join(srv.workerRootDir, "metadata_v2.db")
	srv.buildkitMountPoolDir = filepath.Join(srv.workerRootDir, "cachemounts")
	srv.executorRootDir = filepath.Join(srv.workerRootDir, "executor")
	return nil
}

func loadSecretSalt(rootDir string) ([]byte, error) {
	if encodedSalt, ok := os.LookupEnv(secretSaltEnvName); ok {
		encoding := base64.StdEncoding.Strict()
		secretSalt, err := encoding.DecodeString(encodedSalt)
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", secretSaltEnvName, err)
		}
		if len(secretSalt) != secretSaltSize {
			return nil, fmt.Errorf("%s must decode to exactly %d bytes, got %d", secretSaltEnvName, secretSaltSize, len(secretSalt))
		}
		if encoding.EncodeToString(secretSalt) != encodedSalt {
			return nil, fmt.Errorf("%s must use canonical base64 encoding", secretSaltEnvName)
		}
		return secretSalt, nil
	}

	secretSaltPath := filepath.Join(rootDir, "secret-salt")
	secretSalt, err := os.ReadFile(secretSaltPath)
	if err == nil && len(secretSalt) == secretSaltSize {
		return secretSalt, nil
	}
	if err != nil && !os.IsNotExist(err) {
		slog.Warn("failed to read secret salt", "error", err)
	}

	secretSalt = make([]byte, secretSaltSize)
	if _, err := rand.Read(secretSalt); err != nil {
		return nil, fmt.Errorf("failed to read secret salt rand bytes: %w", err)
	}
	if err := os.WriteFile(secretSaltPath, secretSalt, 0600); err != nil {
		slog.Warn("failed to write secret salt", "error", err, "path", secretSaltPath)
	}
	return secretSalt, nil
}

func (srv *Server) configureLocalCacheGC(gcConfig config.GCConfig, workerGCConfig bkconfig.GCConfig, memory int64) error {
	enabled, maximum, target, err := resolveDagqlCacheGCConfig(gcConfig, workerGCConfig, memory)
	if err != nil {
		return err
	}
	srv.localCacheGCEnabled = enabled
	srv.dagqlCacheMaxEstimatedBytes = maximum
	srv.dagqlCacheTargetEstimatedBytes = target
	return nil
}

func (srv *Server) initRecursiveReadOnlyMounts(ctx context.Context) {
	var err error
	srv.recursiveReadOnlyMounts, err = probeRecursiveReadOnlyMounts()
	if err != nil {
		// ENOSYS on old kernels and EPERM under namespace/seccomp restrictions
		// are expected compatibility cases. Retain false and use rbind,ro.
		slog.DebugContext(ctx, "recursive read-only mounts unavailable; engine volumes will use top-level read-only fallback", "error", err)
	}
}

func (srv *Server) initLocalCacheState(ctx context.Context, cfg config.Config, ociCfg bkconfig.OCIConfig) error {
	for attempt := 0; attempt < 2; attempt++ {
		resetReason, err := srv.initLocalCacheStateOnce(ctx, cfg, ociCfg)
		if srv.engineCache != nil {
			srv.noteWipedCacheID(srv.engineCache.WipedCacheID())
		}
		if resetReason == localCacheStateResetNone {
			if err != nil {
				// A reset can't fix this failure. Close what it opened, as
				// the reset path does. A failure before the dagql cache
				// opens leaves the metadata stores unchanged, so they're
				// saved clean and the next start keeps the local cache. So
				// does an open of the cache that is cancelled, which leaves
				// its store as the last close left it. After it opens, its
				// store stays marked dirty, so the next start resets as
				// before.
				return errors.Join(err, srv.closeLocalCacheStateForReset())
			}
			return nil
		}
		if attempt == 1 {
			if err != nil {
				return fmt.Errorf("local cache state still invalid after reset (%s): %w", resetReason, err)
			}
			return fmt.Errorf("local cache state still invalid after reset (%s)", resetReason)
		}

		if resetReason == localCacheStateResetBoltDBInitFailed {
			srv.corruptDBReset = true
		}
		slog.Warn("local cache state invalid; resetting worker and dagql persistence state", "reason", resetReason, "error", err)
		if closeErr := srv.closeLocalCacheStateForReset(); closeErr != nil {
			return fmt.Errorf("close local cache state before reset: %w", closeErr)
		}
		if err := srv.removeLocalCacheStateOnDisk(ctx); err != nil {
			return fmt.Errorf("remove local cache state after %s: %w", resetReason, err)
		}
	}
	return errors.New("local cache state reset retry exhausted")
}

// noteWipedCacheID remembers the identity of a dagql cache database this start
// wiped, for engine.start. The first one is the cache the previous process
// used; a reset can wipe a database the same start created in between.
func (srv *Server) noteWipedCacheID(id string) {
	if srv.wipedCacheID == "" {
		srv.wipedCacheID = id
	}
}

func (srv *Server) initLocalCacheStateOnce(ctx context.Context, cfg config.Config, ociCfg bkconfig.OCIConfig) (localCacheStateResetReason, error) {
	if err := srv.mkdirBaseDirs(); err != nil {
		return localCacheStateResetNone, err
	}
	dagqlCacheDBPath := filepath.Join(srv.rootDir, "dagql-cache.db")
	readFilesAhead(srv.snapshotterDBPath, srv.containerdMetaDBPath, dagqlCacheDBPath)

	if err := srv.initBoltDBs(); err != nil {
		return localCacheStateResetBoltDBInitFailed, fmt.Errorf("failed to initialize boltdbs: %w", err)
	}

	var err error
	srv.snapshotter, srv.snapshotterName, err = newSnapshotter(srv.snapshotterRootDir, ociCfg, srv.snapshotterMDStore)
	if err != nil {
		return localCacheStateResetNone, fmt.Errorf("failed to create snapshotter: %w", err)
	}
	// initBoltDBs opened the snapshotter's store to check it. Only the
	// built-in overlayfs snapshotter uses that handle: native opens its own
	// store on the same file, which this one would leave marked in use, and a
	// proxied snapshotter, whatever its name, keeps its metadata elsewhere.
	if srv.snapshotterName != "overlayfs" || ociCfg.ProxySnapshotterPath != "" {
		closeErr := srv.snapshotterMDStore.Close()
		srv.snapshotterMDStore = nil
		if closeErr != nil {
			return localCacheStateResetNone, fmt.Errorf("failed to close metadata store for snapshotter: %w", closeErr)
		}
	}

	// The image's entries name their parts' blobs, which the image holds:
	// the store reads them in place rather than copying each one in.
	blobs, err := blobstore.New(srv.contentStoreRootDir, blobstore.WithImageBlobs(distconsts.EngineContainerImageEntriesDir))
	if err != nil {
		return localCacheStateResetNone, fmt.Errorf("failed to create content store: %w", err)
	}
	srv.localContentStore = blobs

	srv.containerdMetaDB = ctdmetadata.NewDB(srv.containerdMetaBoltDB, srv.localContentStore, map[string]ctdsnapshot.Snapshotter{
		srv.snapshotterName: srv.snapshotter,
	})
	if err := srv.containerdMetaDB.Init(context.TODO()); err != nil {
		return localCacheStateResetNone, fmt.Errorf("failed to init metadata db: %w", err)
	}

	// Records of image blobs a previous image held in place, and this one
	// doesn't, name bytes that are gone: drop them before anything reads them.
	if err := blobs.ForgetLostImageBlobs(namespaces.WithNamespace(ctx, "dagger"), srv.containerdMetaDB.ContentStore()); err != nil {
		return localCacheStateResetNone, fmt.Errorf("failed to reconcile the image's blobs: %w", err)
	}

	srv.leaseManager = bkcache.NewLeaseManager(ctdmetadata.NewLeaseManager(srv.containerdMetaDB), "dagger")
	srv.contentStore = containerdsnapshot.NewContentStore(srv.containerdMetaDB.ContentStore(), "dagger")

	workerSnapshotter := containerdsnapshot.NewSnapshotter(
		srv.snapshotterName,
		srv.containerdMetaDB.Snapshotter(srv.snapshotterName),
		"dagger",
	)

	workerGCPolicies := getDagqlGCPolicy(cfg, ociCfg.GCConfig, srv.rootDir)
	// Content-hash trees, about a hundred bytes per file of every hashed
	// snapshot, are kept on disk rather than in memory. The manager keeps
	// this process's in a fresh directory under contentHashDir; the ones the
	// previous process left go to the trash.
	contentHashDir := filepath.Join(srv.workerRootDir, "contenthash")
	moveContentHashTreesToTrash(ctx, srv.rootDir, contentHashDir, workerGCPolicies)
	srv.workerCache, err = bkcache.NewSnapshotManager(bkcache.SnapshotManagerOpt{
		Snapshotter:  workerSnapshotter,
		ContentStore: srv.contentStore,
		LeaseManager: srv.leaseManager,
		Applier:      winlayers.NewFileSystemApplierWithWindows(srv.contentStore, bkcache.NewLayerApplier(srv.contentStore)),
		ApplyFrom: func(provider content.Provider) diff.Applier {
			return winlayers.NewFileSystemApplierWithWindows(provider, bkcache.NewLayerApplier(provider))
		},
		Differ:         winlayers.NewWalkingDiffWithWindows(srv.contentStore, walking.NewWalkingDiff(srv.contentStore)),
		MountPoolRoot:  srv.buildkitMountPoolDir,
		ContentHashDir: contentHashDir,
		MetadataDB:     srv.containerdMetaDB,
		// The image's blobs, which the store holds in place, take no disk
		// a snapshot's release would free.
		InPlaceContent: blobs.InPlace,
	})
	if err != nil {
		return localCacheStateResetNone, fmt.Errorf("failed to create snapshot manager: %w", err)
	}
	srv.workerGCPolicies = cloneDagqlCachePrunePolicies(workerGCPolicies)
	srv.workerDefaultGCPolicy = getDefaultDagqlGCPolicy(cfg, ociCfg.GCConfig, srv.rootDir)

	srv.snapshotGarbage = newSnapshotGarbage(srv.containerdMetaDB, srv.workerCache)
	snapshotGC := srv.snapshotGarbage.Collect
	cacheOpts := []dagql.CacheOption{
		dagql.WithEngineInstanceID(srv.engineInstanceID),
		dagql.WithPartPrefetchRoom(srv.partPrefetchRoom),
		dagql.WithExternalBytes(snapshotMemoryBytes(srv.workerCache)),
		dagql.WithCrashRecovery(crashRecoveryToken()),
	}
	if srv.engineEvents != nil {
		cacheOpts = append(cacheOpts, dagql.WithOwedPartReport(srv.emitPartsEvent))
		cacheOpts = append(cacheOpts, dagql.WithPartReadReport(srv.emitReadEvent))
	}
	srv.engineCache, err = dagql.NewCache(ctx, dagqlCacheDBPath, srv.workerCache, snapshotGC, cacheOpts...)
	if err != nil {
		resetReason := localCacheStateResetDagqlOpenFailed
		if ctx.Err() != nil {
			// The engine was stopped during the open, which says nothing of
			// the stores: NewCache leaves its own as it found it, and a
			// reset would remove them all.
			resetReason = localCacheStateResetNone
		}
		return resetReason, fmt.Errorf("failed to create dagql cache: %w", err)
	}
	if resetReason := srv.engineCache.PersistenceResetReason(); resetReason != dagql.CachePersistenceResetNone {
		return localCacheStateResetReason("dagql_" + string(resetReason)), nil
	}
	if srv.engineCache.RecoveredRetained() {
		// The previous process died. The cache restored what it had saved
		// of its retained results while it ran, took back the snapshots
		// they own and let go of every other one: the worker state stays,
		// and garbage collection removes what nothing owns any more.
		slog.Warn("the previous engine process did not stop cleanly; kept the retained results it saved while running and released the rest of the local cache")
	}
	// NewCache has restored durable snapshot owners. Previous process transfer
	// refs no longer exist, and this server has not admitted any new work yet.
	if err := bkcache.ReleaseTransferLeasesAfterRestart(ctx, srv.leaseManager); err != nil {
		return localCacheStateResetNone, fmt.Errorf("release previous snapshot transfers: %w", err)
	}
	if err := bkcache.ReleaseOperationLeasesAfterRestart(ctx, srv.leaseManager); err != nil {
		return localCacheStateResetNone, fmt.Errorf("release previous operation leases: %w", err)
	}
	if err := resolver.ReleasePullLeasesAfterRestart(ctx, srv.leaseManager); err != nil {
		return localCacheStateResetNone, fmt.Errorf("release previous image pull leases: %w", err)
	}

	return localCacheStateResetNone, nil
}

// crashRecoveryTokenEnvName overrides the engine's crash recovery token; set
// to nothing, it turns crash recovery off.
const crashRecoveryTokenEnvName = "_EXPERIMENTAL_DAGGER_CRASH_RECOVERY_TOKEN"

// crashRecoveryToken names the state of the engine's local cache files as the
// operating system holds them: the identity of the machine's boot.
//
// A process that dies, however it dies, loses nothing it had finished
// writing: the kernel holds those writes, synced or not, and the next process
// reads them. So while the machine has not restarted, the snapshots, their
// metadata and what the dagql cache saved while it ran are all as the dead
// process left them, and a start can keep the part of them it saved for that
// (dagql.WithCrashRecovery). Once the machine has restarted, writes that were
// never synced may be missing from any of those files, and nothing says
// which: the boot's identity differs, and the start discards everything, as
// every start after an unclean stop did.
//
// Without the identity (no procfs) there is no token and no crash recovery.
func crashRecoveryToken() string {
	if token, ok := os.LookupEnv(crashRecoveryTokenEnvName); ok {
		return token
	}
	bootID, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(bootID))
}

func (srv *Server) closeLocalCacheStateForReset() error {
	var err error
	if srv.engineCache != nil {
		err = errors.Join(err, srv.engineCache.CloseDiscardingPersistence())
		srv.engineCache = nil
	}
	if srv.workerCache != nil {
		err = errors.Join(err, srv.workerCache.Close())
		srv.workerCache = nil
	}

	snapshotterClosedMDStore := false
	if srv.snapshotter != nil {
		if closeErr := srv.snapshotter.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		} else if srv.snapshotterName == "overlayfs" {
			snapshotterClosedMDStore = true
		}
		srv.snapshotter = nil
	}
	if srv.snapshotterMDStore != nil {
		if !snapshotterClosedMDStore {
			err = errors.Join(err, srv.snapshotterMDStore.Close())
		}
		srv.snapshotterMDStore = nil
	}
	if srv.containerdMetaBoltDB != nil {
		err = errors.Join(err, srv.containerdMetaBoltDB.Close())
		srv.containerdMetaBoltDB = nil
	}

	srv.snapshotterName = ""
	srv.localContentStore = nil
	srv.containerdMetaDB = nil
	srv.snapshotGarbage = nil
	srv.leaseManager = nil
	srv.contentStore = nil
	srv.workerGCPolicies = nil
	srv.workerDefaultGCPolicy = nil
	return err
}

func (srv *Server) removeLocalCacheStateOnDisk(ctx context.Context) error {
	trashDir, err := moveLocalCacheStateToTrash(srv.workerRootDir)
	if err != nil {
		return fmt.Errorf("move worker state to trash: %w", err)
	}
	if trashDir != "" {
		// The rename is O(1), so startup proceeds immediately; the trash dir
		// is removed in the background once startup settles (see
		// startLocalCacheTrashSweeper).
		slog.Info("moved invalid worker state aside for background removal", "dir", trashDir)
	}
	wipedCacheID, err := dagql.RemoveCachePersistenceStore(ctx, filepath.Join(srv.rootDir, "dagql-cache.db"))
	if err != nil {
		return fmt.Errorf("remove dagql persistence state: %w", err)
	}
	srv.noteWipedCacheID(wipedCacheID)
	return nil
}

func (srv *Server) mkdirBaseDirs() (err error) {
	if err := os.MkdirAll(srv.workerRootDir, 0700); err != nil {
		return err
	}
	if err := os.MkdirAll(srv.executorRootDir, 0o711); err != nil {
		return err
	}
	return nil
}

// Some containerd snapshotter constructors open bbolt internally with nil
// options, so the process default is set before anything can open a database,
// and never while one opens.
func init() {
	bolt.DefaultOptions.FreelistType = bolt.FreelistMapType
	bolt.DefaultOptions.NoStatistics = true
}

func (srv *Server) initBoltDBs() (err error) {
	defer func() {
		if panicErr := recover(); panicErr != nil {
			err = fmt.Errorf("panic while initializing boltdbs: %v", panicErr)
		}
	}()

	// Both stores keep a journal under the crash recovery token, so that a
	// start after the engine process died finds them as that process left
	// them, not as its last clean stop did (see crashRecoveryToken). What a
	// start then keeps of the local cache is for the dagql cache to say; a
	// journal that cannot be trusted is the unclean database it always was.
	journal := crashRecoveryToken()
	srv.snapshotterMDStore, err = storage.NewMetaStore(srv.snapshotterDBPath,
		func(opts *bolt.Options) error {
			opts.Journal = journal
			opts.NoSync = true
			opts.NoFreelistSync = true
			opts.FreelistType = bolt.FreelistMapType
			opts.NoStatistics = true
			opts.NoGrowSync = true
			return nil
		},
	)
	if err != nil {
		return fmt.Errorf("failed to create metadata store for snapshotter: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, srv.snapshotterMDStore.Close())
			srv.snapshotterMDStore = nil
		}
	}()
	// The snapshotter's store opens its database on first use. Open it here,
	// so a database that can't be opened (one its last engine never closed)
	// resets local cache state, as the containerd one does. Its directory is
	// otherwise made by the snapshotter, later.
	if err := os.MkdirAll(filepath.Dir(srv.snapshotterDBPath), 0o700); err != nil {
		return fmt.Errorf("failed to create metadata store directory for snapshotter: %w", err)
	}
	_, snapshotterTx, err := srv.snapshotterMDStore.TransactionContext(context.Background(), false)
	if err != nil {
		return fmt.Errorf("failed to open metadata store for snapshotter: %w", err)
	}
	if err := snapshotterTx.Rollback(); err != nil {
		return fmt.Errorf("failed to open metadata store for snapshotter: %w", err)
	}

	srv.containerdMetaBoltDB, err = bolt.Open(srv.containerdMetaDBPath, 0644, &bolt.Options{
		Journal:        journal,
		NoSync:         true,
		NoFreelistSync: true,
		FreelistType:   bolt.FreelistMapType,
		NoStatistics:   true,
		NoGrowSync:     true,
	})
	if err != nil {
		return fmt.Errorf("failed to open metadata db: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, srv.containerdMetaBoltDB.Close())
			srv.containerdMetaBoltDB = nil
		}
	}()

	return nil
}

var errServerShuttingDown = errors.New("engine is shutting down")

// slowGracefulStopPhase is how long a graceful stop stage runs before the
// engine reports which of its threads are waiting in the kernel.
const slowGracefulStopPhase = 15 * time.Second

func (srv *Server) BeginGracefulStop() {
	if srv.shuttingDown.CompareAndSwap(false, true) && srv.shutdownCancel != nil {
		srv.shutdownCancel(errServerShuttingDown)
	}
}

func (srv *Server) isShuttingDown() bool {
	return srv != nil && srv.shuttingDown.Load()
}

func (srv *Server) withShutdownCancel(ctx context.Context) context.Context {
	if srv == nil || srv.shutdownCtx == nil {
		return ctx
	}
	ctx, cancel := context.WithCancelCause(ctx)
	go func() {
		select {
		case <-srv.shutdownCtx.Done():
			cancel(context.Cause(srv.shutdownCtx))
		case <-ctx.Done():
		}
	}()
	return ctx
}

func (srv *Server) EngineName() string {
	return srv.engineName
}

// EngineInstanceID returns the random ID naming this engine process.
func (srv *Server) EngineInstanceID() string {
	return srv.engineInstanceID
}

func (srv *Server) Clients() []string {
	// Snapshot the session pointers under daggerSessionsMu, then read each
	// session's liveness and identity WITHOUT any per-session lock: state is
	// atomic and mainClientCallerID is immutable (set at construction). This is
	// what keeps the active-clients API (polled by the cloud keepalive) from ever
	// blocking on a session that is initializing or tearing down.
	srv.daggerSessionsMu.RLock()
	sessions := make([]*daggerSession, 0, len(srv.daggerSessions))
	for _, sess := range srv.daggerSessions {
		sessions = append(sessions, sess)
	}
	srv.daggerSessionsMu.RUnlock()

	clients := map[string]struct{}{}
	for _, sess := range sessions {
		if sess.state.Load() != sessionStateInitialized {
			continue
		}
		clients[sess.mainClientCallerID] = struct{}{}
	}

	return slices.Collect(maps.Keys(clients))
}

// GracefulStop stops sessions, persists the dagql cache and closes the engine's
// DBs. The DBs run without syncing (bolt NoSync=true plus
// NoFreelistSync/NoGrowSync, SQLite synchronous=OFF) for performance, and the
// stop does not sync them either; see the comment at the end.
//
// The stop abandons a garbage collection that's running
// (backgroundGCContext). The exception is one already removing snapshot
// directories: containerd finishes those whatever the context, and a stop
// that keeps its state waits for them.
//
// The stop runs no collection of its own beyond the cache volume directory's:
// it neither prunes the dagql cache nor collects snapshot garbage. A pass can
// take longer than the stop's whole budget (it sizes what the sessions wrote
// before it removes anything), and a stop that overran its budget would save
// nothing, so the next engine would discard the state. The cost is that the
// stop can save a cache above its limits and leave snapshot garbage on disk.
// They stay until the next engine's first pass, which runs a second after it
// starts, prunes the cache and collects the snapshot garbage.
//
// When the state directory is discarded (stateDiscarded), nothing reads it
// again, so the stop does only what outlives the engine: the remote cache
// exports, the sessions' end and the telemetry flushes, and the cache volume
// directory's collection and close. It doesn't wait for the abandoned
// collection to let go, and it doesn't save the cache, close the DBs, release
// read-only mounts nor release the network namespaces.
func (srv *Server) GracefulStop(ctx context.Context) error {
	srv.BeginGracefulStop()

	var err error

	// stopPhase times one stage of the stop, logging before and after: the
	// caller bounds the whole stop, so a stage that stalls must be
	// attributable from the engine log alone.
	stopStart := time.Now()
	// While the engine records, the stop and each of its phases are ops, and
	// the stop dump is rewritten (in the background: a phase doesn't wait for
	// it) as each phase begins and ends, so an engine killed in a phase, or
	// between two, leaves a dump that shows where.
	stopCtx, stopOp := wcprof.BeginOp(context.WithoutCancel(ctx), wcprof.OpKindInternal, "engine.stop", wcprof.OpOpts{})
	// stopPhaseOutcome is stopPhase for a phase that says how it ended.
	stopPhaseOutcome := func(name string, fn func() wcprof.Outcome) {
		slog.Debug("graceful stop phase starting", "phase", name)
		_, phaseOp := wcprof.BeginOp(stopCtx, wcprof.OpKindInternal, "engine.stop."+name, wcprof.OpOpts{})
		srv.requestStopDump()
		start := time.Now()
		// A stage that runs long is usually waiting in the kernel; name the
		// threads doing so while they still are.
		slow := time.AfterFunc(slowGracefulStopPhase, func() {
			slog.Warn("graceful stop phase is slow", "phase", name, "elapsed", time.Since(start),
				"threads", engineutil.DescribeUninterruptibleThreads("/proc/self"))
		})
		outcome := fn()
		slow.Stop()
		phaseOp.End(outcome)
		srv.requestStopDump()
		slog.Info("graceful stop phase done", "phase", name, "duration", time.Since(start))
	}
	stopPhase := func(name string, fn func()) {
		stopPhaseOutcome(name, func() wcprof.Outcome {
			fn()
			return wcprof.OutcomeOK
		})
	}
	defer func() {
		stopOp.EndErr(err)
		srv.requestStopDump()
		slog.Info("graceful stop done", "duration", time.Since(stopStart), "error", err)
	}()

	// note this *could* cause a panic in Session if it was still running, so
	// the server should be shutdown first
	// snapshot the session pointers into a slice (not an alias of the live map)
	// so concurrent pointer-conditional deleteSession calls can't race this
	// iteration.
	srv.daggerSessionsMu.Lock()
	daggerSessions := make([]*daggerSession, 0, len(srv.daggerSessions))
	for _, s := range srv.daggerSessions {
		daggerSessions = append(daggerSessions, s)
	}
	srv.daggerSessionsMu.Unlock()

	// Decide the integration's stop outcome before draining sessions or closing
	// the cache, and join Run outside gcmu and every cache lock. A failed stop
	// keeps the cache checkpoint dirty and is returned. The phase ends
	// canceled when the drain cut exports off.
	var adapterStopErr error
	stopPhaseOutcome("stop remote cache integration", func() wcprof.Outcome {
		adapterStopErr = srv.stopRemoteCacheIntegration(ctx)
		if srv.remoteCacheExportsCut() {
			return wcprof.OutcomeCanceled
		}
		return wcprof.OutcomeOK
	})
	if adapterStopErr != nil {
		slog.Error("failed to stop remote cache integration", "error", adapterStopErr)
	}

	discard := srv.stateDiscarded
	if srv.engineCache != nil && !discard {
		// A garbage collection holds gcmu while it runs, an abandoned one
		// until it reaches its next check of its context.
		stopPhase("wait for garbage collection", srv.gcmu.Lock)
		defer srv.gcmu.Unlock()
	}

	stopPhase("remove sessions", func() {
		for _, s := range daggerSessions {
			s.lifecycleMu.Lock()
			// Wait out any in-flight init (lifecycleMu serializes it), then tear
			// down only if the session actually initialized. An already-removed
			// tombstone belongs to the teardown or failed-initialization path
			// that published it; that path also owns the matching
			// retire-or-delete decision.
			state := s.state.Load()
			retire := state == sessionStateInitialized
			if retire {
				err = errors.Join(err, srv.removeDaggerSession(ctx, s))
			}
			s.lifecycleMu.Unlock()
			if retire {
				srv.retireSession(s)
			} else if state == sessionStateUninitialized {
				srv.deleteSession(s)
			}
		}
	})

	// Sessions are gone, and their stores' ends final: forwarders still
	// publishing to Cloud get one Cloud bound to finish, then stop,
	// releasing their stores.
	stopPhase("stop Cloud telemetry forwarders", func() {
		if stopErr := srv.cloudForwarders.stopAll(ctx, sessionTelemetryFlushTimeout); stopErr != nil {
			slog.Warn("Cloud telemetry forwarders did not stop in time", "error", stopErr)
		}
	})

	if srv.clientDBs != nil && !discard {
		stopPhase("close client DBs", func() {
			err = errors.Join(err, srv.clientDBs.Close())
		})
	}

	// Shared read-only mounts nobody is using, and the releases running in
	// the background, are released before the metadata DBs close.
	if releaser, ok := srv.workerCache.(bkcache.ReadOnlyMountReleaser); ok && !discard {
		stopPhase("wait for read-only mount releases", releaser.WaitForBackgroundReleases)
	}

	err = errors.Join(err, srv.collectAtStop(ctx, stopPhase))

	stopPhase("close cache volume directory", func() {
		err = errors.Join(err, srv.closeCacheVolumeDir())
	})

	cleanCacheClose := false
	if srv.engineCache != nil && !discard {
		stopPhase("close dagql cache", func() {
			if closeErr := srv.engineCache.CloseWithShutdownError(ctx, adapterStopErr); closeErr != nil {
				slog.Error("failed to close base dagql cache", "error", closeErr)
				err = errors.Join(err, closeErr)
			} else {
				cleanCacheClose = true
			}
		})
	}
	stopPhase("stop engine events", func() {
		srv.stopEngineEvents(ctx, cleanCacheClose)
	})

	if !discard {
		stopPhase("close network providers", func() {
			err = errors.Join(err, srv.engineUtilOpts.Close())
		})
	}

	// Shutdown the global namespace worker pool
	stopPhase("stop namespace worker pool", engineutil.ShutdownGlobalNamespaceWorkerPool)

	if discard {
		return errors.Join(err, adapterStopErr)
	}

	var eg errgroup.Group
	eg.Go(func() error {
		// The snapshotter closes the metadata store it uses: overlayfs the
		// engine's (srv.snapshotterMDStore), native its own. Without a
		// snapshotter, the engine's store is closed directly.
		if srv.snapshotter != nil {
			if err := srv.snapshotter.Close(); err != nil {
				return fmt.Errorf("failed to close snapshotter: %w", err)
			}
			return nil
		}
		if srv.snapshotterMDStore != nil {
			if err := srv.snapshotterMDStore.Close(); err != nil {
				return fmt.Errorf("failed to close snapshotter metadata store: %w", err)
			}
		}
		return nil
	})
	eg.Go(func() error {
		err := srv.containerdMetaBoltDB.Close()
		if err != nil {
			return fmt.Errorf("failed to close containerd metadata db: %w", err)
		}
		return nil
	})

	// Buffered, so the closing goroutine can finish after GracefulStop returns
	// through ctx.Done().
	//
	// There is deliberately no final sync, so the engine's writes reach disk
	// through ordinary kernel writeback. They stay in the page cache, which
	// outlives the engine process, so a restart on the same kernel sees them;
	// a host crash before writeback, even after a reported successful stop,
	// can lose them. The next start wipes local cache state only when a bolt
	// DB fails to open or the dagql store is unclean or fails to import, so
	// stale or partial state can go undetected. That was already possible for
	// a crash during the old sync, since the clean marker is written before
	// it; dropping the sync extends that window to the writeback delay.
	// syncfs flushed every other writer's dirty data on the filesystem
	// holding the engine state, which is often shared (a host volume, or a
	// nested engine's cache volume in CI): minutes on a busy disk, in
	// uninterruptible sleep that not even SIGKILL can cut short. Syncing only
	// the DB files can still wait on other files' data on ext4, where fsync
	// commits the journal and the commit writes out ordered data first.
	doneClosingCh := make(chan error, 1)
	go func() {
		defer close(doneClosingCh)
		var dbErr error
		stopPhase("close metadata DBs", func() {
			dbErr = eg.Wait()
		})
		doneClosingCh <- dbErr
	}()

	select {
	case dbCloseErr := <-doneClosingCh:
		err = errors.Join(err, adapterStopErr, dbCloseErr)
	case <-ctx.Done():
		err = errors.Join(err, adapterStopErr, ctx.Err())
	}
	return err
}

// collectAtStop runs the stop's garbage collection, as one stop phase: the
// cache volume directory's collection, which keeps the volumes handed to the
// next engine within their capacity. It's cheap, and it has to happen at the
// stop, since no later pass runs in this engine. A directory in the state that
// the engine discards goes to no next engine, so the stop doesn't collect it.
//
// The stop neither prunes the dagql cache nor collects snapshot garbage,
// whether it keeps its state or not (see GracefulStop).
func (srv *Server) collectAtStop(ctx context.Context, stopPhase func(string, func())) (err error) {
	if !srv.localCacheGCEnabled || !srv.cacheVolumeDirOutlivesEngine() {
		return nil
	}
	stopPhase("collect cache volume directory", func() {
		if gcErr := srv.collectCacheVolumeDirAtShutdown(ctx); gcErr != nil {
			err = fmt.Errorf("failed to collect cache volume directory during graceful shutdown: %w", gcErr)
		}
	})
	return err
}

// requestStopDump asks for the engine's stop dump to be rewritten
// (wcprof.RequestStopDump) while it records, without waiting for the write.
func (srv *Server) requestStopDump() {
	wcprof.RequestStopDump(wcprof.StopDumpPath(srv.rootDir))
}

func (srv *Server) SnapshotManager() bkcache.SnapshotManager {
	return srv.workerCache
}

func (srv *Server) CacheAccessor() bkcache.Accessor {
	return srv.workerCache
}

func (srv *Server) Info(context.Context, *controlapi.InfoRequest) (*controlapi.InfoResponse, error) {
	return &controlapi.InfoResponse{
		BuildkitVersion: &apitypes.BuildkitVersion{
			Package:  engine.Package,
			Version:  engine.FullVersion(),
			Revision: srv.engineName,
		},
		SystemInfo: &controlapi.SystemInfo{
			NumCPU: int32(runtime.NumCPU()),
		},
	}, nil
}

func (srv *Server) ListWorkers(context.Context, *controlapi.ListWorkersRequest) (*controlapi.ListWorkersResponse, error) {
	resp := &controlapi.ListWorkersResponse{
		Record: []*apitypes.WorkerRecord{{
			ID:        srv.engineUtilOpts.ID,
			Labels:    srv.engineUtilOpts.Labels,
			Platforms: pb.PlatformsFromSpec(srv.enabledPlatforms),
		}},
	}
	return resp, nil
}

// attachWorkloadNetworkAccounting counts executor workloads' traffic with
// programs attached once to the cgroup containing every workload's cgroup,
// never per container.
func attachWorkloadNetworkAccounting(cgroupParent string) {
	tracer := nettracer.Active()
	if tracer == nil {
		return
	}
	parent, ok := nettracer.WorkloadParentPath(cgroupParent)
	if !ok {
		return
	}
	if err := tracer.AttachWorkloads(parent); err != nil {
		slog.Warn("workload network accounting unavailable", "error", err)
	}
}

func (srv *Server) LogMetrics(l *logrus.Entry) *logrus.Entry {
	srv.daggerSessionsMu.RLock()
	defer srv.daggerSessionsMu.RUnlock()
	l = l.WithField("dagger-session-count", len(srv.daggerSessions))
	l = l.WithField("dagql-cache-size", srv.engineCache.Size())
	return l
}

func (srv *Server) Register(server *grpc.Server) {
	controlapi.RegisterControlServer(server, srv)
}

func (srv *Server) DagqlCacheEntries() int {
	if srv.engineCache == nil {
		return 0
	}
	return srv.engineCache.Size()
}

// DagqlCacheMetadataEstimate returns the engine cache's metadata estimate: the
// counts it is built from, each byte term and the total, read together.
func (srv *Server) DagqlCacheMetadataEstimate() dagql.CacheMetadataEstimate {
	if srv.engineCache == nil {
		return dagql.CacheMetadataEstimate{}
	}
	return srv.engineCache.MetadataEstimate()
}

func (srv *Server) DagqlCacheEntryStats() dagql.CacheEntryStats {
	if srv.engineCache == nil {
		return dagql.CacheEntryStats{}
	}
	return srv.engineCache.EntryStats()
}

func (srv *Server) DagqlDebugSnapshot() *dagql.EGraphDebugSnapshot {
	if srv.engineCache == nil {
		return nil
	}
	return srv.engineCache.DebugEGraphSnapshot()
}

// DagqlOwnershipDebugSnapshot counts what each live session holds in the
// dagql cache, and says whether function call clients release what they
// held when they are reclaimed (see clientResultOwnerScope).
type DagqlOwnershipDebugSnapshot struct {
	ScopedResultRelease bool `json:"scoped_result_release"`
	// ConversationDetach says whether an agent's committed conversation
	// lets go of the conversations it came from.
	ConversationDetach bool `json:"conversation_detach"`
	// LocalCacheGC says whether the engine prunes its cache by itself, and
	// MetadataPruneMaximumEstimatedBytes and
	// MetadataPruneTargetEstimatedBytes are the bounds its metadata prunes
	// run with: above the maximum the estimate (metadata_estimate) is
	// pruned down to the target.
	LocalCacheGC                       bool  `json:"local_cache_gc"`
	MetadataPruneMaximumEstimatedBytes int64 `json:"metadata_prune_maximum_estimated_bytes"`
	MetadataPruneTargetEstimatedBytes  int64 `json:"metadata_prune_target_estimated_bytes"`
	dagql.CacheDebugOwnership
}

func (srv *Server) DagqlOwnershipDebugSnapshot() DagqlOwnershipDebugSnapshot {
	out := DagqlOwnershipDebugSnapshot{
		ScopedResultRelease:                ScopedResultRelease(),
		ConversationDetach:                 ConversationDetach(),
		LocalCacheGC:                       srv.localCacheGCEnabled,
		MetadataPruneMaximumEstimatedBytes: srv.dagqlCacheMaxEstimatedBytes,
		MetadataPruneTargetEstimatedBytes:  srv.dagqlCacheTargetEstimatedBytes,
	}
	if srv.engineCache != nil {
		out.CacheDebugOwnership = srv.engineCache.DebugOwnership()
	}
	return out
}

// SetDagqlClaimSites turns on or off the counting of where sessions claim
// results under their own owner scope (dagql.Cache.SetClaimSites), which the
// ownership snapshot reports while it is on.
func (srv *Server) SetDagqlClaimSites(on bool) {
	srv.engineCache.SetClaimSites(on)
}

func (srv *Server) WriteDagqlCacheDebugSnapshot(w io.Writer) error {
	if srv.engineCache == nil {
		return fmt.Errorf("dagql cache not available")
	}
	return srv.engineCache.WriteDebugCacheSnapshot(w)
}

// ConnectedClients returns the number of currently connected clients
func (srv *Server) ConnectedClients() int {
	srv.daggerSessionsMu.RLock()
	defer srv.daggerSessionsMu.RUnlock()
	return len(srv.daggerSessions)
}

func (srv *Server) CorruptDBReset() bool {
	return srv.corruptDBReset
}

func (srv *Server) Locker() *locker.Locker {
	return srv.locker
}

func (srv *Server) gcClientDBs() {
	for range time.NewTicker(time.Minute).C {
		srv.gcClientDBsOnce()
	}
}

// gcClientDBsOnce collects the client stores no active session, archive or
// Cloud forwarder keeps.
func (srv *Server) gcClientDBsOnce() {
	keep := srv.activeClientIDs()
	if srv.archives != nil {
		if _, err := srv.archives.GC(); err != nil {
			slog.Error("failed to GC archives", "error", err)
		}
		maps.Copy(keep, srv.archives.KeepSet())
	}
	maps.Copy(keep, srv.cloudForwarders.KeepSet())
	if err := srv.clientDBs.GC(keep); err != nil {
		slog.Error("failed to GC client DBs", "error", err)
	}
}

func (srv *Server) activeClientIDs() map[string]bool {
	keep := map[string]bool{}

	// Snapshot session pointers under daggerSessionsMu, then per session read
	// state atomically (lock-free) and the clients map under clientMu. No
	// per-session lifecycle lock is taken, so the client-DB GC ticker can never
	// block on a session that is initializing or tearing down.
	srv.daggerSessionsMu.RLock()
	sessions := make([]*daggerSession, 0, len(srv.daggerSessions))
	for _, sess := range srv.daggerSessions {
		sessions = append(sessions, sess)
	}
	srv.daggerSessionsMu.RUnlock()

	for _, sess := range sessions {
		// clients is only populated once a session is initialized, and a removed
		// session's client DBs are already being torn down, so only initialized
		// sessions contribute IDs worth keeping.
		if sess.state.Load() != sessionStateInitialized {
			continue
		}
		sess.clientMu.RLock()
		for id := range sess.clientRecords {
			keep[id] = true
		}
		sess.clientMu.RUnlock()
	}

	return keep
}

// snapshotMemoryBytes returns the function that reports what the engine holds in
// memory for its snapshots, which the dagql cache counts in its estimate: the
// metadata databases of containerd, which are in memory (internal/fastbolt),
// and the maps of the snapshot manager.
func snapshotMemoryBytes(manager bkcache.SnapshotManager) func() int64 {
	return func() int64 {
		return bolt.TotalMemoryBytes() + manager.MemoryBytes()
	}
}

// ExternalMemory is what the engine holds in memory for its snapshots, by
// source: the maps of the snapshot manager, in the groups that add up to them,
// and the metadata databases of containerd.
type ExternalMemory struct {
	SnapshotManagerParts []bkcache.MemoryPart
	MetadataDB           int64
}

// SnapshotManager returns the sum of the parts of the snapshot manager's maps.
func (m ExternalMemory) SnapshotManager() int64 {
	var n int64
	for _, part := range m.SnapshotManagerParts {
		n += part.Bytes
	}
	return n
}

// ExternalMemory returns the two sources of what snapshotMemoryBytes reports,
// the snapshot manager with its parts, and the metadata databases of containerd,
// each read once.
func (srv *Server) ExternalMemory() ExternalMemory {
	var m ExternalMemory
	if parter, ok := srv.workerCache.(interface{ MemoryParts() []bkcache.MemoryPart }); ok {
		m.SnapshotManagerParts = parter.MemoryParts()
	}
	m.MetadataDB = bolt.TotalMemoryBytes()
	return m
}
