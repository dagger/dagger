package engineutil

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/containerd/containerd/v2/core/mount"
	ctdoci "github.com/containerd/containerd/v2/pkg/oci"
	runc "github.com/containerd/go-runc"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/client/pathutil"
	"github.com/dagger/dagger/engine/ebpf/nettracer"
	"github.com/dagger/dagger/engine/ebpf/wcbpf"
	"github.com/dagger/dagger/engine/engineutil/resources"
	"github.com/dagger/dagger/engine/slog"
	overlay "github.com/dagger/dagger/engine/snapshots/fsdiff"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/internal/buildkit/executor"
	"github.com/dagger/dagger/internal/buildkit/executor/oci"
	"github.com/dagger/dagger/internal/buildkit/solver/pb"
	"github.com/dagger/dagger/internal/buildkit/util/bklog"
	bknetwork "github.com/dagger/dagger/internal/buildkit/util/network"
	"github.com/dagger/dagger/util/cleanups"
	"github.com/dagger/dagger/util/fsxutil"
	"github.com/google/uuid"
	"github.com/moby/sys/user"
	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/sirupsen/logrus"
	"github.com/sourcegraph/conc/pool"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/distconsts"
	"github.com/dagger/dagger/engine/engineutil/cacerts"
	"github.com/dagger/dagger/engine/engineutil/containerfs"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/dagger/dagger/network"
	telemetry "github.com/dagger/otel-go"
)

const (
	DaggerSessionIDEnv       = "_DAGGER_SESSION_ID"
	DaggerCallDigestEnv      = "_DAGGER_CALL_DIGEST"
	DaggerEngineVersionEnv   = "_DAGGER_ENGINE_VERSION"
	DaggerRedirectStdinEnv   = "_DAGGER_REDIRECT_STDIN"
	DaggerRedirectStdoutEnv  = "_DAGGER_REDIRECT_STDOUT"
	DaggerRedirectStderrEnv  = "_DAGGER_REDIRECT_STDERR"
	DaggerHostnameAliasesEnv = "_DAGGER_HOSTNAME_ALIASES"
	DaggerNoInitEnv          = "_DAGGER_NOINIT"

	DaggerSessionPortEnv  = "DAGGER_SESSION_PORT"
	DaggerSessionTokenEnv = "DAGGER_SESSION_TOKEN"
	DaggerEngineNumCPUEnv = "DAGGER_ENGINE_NUM_CPU"
	DaggerEngineEnv       = "DAGGER_ENGINE"

	DaggerQemuEmulatorMountPoint = "/dev/.dagger_qemu_emulator"

	// DaggerCLIDir holds the engine's dagger CLI in containers with nesting
	// enabled, and is appended to their PATH. It lives under /dev because
	// every container gets a fresh /dev, so nothing is created in the
	// container's own filesystem.
	DaggerCLIDir = "/dev/.dagger"

	cgroupSampleInterval     = 5 * time.Second
	finalCgroupSampleTimeout = 5 * time.Second

	defaultHostname = "dagger"
)

var removeEnvs = map[string]struct{}{
	// envs that are used to scope cache but not needed at runtime
	DaggerCallDigestEnv:      {},
	DaggerEngineVersionEnv:   {},
	DaggerRedirectStdinEnv:   {},
	DaggerRedirectStdoutEnv:  {},
	DaggerRedirectStderrEnv:  {},
	DaggerHostnameAliasesEnv: {},
	DaggerNoInitEnv:          {},
}

type execState struct {
	id        string
	procInfo  *executor.ProcessInfo
	rootMount executor.Mount
	mounts    []executor.Mount
	// slot is released when the command first queries the Dagger API.
	slot *ExecSlot

	cleanups             *cleanups.Cleanups
	mountResources       enginetel.ExecMountResources
	resourceCgroupPath   string
	stopResourceSampler  func()
	closeWorkloadNetwork func() error

	spec             *specs.Spec
	networkNamespace bknetwork.Namespace
	rootfsPath       string
	nonRootMounts    []mount.Mount
	uid              uint32
	gid              uint32
	sgids            []uint32
	resolvConfPath   string
	hostsFilePath    string
	exitCodePath     string
	metaMountDirPath string
	origEnvMap       map[string]string
	// profSecretFilePaths is the resolved, stat-filtered secret file path list
	// stashed by setupSecretScrubbing, so the profile-argv scrubber at the emit
	// site reuses the exact same secret set as the stdout/stderr scrubbers.
	profSecretFilePaths []string
	// stdoutRedirected/stderrRedirected are set by setupStdio when the stream
	// is redirected to a file in the container, in which case setupOTel leaves
	// it out of the exec's logs.
	stdoutRedirected bool
	stderrRedirected bool

	startedOnce *sync.Once
	startedCh   chan<- struct{}

	causeCtx                 trace.SpanContext
	execMD                   *ExecutionMetadata
	sessionID                string
	callerClientID           string
	nestedClientMetadata     *engine.ClientMetadata
	nestedClientModule       dagql.AnyObjectResult
	nestedClientFunctionCall dagql.Typed

	// profExecOpID is the wcprof exec.run op of this run (0 when not
	// profiling): the op nested clients of this exec are linked to.
	profExecOpID uint64
	// profUsageWanted is set when the exec is profiled (wcprof or OTel), so
	// its cgroups' usage is read at cleanup (recordExecUsage); profUsage
	// holds the readings for the exec.run span.
	profUsageWanted bool
	profUsageMu     sync.Mutex
	profUsage       map[string]wcprof.Usage
	// memoryEvents is the exec's memory.events once its container ended. It
	// is nil when the container never ran or the file couldn't be read.
	memoryEvents *resources.MemoryEvents
	// profEBPF is the exec as the eBPF programs a recording asked for
	// measure it (engine/ebpf/wcbpf), from before its first mount helper to
	// its cgroups' final reading; nil when none measures it.
	profEBPF *wcbpf.Exec
	// otelExecRunSpanCtx is this run's exec.run span (invalid when the OTel
	// source isn't recording): the causal parent (wcprof.parent) of the spans
	// its container and nested clients start directly under
	// otelPropagatedSpanCtx, the span the container gets as traceparent, as
	// profExecOpID is natively.
	otelExecRunSpanCtx    trace.SpanContext
	otelPropagatedSpanCtx trace.SpanContext

	// sessionHelperStatus carries /.init's report that a nested client's
	// session helper failed, and failSessionHelper fails the waits for its
	// attachables with it (both nil unless /.init starts a helper).
	sessionHelperStatus *sessionHelperStatus
	failSessionHelper   func(error)

	doneErr error
	done    chan struct{}
}

func newExecState(
	id string,
	procInfo *executor.ProcessInfo,
	rootMount executor.Mount,
	mounts []executor.Mount,
	startedCh chan<- struct{},
	causeCtx trace.SpanContext,
	execMD *ExecutionMetadata,
	sessionID string,
	callerClientID string,
	nestedClientMetadata *engine.ClientMetadata,
	nestedClientModule dagql.AnyObjectResult,
	nestedClientFunctionCall dagql.Typed,
) *execState {
	execMDCopy := &ExecutionMetadata{}
	if execMD != nil {
		cp := *execMD
		execMDCopy = &cp
	}
	return &execState{
		id:                       id,
		procInfo:                 procInfo,
		rootMount:                rootMount,
		mounts:                   mounts,
		cleanups:                 &cleanups.Cleanups{},
		startedOnce:              &sync.Once{},
		startedCh:                startedCh,
		causeCtx:                 causeCtx,
		execMD:                   execMDCopy,
		sessionID:                sessionID,
		callerClientID:           callerClientID,
		nestedClientMetadata:     nestedClientMetadata,
		nestedClientModule:       nestedClientModule,
		nestedClientFunctionCall: nestedClientFunctionCall,
		done:                     make(chan struct{}),
	}
}

type executorSetupFunc func(context.Context, *execState) error

// startingContainerLog is the logger for an exec's "starting container" and
// "container done" lines. Its fields are set at once, and args formatted
// once for both lines, as the text formatter would.
func startingContainerLog(ctx context.Context, state *execState) *logrus.Entry {
	cacheMounts := 0
	if state.execMD != nil {
		cacheMounts = state.execMD.CacheMounts
	}
	fields := logrus.Fields{
		"id":           state.id,
		"args":         fmt.Sprint(state.spec.Process.Args),
		"cache_mounts": cacheMounts,
	}
	if state.execMD != nil {
		if state.execMD.CallDigest != "" {
			fields["call_id"] = state.execMD.CallDigest
		}
	}
	if state.callerClientID != "" {
		fields["caller_client_id"] = state.callerClientID
	}
	if state.nestedClientMetadata != nil && state.nestedClientMetadata.ClientID != "" {
		fields["nested_client_id"] = state.nestedClientMetadata.ClientID
	}
	return bklog.G(ctx).WithFields(fields)
}

//nolint:gocyclo
func (c *Client) setupNetwork(ctx context.Context, state *execState) error {
	provider, ok := c.NetworkProviders[state.procInfo.Meta.NetMode]
	if !ok {
		return fmt.Errorf("unknown network mode %s", state.procInfo.Meta.NetMode)
	}

	networkHostname := state.procInfo.Meta.Hostname
	switch {
	case networkHostname != "":
	case state.procInfo.Meta.SecurityMode == pb.SecurityMode_INSECURE:
		networkHostname = uuid.NewString()
		state.procInfo.Meta.Hostname = networkHostname
	default:
		state.procInfo.Meta.Hostname = defaultHostname
	}

	networkNamespace, err := provider.New(ctx, networkHostname)
	if err != nil {
		return fmt.Errorf("create network namespace: %w", err)
	}
	state.cleanups.Add("close network namespace", networkNamespace.Close)
	state.networkNamespace = networkNamespace

	state.resolvConfPath, err = oci.GetResolvConf(ctx, c.ExecutorRoot, c.IdentityMapping, c.DNSConfig, state.procInfo.Meta.NetMode)
	if err != nil {
		return fmt.Errorf("get base resolv.conf: %w", err)
	}

	var cleanupBaseHosts func()
	state.hostsFilePath, cleanupBaseHosts, err = oci.GetHostsFile(
		ctx, c.ExecutorRoot, state.procInfo.Meta.ExtraHosts, c.IdentityMapping, state.procInfo.Meta.Hostname)
	if err != nil {
		return fmt.Errorf("get base hosts file: %w", err)
	}
	if cleanupBaseHosts != nil {
		state.cleanups.Add("cleanup base hosts file", cleanups.Infallible(cleanupBaseHosts))
	}

	if state.sessionID == "" {
		return nil
	}

	extraSearchDomains := []string{}
	if state.execMD != nil {
		extraSearchDomains = append(extraSearchDomains, state.execMD.ExtraSearchDomains...)
	}
	extraSearchDomains = append(extraSearchDomains, network.SessionDomain(state.sessionID))

	baseResolvFile, err := os.Open(state.resolvConfPath)
	if err != nil {
		return fmt.Errorf("open base resolv.conf: %w", err)
	}
	defer baseResolvFile.Close()

	baseResolvStat, err := baseResolvFile.Stat()
	if err != nil {
		return fmt.Errorf("stat base resolv.conf: %w", err)
	}

	ctrResolvFile, err := os.CreateTemp("", "resolv.conf")
	if err != nil {
		return fmt.Errorf("create container resolv.conf tmp file: %w", err)
	}
	defer ctrResolvFile.Close()
	state.resolvConfPath = ctrResolvFile.Name()
	state.cleanups.Add("remove resolv.conf", func() error {
		return os.RemoveAll(state.resolvConfPath)
	})

	if err := ctrResolvFile.Chmod(baseResolvStat.Mode().Perm()); err != nil {
		return fmt.Errorf("chmod resolv.conf: %w", err)
	}

	scanner := bufio.NewScanner(baseResolvFile)
	var replaced bool
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "search") {
			if _, err := fmt.Fprintln(ctrResolvFile, line); err != nil {
				return fmt.Errorf("write resolv.conf: %w", err)
			}
			continue
		}

		domains := strings.Fields(line)[1:]
		domains = append(domains, extraSearchDomains...)
		if _, err := fmt.Fprintln(ctrResolvFile, "search", strings.Join(domains, " ")); err != nil {
			return fmt.Errorf("write resolv.conf: %w", err)
		}
		replaced = true
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read resolv.conf: %w", err)
	}
	if !replaced {
		if _, err := fmt.Fprintln(ctrResolvFile, "search", strings.Join(extraSearchDomains, " ")); err != nil {
			return fmt.Errorf("write resolv.conf: %w", err)
		}
	}

	if len(state.execMD.HostAliases) == 0 && len(state.execMD.ServiceAliases) == 0 {
		return nil
	}

	baseHostsFile, err := os.Open(state.hostsFilePath)
	if err != nil {
		return fmt.Errorf("open base hosts file: %w", err)
	}
	defer baseHostsFile.Close()

	baseHostsStat, err := baseHostsFile.Stat()
	if err != nil {
		return fmt.Errorf("stat base hosts file: %w", err)
	}

	ctrHostsFile, err := os.CreateTemp("", "hosts")
	if err != nil {
		return fmt.Errorf("create container hosts tmp file: %w", err)
	}
	defer ctrHostsFile.Close()
	state.hostsFilePath = ctrHostsFile.Name()
	state.cleanups.Add("remove hosts file", func() error {
		return os.RemoveAll(state.hostsFilePath)
	})

	if err := ctrHostsFile.Chmod(baseHostsStat.Mode().Perm()); err != nil {
		return fmt.Errorf("chmod hosts file: %w", err)
	}

	if _, err := io.Copy(ctrHostsFile, baseHostsFile); err != nil {
		return fmt.Errorf("copy base hosts file: %w", err)
	}

	for _, hosts := range []map[string][]string{state.execMD.HostAliases, state.execMD.ServiceAliases} {
		for target, aliases := range hosts {
			var ips []net.IP
			var errs error
			candidates := []string{target}
			if !strings.HasSuffix(target, network.DomainSuffix) {
				for _, domain := range extraSearchDomains {
					candidates = append(candidates, target+"."+domain)
				}
			}

			for _, qualified := range candidates {
				var err error
				ips, err = net.LookupIP(qualified)
				if err == nil {
					errs = nil // ignore prior failures
					break
				}

				errs = errors.Join(errs, err)
			}
			if errs != nil {
				if !state.execMD.SkipUnresolvableHostAliases {
					return fmt.Errorf("lookup %s for hosts file: %w", target, errs)
				}
				bklog.G(ctx).WithError(errs).Warnf("skipping unresolvable host aliases %v for %s", aliases, target)
				if state.procInfo.Stderr != nil {
					fmt.Fprintf(state.procInfo.Stderr, "warning: could not resolve bound service %s; skipping its host aliases\r\n", strings.Join(aliases, ", "))
				}
				continue
			}

			for _, ip := range ips {
				for _, alias := range aliases {
					if _, err := fmt.Fprintf(ctrHostsFile, "\n%s\t%s\n", ip, alias); err != nil {
						return fmt.Errorf("write hosts file: %w", err)
					}
				}
			}
		}
	}

	return nil
}

type hostBindMount struct {
	srcPath string
}

var _ executor.Mountable = (*hostBindMount)(nil)

func (m hostBindMount) Mount(_ context.Context, readonly bool) (executor.MountableRef, error) {
	if !readonly {
		return nil, errors.New("host bind mounts must be readonly")
	}
	return hostBindMountRef(m), nil
}

type hostBindMountRef hostBindMount

var _ executor.MountableRef = (*hostBindMountRef)(nil)

func (m hostBindMountRef) Mount() ([]mount.Mount, func() error, error) {
	return []mount.Mount{{
		Type:    "bind",
		Source:  m.srcPath,
		Options: []string{"ro", "rbind"},
	}}, func() error { return nil }, nil
}

// initPath is where the injected init is mounted in the container.
const initPath = "/.init"

func (c *Client) injectInit(_ context.Context, state *execState) error {
	if state.execMD != nil && state.execMD.NoInit {
		return nil
	}

	state.mounts = append(state.mounts, executor.Mount{
		Src:      hostBindMount{srcPath: distconsts.DaggerInitPath},
		Dest:     initPath,
		Readonly: true,
	})
	state.procInfo.Meta.Args = append([]string{initPath}, state.procInfo.Meta.Args...)

	// nested clients' /.init starts the session attachables helper
	if state.nestedClientMetadata != nil && state.nestedClientMetadata.ClientID != "" {
		state.mounts = append(state.mounts, executor.Mount{
			Src:      hostBindMount{srcPath: distconsts.DaggerInitSessionPath},
			Dest:     distconsts.InitSessionContainerPath,
			Readonly: true,
		})
	}

	return nil
}

// injectDaggerCLI mounts the engine's own dagger CLI read-only into containers
// that can connect back to Dagger, and appends its directory to PATH. The CLI
// is built for the engine's architecture; the bundled QEMU runs host binaries
// directly, so it also works in emulated containers.
func (c *Client) injectDaggerCLI(_ context.Context, state *execState) error {
	if !state.hasDaggerCLI() {
		return nil
	}

	state.mounts = append(state.mounts, executor.Mount{
		Src:      hostBindMount{srcPath: distconsts.DaggerCLIPath},
		Dest:     path.Join(DaggerCLIDir, "dagger"),
		Readonly: true,
	})

	state.procInfo.Meta.Env = appendDaggerCLIToPath(state.procInfo.Meta.Env)

	return nil
}

// hasDaggerCLI reports whether the container gets the dagger CLI, i.e. whether
// it can connect back to Dagger, as a nested client or as a new session.
func (state *execState) hasDaggerCLI() bool {
	if state.nestedClientMetadata != nil && state.nestedClientMetadata.ClientID != "" {
		return true
	}
	return state.execMD != nil && state.execMD.DaggerInDaggerNewSession
}

// appendDaggerCLIToPath returns a copy of env with DaggerCLIDir appended to
// PATH, if PATH is set.
func appendDaggerCLIToPath(env []string) []string {
	env = slices.Clone(env)
	for i, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k != "PATH" {
			continue
		}
		if v == "" {
			v = DaggerCLIDir
		} else {
			v += ":" + DaggerCLIDir
		}
		env[i] = k + "=" + v
	}
	return env
}

func (c *Client) generateBaseSpec(ctx context.Context, state *execState) error {
	var extraOpts []ctdoci.SpecOpts
	// Reverse cleanup order: delete the container, release its mounts, take
	// the final parent sample, then release the retained helper counters.
	state.cleanups.Add("release exec mount accounting", func() error {
		return releaseExecCgroup(ctx, state.mountResources, state.resourceCgroupPath, hostCgroupOps)
	})
	state.cleanups.Add("release workload network accounting", func() error {
		if state.closeWorkloadNetwork != nil {
			return state.closeWorkloadNetwork()
		}
		return nil
	})
	state.cleanups.Add("finish exec mount resource sample", func() error {
		// After the final parent sample, with the helpers' cgroup not yet
		// removed: the resource cgroup's total, the workload and its mount
		// helpers, and the helpers' own share; and what the eBPF programs
		// measured of them.
		defer recordExecUsage(ctx, state, wcprof.UsageScopeMountHelpers)
		defer recordExecUsage(ctx, state, wcprof.UsageScopeExecCgroup)
		defer state.profEBPF.Finish(ctx, state.profExecOpID)
		if state.stopResourceSampler != nil {
			state.stopResourceSampler()
			return nil
		}
		return sampleFailedExecMountResources(ctx, state)
	})
	if state.procInfo.Meta.ReadonlyRootFS {
		extraOpts = append(extraOpts, ctdoci.WithRootFSReadonly())
	}

	baseSpec, ociSpecCleanup, err := oci.GenerateSpec(
		ctx,
		state.procInfo.Meta,
		withRuntimeBoundMountsOwn(state.mounts),
		state.id,
		state.resolvConfPath,
		state.hostsFilePath,
		state.networkNamespace,
		c.DefaultCgroupParent,
		c.ProcessMode,
		c.IdentityMapping,
		c.ApparmorProfile,
		c.SELinux,
		"",
		func(ctx context.Context, spec *specs.Spec) context.Context {
			state.resourceCgroupPath = spec.Linux.CgroupsPath
			if state.profExecOpID != 0 {
				if dir := execUsageCgroup(state.resourceCgroupPath, wcprof.UsageScopeExecCgroup); dir != "" {
					injectedInit := state.execMD == nil || !state.execMD.NoInit
					state.profEBPF = wcbpf.WatchExec(dir, injectedInit)
				}
			}
			state.mountResources = enginetel.NewExecMountResources(spec.Linux.CgroupsPath)
			if state.mountResources != nil {
				return enginetel.WithExecMountResources(ctx, state.mountResources)
			}
			return ctx
		},
		extraOpts...,
	)
	if err != nil {
		return err
	}
	state.cleanups.Add("base OCI spec cleanup", cleanups.Infallible(ociSpecCleanup))

	state.spec = baseSpec
	oomScoreAdj := c.OOMScoreAdj
	state.spec.Process.OOMScoreAdj = &oomScoreAdj
	// Systemd uses a scope identifier, not a filesystem path. Preserve it.
	if filepath.IsAbs(state.resourceCgroupPath) && !strings.Contains(state.resourceCgroupPath, ":") {
		state.spec.Linux.CgroupsPath = filepath.Join(state.resourceCgroupPath, "container")
	}
	return nil
}

func (c *Client) filterEnvs(_ context.Context, state *execState) error {
	state.origEnvMap = make(map[string]string)
	filteredEnvs := make([]string, 0, len(state.spec.Process.Env))
	for _, env := range state.spec.Process.Env {
		k, v, ok := strings.Cut(env, "=")
		if !ok {
			continue
		}
		if _, ok := removeEnvs[k]; !ok {
			state.origEnvMap[k] = v
			filteredEnvs = append(filteredEnvs, env)
		}
	}
	state.spec.Process.Env = filteredEnvs

	return nil
}

type rootfsUnmountOps struct {
	unmount          func(target string, flags int) error
	unmountRecursive func(target string, flags int) error
	// unmountSyscall is the raw syscall: unlike unmount, it reports EINVAL.
	unmountSyscall func(target string, flags int) error
}

var systemRootfsUnmountOps = rootfsUnmountOps{
	unmount:          mount.Unmount,
	unmountRecursive: mount.UnmountRecursive,
	unmountSyscall:   unix.Unmount,
}

// removeMountTempDir removes a temporary directory that served as a mount
// target. It deliberately does not recurse: the directory is only empty when
// the earlier unmount cleanup succeeded, so a plain os.Remove is enough. If
// the unmount failed (e.g. EBUSY because a process still uses the mount), a
// recursive remove would walk into the still-live mount and delete its
// contents; os.Remove fails with EBUSY on the live mount point instead and
// leaves them untouched.
func removeMountTempDir(path string) error {
	return os.Remove(path)
}

// unmountFromRootfs undoes a mount the executor made into a container rootfs.
// A recursive bind is first detached with MNT_DETACH, which takes its whole
// subtree in one syscall, as moby's mount.RecursiveUnmount does.
// UnmountRecursive is only the fallback: it parses the entire mount table,
// which is large when many containers are running, and every read of the
// table holds the kernel's mount lock.
func unmountFromRootfs(ops rootfsUnmountOps, dstPath string, recursive bool) error {
	if !recursive {
		return ops.unmount(dstPath, 0)
	}
	if err := ops.unmountSyscall(dstPath, unix.MNT_DETACH); err == nil {
		return nil
	}
	return ops.unmountRecursive(dstPath, 0)
}

// unmountRootfs unmounts an exec's rootfs once the exec is done, detaching it
// instead if it is still busy after containerd's EBUSY retries (#14744). The
// exec's processes only ever see a clone of this mount, so whatever holds it
// is outside the exec and won't be waited out; failing the exec over it would
// also leak the mount for the engine's lifetime. A detached mount is gone from
// the engine's namespace at once, and the kernel frees it when the holder lets
// go.
func unmountRootfs(ctx context.Context, ops rootfsUnmountOps, execID, rootfsPath string) error {
	err := ops.unmount(rootfsPath, 0)
	if !errors.Is(err, unix.EBUSY) {
		return err
	}
	if detachErr := ops.unmountSyscall(rootfsPath, unix.MNT_DETACH); detachErr != nil {
		return errors.Join(err, detachErr)
	}
	bklog.G(ctx).WithError(err).
		WithField("id", execID).
		WithField("rootfs", rootfsPath).
		Warn("rootfs still busy after unmount retries, detached it")
	return nil
}

//nolint:gocyclo
func (c *Client) setupRootfs(ctx context.Context, state *execState) error {
	var err error
	state.rootfsPath, err = os.MkdirTemp("", "rootfs")
	if err != nil {
		return fmt.Errorf("create rootfs temp dir: %w", err)
	}
	state.cleanups.Add("remove rootfs temp dir", func() error {
		return removeMountTempDir(state.rootfsPath)
	})
	state.spec.Root.Path = state.rootfsPath
	if state.rootMount.Selector != "" {
		state.spec.Root.Path, err = fsxutil.RootPath(state.rootfsPath, state.rootMount.Selector)
		if err != nil {
			return fmt.Errorf("root mount %s points to invalid root path: %w", state.rootMount.Selector, err)
		}
	}

	rootMountable, err := state.rootMount.Src.Mount(ctx, false)
	if err != nil {
		return fmt.Errorf("get rootfs mountable: %w", err)
	}
	rootMnts, releaseRootMount, err := rootMountable.Mount()
	if err != nil {
		return fmt.Errorf("get rootfs mount: %w", err)
	}
	if releaseRootMount != nil {
		state.cleanups.Add("release rootfs mount", releaseRootMount)
	}
	if err := mount.All(rootMnts, state.rootfsPath); err != nil {
		return fmt.Errorf("mount rootfs: %w", err)
	}

	overlayIncompatDirs := overlay.VolatileIncompatDirs(rootMnts)

	state.cleanups.Add("unmount rootfs", func() error {
		if err := unmountRootfs(ctx, systemRootfsUnmountOps, state.id, state.rootfsPath); err != nil {
			return err
		}
		for _, dir := range overlayIncompatDirs {
			if err := os.RemoveAll(dir); err != nil {
				return err
			}
		}
		return nil
	})

	var filteredMounts []specs.Mount
	var metaMount *specs.Mount
	for _, mnt := range state.spec.Mounts {
		switch {
		case mnt.Destination == MetaMountDestPath:
			metaMount = &mnt

		case runtimeBoundMount(mnt.Destination):
			// Keep specific sub-mounts of /dev in the OCI spec so that runc processes
			// them after the /dev tmpfs mount.
			filteredMounts = append(filteredMounts, mnt)

		case containerfs.IsSpecialMountType(mnt.Type):
			// only keep special namespaced mounts like /proc, /sys, /dev, etc. in the actual spec
			filteredMounts = append(filteredMounts, mnt)

		default:
			// bind, overlay, etc. mounts will be done to the rootfs now rather than by runc.
			// This is to support read/write ops on them from the executor, such as filesync
			// for nested execs, stdout/err redirection, CA configuration, etc.
			state.nonRootMounts = append(state.nonRootMounts, mount.Mount{
				Type:    mnt.Type,
				Source:  mnt.Source,
				Target:  mnt.Destination,
				Options: mnt.Options,
			})
		}
	}
	state.spec.Mounts = filteredMounts

	if metaMount != nil {
		switch metaMount.Type {
		case "bind", "rbind":
			state.metaMountDirPath = metaMount.Source
		default:
			mntPath, err := os.MkdirTemp("", "meta-mount")
			if err != nil {
				return fmt.Errorf("create meta mount temp dir: %w", err)
			}
			state.cleanups.Add("remove meta mount temp dir", func() error {
				return removeMountTempDir(mntPath)
			})
			mnts := []mount.Mount{{
				Type:    metaMount.Type,
				Source:  metaMount.Source,
				Options: metaMount.Options,
			}}
			if err := mount.All(mnts, mntPath); err != nil {
				return fmt.Errorf("mount meta mount: %w", err)
			}
			state.cleanups.Add("unmount meta mount", func() error {
				return mount.UnmountMounts(mnts, mntPath, 0)
			})
			state.metaMountDirPath = mntPath
		}
	}

	functionErrorFile, err := setupFunctionErrorFile(state)
	if err != nil {
		return err
	}
	stubbed := state.mounts
	if functionErrorFile {
		// The function error file's mount is the engine's own, so its stub
		// must not be left in the process's filesystem.
		stubbed = append(slices.Clone(stubbed), executor.Mount{Dest: FunctionErrorMountPath})
	}

	state.cleanups.Add("cleanup rootfs stubs", cleanups.Infallible(executor.MountStubsCleaner(
		ctx,
		state.rootfsPath,
		stubbed,
		state.procInfo.Meta.RemoveMountStubsRecursive,
	)))

	for _, mnt := range state.nonRootMounts {
		mnt, recursiveReadOnly := consumeRecursiveReadOnlyOption(mnt)
		dstPath, err := fsxutil.RootPath(state.spec.Root.Path, mnt.Target)
		if err != nil {
			return fmt.Errorf("mount %s points to invalid target: %w", mnt.Target, err)
		}

		if _, err := os.Stat(dstPath); err != nil {
			if !os.IsNotExist(err) {
				return fmt.Errorf("stat mount target %s: %w", dstPath, err)
			}

			// Need to check if the source is a directory or file so we can create the stub for the mount
			// with the correct type. Only bind mounts can be files (as far as we are concerned), so look
			// for that option and otherwise assume it is a directory (i.e. overlay).
			srcIsDir := true
			for _, opt := range mnt.Options {
				if opt == "bind" || opt == "rbind" {
					srcStat, err := os.Stat(mnt.Source)
					if err != nil {
						return fmt.Errorf("stat mount source %s: %w", mnt.Source, err)
					}
					srcIsDir = srcStat.IsDir()
					break
				}
			}

			if srcIsDir {
				if err := os.MkdirAll(dstPath, 0o755); err != nil {
					return fmt.Errorf("create mount target dir %s: %w", dstPath, err)
				}
			} else {
				if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
					return fmt.Errorf("create mount target parent dir %s: %w", dstPath, err)
				}
				if f, err := os.OpenFile(dstPath, os.O_CREATE, 0o755); err != nil {
					return fmt.Errorf("create mount target file %s: %w", dstPath, err)
				} else {
					f.Close()
				}
			}
		}

		if err := mnt.Mount(state.spec.Root.Path); err != nil {
			return fmt.Errorf("mount to rootfs %s: %w", mnt.Target, err)
		}
		overlayIncompatDir := overlay.VolatileIncompatDir(mnt)

		state.cleanups.Add("unmount from rootfs "+mnt.Target, func() error {
			if err := unmountFromRootfs(systemRootfsUnmountOps, dstPath, slices.Contains(mnt.Options, "rbind")); err != nil {
				return err
			}
			if overlayIncompatDir != "" {
				if err := os.RemoveAll(overlayIncompatDir); err != nil {
					return err
				}
			}
			return nil
		})

		if recursiveReadOnly {
			if err := unix.MountSetattr(unix.AT_FDCWD, dstPath, unix.AT_RECURSIVE, &unix.MountAttr{
				Attr_set: unix.MOUNT_ATTR_RDONLY,
			}); err != nil {
				return fmt.Errorf("make mount %s recursively read-only: %w", mnt.Target, err)
			}
		}
	}

	return nil
}

// setupFunctionErrorFile gives a module entrypoint's module process the file
// it writes its function's error to (FunctionErrorPathEnv): a directory of the
// exec's meta mount, bound into the container, so the engine reads the file
// from the exec's meta snapshot as it reads its stdout and exit code. Anyone
// may write there, as the process may run as any user.
func setupFunctionErrorFile(state *execState) (bool, error) {
	if state.execMD == nil || !state.execMD.FunctionErrorFile || state.metaMountDirPath == "" {
		return false, nil
	}
	dir := filepath.Join(state.metaMountDirPath, MetaMountFunctionErrorDir)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return false, fmt.Errorf("create function error dir: %w", err)
	}
	// MkdirAll is subject to the umask.
	if err := os.Chmod(dir, 0o777); err != nil {
		return false, fmt.Errorf("chmod function error dir: %w", err)
	}
	state.nonRootMounts = append(state.nonRootMounts, mount.Mount{
		Type:    "bind",
		Source:  dir,
		Target:  FunctionErrorMountPath,
		Options: []string{"rbind"},
	})
	state.spec.Process.Env = append(state.spec.Process.Env,
		FunctionErrorPathEnv+"="+path.Join(FunctionErrorMountPath, FunctionErrorFileName))
	return true, nil
}

// consumeRecursiveReadOnlyOption handles the OCI rro option for mounts Dagger
// materializes before runc. containerd's mount helper does not interpret rro,
// so leaving it in Options would pass it to mount(2) as filesystem data.
func consumeRecursiveReadOnlyOption(mnt mount.Mount) (mount.Mount, bool) {
	var recursiveReadOnly bool
	options := make([]string, 0, len(mnt.Options))
	for _, option := range mnt.Options {
		if option == "rro" {
			recursiveReadOnly = true
			continue
		}
		options = append(options, option)
	}
	if recursiveReadOnly {
		mnt.Options = options
	}
	return mnt, recursiveReadOnly
}

func (c *Client) setUserGroup(_ context.Context, state *execState) error {
	var err error
	state.uid, state.gid, state.sgids, err = oci.GetUser(state.rootfsPath, state.procInfo.Meta.User)
	if err != nil {
		return fmt.Errorf("get user: %w", err)
	}

	if state.spec.Process == nil {
		state.spec.Process = &specs.Process{}
	}
	state.spec.Process.User.UID = state.uid
	state.spec.Process.User.GID = state.gid
	state.spec.Process.User.AdditionalGids = state.sgids
	// ensure the primary GID is also included in the additional GID list
	if !slices.Contains(state.sgids, state.gid) {
		state.spec.Process.User.AdditionalGids = append([]uint32{state.gid}, state.sgids...)
	}

	return nil
}

func (c *Client) setExitCodePath(_ context.Context, state *execState) error {
	if state.metaMountDirPath != "" {
		state.exitCodePath = filepath.Join(state.metaMountDirPath, MetaMountExitCodePath)
	}
	return nil
}

func (c *Client) setupStdio(_ context.Context, state *execState) error {
	if state.procInfo.Meta.Tty {
		state.spec.Process.Terminal = true
		// no more stdio setup needed
		return nil
	}
	if state.metaMountDirPath == "" {
		return nil
	}

	combinedOutputPath := filepath.Join(state.metaMountDirPath, MetaMountCombinedOutputPath)
	combinedOutputFile, err := os.OpenFile(combinedOutputPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open combined output file: %w", err)
	}
	state.cleanups.Add("close container combined output file", combinedOutputFile.Close)

	var stdoutWriters []io.Writer
	if state.procInfo.Stdout != nil {
		stdoutWriters = append(stdoutWriters, state.procInfo.Stdout)
	}
	stdoutPath := filepath.Join(state.metaMountDirPath, MetaMountStdoutPath)
	stdoutFile, err := os.OpenFile(stdoutPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open stdout file: %w", err)
	}
	state.cleanups.Add("close container stdout file", stdoutFile.Close)
	stdoutWriters = append(stdoutWriters, stdoutFile)
	stdoutWriters = append(stdoutWriters, combinedOutputFile)

	var stderrWriters []io.Writer
	if state.procInfo.Stderr != nil {
		stderrWriters = append(stderrWriters, state.procInfo.Stderr)
	}
	stderrPath := filepath.Join(state.metaMountDirPath, MetaMountStderrPath)
	stderrFile, err := os.OpenFile(stderrPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open stderr file: %w", err)
	}
	state.cleanups.Add("close container stderr file", stderrFile.Close)
	stderrWriters = append(stderrWriters, stderrFile)
	stderrWriters = append(stderrWriters, combinedOutputFile)

	if state.execMD != nil && (state.execMD.RedirectStdinPath != "" || state.execMD.RedirectStdoutPath != "" || state.execMD.RedirectStderrPath != "") {
		ctrFS, err := containerfs.NewContainerFS(state.spec, nil)
		if err != nil {
			return err
		}

		ctrCwd := state.spec.Process.Cwd
		if ctrCwd == "" {
			ctrCwd = "/"
		}
		if !path.IsAbs(ctrCwd) {
			ctrCwd = filepath.Join("/", ctrCwd)
		}

		redirectStdinPath := state.execMD.RedirectStdinPath
		if redirectStdinPath != "" {
			if state.procInfo.Stdin != nil {
				return fmt.Errorf("cannot set redirect stdin path %q when stdin is already set", redirectStdinPath)
			}
			if !path.IsAbs(redirectStdinPath) {
				redirectStdinPath = filepath.Join(ctrCwd, redirectStdinPath)
			}
			redirectStdinFile, err := ctrFS.Open(redirectStdinPath)
			if err != nil {
				return fmt.Errorf("open redirect stdin file: %w", err)
			}
			state.cleanups.Add("close redirect stdin file", redirectStdinFile.Close)
			state.procInfo.Stdin = io.NopCloser(redirectStdinFile)
		}

		redirectStdoutPath := state.execMD.RedirectStdoutPath
		if redirectStdoutPath != "" {
			if !path.IsAbs(redirectStdoutPath) {
				redirectStdoutPath = filepath.Join(ctrCwd, redirectStdoutPath)
			}
			redirectStdoutFile, err := ctrFS.OpenFile(redirectStdoutPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if err != nil {
				return fmt.Errorf("open redirect stdout file: %w", err)
			}
			state.cleanups.Add("close redirect stdout file", redirectStdoutFile.Close)
			if err := redirectStdoutFile.Chown(int(state.spec.Process.User.UID), int(state.spec.Process.User.GID)); err != nil {
				return fmt.Errorf("chown redirect stdout file: %w", err)
			}
			stdoutWriters = append(stdoutWriters, redirectStdoutFile)
			state.stdoutRedirected = true
		}

		redirectStderrPath := state.execMD.RedirectStderrPath
		if redirectStderrPath != "" {
			if !path.IsAbs(redirectStderrPath) {
				redirectStderrPath = filepath.Join(ctrCwd, redirectStderrPath)
			}
			redirectStderrFile, err := ctrFS.OpenFile(redirectStderrPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if err != nil {
				return fmt.Errorf("open redirect stderr file: %w", err)
			}
			state.cleanups.Add("close redirect stderr file", redirectStderrFile.Close)
			if err := redirectStderrFile.Chown(int(state.spec.Process.User.UID), int(state.spec.Process.User.GID)); err != nil {
				return fmt.Errorf("chown redirect stderr file: %w", err)
			}
			stderrWriters = append(stderrWriters, redirectStderrFile)
			state.stderrRedirected = true
		}
	}

	state.procInfo.Stdout = nopCloser{io.MultiWriter(stdoutWriters...)}
	state.procInfo.Stderr = nopCloser{io.MultiWriter(stderrWriters...)}

	return nil
}

func (c *Client) setupOTel(ctx context.Context, state *execState) error {
	if state.procInfo.Meta.NetMode != pb.NetMode_UNSET {
		// align with setupNetwork; otherwise we hang waiting for a netNS worker
		return nil
	}

	if state.causeCtx.IsValid() {
		ctx = trace.ContextWithSpanContext(ctx, state.causeCtx)
	}

	var destSession string
	var destClientID string
	if state.sessionID != "" {
		destSession = state.sessionID

		// Send telemetry to the caller client, *not* the nested client (ClientID).
		//
		// If you set ClientID here, nested dagger CLI calls made against an engine running
		// as a service in Dagger will end up in a loop sending logs to themselves.
		destClientID = state.callerClientID
	}

	// A process with API access logs where its telemetry goes (see
	// ExecutionMetadata.UserFacingSpanCtx). That is the exec's own span except
	// for a module entrypoint's module process, whose output is the function
	// body's and so shows on the function call, as a runtime's does.
	stdioCtx := ctx
	if state.nestedClientMetadata != nil && state.execMD != nil && state.execMD.UserFacingSpanCtx.IsValid() {
		stdioCtx = trace.ContextWithSpanContext(ctx, state.execMD.UserFacingSpanCtx)
	}
	stdio := telemetry.SpanStdio(stdioCtx, InstrumentationLibrary)
	state.cleanups.Add("close logs", stdio.Close)
	// A stream redirected to a file is meant to go to that file, not to the
	// exec's logs, so leave it out of telemetry. setupStdio still captures it
	// for Container.stdout/stderr. Callers on API views before v1.0.0 opt back
	// into logging it with LogRedirectedOutput.
	logRedirected := state.execMD != nil && state.execMD.LogRedirectedOutput
	if !state.stdoutRedirected || logRedirected {
		state.procInfo.Stdout = nopCloser{io.MultiWriter(stdio.Stdout, state.procInfo.Stdout)}
	}
	if !state.stderrRedirected || logRedirected {
		state.procInfo.Stderr = nopCloser{io.MultiWriter(stdio.Stderr, state.procInfo.Stderr)}
	}

	listener, err := runInNetNS(ctx, state, func() (net.Listener, error) {
		return net.Listen("tcp", "127.0.0.1:0")
	})
	if err != nil {
		return fmt.Errorf("internal telemetry proxy listen: %w", err)
	}
	otelSrv := &http.Server{
		Handler: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if r.Header == nil {
				r.Header = http.Header{}
			}
			r.Header.Set("X-Dagger-Session-ID", destSession)
			r.Header.Set("X-Dagger-Client-ID", destClientID)
			// The traceparent is set below, before the container runs.
			setWcprofHostHeader(r.Header, dagql.OTelHostExec{ExecRun: state.otelExecRunSpanCtx, Propagated: state.otelPropagatedSpanCtx})
			c.TelemetryPubSub.ServeHTTP(rw, r)
		}),
		ReadHeaderTimeout: 5 * time.Second, // for gocritic
	}
	listenerPool := pool.New().WithErrors()
	listenerPool.Go(func() error {
		return otelSrv.Serve(listener)
	})
	state.cleanups.Add("wait for internal telemetry forwarder", func() error {
		if err := listenerPool.Wait(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	})
	state.cleanups.Add("shutdown internal telemetry forwarder", cleanups.Infallible(func() {
		shutdownCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		switch err := otelSrv.Shutdown(shutdownCtx); {
		case err == nil:
			return
		case errors.Is(err, context.DeadlineExceeded):
			slog.ErrorContext(ctx, "timeout waiting for internal telemetry forwarder to shutdown", err)
		default:
			slog.ErrorContext(ctx, "failed to shutdown internal telemetry forwarder", err)
		}
	}))

	// Configure our OpenTelemetry proxy. A lot.
	otelProto := "http/protobuf"
	otelEndpoint := "http://" + listener.Addr().String()
	// Signal-specific exporter selection enables auto-configuring SDKs; endpoint
	// vars alone are not enough. Preserve an explicit user setting, e.g. "none".
	if _, ok := state.origEnvMap[engine.OTelTracesExporterEnv]; !ok {
		state.spec.Process.Env = append(state.spec.Process.Env, engine.OTelTracesExporterEnv+"=otlp")
	}
	state.spec.Process.Env = append(state.spec.Process.Env,
		engine.OTelExporterProtocolEnv+"="+otelProto,
		engine.OTelExporterEndpointEnv+"="+otelEndpoint,
		engine.OTelTracesProtocolEnv+"="+otelProto,
		engine.OTelTracesEndpointEnv+"="+otelEndpoint+"/v1/traces",
		// Indicate that the /v1/trace endpoint accepts live telemetry.
		engine.OTelTracesLiveEnv+"=1",
		// Dagger sets up log+metric exporters too. Explicitly set them
		// so things can detect support for it.
		engine.OTelLogsProtocolEnv+"="+otelProto,
		engine.OTelLogsEndpointEnv+"="+otelEndpoint+"/v1/logs",
		engine.OTelMetricsProtocolEnv+"="+otelProto,
		engine.OTelMetricsEndpointEnv+"="+otelEndpoint+"/v1/metrics",
	)

	// Telemetry propagation (traceparent, tracestate, baggage, etc). The
	// injected traceparent parents everything the container emits — the nested
	// SDK client's spans and the user process's logs — so it must name the
	// user-facing span (the withExec / function call), not the exec.run
	// profiling span this ctx currently carries: telemetry parented to an
	// unrendered passthrough span vanishes from the row that should show it.
	propSpanCtx := dagql.UserFacingSpanContext(ctx)
	if state.execMD != nil && state.execMD.UserFacingSpanCtx.IsValid() {
		// The in-process value from core is authoritative: the exec runs on a
		// detached execution context that does not carry the caller's context
		// mark, so resolving from this ctx alone still lands on a profiling
		// span (see ExecutionMetadata.UserFacingSpanCtx).
		propSpanCtx = state.execMD.UserFacingSpanCtx
	}
	state.spec.Process.Env = append(state.spec.Process.Env,
		telemetry.PropagationEnv(trace.ContextWithSpanContext(ctx, propSpanCtx))...)
	state.otelPropagatedSpanCtx = propSpanCtx

	return nil
}

func (c *Client) setupSecretScrubbing(ctx context.Context, state *execState) error {
	if state.execMD == nil {
		return nil
	}
	if len(state.execMD.SecretEnvNames) == 0 && len(state.execMD.SecretFilePaths) == 0 {
		return nil
	}

	ctrCwd := state.spec.Process.Cwd
	if ctrCwd == "" {
		ctrCwd = "/"
	}
	if !path.IsAbs(ctrCwd) {
		ctrCwd = filepath.Join("/", ctrCwd)
	}

	var secretFilePaths []string
	for _, filePath := range state.execMD.SecretFilePaths {
		if !path.IsAbs(filePath) {
			filePath = filepath.Join(ctrCwd, filePath)
		}
		var err error
		filePath, err = fsxutil.RootPath(state.rootfsPath, filePath)
		if err != nil {
			return fmt.Errorf("secret file path %s points to invalid target: %w", filePath, err)
		}
		if _, err := os.Stat(filePath); err == nil {
			secretFilePaths = append(secretFilePaths, filePath)
		} else if !os.IsNotExist(err) {
			bklog.G(ctx).Warnf("failed to stat secret file path %s: %v", filePath, err)
		}
	}
	// Stash the resolved set so the profile-argv scrubber (emit site) reuses it.
	state.profSecretFilePaths = secretFilePaths

	stdoutR, stdoutW := io.Pipe()
	stdoutScrubReader, err := NewSecretScrubReader(stdoutR, state.spec.Process.Env, state.execMD.SecretEnvNames, secretFilePaths)
	if err != nil {
		return fmt.Errorf("setup stdout secret scrubbing: %w", err)
	}
	stderrR, stderrW := io.Pipe()
	stderrScrubReader, err := NewSecretScrubReader(stderrR, state.spec.Process.Env, state.execMD.SecretEnvNames, secretFilePaths)
	if err != nil {
		return fmt.Errorf("setup stderr secret scrubbing: %w", err)
	}

	var pipeWg sync.WaitGroup

	finalStdout := state.procInfo.Stdout
	state.procInfo.Stdout = stdoutW
	pipeWg.Add(1)
	go func() {
		defer pipeWg.Done()
		io.Copy(finalStdout, stdoutScrubReader)
	}()

	finalStderr := state.procInfo.Stderr
	state.procInfo.Stderr = stderrW
	pipeWg.Add(1)
	go func() {
		defer pipeWg.Done()
		io.Copy(finalStderr, stderrScrubReader)
	}()

	state.cleanups.Add("close secret scrub stderr reader", stderrR.Close)
	state.cleanups.Add("close secret scrub stdout reader", stdoutR.Close)
	state.cleanups.Add("wait for secret scrubber pipes", cleanups.Infallible(pipeWg.Wait))
	state.cleanups.Add("close secret scrub stderr writer", stderrW.Close)
	state.cleanups.Add("close secret scrub stdout writer", stdoutW.Close)

	return nil
}

func (c *Client) setProxyEnvs(_ context.Context, state *execState) error {
	for _, upperProxyEnvName := range engine.ProxyEnvNames {
		upperProxyVal, upperSet := state.origEnvMap[upperProxyEnvName]

		lowerProxyEnvName := strings.ToLower(upperProxyEnvName)
		lowerProxyVal, lowerSet := state.origEnvMap[lowerProxyEnvName]

		// try to set both upper and lower case proxy env vars, some programs
		// only respect one or the other
		switch {
		case upperSet && lowerSet:
			// both were already set explicitly by the user, don't overwrite
			continue
		case upperSet:
			// upper case was set, set lower case to the same value
			state.spec.Process.Env = append(state.spec.Process.Env, lowerProxyEnvName+"="+upperProxyVal)
		case lowerSet:
			// lower case was set, set upper case to the same value
			state.spec.Process.Env = append(state.spec.Process.Env, upperProxyEnvName+"="+lowerProxyVal)
		default:
			// neither was set by the user, check if the engine itself has the upper case
			// set and pass that through to the container in both cases if so
			val, ok := os.LookupEnv(upperProxyEnvName)
			if ok {
				state.spec.Process.Env = append(state.spec.Process.Env, upperProxyEnvName+"="+val, lowerProxyEnvName+"="+val)
			}
		}
	}

	var entries []string
	if state.execMD != nil {
		entries = append(entries, state.execMD.SystemEnvNames...)
	}
	// Last, so that an entry the container has with a fallback keeps it.
	entries = append(entries, goModuleEnvNames...)
	if state.origEnvMap["GOPRIVATE"] != "" {
		// The go command defaults these two to GOPRIVATE. The engine's would
		// send the modules the container calls private to a proxy or a public
		// checksum database.
		entries = slices.DeleteFunc(entries, func(entry string) bool {
			return entry == "GONOPROXY" || entry == "GONOSUMDB"
		})
	}

	handled := map[string]bool{}
	for _, entry := range entries {
		systemEnvName, fallback, hasFallback := strings.Cut(entry, "=")
		if _, ok := state.origEnvMap[systemEnvName]; ok || handled[systemEnvName] {
			// don't overwrite explicit user-provided values
			continue
		}
		systemVal, ok := SystemEnvValue(systemEnvName)
		if !ok && hasFallback {
			// neither the container nor the engine sets it
			systemVal, ok = fallback, true
		}
		if ok {
			handled[systemEnvName] = true
			state.spec.Process.Env = append(state.spec.Process.Env, systemEnvName+"="+systemVal)
		}
	}

	return nil
}

func (c *Client) enableGPU(_ context.Context, state *execState) error {
	if state.execMD == nil {
		return nil
	}
	if len(state.execMD.EnabledGPUs) == 0 {
		return nil
	}

	if state.spec.Hooks == nil {
		state.spec.Hooks = &specs.Hooks{}
	}
	//nolint:staticcheck
	state.spec.Hooks.Prestart = append(state.spec.Hooks.Prestart, specs.Hook{
		Args: []string{
			"nvidia-container-runtime-hook",
			"prestart",
		},
		Path: "/usr/bin/nvidia-container-runtime-hook",
	})
	state.spec.Process.Env = append(state.spec.Process.Env, fmt.Sprintf("NVIDIA_VISIBLE_DEVICES=%s",
		strings.Join(state.execMD.EnabledGPUs, ","),
	))

	return nil
}

func (c *Client) createCWD(_ context.Context, state *execState) error {
	newp, err := fsxutil.RootPath(state.rootfsPath, state.procInfo.Meta.Cwd)
	if err != nil {
		return fmt.Errorf("working dir %s points to invalid target: %w", newp, err)
	}
	if _, err := os.Stat(newp); err != nil {
		if err := user.MkdirAllAndChown(newp, 0o755, int(state.uid), int(state.gid), user.WithOnlyNew); err != nil {
			return fmt.Errorf("failed to create working directory %s: %w", newp, err)
		}
	}

	return nil
}

func (c *Client) setupNestedClient(ctx context.Context, state *execState) (rerr error) {
	if state.nestedClientMetadata == nil || state.nestedClientMetadata.ClientID == "" {
		return nil
	}

	if state.nestedClientMetadata.ClientSecretToken == "" {
		state.nestedClientMetadata.ClientSecretToken = rand.Text()
	}
	if state.nestedClientMetadata.ClientHostname == "" {
		state.nestedClientMetadata.ClientHostname = state.spec.Hostname
	}

	// propagate trace ctx to session attachables
	ctx = trace.ContextWithSpanContext(ctx, state.causeCtx)

	state.spec.Process.Env = append(state.spec.Process.Env, DaggerSessionTokenEnv+"="+state.nestedClientMetadata.ClientSecretToken)
	state.spec.Process.Env = append(state.spec.Process.Env, engine.NestedClientIDEnv+"="+state.nestedClientMetadata.ClientID)

	state.nestedClientMetadata.ClientStableID = rand.Text()

	parentClientID, err := engine.NestedClientParentID(ctx, state.nestedClientMetadata.SessionID)
	if err != nil {
		return err
	}

	// include SSH_AUTH_SOCK if it's set in the exec's env vars
	if sockPath, ok := state.origEnvMap["SSH_AUTH_SOCK"]; ok {
		if strings.HasPrefix(sockPath, "~") {
			if homeDir, ok := state.origEnvMap["HOME"]; ok {
				expandedPath, err := pathutil.ExpandHomeDir(homeDir, sockPath)
				if err != nil {
					return fmt.Errorf("failed to expand homedir: %w", err)
				}
				state.nestedClientMetadata.SSHAuthSocketPath = expandedPath
			} else {
				return fmt.Errorf("HOME not set, cannot expand SSH_AUTH_SOCK path: %s", sockPath)
			}
		} else {
			state.nestedClientMetadata.SSHAuthSocketPath = sockPath
		}
	}

	// include overridden client version if it's set in the exec's env vars
	if version, ok := state.origEnvMap["_EXPERIMENTAL_DAGGER_VERSION"]; ok {
		state.nestedClientMetadata.ClientVersion = version
	}
	if version := state.origEnvMap["DAGGER_CLIENT_VERSION"]; version != "" {
		state.nestedClientMetadata.ClientVersion = version
		state.nestedClientMetadata.ClientVersionDeclared = true
	}

	// /.init starts the session helper alongside the command rather than
	// before it, so the client's queries wait for its attachables. Without
	// /.init nothing starts a helper, and the default wait applies.
	fromExecHelper := state.execMD == nil || !state.execMD.NoInit

	transports := newNestedClientTransportManager(
		ctx,
		c.SessionHandler,
		state.nestedClientMetadata,
		parentClientID,
		fromExecHelper,
	)
	transports.profExecOpID = state.profExecOpID
	transports.otelHostExec = dagql.OTelHostExec{ExecRun: state.otelExecRunSpanCtx, Propagated: state.otelPropagatedSpanCtx}
	state.cleanups.Add("close nested client transports", cleanups.Infallible(transports.Close))

	if fromExecHelper {
		fail, done, err := c.SessionHandler.ExpectNestedExecAttachables(state.nestedClientMetadata.SessionID, state.nestedClientMetadata.ClientID)
		if err != nil {
			return fmt.Errorf("expect nested client attachables: %w", err)
		}
		state.cleanups.Add("end nested client attachables wait", cleanups.Infallible(done))
		status, err := newSessionHelperStatus()
		if err != nil {
			return err
		}
		state.cleanups.Add("close session helper status", cleanups.Infallible(status.close))
		state.sessionHelperStatus = status
		state.failSessionHelper = fail
	}

	srvCtx, srvCancel := context.WithCancelCause(ctx)
	state.cleanups.Add("cancel session server", cleanups.Infallible(func() {
		srvCancel(errors.New("container cleanup"))
	}))
	srvPool := pool.New().WithContext(srvCtx).WithCancelOnError()

	httpListener, err := runInNetNS(ctx, state, func() (net.Listener, error) {
		return net.Listen("tcp", "127.0.0.1:0")
	})
	if err != nil {
		return fmt.Errorf("listen for nested client: %w", err)
	}
	state.cleanups.Add("close nested client listener", cleanups.IgnoreErrs(httpListener.Close, net.ErrClosed))

	tcpAddr, ok := httpListener.Addr().(*net.TCPAddr)
	if !ok {
		return fmt.Errorf("unexpected listener address type: %T", httpListener.Addr())
	}
	state.spec.Process.Env = append(state.spec.Process.Env, DaggerSessionPortEnv+"="+strconv.Itoa(tcpAddr.Port))
	// Logical clients of this port may serve their own attachables (see
	// transportForRequest); a proxy a process starts on another port may not.
	state.spec.Process.Env = append(state.spec.Process.Env, engine.NestedClientAttachablesEnv+"="+strconv.Itoa(tcpAddr.Port))
	state.spec.Process.Env = append(state.spec.Process.Env, DaggerEngineNumCPUEnv+"="+strconv.Itoa(runtime.NumCPU()))

	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	httpSrv := &http.Server{
		// NOTE: no ReadHeaderTimeout (gosec G112) — see cmd/engine/main.go. On
		// Go >= 1.26.6 it becomes a hard lifetime cap on unencrypted HTTP/2
		// connections, which would kill every module function call that runs
		// longer than it.
		Handler: http.HandlerFunc(func(resp http.ResponseWriter, req *http.Request) {
			if req.URL.Path == engine.QueryEndpoint {
				state.slot.Release()
			}
			if wcprof.Active() != nil {
				// whether the request's session records is only known later
				req = req.WithContext(wcprof.ContextWithRequestArrival(req.Context(), time.Now()))
			}
			transport, metadata, status, err := transports.transportForRequest(req)
			if err != nil {
				http.Error(resp, err.Error(), status)
				return
			}
			req = transports.hostedRequest(req)
			// The process's calls are made under the exec's call, its part reads
			// count as reads made under that call, and its waits are the waits of
			// the work that runs the exec.
			req = req.WithContext(state.execMD.ContextForRequests(req.Context()))
			c.SessionHandler.ServeHTTPToNestedClient(resp, req, transport, metadata, transports.parentClientID, false, state.nestedClientModule, state.nestedClientFunctionCall)
		}),
		Protocols: protocols,
		HTTP2:     engine.SessionHTTP2Config(),
	}

	srvPool.Go(func(_ context.Context) error {
		err := httpSrv.Serve(httpListener)
		if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			return fmt.Errorf("serve nested client listener: %w", err)
		}
		return nil
	})

	state.cleanups.Add("wait for nested client server pool", srvPool.Wait)
	// state.cleanups.ReAdd(stopSessionSrv)
	state.cleanups.Add("close nested client http server", httpSrv.Close)
	state.cleanups.Add("cancel nested client server pool", cleanups.Infallible(func() {
		srvCancel(errors.New("container cleanup"))
	}))

	return nil
}

// setupNewSessionEndpoint gives the container an engine endpoint of its own,
// so each Dagger client started in it connects as the main client of a new
// session rather than as a nested client of the caller's session. The stock
// CLI and SDKs find it through DAGGER_ENGINE.
func (c *Client) setupNewSessionEndpoint(ctx context.Context, state *execState) error {
	if state.execMD == nil || !state.execMD.DaggerInDaggerNewSession {
		return nil
	}

	listener, err := runInNetNS(ctx, state, func() (net.Listener, error) {
		return net.Listen("tcp", "127.0.0.1:0")
	})
	if err != nil {
		return fmt.Errorf("listen for new session clients: %w", err)
	}
	state.cleanups.Add("close new session listener", cleanups.IgnoreErrs(listener.Close, net.ErrClosed))
	tracked := newConnTrackingListener(listener)

	state.spec.Process.Env = append(state.spec.Process.Env, DaggerEngineEnv+"=tcp://"+listener.Addr().String())

	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	httpSrv := &http.Server{
		// NOTE: no ReadHeaderTimeout (gosec G112), for the same reason as the
		// nested client listener above.
		Handler: http.HandlerFunc(func(resp http.ResponseWriter, req *http.Request) {
			if req.URL.Path == engine.QueryEndpoint {
				state.slot.Release()
			}
			c.SessionHandler.ServeHTTPToNewSession(resp, req)
		}),
		Protocols: protocols,
		HTTP2:     engine.SessionHTTP2Config(),
	}
	srvPool := pool.New().WithErrors()
	srvPool.Go(func() error {
		err := httpSrv.Serve(tracked)
		if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			return fmt.Errorf("serve new session listener: %w", err)
		}
		return nil
	})
	state.cleanups.Add("wait for new session server", srvPool.Wait)
	// The exec's end is the one certain sign that no client of this endpoint
	// is left to close its connections, so end them here instead of waiting for
	// the engine to notice. http.Server.Close, which runs first, skips the
	// hijacked connection that carries a client's session attachables.
	state.cleanups.Add("close new session connections", func() error {
		if open := tracked.closeOpenConns(); open > 0 {
			slog.Info("closed connections that a new session endpoint still had open when its exec ended",
				"open", open,
				"execID", state.id,
				"hostname", state.procInfo.Meta.Hostname,
				"sessionID", state.sessionID,
				"callerClientID", state.callerClientID,
			)
		}
		return nil
	})
	state.cleanups.Add("close new session http server", httpSrv.Close)
	return nil
}

// nestedClientTransportManager is the process-level proxy capability for one
// exec. A nested process may create more than one sequential engine client, so
// each exact header-aware client ID gets its own registered, one-shot transport;
// headerless SDK calls use the exec's explicitly delegated base ID. Closed IDs
// remain cached and can never be rebound to a new transport.
type nestedClientTransportManager struct {
	mu sync.Mutex

	registrationCtx context.Context
	sessionHandler  sessionHandler
	baseMetadata    *engine.ClientMetadata
	parentClientID  string
	// fromExecHelper says that the exec's session helper registers the
	// attachables of every client it hosts.
	fromExecHelper bool
	// profExecOpID is the wcprof op of the exec hosting these clients, and
	// otelHostExec its spans.
	profExecOpID uint64
	otelHostExec dagql.OTelHostExec

	closed     bool
	transports map[string]*nestedClientTransport
}

type nestedClientTransport struct {
	metadata *engine.ClientMetadata

	// ready is closed once the registration for this ID has finished, after
	// which exactly one of transport or err is set.
	ready     chan struct{}
	transport *engine.NestedClientTransport
	err       error
}

func newNestedClientTransportManager(
	ctx context.Context,
	handler sessionHandler,
	baseMetadata *engine.ClientMetadata,
	parentClientID string,
	fromExecHelper bool,
) *nestedClientTransportManager {
	return &nestedClientTransportManager{
		registrationCtx: ctx,
		sessionHandler:  handler,
		baseMetadata:    baseMetadata,
		parentClientID:  parentClientID,
		fromExecHelper:  fromExecHelper,
		transports:      map[string]*nestedClientTransport{},
	}
}

func (manager *nestedClientTransportManager) transportForRequest(req *http.Request) (*engine.NestedClientTransport, *engine.ClientMetadata, int, error) {
	// Headerless SDK calls use the one identity explicitly delegated to this
	// exec's proxy. Header-aware clients name their own logical lifetime. The
	// distinction is syntactic: a malformed or explicitly empty identity never
	// falls through to the proxy identity.
	clientID := manager.baseMetadata.ClientID
	var declaredVersion string
	if req.Header.Get(engine.ClientMetadataMetaKey) != "" {
		requestMetadata, err := engine.ClientMetadataFromHTTPHeaders(req.Header)
		if err != nil {
			return nil, nil, http.StatusBadRequest, fmt.Errorf("invalid nested client metadata: %w", err)
		}
		if requestMetadata.ClientID == "" {
			return nil, nil, http.StatusBadRequest, errors.New("nested client metadata is missing client ID")
		}
		clientID = requestMetadata.ClientID
		declaredVersion = requestMetadata.ClientVersion
	}

	manager.mu.Lock()
	if manager.closed {
		manager.mu.Unlock()
		return nil, nil, http.StatusGone, errors.New("nested client proxy is closed")
	}
	if client, ok := manager.transports[clientID]; ok {
		manager.mu.Unlock()
		return client.await(req.Context())
	}

	client := manager.newEntryLocked(clientID, declaredVersion)
	manager.mu.Unlock()

	// A CLI can supply its own local attachables (including interactive
	// prompts) as its first request. Bind that fresh identity to its own
	// channel, not the exec bootstrap's: it then owns the host those
	// attachables serve (see RegisterNestedCLITransportForExec). Once
	// registered, the cached transport above keeps this choice immutable;
	// later requests cannot rebind it. The exec's own identity is the
	// bootstrap, whose channel the exec's session helper serves.
	ownAttachables := req.URL.Path == engine.SessionAttachablesEndpoint &&
		clientID != manager.baseMetadata.ClientID

	// The registration runs for the exec rather than this request: a canceled
	// request stops waiting without failing the registration for the requests
	// that share it.
	go manager.register(client, ownAttachables)
	return client.await(req.Context())
}

// newEntryLocked adds the pending registration of clientID. manager.mu must
// be held.
func (manager *nestedClientTransportManager) newEntryLocked(clientID, declaredVersion string) *nestedClientTransport {
	metadata := *manager.baseMetadata
	metadata.ClientID = clientID
	if declaredVersion != "" {
		metadata.ClientVersion = declaredVersion
		metadata.ClientVersionDeclared = true
	}
	client := &nestedClientTransport{
		metadata: &metadata,
		ready:    make(chan struct{}),
	}
	manager.transports[clientID] = client
	return client
}

// registerBootstrap registers the exec's own client, the bootstrap whose
// attachables the exec's session helper serves, unless it is registered
// already, and returns the outcome.
//
// A logical client of the exec, such as a CLI, is bound to the bootstrap's
// record. The session helper's first request would register the bootstrap,
// but the helper starts alongside the command, so the command's client can
// come first. Registering the bootstrap here lets the client register at
// once instead of waiting for the helper: its queries wait for the helper's
// attachables, for as long as the exec runs. Its first request, such as a
// CLI's /init, has a deadline of its own that a slow helper would otherwise
// use up.
func (manager *nestedClientTransportManager) registerBootstrap() error {
	clientID := manager.baseMetadata.ClientID
	manager.mu.Lock()
	if manager.closed {
		manager.mu.Unlock()
		return errors.New("nested client proxy is closed")
	}
	bootstrap, ok := manager.transports[clientID]
	if !ok {
		bootstrap = manager.newEntryLocked(clientID, "")
	}
	manager.mu.Unlock()
	if !ok {
		manager.register(bootstrap, false)
	}
	// The bootstrap's registration waits for nothing outside the session.
	<-bootstrap.ready
	return bootstrap.err
}

// register registers client's transport with the session and records the
// outcome on client.
func (manager *nestedClientTransportManager) register(client *nestedClientTransport, ownAttachables bool) {
	// Register without holding manager.mu. Close runs from exec cleanup, which
	// can itself be waited on by the session that serves this registration, so
	// the server call must never be able to block Close. Concurrent requests
	// for the same ID wait on the pending entry instead of racing a second
	// registration.
	var transport *engine.NestedClientTransport
	var err error
	switch {
	case ownAttachables:
		transport, err = manager.sessionHandler.RegisterNestedCLITransportForExec(
			manager.registrationCtx,
			client.metadata,
			manager.parentClientID,
		)
	case manager.fromExecHelper && client.metadata.ClientID != manager.baseMetadata.ClientID:
		// The client is bound to the bootstrap's record (see registerBootstrap).
		if err = manager.registerBootstrap(); err != nil {
			err = fmt.Errorf("register the exec's own client: %w", err)
			break
		}
		fallthrough
	default:
		transport, err = manager.sessionHandler.RegisterNestedClientTransportForExec(
			manager.registrationCtx,
			client.metadata,
			manager.parentClientID,
			manager.baseMetadata.ClientID,
			manager.fromExecHelper,
		)
	}

	manager.mu.Lock()
	if err != nil {
		// Registration is an exact, one-time binding. A failure must not send an
		// SSE client into a retry loop or fall through to any other client, and
		// it is not cached: a later request for the same ID registers again.
		if manager.transports[client.metadata.ClientID] == client {
			delete(manager.transports, client.metadata.ClientID)
		}
		client.err = fmt.Errorf("register nested client transport: %w", err)
		close(client.ready)
		manager.mu.Unlock()
		return
	}
	client.transport = transport
	closedMeanwhile := manager.closed
	manager.mu.Unlock()

	if closedMeanwhile {
		// Close could not see this transport while the registration was in
		// flight, so the registration completes the cleanup, before any
		// request can see the transport.
		transport.Close()
	}
	if wcprof.Enabled(manager.registrationCtx) {
		// The analyzer stitches each logical nested client's ops under this exec.
		// The link is from the exec op itself, not the setupNestedClient phase
		// the registration context carries: that phase ends before the
		// container starts, so ops hung under it would sit outside the exec's
		// run. It is recorded before any request can use the client.
		wcprof.Link(manager.registrationCtx, wcprof.LinkKindNestedClient, manager.profExecOpID, 0, client.metadata.ClientID, 0)
	}
	close(client.ready)
}

// await returns the outcome of the registration that created this entry,
// waiting for it if it is still in flight, or until ctx is done.
func (client *nestedClientTransport) await(ctx context.Context) (*engine.NestedClientTransport, *engine.ClientMetadata, int, error) {
	select {
	case <-client.ready:
	case <-ctx.Done():
		return nil, nil, http.StatusServiceUnavailable, fmt.Errorf("wait for nested client transport: %w", context.Cause(ctx))
	}
	if client.err != nil {
		return nil, nil, http.StatusConflict, client.err
	}
	return client.transport, client.metadata, 0, nil
}

func (manager *nestedClientTransportManager) Close() {
	manager.mu.Lock()
	if manager.closed {
		manager.mu.Unlock()
		return
	}
	manager.closed = true
	transports := make([]*engine.NestedClientTransport, 0, len(manager.transports))
	for _, client := range manager.transports {
		// A registration still in flight closes its own transport once it
		// observes the closed manager.
		if client.transport != nil {
			transports = append(transports, client.transport)
		}
	}
	manager.mu.Unlock()

	for _, transport := range transports {
		transport.Close()
	}
}

func (c *Client) installCACerts(ctx context.Context, state *execState) error {
	caInstaller, err := cacerts.NewInstaller(ctx, state.spec, func(ctx context.Context, args ...string) error {
		output := new(bytes.Buffer)
		caExecState := &execState{
			id: rand.Text(),
			procInfo: &executor.ProcessInfo{
				Stdout: nopCloser{output},
				Stderr: nopCloser{output},
				Meta: executor.Meta{
					Args: args,
					Env:  state.spec.Process.Env,
					User: "0:0",
					Cwd:  "/",
				},
			},
			rootMount: state.rootMount,
			mounts:    state.mounts,

			cleanups: &cleanups.Cleanups{},

			spec:             &specs.Spec{},
			networkNamespace: state.networkNamespace,
			rootfsPath:       state.rootfsPath,
			resolvConfPath:   state.resolvConfPath,
			hostsFilePath:    state.hostsFilePath,

			startedOnce: &sync.Once{},
			startedCh:   make(chan struct{}),

			done: make(chan struct{}),
		}

		// copy the spec by doing a json ser/deser round (this could be more efficient, but
		// probably not a bottleneck)
		bs, err := json.Marshal(state.spec)
		if err != nil {
			return fmt.Errorf("marshal spec: %w", err)
		}
		if err := json.Unmarshal(bs, caExecState.spec); err != nil {
			return fmt.Errorf("unmarshal spec: %w", err)
		}
		caExecState.spec.Process.Args = caExecState.procInfo.Meta.Args
		caExecState.spec.Process.User.UID = 0
		caExecState.spec.Process.User.GID = 0
		caExecState.spec.Process.Cwd = "/"
		caExecState.spec.Process.Terminal = false

		if err := c.run(ctx, caExecState, namedSetupFunc{"runContainer", c.runContainer}); err != nil {
			return fmt.Errorf("installer command failed: %w, output: %s", err, output.String())
		}
		return nil
	})
	if err != nil {
		bklog.G(ctx).Errorf("failed to create cacerts installer, falling back to not installing CA certs: %v", err)
		return nil
	}

	err = caInstaller.Install(ctx)
	switch {
	case err == nil:
		state.cleanups.Add("uninstall CA certs", func() error {
			return caInstaller.Uninstall(ctx)
		})
	case errors.As(err, new(cacerts.CleanupErr)):
		// if install failed and cleanup failed too, we have no choice but to fail this exec; otherwise we're
		// leaving the container in some weird half state
		return fmt.Errorf("failed to install cacerts: %w", err)
	default:
		// if install failed but we were able to cleanup, then we should log it but don't need to fail the exec
		bklog.G(ctx).Errorf("failed to install cacerts but successfully cleaned up, continuing without CA certs: %v", err)
	}

	return nil
}

//nolint:gocyclo
func (c *Client) runContainer(ctx context.Context, state *execState) (rerr error) {
	bundle := filepath.Join(c.ExecutorRoot, state.id)
	if err := os.Mkdir(bundle, 0o711); err != nil {
		return err
	}
	state.cleanups.Add("remove bundle", func() error {
		return os.RemoveAll(bundle)
	})

	initTiming, err := newInitTiming(ctx, state.spec)
	if err != nil {
		return err
	}
	defer initTiming.close()

	configPath := filepath.Join(bundle, "config.json")
	f, err := os.Create(configPath)
	if err != nil {
		return err
	}
	defer f.Close()

	var initFDs initFDs
	initFDs.add(distconsts.SessionHelperStatusFDEnv, state.sessionHelperStatus.writeEnd())
	initFDs.add(distconsts.InitTimingFDEnv, initTiming.writeEnd())
	if state.sessionHelperStatus != nil {
		go state.sessionHelperStatus.watch(func(err error) {
			// A query waiting for the helper's attachables gets this error, but
			// a helper that fails after registering may have none waiting, so
			// keep the report, with what the helper wrote, in the engine's log.
			bklog.G(ctx).WithField("nested_client_id", state.nestedClientMetadata.ClientID).
				Warnf("exec %s: %v", state.id, err)
			state.failSessionHelper(err)
		})
	}

	if err := writeSpec(f, initFDs.withEnv(state.spec)); err != nil {
		return fmt.Errorf("failed to encode spec: %w", err)
	}
	f.Close()

	lg := startingContainerLog(ctx, state)
	lg.Info("starting container")
	defer func() {
		lg.WithError(rerr).Info("container done")
	}()

	trace.SpanFromContext(ctx).AddEvent("Container created")

	cgroupPath := state.resourceCgroupPath
	readWorkloads := enginetel.HasWorkloadReadings(ctx)
	hasCallDigest := state.execMD != nil && state.execMD.CallDigest != ""
	sampleCgroup := cgroupPath != "" && (hasCallDigest || readWorkloads)
	// setExitMemoryEvents gives the sampler the memory.events that the end of
	// the container read, for its final sample.
	var setExitMemoryEvents func(resources.MemoryEvents)

	// Reserve the workload's network counters before runc starts it, so its
	// first packet counts. Cleanups run in reverse, so the release runs after
	// the sampler's final sample and after runc deletes the container.
	var workloadNetwork *nettracer.Workload
	if tracer := nettracer.Active(); tracer != nil && sampleCgroup {
		path := filepath.Join(cgroupMountpoint, cgroupPath)
		workload, err := func() (*nettracer.Workload, error) {
			cookie, err := workloadNetnsCookie(ctx, state)
			if err != nil {
				return nil, fmt.Errorf("network namespace cookie: %w", err)
			}
			return tracer.Workload(path, cookie)
		}()
		if err != nil {
			bklog.G(ctx).Debugf("workload network accounting unavailable for %s: %s", state.id, err)
		} else {
			workloadNetwork = workload
			// Keep these counters through mount teardown and the final
			// parent sample. The exec cleanup removes the parent cgroup.
			state.closeWorkloadNetwork = workload.Close
		}
	}

	// The runtime removes the container itself when its run returns. A run
	// that failed early, or whose runtime was killed, can leave its state.
	var runtimeRemoved bool
	state.cleanups.Add("runc delete container", func() error {
		if runtimeRemoved {
			return nil
		}
		return c.Runc.Delete(context.WithoutCancel(ctx), state.id, &runc.DeleteOpts{})
	})
	// Wake the existing sampler when runc starts. The cgroup may not exist at
	// that point; the final cleanup sample also covers short executions.
	var readingsStarted chan struct{}
	if readWorkloads {
		readingsStarted = make(chan struct{})
	}
	if sampleCgroup {
		var meter metric.Meter
		var commonAttrs attribute.Set
		ctx, meter, commonAttrs = execResourceTelemetry(ctx, state)
		readingInterval := min(enginetel.WorkloadReadingInterval(ctx, cgroupSampleInterval), cgroupSampleInterval)
		var networkSampler resources.BKNetworkSampler = state.networkNamespace
		if workloadNetwork != nil {
			networkSampler = workloadNetworkSampler{netNS: state.networkNamespace, workload: workloadNetwork}
		}
		cgroupSampler, err := resources.NewSampler(cgroupPath, networkSampler, meter, commonAttrs)
		if err != nil {
			return fmt.Errorf("create cgroup sampler: %w", err)
		}
		if state.mountResources != nil {
			cgroupSampler.SetMountNetwork(state.mountResources)
			if !state.mountResources.Available() {
				cgroupSampler.DisableCgroupSamples()
			}
		}

		cgroupSamplerCtx, cgroupSamplerCancel := context.WithCancelCause(context.WithoutCancel(ctx))
		cgroupSamplerPool := pool.New()

		stopSampler := sync.OnceFunc(func() {
			cgroupSamplerCancel(fmt.Errorf("container cleanup: %w", context.Canceled))
			cgroupSamplerPool.Wait()
		})
		state.stopResourceSampler = stopSampler
		setExitMemoryEvents = cgroupSampler.SetExitMemoryEvents

		cgroupSamplerPool.Go(func() {
			ticker := time.NewTicker(cgroupSampleInterval)
			defer ticker.Stop()
			samplePeriodic := cgroupSampler.Sample
			// Only the readings workload export copies move to its interval.
			var usageTick <-chan time.Time
			if readWorkloads {
				usageTicker := time.NewTicker(readingInterval)
				defer usageTicker.Stop()
				usageTick = usageTicker.C
				samplePeriodic = cgroupSampler.SampleOther
			}
			started := readingsStarted
			var startupTimer *time.Timer
			var startupSample <-chan time.Time
			defer func() {
				if startupTimer != nil {
					startupTimer.Stop()
				}
			}()

			for {
				select {
				case <-cgroupSamplerCtx.Done():
					// try a quick final sample before closing
					finalCtx, finalCancel := context.WithTimeout(context.WithoutCancel(cgroupSamplerCtx), finalCgroupSampleTimeout)
					defer finalCancel()
					if err := cgroupSampler.Sample(enginetel.WithSamplePhase(finalCtx, "final")); err != nil {
						bklog.G(ctx).Error("failed to sample cgroup after cancel", "err", err)
					}

					return
				case <-started:
					started = nil
					if err := cgroupSampler.SampleUsage(enginetel.WithSamplePhase(cgroupSamplerCtx, "startup")); err != nil {
						bklog.G(ctx).Error("failed to sample cgroup at start", "err", err)
					}
					// runc announces its own process before it creates the cgroup.
					// One delayed read reduces the uncovered startup interval.
					startupTimer = time.NewTimer(100 * time.Millisecond)
					startupSample = startupTimer.C
				case <-startupSample:
					startupSample = nil
					if err := cgroupSampler.SampleUsage(enginetel.WithSamplePhase(cgroupSamplerCtx, "startup")); err != nil {
						bklog.G(ctx).Error("failed to sample cgroup after start", "err", err)
					}
				case <-usageTick:
					if err := cgroupSampler.SampleUsage(enginetel.WithSamplePhase(cgroupSamplerCtx, "periodic")); err != nil {
						bklog.G(ctx).Error("failed to sample cgroup", "err", err)
					}
				case <-ticker.C:
					if err := samplePeriodic(enginetel.WithSamplePhase(cgroupSamplerCtx, "periodic")); err != nil {
						bklog.G(ctx).Error("failed to sample cgroup", "err", err)
					}
				}
			}
		})
	}

	profStartNS := wcprof.NowNS()
	profStartWall := time.Now()
	var profStartedNS atomic.Int64
	// wall-clock counterpart of profStartedNS for the OTel exec split: the OTel
	// spans carry absolute wall-clock intervals, captured at the
	// same started-callback boundary native records. Stored unconditionally (one
	// cheap atomic per container run); only read when OTel emit is active.
	var profStartedWall atomic.Int64
	startedCallback := func() {
		state.startedOnce.Do(func() {
			if readingsStarted != nil {
				close(readingsStarted)
			}
			trace.SpanFromContext(ctx).AddEvent("Container started")
			if wcprof.Enabled(ctx) {
				profStartedNS.Store(wcprof.NowNS())
			}
			profStartedWall.Store(time.Now().UnixNano())
			if state.startedCh != nil {
				close(state.startedCh)
			}
		})
	}

	// With wcprof on, runc writes a pid file once the workload is released,
	// which splits runc's container start-up from the user's process run.
	// runc's pid file marks when it released the workload, which splits
	// exec.runtimeStart from exec.processRun for both profiling sources
	var pidFile string
	if wcprof.Enabled(ctx) || dagql.OTelProfActive(ctx) {
		pidFile = filepath.Join(bundle, "init.pid")
	}

	killer := newRunProcKiller(c.Runc, state.id)

	runcCall := func(ctx context.Context, started chan<- int, io runc.IO, consoleSocket runc.ConsoleSocket, pidfile string) error {
		/*
			We need to avoid the following type of race condition, which can result in invalid overlapping overlay mounts:
			1. Engine creates random (unrelated to this exec) overlay mount like upperdir=B,lowerdir=A
			2. We hit this code and start runc, which gets to the point where it has unshared its mount namespace but
			   not yet pivot_root'd. In this state, since mount namespaces are forks of their parent, the overlay mount
				 from (1) is visible in the runc processes mount namespace.
			3. Engine unmounts the overlay from (1), but that does NOT unmount it from the runc process's mount namespace
			4. Engine creates a new overlay mount like upperdir=C,lowerdir=B:A (i.e. upperdir from (1) is now lowerdir).
				 This mount is invalid and technically hitting "undefined behavior" since B is still an upperdir in mounts
				 that exist on the system.

			We avoid this by starting the runc process in a clean mount namespace that was created during engine init before
			any mounts existed, guaranteeing none are leaked into it. We setns to that clean mount namespace and then unshare
			again to guarantee the namespace for the runc process is fully isolated. OpenTree+MoveMount are then used to
			bind the mounts actually needed by the container into that isolated namespace so that runc can see them.
		*/
		rootfsFD, err := unix.OpenTree(unix.AT_FDCWD, state.rootfsPath, unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC|unix.AT_RECURSIVE)
		var isOldKernel bool
		switch {
		case errors.Is(err, unix.ENOSYS):
			// truly ancient kernels like 4.14 are still used in places like AWS CodeBuild, so just accept the problem with overlay leaks
			// in those obscure cases rather than erroring out.
			isOldKernel = true
		case err != nil:
			return fmt.Errorf("open rootfs path %s: %w", state.rootfsPath, err)
		}

		var rootfsFile *os.File
		var nsPath string
		var nsPathFile *os.File
		if !isOldKernel {
			rootfsFile = os.NewFile(uintptr(rootfsFD), "rootfs")
			defer rootfsFile.Close()

			// CNI network namespaces are actually bind mounts of the namespace file, so we gotta move this into the mount ns for runc too
			if state.networkNamespace != nil {
				var tmpSpec specs.Spec
				if err := state.networkNamespace.Set(&tmpSpec); err != nil {
					return fmt.Errorf("set network namespace: %w", err)
				}
				if tmpSpec.Linux != nil {
					for _, ns := range tmpSpec.Linux.Namespaces {
						if ns.Type == specs.NetworkNamespace {
							nsPath = ns.Path
							break
						}
					}
				}
			}
			if nsPath != "" {
				nsPathFD, err := unix.OpenTree(unix.AT_FDCWD, nsPath, unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC)
				if err != nil {
					return fmt.Errorf("open network namespace path %s: %w", nsPath, err)
				}
				nsPathFile = os.NewFile(uintptr(nsPathFD), "netns")
				defer nsPathFile.Close()
			}
		}

		var eg errgroup.Group
		eg.Go(func() error {
			if !isOldKernel {
				runtime.LockOSThread()

				// gotta CLONE_FS first to avoid EINVAL when setns'ing to another mount namespace
				if err := unix.Unshare(unix.CLONE_FS); err != nil {
					return fmt.Errorf("unshare fs attrs: %w", err)
				}
				// switch to the clean mount namespace free of leaks from other unrelated engine mounts
				if err := unix.Setns(int(c.CleanMntNS.Fd()), unix.CLONE_NEWNS); err != nil {
					return fmt.Errorf("setns clean mount namespace: %w", err)
				}
				// do a final unshare, forking from the clean mount namespace to get a final fully isolated mount namespace for runc
				if err := unix.Unshare(unix.CLONE_NEWNS); err != nil {
					return fmt.Errorf("unshare new mount namespace: %w", err)
				}

				defer func() {
					// best effort try to setns back to the host mount namespace so the go runtime can re-use this thread rather than
					// burning it off
					err := unix.Setns(int(c.HostMntNS.Fd()), unix.CLONE_NEWNS)
					if err != nil {
						slog.Error("failed to setns host mount namespace after container run", "err", err)
					} else {
						runtime.UnlockOSThread()
					}
				}()

				if err := unix.MoveMount(int(rootfsFile.Fd()), "", unix.AT_FDCWD, state.rootfsPath, unix.MOVE_MOUNT_F_EMPTY_PATH); err != nil {
					return fmt.Errorf("move mount rootfs %s: %w", state.rootfsPath, err)
				}
				rootfsFile.Close()

				if nsPathFile != nil {
					if err := unix.MoveMount(int(nsPathFile.Fd()), "", unix.AT_FDCWD, nsPath, unix.MOVE_MOUNT_F_EMPTY_PATH); err != nil {
						return fmt.Errorf("move mount network namespace %s: %w", nsPath, err)
					}
					nsPathFile.Close()
				}
			}

			return startWithTHP(state.procInfo.Meta.TransparentHugePages, started, func(started chan<- int) error {
				_, err := c.Runc.Run(ctx, state.id, bundle, &runc.CreateOpts{
					Started:       started,
					IO:            io,
					ConsoleSocket: consoleSocket,
					PidFile:       pidFile,
					ExtraFiles:    initFDs.files,
				})
				return err
			})
		})
		return eg.Wait()
	}

	runErr := c.callWithIO(ctx, state.procInfo, startedCallback, killer, runcCall)
	endWall := time.Now()
	if _, err := os.Stat(filepath.Join(c.Runc.Root, state.id)); errors.Is(err, os.ErrNotExist) {
		runtimeRemoved = true
	}
	// Scrub + bound the captured user command ONCE, only when a profile source is
	// active, and feed the SAME slice to both sinks below so native and OTel carry
	// a byte-identical argv. It rides only on the user processRun phase (where the
	// scalable self-time lives); a never-started exec emits no processRun and no argv.
	var profArgv []string
	if wcprof.Enabled(ctx) || dagql.OTelProfActive(ctx) {
		profArgv = execProfArgv(state)
	}
	// the native phases the OTel split's phase spans are emitted for
	var phaseOps execPhaseOps
	if wcprof.Enabled(ctx) {
		// split engine overhead (creating/starting the container) from the
		// user's process runtime
		endNS := wcprof.NowNS()
		outcome := wcprof.OutcomeOK
		if runErr != nil {
			outcome = wcprof.OutcomeError
		}
		if startedNS := profStartedNS.Load(); startedNS > 0 {
			phaseOps.containerStart = wcprof.RecordOp(ctx, wcprof.OpKindExecPhase, "exec.containerStart", wcprof.OpOpts{Ident: state.id}, profStartNS, startedNS, wcprof.OutcomeOK)
			processStartNS := startedNS
			if releasedNS := workloadReleasedNS(pidFile, startedNS, profStartedWall.Load()); releasedNS != 0 && releasedNS <= endNS {
				// runc creating the container, up to releasing the workload
				phaseOps.runtimeStart = wcprof.RecordOp(ctx, wcprof.OpKindExecPhase, "exec.runtimeStart", wcprof.OpOpts{Ident: state.id}, startedNS, releasedNS, wcprof.OutcomeOK)
				processStartNS = releasedNS
			}
			runID := wcprof.RecordOp(ctx, wcprof.OpKindExecPhase, "exec.processRun", wcprof.OpOpts{Ident: state.id, WorkType: wcprof.WorkTypeUser, Argv: profArgv}, processStartNS, endNS, outcome)
			phaseOps.processRun = runID
			if initStartedNS, spawnedNS, exitedNS, ok := initTiming.read(); ok {
				recordProcessRunSplit(ctx, runID, state.id, profArgv, processStartNS, endNS, initStartedNS, spawnedNS, exitedNS, outcome)
			}
		} else {
			phaseOps.containerStart = wcprof.RecordOp(ctx, wcprof.OpKindExecPhase, "exec.containerStart", wcprof.OpOpts{Ident: state.id}, profStartNS, endNS, outcome)
		}
	}
	// OTel exec split: the same containerStart/runtimeStart/processRun boundaries,
	// emitted as backdated children of the exec.run span so a slow user process
	// headlines as user work (work_type=user) rather than engine overhead.
	// emitOTelExecSplit self-gates on telemetry being active.
	var profStartedWallTime time.Time
	if ns := profStartedWall.Load(); ns > 0 {
		profStartedWallTime = time.Unix(0, ns)
	}
	var releasedWall time.Time
	if dagql.OTelProfActive(ctx) {
		releasedWall = workloadReleasedAt(pidFile, profStartedWallTime)
	}
	emitOTelExecSplit(ctx, state.id, profStartWall, profStartedWallTime, releasedWall, endWall, runErr, profArgv, phaseOps)
	state.memoryEvents = readExecMemoryEvents(ctx, state)
	if setExitMemoryEvents != nil && state.memoryEvents != nil {
		setExitMemoryEvents(*state.memoryEvents)
	}
	return exitError(ctx, state.exitCodePath, state.memoryEvents, runErr, state.procInfo.Meta.ValidExitCodes)
}

// runtimeBoundMount reports whether the container runtime, not the engine,
// binds a mount: the sub-mounts of /dev, which must come after the runtime's
// /dev tmpfs. The qemu emulator is at /dev/.dagger_qemu_emulator, the dagger
// CLI is under /dev/.dagger/ and /dev/pipes/ is used by heredoc processing.
func runtimeBoundMount(dest string) bool {
	return dest == DaggerQemuEmulatorMountPoint ||
		strings.HasPrefix(dest, DaggerCLIDir+"/") ||
		strings.HasPrefix(dest, "/dev/pipes/")
}

// withRuntimeBoundMountsOwn returns mounts with each runtime-bound mount's
// source hiding a shared read-only mount. The runtime binds those in a mount
// namespace forked from the one the engine started with, which doesn't see the
// shared mounts the engine makes later, so they get a mount of their own.
func withRuntimeBoundMountsOwn(mounts []executor.Mount) []executor.Mount {
	out := make([]executor.Mount, len(mounts))
	for i, m := range mounts {
		if runtimeBoundMount(m.Dest) {
			m.Src = ownMountable{m.Src}
		}
		out[i] = m
	}
	return out
}

// ownMountable is a mount source with only its own Mount.
type ownMountable struct {
	executor.Mountable
}

// hostedRequest is req, marked as served for a client this exec hosts, so the
// client's request spans name the exec as their causal parent.
func (manager *nestedClientTransportManager) hostedRequest(req *http.Request) *http.Request {
	if !manager.otelHostExec.ExecRun.IsValid() {
		return req
	}
	return req.WithContext(dagql.ContextWithOTelHostExec(req.Context(), manager.otelHostExec))
}

// setWcprofHostHeader names host, the exec a container runs in, on the
// container's telemetry exports, so the engine names the exec as the causal
// parent of the spans the container starts directly under its traceparent;
// with no host, it drops any such header the container sent.
func setWcprofHostHeader(h http.Header, host dagql.OTelHostExec) {
	h.Del(enginetel.WcprofHostHeader)
	if host.ExecRun.IsValid() && host.Propagated.IsValid() {
		h.Set(enginetel.WcprofHostHeader, enginetel.WcprofHostHeaderValue(host.Propagated.SpanID(), host.ExecRun.SpanID()))
	}
}
