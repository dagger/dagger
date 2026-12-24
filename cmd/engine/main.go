package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/containerd/containerd/v2/pkg/sys"
	"github.com/containerd/platforms"
	sddaemon "github.com/coreos/go-systemd/v22/daemon"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/config"
	"github.com/dagger/dagger/engine/ebpf"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/engine/telemetry/networkmetrics"
	bkconfig "github.com/dagger/dagger/internal/buildkit/cmd/buildkitd/config"
	"github.com/dagger/dagger/internal/buildkit/util/bklog"
	"github.com/dagger/dagger/internal/buildkit/util/disk"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/gofrs/flock"
	"github.com/google/uuid"
	"github.com/moby/sys/reexec"
	"github.com/moby/sys/userns"
	"github.com/sirupsen/logrus"
	"github.com/urfave/cli"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"

	"github.com/dagger/dagger/engine/ebpf/execsched"
	"github.com/dagger/dagger/engine/ebpf/filetracer"
	"github.com/dagger/dagger/engine/ebpf/nettracer"
	"github.com/dagger/dagger/engine/ebpf/ovltracer"
	"github.com/dagger/dagger/engine/ebpf/wcbpf"
	"github.com/dagger/dagger/engine/engineutil/cacerts"
	"github.com/dagger/dagger/engine/server"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/dagger/dagger/network"
	"github.com/dagger/dagger/network/netinst"
	telemetry "github.com/dagger/otel-go"
)

const ebpfProgramEnvPrefix = "DAGGER_EBPF_PROG_"

type ebpfProgram struct {
	name string
	new  func() (ebpf.Tracer, error)
}

// Program names map to env vars: _DAGGER_EBPF_PROG_<NAME> (uppercased, non-alnum -> _).
var ebpfPrograms = []ebpfProgram{
	{
		name: "ovl_inuse",
		new:  ovltracer.New,
	},
	{
		name: "filetracer",
		new:  filetracer.New,
	},
}

// eBPF programs that run by default when extra-debug (or trace) logging is enabled.
var defaultEbpfPrograms = map[string]struct{}{
	// "ovl_inuse":  {},
	// "filetracer": {},
}

func init() {
	if reexec.Init() {
		os.Exit(0)
	}
}

// The eBPF programs that feed wcprof's profiles, attached while a recording
// asks for them by name (engine/ebpf/wcbpf).
func init() {
	wcbpf.Register(execsched.Program)
}

func enabledEbpfPrograms(loadDefaults bool) []ebpfProgram {
	enabled := make([]ebpfProgram, 0, len(ebpfPrograms))
	for _, prog := range ebpfPrograms {
		envName := ebpfProgramEnvPrefix + strings.ToUpper(prog.name)
		if _, ok := os.LookupEnv(envName); ok {
			enabled = append(enabled, prog)
			continue
		}
		if loadDefaults {
			if _, ok := defaultEbpfPrograms[prog.name]; ok {
				enabled = append(enabled, prog)
			}
		}
	}
	return enabled
}

func startEbpfProgram(ctx context.Context, prog ebpfProgram) func() {
	tracer, err := prog.new()
	if err != nil {
		slog.Debug("eBPF program disabled", "program", prog.name, "reason", err.Error())
		return nil
	}
	tracerCtx, cancelTracer := context.WithCancel(ctx)
	go tracer.Run(tracerCtx)
	return func() {
		cancelTracer()
		if err := tracer.Close(); err != nil {
			slog.Warn("eBPF program close failed", "program", prog.name, "error", err)
		}
	}
}

// engineLogWriter carries the engine's log output to stderr once set up.
var engineLogWriter *slog.Writer

func addFlags(app *cli.App) {
	defaultConf, err := defaultBuildkitConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%+v\n", err)
		os.Exit(1)
	}

	rootlessUsage := "set all the default options to be compatible with rootless containers"
	if userns.RunningInUserNS() {
		app.Flags = append(app.Flags, cli.BoolTFlag{
			Name:  "rootless",
			Usage: rootlessUsage + " (default: true)",
		})
	} else {
		app.Flags = append(app.Flags, cli.BoolFlag{
			Name:  "rootless",
			Usage: rootlessUsage,
		})
	}

	groupValue := func(gid *int) string {
		if gid == nil {
			return ""
		}
		return strconv.Itoa(*gid)
	}

	app.Flags = append(app.Flags,
		cli.StringFlag{
			Name:  "config",
			Usage: "path to config file",
			Value: defaultBuildkitConfigPath(),
		},
		cli.BoolFlag{
			Name:  "debug",
			Usage: "enable debug output in logs",
		},
		cli.BoolFlag{
			Name:  "extra-debug",
			Usage: "enable extra debug output in logs",
		},
		cli.BoolFlag{
			Name:   "wcprof",
			Usage:  "enable experimental wall-clock profiling for all work on the engine (toggleable at runtime via the /debug/wcprof/enabled debug endpoint)",
			Hidden: true,
		},
		cli.StringSliceFlag{
			Name:   "wcprof-ebpf",
			Usage:  "with --wcprof, eBPF programs to profile all work on the engine with, such as exec_sched",
			Hidden: true,
		},
		cli.BoolFlag{
			Name:  "trace",
			Usage: "enable trace output in logs (highly verbose, could affect performance)",
		},
		cli.StringFlag{
			Name:  "root",
			Usage: "path to state directory",
			Value: defaultConf.Root,
		},
		cli.StringFlag{
			Name:  "cache-volumes-dir",
			Usage: "keep cache volumes as directories under this absolute path instead of as snapshots (overrides cacheVolumes.dir)",
		},
		cli.DurationFlag{
			Name:  "graceful-stop-timeout",
			Usage: "bound the engine's whole stop, from the first SIGTERM or SIGINT to exit (default 5m; overrides shutdown.gracefulStopTimeout)",
		},
		cli.StringSliceFlag{
			Name:  "addr",
			Usage: "listening address (socket or tcp)",
			Value: func() *cli.StringSlice {
				slice := cli.StringSlice(defaultConf.GRPC.Address)
				return &slice
			}(),
		},
		cli.StringFlag{
			Name:  "group",
			Usage: "group (name or gid) which will own all Unix socket listening addresses",
			Value: groupValue(defaultConf.GRPC.GID),
		},
		cli.StringFlag{
			Name:  "debugaddr",
			Usage: "debugging address (eg. 0.0.0.0:6060)",
			Value: defaultConf.GRPC.DebugAddress,
		},
		cli.StringFlag{
			Name:  "tlscert",
			Usage: "certificate file to use",
			Value: defaultConf.GRPC.TLS.Cert,
		},
		cli.StringFlag{
			Name:  "tlskey",
			Usage: "key file to use",
			Value: defaultConf.GRPC.TLS.Key,
		},
		cli.StringFlag{
			Name:  "tlscacert",
			Usage: "ca certificate to verify clients",
			Value: defaultConf.GRPC.TLS.CA,
		},
		cli.StringSliceFlag{
			Name:  "allow-insecure-entitlement",
			Usage: "allows insecure entitlements e.g. network.host, security.insecure",
		},
		cli.StringFlag{
			Name:  "network-name",
			Usage: "short name for the engine's container network; used for interface name",
			Value: network.DefaultName,
		},
		cli.StringFlag{
			Name:  "network-cidr",
			Usage: "address range to use for networked containers",
			Value: network.DefaultCIDR,
		},
		cli.StringSliceFlag{
			Name:  "oci-worker-labels",
			Usage: "user-specific annotation labels (com.example.foo=bar)",
		},
		cli.StringFlag{
			Name:  "oci-worker-snapshotter",
			Usage: "name of snapshotter (overlayfs, native, etc.)",
			Value: defaultConf.Workers.OCI.Snapshotter,
		},
		cli.StringFlag{
			Name:  "oci-worker-proxy-snapshotter-path",
			Usage: "address of proxy snapshotter socket (do not include 'unix://' prefix)",
		},
		cli.StringSliceFlag{
			Name:  "oci-worker-platform",
			Usage: "override supported platforms for worker",
		},
		cli.StringFlag{
			Name:  "oci-worker-net",
			Usage: "worker network type (auto, cni or host)",
			Value: defaultConf.Workers.OCI.NetworkConfig.Mode,
		},
		cli.StringFlag{
			Name:  "oci-cni-config-path",
			Usage: "path of cni config file",
			Value: defaultConf.Workers.OCI.NetworkConfig.CNIConfigPath,
		},
		cli.StringFlag{
			Name:  "oci-cni-binary-dir",
			Usage: "path of cni binary files",
			Value: defaultConf.Workers.OCI.NetworkConfig.CNIBinaryPath,
		},
		cli.IntFlag{
			Name:  "oci-cni-pool-size",
			Usage: "size of cni network namespace pool",
			Value: defaultConf.Workers.OCI.NetworkConfig.CNIPoolSize,
		},
		cli.StringFlag{
			Name:  "oci-worker-binary",
			Usage: "name of specified oci worker binary",
			Value: defaultConf.Workers.OCI.Binary,
		},
		cli.StringFlag{
			Name:  "oci-worker-apparmor-profile",
			Usage: "set the name of the apparmor profile applied to containers",
		},
		cli.BoolFlag{
			Name:  "oci-worker-selinux",
			Usage: "apply SELinux labels",
		},
		cli.StringFlag{
			Name:  "oci-max-parallelism",
			Usage: "maximum number of container execs that can run at the same time (or \"num-cpu\" to automatically set to the number of CPUs). 0 means unlimited parallelism. An exec stops counting toward the limit once its command calls the Dagger API, as module function calls do.",
		},
		cli.StringFlag{
			Name:  "oci-worker-gc-keepstorage",
			Usage: "Amount of storage GC keep locally, format \"Reserved[,Free[,Maximum]]\" (MB)",
			Value: func() string {
				cfg := defaultConf.Workers.OCI.GCConfig
				dstat, _ := disk.GetDiskStat(defaultConf.Root)
				return gcConfigToString(cfg, dstat)
			}(),
			Hidden: len(defaultConf.Workers.OCI.GCPolicy) != 0,
		},
	)

	if defaultConf.Workers.OCI.GC == nil || *defaultConf.Workers.OCI.GC {
		app.Flags = append(app.Flags, cli.BoolTFlag{
			Name:  "oci-worker-gc",
			Usage: "Enable automatic garbage collection on worker",
		})
	} else {
		app.Flags = append(app.Flags, cli.BoolFlag{
			Name:  "oci-worker-gc",
			Usage: "Enable automatic garbage collection on worker",
		})
	}
}

// signalContext returns a context that is canceled on the first SIGTERM or
// SIGINT. The third such signal forces the process to exit.
func signalContext() context.Context {
	const exitLimit = 3

	signals := make(chan os.Signal, 2048)
	signal.Notify(signals, unix.SIGTERM, unix.SIGINT)

	ctx, cancel := context.WithCancelCause(context.Background())
	go func() {
		for retries := 1; ; retries++ {
			s := <-signals
			engineStopBudget.start()
			fmt.Printf("Received signal %s, retries: %d/%d\n", s, retries, exitLimit)

			err := fmt.Errorf("got %d SIGTERM/SIGINTs, forcing shutdown", retries)
			cancel(err)
			if retries == 1 {
				if path := stopDumpPath.Load(); path != nil {
					recordStopSignal(*path)
				}
			}
			if retries >= exitLimit {
				bklog.G(ctx).Error(err.Error())
				os.Exit(1)
			}
		}
	}()
	return ctx
}

func main() { //nolint:gocyclo
	if len(os.Args) == 3 && os.Args[1] == "git-credential" {
		if err := gitutil.GitCredential(os.Args[2], os.Stdin, os.Stdout); err != nil {
			// Do not ask any subsequent helper or include the provider error.
			fmt.Fprintln(os.Stderr, "git HTTP credential lookup failed")
			fmt.Fprintln(os.Stdout, "quit=true")
		}
		return
	}
	engineVersion := fmt.Sprintf("%s %s %s", engine.Version, engine.Tag, platforms.DefaultString())
	cli.VersionPrinter = func(c *cli.Context) {
		fmt.Println(engineVersion)
	}
	app := cli.NewApp()
	app.Name = "dagger-engine"
	app.Version = engine.Version

	addFlags(app)

	ctx, cancel := context.WithCancelCause(signalContext())
	var resourceMetrics *sdkmetric.MeterProvider
	var networkAccounting *nettracer.Tracer
	var closeCommandPlacement func() error

	// One random ID names this engine process in all its telemetry
	// (service.instance.id), its cache events included, and marks the epoch
	// of its cumulative cgroup counters. It is created before the process
	// telemetry so the process resource carries it.
	engineInstanceID := uuid.NewString()
	var eventExport *engineEventExport
	var workloadExport *enginetel.WorkloadExport

	app.Action = func(c *cli.Context) error {
		bklog.G(ctx).Info("starting dagger engine version:", engineVersion)
		defer cancel(errors.New("main done"))

		if c.GlobalBool("wcprof") {
			wcprof.EnableGlobal()
		}
		if programs := c.GlobalStringSlice("wcprof-ebpf"); len(programs) > 0 {
			if !c.GlobalBool("wcprof") {
				return errors.New("--wcprof-ebpf needs --wcprof")
			}
			if err := wcbpf.SetEngineWide(programs); err != nil {
				return err
			}
		}
		// TODO: On Windows this always returns -1. The actual "are you admin" check is very Windows-specific.
		// See https://github.com/golang/go/issues/28804#issuecomment-505326268 for the "short" version.
		if os.Geteuid() > 0 {
			return errors.New("rootless mode requires to be executed as the mapped root in a user namespace; you may use RootlessKit for setting up the namespace")
		}

		// install CA certs in case the user has a custom engine w/ extra certs installed to
		// /usr/local/share/ca-certificates
		// Ignore if there's only an OrbStack CA, which we don't care about
		dirEnts, err := os.ReadDir(cacerts.EngineCustomCACertsDir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("failed to read %s: %w", cacerts.EngineCustomCACertsDir, err)
		}
		if len(dirEnts) > 1 || (len(dirEnts) == 1 && dirEnts[0].Name() != cacerts.OrbstackCACertName) {
			if out, err := exec.CommandContext(ctx, "update-ca-certificates").CombinedOutput(); err != nil {
				bklog.G(ctx).WithError(err).Warnf("failed to update ca-certificates: %s", out)
			} else {
				if out, err := exec.CommandContext(ctx, "c_rehash", cacerts.EngineCustomCACertsDir).CombinedOutput(); err != nil {
					bklog.G(ctx).WithError(err).Warnf("failed to rehash ca-certificates: %s", out)
				}
			}
		}

		var processResource *resource.Resource
		ctx, processResource = InitTelemetry(ctx, engineInstanceID)

		bklog.G(ctx).Debug("loading buildkit config file")
		bkcfg, err := bkconfig.LoadFile(c.GlobalString("config"))
		if err != nil {
			return err
		}

		bklog.G(ctx).Debug("loading engine config file")
		cfg, err := config.LoadDefault()
		if err != nil {
			return err
		}
		stopTimeout, err := gracefulStopTimeoutSetting(c, cfg)
		if err != nil {
			return err
		}
		engineStopBudget.setTimeout(stopTimeout)
		engineStopBudget.setFlushTimeout(stopFlushTimeoutSetting(cfg))
		applyCacheVolumesFlags(c, &cfg)
		if cfg.Telemetry.WorkloadExport {
			workloadExport, err = enginetel.NewWorkloadExport(ctx, engineInstanceID)
			if err != nil {
				return err
			}
		}
		remoteCache := newRemoteCacheIntegration(&cfg)
		resourceMetrics = initResourceMetrics(ctx, cfg.Telemetry)
		networkAccounting, err = nettracer.New()
		var placementErr error
		closeCommandPlacement, placementErr = nettracer.InitCommandPlacement()
		if placementErr != nil {
			bklog.G(ctx).Warnf("command cgroup placement unavailable: %s", placementErr)
		}
		enginetel.SetCommandNetworkHook(networkmetrics.PrepareCommandNetwork)
		enginetel.SetExecMountResourcesHook(networkmetrics.NewExecMountResources)
		if err != nil {
			bklog.G(ctx).Warnf("network accounting unavailable: %s", err)
		} else if err := nettracer.EngineAccountingError(); err != nil {
			bklog.G(ctx).Warnf(
				"engine cgroup network accounting unavailable: %s",
				err,
			)
		}
		eventExport = newEngineEventExport(ctx, processResource, cfg.Telemetry)

		bklog.G(ctx).Debug("setting up engine networking")
		networkContext, cancelNetworking := context.WithCancelCause(context.Background())
		defer cancelNetworking(errors.New("main done"))
		netConf, err := setupNetwork(networkContext,
			c.GlobalString("network-name"),
			c.GlobalString("network-cidr"),
			c.IsSet("network-cidr"),
			cfg.DNSStrictOrder(),
		)
		if err != nil {
			return err
		}

		bklog.G(ctx).Debug("setting engine configs from defaults and flags")
		setDefaultBuildkitConfig(&bkcfg, netConf)

		if err := applyMainFlags(c, &bkcfg); err != nil {
			return err
		}

		// The generated CNI config leaves masquerading, and forwarding unless
		// firewalld manages the network, to rules installed once for the whole
		// subnet. A custom CNI config brings its own.
		if ociNet := bkcfg.Workers.OCI.NetworkConfig; ociNet.Mode != "host" && ociNet.CNIConfigPath == netConf.CNIConfigPath {
			if err := netinst.InstallSubnetRules(networkContext, netConf.NetName, netConf.NetCIDR, !netConf.FirewallPlugin); err != nil {
				return fmt.Errorf("install subnet rules: %w", err)
			}
		}

		logrus.SetFormatter(&logrus.TextFormatter{FullTimestamp: true})

		noiseReduceHook := &noiseReductionHook{
			ignoreLogger: logrus.New(),
		}
		noiseReduceHook.ignoreLogger.SetOutput(io.Discard)

		logLevel := cfg.LogLevel
		if logLevel == "" {
			switch {
			case bkcfg.Trace:
				logLevel = config.LevelTrace
			case c.IsSet("extra-debug"):
				logLevel = config.LevelExtraDebug
			case bkcfg.Debug:
				logLevel = config.LevelDebug
			default:
				logLevel = config.LevelDebug
			}
		}
		var slogLevel slog.Level
		if logLevel != "" {
			slogLevel, err = logLevel.ToSlogLevel()
			if err != nil {
				return err
			}

			logrusLevel, err := logLevel.ToLogrusLevel()
			if err != nil {
				return err
			}
			logrus.SetLevel(logrusLevel)

			if slogLevel >= slog.LevelDebug {
				// add noise reduction hook for less verbose levels
				logrus.AddHook(noiseReduceHook)
			}
		}

		// Engine logs go through one queue, written to stderr by a background
		// goroutine in the order they were logged, so hot paths don't wait on
		// each other's writes. WARN and worse wait until written, and the queue
		// is flushed on exit.
		engineLogWriter = slog.NewWriter(os.Stderr, 1<<20)
		engineLogWriter.SyncWarn = true
		defer engineLogWriter.Flush()
		logrus.RegisterExitHandler(func() { _ = engineLogWriter.Flush() })
		logrus.SetOutput(engineLogWriter)
		// The writer is safe for concurrent use, so logrus needn't format
		// every entry under its global lock.
		logrus.StandardLogger().SetNoLock()
		noiseReduceHook.ignoreLogger.SetNoLock()
		slog.SetDefault(slog.New(slog.NewTextHandler(engineLogWriter, &slog.HandlerOptions{
			Level: slogLevel,
		})))

		extraDebugEnabled := slogLevel == slog.LevelExtraDebug || slogLevel == slog.LevelTrace
		enabledEbpfPrgs := enabledEbpfPrograms(extraDebugEnabled)
		loadEbpf := len(enabledEbpfPrgs) > 0
		if loadEbpf {
			_, err := os.Lstat("/sys/kernel/tracing/trace")
			switch {
			case err == nil:
			case errors.Is(err, os.ErrNotExist):
				if err := unix.Mount("", "/sys/kernel/tracing", "tracefs", unix.MS_NODEV, ""); err != nil {
					loadEbpf = false
					slog.Debug("could not mount tracefs, skipping ebpf", "err", err.Error())
				}
			default:
				loadEbpf = false
				slog.Debug("failed to stat /sys/kernel/tracing, skipping ebpf", "err", err.Error())
			}
		}
		if loadEbpf {
			for _, prog := range enabledEbpfPrgs {
				if cleanup := startEbpfProgram(ctx, prog); cleanup != nil {
					defer cleanup()
				}
			}
		}

		bklog.G(context.Background()).Infof("engine name: %s", engineName)

		bklog.G(ctx).Debug("creating engine GRPC server")
		grpcServer := grpc.NewServer(grpc.StatsHandler(otelgrpc.NewServerHandler()))

		// relative path does not work with nightlyone/lockfile
		root, err := filepath.Abs(bkcfg.Root)
		if err != nil {
			return err
		}
		bkcfg.Root = root
		dumpPath := wcprof.StopDumpPath(root)
		stopDumpPath.Store(&dumpPath)

		if err := os.MkdirAll(root, 0o700); err != nil {
			return fmt.Errorf("failed to create %s: %w", root, err)
		}

		bklog.G(ctx).Debug("creating engine lockfile")
		lockPath := filepath.Join(root, "dagger-engine.lock")
		lock := flock.New(lockPath)
		locked, err := lock.TryLock()
		if err != nil {
			return fmt.Errorf("could not lock %s: %w", lockPath, err)
		}
		if !locked {
			return fmt.Errorf("could not lock %s, another instance running?", lockPath)
		}
		defer func() {
			lock.Unlock()
			os.RemoveAll(lockPath)
		}()

		bklog.G(ctx).Debug("creating engine server")
		srv, err := server.NewServer(ctx, &server.NewServerOpts{
			Name:                   engineName,
			Config:                 &cfg,
			BuildkitConfig:         &bkcfg,
			EngineInstanceID:       engineInstanceID,
			EngineEvents:           serverEngineEventExport(eventExport),
			WorkloadExport:         workloadExport,
			RemoteCacheIntegration: remoteCache,
		})
		if err != nil {
			return fmt.Errorf("failed to create engine: %w", err)
		}
		var httpServer *http.Server
		shutdownServer := func(stopCtx context.Context) {
			if srv == nil {
				return
			}
			srv.BeginGracefulStop()
			var httpShutdown func(context.Context) error
			var httpClose func() error
			if httpServer != nil {
				httpShutdown, httpClose = httpServer.Shutdown, httpServer.Close
			}
			stopListeners(stopCtx, httpShutdown, httpClose, grpcServer.GracefulStop, grpcServer.Stop)
			// stopCtx carries the graceful stop deadline and nothing else, so
			// it must reach session teardown intact: a session whose producer
			// ignores cancellation is bounded by that deadline rather than
			// holding the engine up forever.
			if err := srv.GracefulStop(stopCtx); err != nil {
				slog.Error("server graceful stop", "error", err)
			}
			srv = nil
		}
		defer func() {
			srvStopCtx, srvStopCancel := engineStopBudget.serverContext(ctx)
			defer srvStopCancel()
			shutdownServer(srvStopCtx)
		}()

		if bkcfg.GRPC.DebugAddress != "" {
			if err := setupDebugHandlers(bkcfg.GRPC.DebugAddress, srv); err != nil {
				return err
			}
		}

		// start Prometheus metrics server if configured
		if metricsAddr := os.Getenv("_EXPERIMENTAL_DAGGER_METRICS_ADDR"); metricsAddr != "" {
			if err := setupMetricsServer(ctx, srv, metricsAddr); err != nil {
				return fmt.Errorf("failed to start metrics server: %w", err)
			}
		}

		go logMetrics(context.Background(), bkcfg.Root, srv.LogMetrics)
		if bkcfg.Trace {
			go logTraceMetrics(context.Background())
		}

		// start serving on the listeners for actual clients
		bklog.G(ctx).Debug("starting main engine api listeners")
		srv.Register(grpcServer)
		httpServer = newAPIServer(apiHandler(grpcServer, http.HandlerFunc(srv.ServeStatus), srv))
		errCh := make(chan error, 1)
		if err := serveAPI(bkcfg.GRPC, httpServer, errCh); err != nil {
			return err
		}

		select {
		case serverErr := <-errCh:
			err = serverErr
			bklog.G(ctx).WithError(err).Error("server error")
			cancel(fmt.Errorf("server error: %w", serverErr))
		case <-ctx.Done():
			bklog.G(context.WithoutCancel(ctx)).WithError(ctx.Err()).Error("server context canceled")
			// context should only be cancelled when a signal is received, which
			// isn't an error
			if ctx.Err() != context.Canceled {
				err = ctx.Err()
			}
		}

		bklog.G(context.WithoutCancel(ctx)).Infof("stopping server")
		if os.Getenv("NOTIFY_SOCKET") != "" {
			notified, notifyErr := sddaemon.SdNotify(false, sddaemon.SdNotifyStopping)
			bklog.G(ctx).Debugf("SdNotifyStopping notified=%v, err=%v", notified, notifyErr)
		}

		srvStopCtx, srvStopCancel := engineStopBudget.serverContext(ctx)
		defer srvStopCancel()
		shutdownServer(srvStopCtx)
		// Networking, dnsmasq included, outlives the server's stop: the
		// engine's own lookups resolve through dnsmasq, and the remote cache
		// exports the stop lets finish upload to hosts they must resolve.
		cancelNetworking(errors.New("shutdown"))

		return err
	}

	app.After = func(*cli.Context) error {
		fmt.Println("shutting down telemetry...")
		defer fmt.Println("telemetry shut down complete")
		// The server's close emitted engine.stop and queued every event on the
		// event provider; flush them before the global providers close.
		// Each final flush gets what remains of the stop budget, at most
		// stopFlushTimeout. Each drain is a step of the recorded stop
		// (exitStep), so a kill during one shows which.
		exitStep("flush engine events", func() {
			flushCtx, flushCancel := engineStopBudget.flushContext(ctx)
			eventExport.shutdownAtExit(flushCtx)
			flushCancel()
		})
		exitStep("close resource metrics", func() {
			flushCtx, flushCancel := engineStopBudget.flushContext(ctx)
			closeResourceMetrics(flushCtx, resourceMetrics)
			flushCancel()
		})
		if closeCommandPlacement != nil {
			if err := closeCommandPlacement(); err != nil {
				bklog.G(ctx).WithError(err).Warn("command cgroup cleanup incomplete")
			}
		}
		if networkAccounting != nil {
			if err := networkAccounting.Close(); err != nil {
				bklog.G(ctx).WithError(err).Warn(
					"network accounting shutdown incomplete",
				)
			}
		}
		// Providers finish before the engine-owned workload export drains.
		// Their shared processor/exporter wrappers do not close it.
		exitStep("close telemetry", telemetry.Close)
		if workloadExport != nil {
			exitStep("drain workload export", func() {
				flushCtx, cancel := engineStopBudget.flushContext(ctx)
				if err := workloadExport.Shutdown(flushCtx); err != nil {
					bklog.G(ctx).WithError(err).Warn("workload export shutdown incomplete")
				}
				cancel()
			})
		}
		flushStopDump()
		return nil
	}

	if err := app.Run(os.Args); err != nil {
		if engineLogWriter != nil {
			engineLogWriter.Flush()
		}
		fmt.Fprintf(os.Stderr, "dagger-engine: %+v\n", err)
		os.Exit(1)
	}
}

func newAPIServer(handler http.Handler) *http.Server {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	return &http.Server{
		// NOTE: do NOT set ReadHeaderTimeout here (gosec G112). As of Go
		// 1.26.6, net/http arms a connection-level read deadline from
		// ReadHeaderTimeout *before* handing an unencrypted HTTP/2
		// connection off to the HTTP/2 server, and the HTTP/2 server only
		// disarms that deadline when ReadTimeout > 0. The result is a hard
		// cap on connection lifetime: every client connection dies after
		// ReadHeaderTimeout no matter how active it is, and since all of a
		// client's streams share one h2 connection, any query outliving it
		// fails with `Post "http://dagger/query": unexpected EOF`.
		Handler:   handler,
		Protocols: protocols,
		HTTP2:     engine.SessionHTTP2Config(),
	}
}

func serveAPI(
	cfg bkconfig.GRPCConfig,
	httpServer *http.Server,
	errCh chan error,
) error {
	addrs := cfg.Address
	if len(addrs) == 0 {
		return errors.New("--addr cannot be empty")
	}
	addrs = removeDuplicates(addrs)

	tlsConfig, err := serverCredentials(cfg.TLS)
	if err != nil {
		return err
	}
	eg, _ := errgroup.WithContext(context.Background())
	listeners := make([]net.Listener, 0, len(addrs))
	for _, addr := range addrs {
		l, err := getListener(addr, *cfg.UID, *cfg.GID, tlsConfig)
		if err != nil {
			for _, l := range listeners {
				l.Close()
			}
			return err
		}
		listeners = append(listeners, l)
	}

	if os.Getenv("NOTIFY_SOCKET") != "" {
		notified, notifyErr := sddaemon.SdNotify(false, sddaemon.SdNotifyReady)
		logrus.Debugf("SdNotifyReady notified=%v, err=%v", notified, notifyErr)
	}
	for _, l := range listeners {
		func(l net.Listener) {
			eg.Go(func() error {
				defer l.Close()
				logrus.Infof("running server on %s", l.Addr())

				err := httpServer.Serve(l)
				if err != nil {
					return fmt.Errorf("serve: %w", err)
				}
				return nil
			})
		}(l)
	}
	go func() {
		errCh <- eg.Wait()
	}()
	return nil
}

// removeDuplicates removes duplicate items from the slice, preserving the original order
func removeDuplicates[T comparable](in []T) (out []T) {
	exists := map[T]struct{}{}
	for _, v := range in {
		if _, ok := exists[v]; ok {
			continue
		}
		out = append(out, v)
		exists[v] = struct{}{}
	}
	return out
}

//nolint:gocyclo
func applyMainFlags(c *cli.Context, cfg *bkconfig.Config) error {
	if c.IsSet("debug") {
		cfg.Debug = c.Bool("debug")
	}
	if c.IsSet("trace") {
		cfg.Trace = c.Bool("trace")
	}
	if c.IsSet("root") {
		cfg.Root = c.String("root")
	}

	if c.IsSet("addr") || len(cfg.GRPC.Address) == 0 {
		cfg.GRPC.Address = append(cfg.GRPC.Address, c.StringSlice("addr")...)
	}

	if c.IsSet("allow-insecure-entitlement") {
		// override values from config
		cfg.Entitlements = c.StringSlice("allow-insecure-entitlement")
	}

	if c.IsSet("debugaddr") {
		cfg.GRPC.DebugAddress = c.String("debugaddr")
	}

	if cfg.GRPC.UID == nil {
		uid := os.Getuid()
		cfg.GRPC.UID = &uid
	}

	if cfg.GRPC.GID == nil {
		gid := os.Getgid()
		cfg.GRPC.GID = &gid
	}

	if group := c.String("group"); group != "" {
		gid, err := grouptoGID(group)
		if err != nil {
			return err
		}
		cfg.GRPC.GID = &gid
	}

	if tlscert := c.String("tlscert"); tlscert != "" {
		cfg.GRPC.TLS.Cert = tlscert
	}
	if tlskey := c.String("tlskey"); tlskey != "" {
		cfg.GRPC.TLS.Key = tlskey
	}
	if tlsca := c.String("tlscacert"); tlsca != "" {
		cfg.GRPC.TLS.CA = tlsca
	}

	labels, err := attrMap(c.GlobalStringSlice("oci-worker-labels"))
	if err != nil {
		return err
	}
	if cfg.Workers.OCI.Labels == nil {
		cfg.Workers.OCI.Labels = make(map[string]string)
	}
	maps.Copy(cfg.Workers.OCI.Labels, labels)

	if c.GlobalIsSet("oci-worker-snapshotter") {
		cfg.Workers.OCI.Snapshotter = c.GlobalString("oci-worker-snapshotter")
	}

	if c.GlobalIsSet("rootless") || c.GlobalBool("rootless") {
		cfg.Workers.OCI.Rootless = c.GlobalBool("rootless")
	}
	if c.GlobalIsSet("oci-worker-rootless") {
		if !userns.RunningInUserNS() || os.Geteuid() > 0 {
			return errors.New("rootless mode requires to be executed as the mapped root in a user namespace; you may use RootlessKit for setting up the namespace")
		}
		cfg.Workers.OCI.Rootless = c.GlobalBool("oci-worker-rootless")
	}
	if c.GlobalIsSet("oci-worker-no-process-sandbox") {
		cfg.Workers.OCI.NoProcessSandbox = c.GlobalBool("oci-worker-no-process-sandbox")
	}

	if platforms := c.GlobalStringSlice("oci-worker-platform"); len(platforms) != 0 {
		cfg.Workers.OCI.Platforms = platforms
	}

	if c.GlobalIsSet("oci-worker-gc") {
		v := c.GlobalBool("oci-worker-gc")
		cfg.Workers.OCI.GC = &v
	}

	if c.GlobalIsSet("oci-worker-gc-keepstorage") {
		gc, err := stringToGCConfig(c.GlobalString("oci-worker-gc-keepstorage"))
		if err != nil {
			return err
		}
		cfg.Workers.OCI.GCReservedSpace = gc.GCReservedSpace
		cfg.Workers.OCI.GCMaxUsedSpace = gc.GCMaxUsedSpace
		cfg.Workers.OCI.GCMinFreeSpace = gc.GCMinFreeSpace
	}

	if c.GlobalIsSet("oci-worker-net") {
		cfg.Workers.OCI.NetworkConfig.Mode = c.GlobalString("oci-worker-net")
	}
	if c.GlobalIsSet("oci-cni-config-path") {
		cfg.Workers.OCI.NetworkConfig.CNIConfigPath = c.GlobalString("oci-cni-config-path")
	}
	if c.GlobalIsSet("oci-cni-binary-dir") {
		cfg.Workers.OCI.NetworkConfig.CNIBinaryPath = c.GlobalString("oci-cni-binary-dir")
	}
	if c.GlobalIsSet("oci-cni-pool-size") {
		cfg.Workers.OCI.NetworkConfig.CNIPoolSize = c.GlobalInt("oci-cni-pool-size")
	}
	if c.GlobalIsSet("oci-worker-binary") {
		cfg.Workers.OCI.Binary = c.GlobalString("oci-worker-binary")
	}
	if c.GlobalIsSet("oci-worker-proxy-snapshotter-path") {
		cfg.Workers.OCI.ProxySnapshotterPath = c.GlobalString("oci-worker-proxy-snapshotter-path")
	}
	if c.GlobalIsSet("oci-worker-apparmor-profile") {
		cfg.Workers.OCI.ApparmorProfile = c.GlobalString("oci-worker-apparmor-profile")
	}
	if c.GlobalIsSet("oci-worker-selinux") {
		cfg.Workers.OCI.SELinux = c.GlobalBool("oci-worker-selinux")
	}
	if c.GlobalIsSet("oci-max-parallelism") {
		maxParallelismStr := c.GlobalString("oci-max-parallelism")
		var maxParallelism int
		if maxParallelismStr == "num-cpu" {
			maxParallelism = runtime.NumCPU()
		} else {
			maxParallelism, err = strconv.Atoi(maxParallelismStr)
			if err != nil {
				return fmt.Errorf("failed to parse oci-max-parallelism, should be positive integer, 0 for unlimited, or 'num-cpu' for setting to the number of CPUs: %w", err)
			}
		}
		cfg.Workers.OCI.MaxParallelism = maxParallelism
	}

	return nil
}

// Convert a string containing either a group name or a stringified gid into a numeric id)
func grouptoGID(group string) (int, error) {
	if group == "" {
		return os.Getgid(), nil
	}

	var (
		err error
		id  int
	)

	// Try and parse as a number, if the error is ErrSyntax
	// (i.e. its not a number) then we carry on and try it as a
	// name.
	if id, err = strconv.Atoi(group); err == nil {
		return id, nil
	} else if err.(*strconv.NumError).Err != strconv.ErrSyntax {
		return 0, err
	}

	ginfo, err := user.LookupGroup(group)
	if err != nil {
		return 0, err
	}
	group = ginfo.Gid

	if id, err = strconv.Atoi(group); err != nil {
		return 0, err
	}

	return id, nil
}

func getListener(addr string, uid, gid int, tlsConfig *tls.Config) (net.Listener, error) {
	addrSlice := strings.SplitN(addr, "://", 2)
	if len(addrSlice) < 2 {
		return nil, fmt.Errorf("address %s does not contain proto, you meant unix://%s ?",
			addr, addr)
	}
	proto := addrSlice[0]
	listenAddr := addrSlice[1]
	switch proto {
	case "unix", "npipe":
		if tlsConfig != nil {
			logrus.Warnf("TLS is disabled for %s", addr)
		}
		return sys.GetLocalListener(listenAddr, uid, gid)
	case "fd":
		return listenFD(listenAddr, tlsConfig)
	case "tcp":
		l, err := net.Listen("tcp", listenAddr)
		if err != nil {
			return nil, err
		}

		if tlsConfig == nil {
			logrus.Warnf("TLS is not enabled for %s. enabling mutual TLS authentication is highly recommended", addr)
			return l, nil
		}
		return newTLSListener(l, tlsConfig), nil
	default:
		return nil, fmt.Errorf("addr %s not supported", addr)
	}
}

// newTLSListener terminates TLS and hands net/http connections it treats as
// plaintext. net/http only accepts prior-knowledge HTTP/2 on connections that
// are not a *tls.Conn, and the tls:// client driver speaks prior-knowledge
// HTTP/2, without ALPN up to v1.0.0-beta.21.
func newTLSListener(l net.Listener, config *tls.Config) net.Listener {
	return tlsTerminatingListener{tls.NewListener(l, config)}
}

type tlsTerminatingListener struct {
	net.Listener
}

func (l tlsTerminatingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &tlsTerminatedConn{Conn: conn, tls: conn.(*tls.Conn)}, nil
}

type tlsTerminatedConn struct {
	net.Conn
	tls       *tls.Conn
	handshake sync.Once
}

// Read logs a failed handshake, since net/http stops reporting handshake
// errors once it no longer sees a *tls.Conn.
func (c *tlsTerminatedConn) Read(b []byte) (int, error) {
	c.handshake.Do(func() {
		if err := c.tls.Handshake(); err != nil {
			logrus.Warnf("TLS handshake error from %s: %v", c.RemoteAddr(), err)
		}
	})
	return c.Conn.Read(b)
}

func serverCredentials(cfg bkconfig.TLSConfig) (*tls.Config, error) {
	certFile := cfg.Cert
	keyFile := cfg.Key
	caFile := cfg.CA
	if certFile == "" && keyFile == "" {
		return nil, nil
	}
	err := errors.New("you must specify key and cert file if one is specified")
	if certFile == "" {
		return nil, err
	}
	if keyFile == "" {
		return nil, err
	}
	certificate, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("could not load server key pair: %w", err)
	}
	tlsConf := &tls.Config{
		Certificates: []tls.Certificate{certificate},
		MinVersion:   tls.VersionTLS12,
		NextProtos:   []string{"h2", "http/1.1"},
	}
	if caFile != "" {
		certPool := x509.NewCertPool()
		ca, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("could not read ca certificate: %w", err)
		}
		// Append the client certificates from the CA
		if ok := certPool.AppendCertsFromPEM(ca); !ok {
			return nil, errors.New("failed to append ca cert")
		}
		tlsConf.ClientAuth = tls.RequireAndVerifyClientCert
		tlsConf.ClientCAs = certPool
	}
	return tlsConf, nil
}

func attrMap(sl []string) (map[string]string, error) {
	m := map[string]string{}
	for _, v := range sl {
		parts := strings.SplitN(v, "=", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("invalid value %s", v)
		}
		m[parts[0]] = parts[1]
	}
	return m, nil
}

// containerNetworkCIDR returns the range the engine's containers take, given
// the one it was started with, whether --network-cidr set it, and the subnets
// the engine is attached to. A container network that overlaps one of them
// cuts the engine off from it: the bridge takes over the subnet's addresses,
// such as the DNS server of an engine it runs inside on the same range, so the
// engine's lookups are answered by its own resolver, which forwards them to
// itself. So the default range moves to the first range of its size, in its
// private block, that overlaps none. A range set with --network-cidr is the
// user's, and is kept. Each overlap left in place is logged.
func containerNetworkCIDR(ctx context.Context, cidr string, set bool, attached []network.Subnet) string {
	_, want, err := net.ParseCIDR(cidr)
	if err != nil {
		// BridgeFromCIDR says what's wrong with it.
		return cidr
	}
	overlap, ok := network.Overlap(want, attached)
	if !ok {
		return cidr
	}
	if set {
		bklog.G(ctx).Warnf("network cidr %s, set with --network-cidr, overlaps %s on %s, a network this engine is attached to; keeping it", cidr, overlap.Addr, overlap.Interface)
		return cidr
	}
	free, ok := network.FreeCIDR(want, attached)
	if !ok {
		bklog.G(ctx).Warnf("network cidr %s overlaps %s on %s, a network this engine is attached to, and so does every other range of its size in its private block; keeping it", cidr, overlap.Addr, overlap.Interface)
		return cidr
	}
	bklog.G(ctx).Warnf("network cidr %s overlaps %s on %s, a network this engine is attached to; using %s", cidr, overlap.Addr, overlap.Interface, free)
	return free.String()
}

type networkConfig struct {
	NetName       string
	NetCIDR       string
	Bridge        net.IP
	CNIConfigPath string
	// FirewallPlugin is set when the CNI config keeps the firewall plugin.
	FirewallPlugin bool
}

func setupNetwork(ctx context.Context, netName, netCIDR string, cidrSet, dnsStrictOrder bool) (*networkConfig, error) {
	attached, err := network.AttachedSubnets(netName + "0")
	if err != nil {
		bklog.G(ctx).Warnf("network cidr %s not checked against the networks this engine is attached to: %s", netCIDR, err)
	}
	netCIDR = containerNetworkCIDR(ctx, netCIDR, cidrSet, attached)

	bridge, err := network.BridgeFromCIDR(netCIDR)
	if err != nil {
		return nil, fmt.Errorf("bridge from cidr: %w", err)
	}

	if err := netinst.EnsureIptablesSymlinks(ctx); err != nil {
		return nil, fmt.Errorf("ensure iptables symlinks: %w", err)
	}

	// NB: this is needed for the Dagger shim worker at the moment for host alias
	// resolution
	err = netinst.InstallResolvconf(netName, bridge.String())
	if err != nil {
		return nil, fmt.Errorf("install resolv.conf: %w", err)
	}

	err = netinst.InstallDnsmasq(ctx, netName, dnsStrictOrder)
	if err != nil {
		return nil, fmt.Errorf("install dnsmasq: %w", err)
	}

	// Where firewalld manages the network, keep the CNI firewall plugin, which
	// registers containers with firewalld; elsewhere InstallSubnetRules
	// accepts their forwarded traffic.
	firewalld := netinst.FirewalldRunning(ctx)
	if firewalld {
		bklog.G(ctx).Info("using firewall: firewalld, through the CNI firewall plugin")
	} else {
		bklog.G(ctx).Info("using firewall: subnet forward rules")
	}

	cniConfigPath, err := netinst.InstallCNIConfig(ctx, netName, netCIDR, firewalld)
	if err != nil {
		return nil, fmt.Errorf("install cni: %w", err)
	}

	return &networkConfig{
		NetName:        netName,
		NetCIDR:        netCIDR,
		Bridge:         bridge,
		CNIConfigPath:  cniConfigPath,
		FirewallPlugin: firewalld,
	}, nil
}

// apiHandler serves the engine's main listener: gRPC requests go to the
// control API, GET server.StatusPath to the engine's status, which needs no
// session, and every other request to a client's session.
func apiHandler(grpcServer, status, sessions http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("content-type"), "application/grpc") &&
			// A client's streams are calls of its session, as its queries are.
			!strings.HasPrefix(r.URL.Path, engine.StreamPathPrefix) {
			// The docs on grpcServer.ServeHTTP warn that some features are missing vs. serving fully "native" gRPC,
			// but in practice it seems to work fine for us and only be relevant for some advanced features we don't use.
			grpcServer.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == server.StatusPath {
			status.ServeHTTP(w, r)
			return
		}
		sessions.ServeHTTP(w, r)
	})
}
