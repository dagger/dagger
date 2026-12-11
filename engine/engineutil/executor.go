package engineutil

/*
The original implementation of this is derived from:
https://github.com/dagger/dagger/internal/buildkit/blob/08180a774253a8199ebdb629d21cd9f378a14419/executor/runcexecutor/executor.go
*/

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/containerd/console"
	runc "github.com/containerd/go-runc"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/engineutil/resources"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/dagger/dagger/internal/buildkit/executor"
	"github.com/dagger/dagger/internal/buildkit/executor/oci"
	gatewayapi "github.com/dagger/dagger/internal/buildkit/frontend/gateway/pb"
	"github.com/dagger/dagger/internal/buildkit/solver/pb"
	"github.com/dagger/dagger/internal/buildkit/util/bklog"
	"github.com/dagger/dagger/internal/buildkit/util/entitlements"
	"github.com/dagger/dagger/util/cleanups"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/runtime-spec/specs-go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
	"golang.org/x/sys/unix"
)

type ExecutionMetadata struct {
	// Internal execution initiated by dagger and not the user.
	// Used when executing the module runtime itself.
	Internal bool

	// UseRecipeIDsByDefault configures nested clients started by this exec to
	// resolve id() as recipe-form IDs unless explicitly requested otherwise.
	UseRecipeIDsByDefault bool

	CallDigest digest.Digest

	// hostname -> list of aliases
	HostAliases map[string][]string
	// If true, an alias whose target no longer resolves is left out of the
	// hosts file instead of failing the exec. Interactive execs set this: a
	// bound service that has already exited must not stop a terminal from
	// starting.
	//
	// omitempty keeps the serialized form, and therefore the cache keys, of
	// every other exec unchanged.
	SkipUnresolvableHostAliases bool `json:",omitempty"`
	// search domains to install prior to the session's domain
	ExtraSearchDomains []string

	RedirectStdinPath  string
	RedirectStdoutPath string
	RedirectStderrPath string
	// LogRedirectedOutput keeps redirected stdout/stderr in the exec's logs
	// too, for API views before v1.0.0. By default a redirected stream goes
	// only to its file.
	//
	// json:"-" like ProfArgs below: core derives it from the exec's opts on
	// every run, so it must not perturb an exec cache key.
	LogRedirectedOutput bool `json:"-"`

	SecretEnvNames  []string
	SecretFilePaths []string

	// SystemEnvNames lists env vars inherited from the engine container (see
	// SystemEnvEntry). An entry may carry a fallback value as "NAME=fallback".
	SystemEnvNames []string

	EnabledGPUs []string

	// If true, skip injecting dagger-init into the container.
	NoInit bool

	// If true, Dagger clients started in the container connect to the engine
	// as new sessions instead of as nested clients of the caller's session.
	//
	// omitempty keeps the serialized form, and therefore the cache keys, of
	// every other exec unchanged.
	DaggerInDaggerNewSession bool `json:",omitempty"`

	// ProfArgs is the fully-resolved user command (entrypoint + args), captured
	// in core at exec-run time BEFORE any engine shim (the QEMU emulator, the
	// executor's /.init) wraps it, so wall-clock profiling can headline the user's
	// real program (e.g. "go build") instead of a shim. It is read at the executor
	// emit site (executor_spec.go) by both the native recorder and the OTel source.
	//
	// json:"-" is load-bearing: ExecutionMetadata is JSON-serialized into exec
	// cache keys (dagql.SerializedString/DigestedSerializedString), and ProfArgs
	// must never perturb a cache key. It is excluded structurally here; it is also
	// set only at run time (after every execMD digest is computed), and the
	// core->executor hand-off is an in-process pointer (never re-serialized), so
	// excluding it from JSON cannot drop it before the emit.
	ProfArgs []string `json:"-"`

	// CacheMounts is the number of cache volume mounts the exec has, for the
	// "starting container" log line. Like ProfArgs it is set by core at run
	// time and json:"-", so it never perturbs a cache key.
	CacheMounts int `json:"-"`

	// UserFacingSpanCtx is the last user-facing (non-profiling) span of the API
	// call this exec runs under, captured in core at exec-setup time (see
	// dagql.UserFacingSpanContext). The executor injects IT as the container's
	// traceparent — not its own current span: the exec runs on a detached
	// execution context (shared/deduped, possibly lazily resumed) whose current
	// span is a profiling span (the call_exec twin / a resume span) and which
	// does not carry the caller's context mark, so only core still knows the
	// user-facing span. Everything the container emits (nested SDK client
	// spans, user process logs, returned Error origin extensions) parents to
	// the injected id, and telemetry parented to an unrendered passthrough span
	// vanishes from the row that should show it.
	//
	// json:"-" is load-bearing for the same reason as ProfArgs above: this
	// run-time-only value must never perturb an exec cache key, and the
	// core->executor hand-off is an in-process pointer, so excluding it from
	// JSON cannot drop it before use.
	UserFacingSpanCtx trace.SpanContext `json:"-"`

	// FunctionErrorFile gives the exec, a module entrypoint's module process,
	// a file to write its function's error to (FunctionErrorPathEnv), which
	// lands in the exec's meta mount. Set by core at run time; json:"-" for
	// the same reason as ProfArgs above: the file never enters a cache key.
	FunctionErrorFile bool `json:"-"`

	// CallerRecipe is the recipe digest of the cached call the exec runs
	// under (dagql.CallerRecipe), captured in core as the exec is set up. A
	// process in the exec makes its calls through the exec's nested client
	// under it, as a resolver makes its calls under its own call, unless the
	// exec is a function runtime's, whose client names the function call.
	// json:"-" for the same reason as ProfArgs: it is set at run time and
	// handed over in process, and must never perturb a cache key.
	CallerRecipe digest.Digest `json:"-"`

	// ReadScope is what the part reads made under the exec's call count as
	// (dagql.CurrentReadScope), captured and handed over like CallerRecipe:
	// the process's requests count as reads made under that call.
	ReadScope dagql.ReadScope `json:"-"`
	// ReadCollector collects what the function whose own code runs in the exec
	// reads of the commit it runs at (dagql.CurrentReadCollector): the calls
	// the process makes through its nested client are that function's direct
	// calls. It is captured and handed over like ReadScope, and is nil for an
	// exec that is not a function's module process.
	ReadCollector *dagql.ReadCollector `json:"-"`

	// WaitNode is the run, or the lazy evaluation, whose work runs the exec
	// (dagql.CurrentWaitNode), captured in core as the exec runs and handed over
	// like CallerRecipe: the waits of the process's requests are the waits of
	// that work, in the cache's wait graph.
	WaitNode dagql.WaitNode `json:"-"`

	// ObservedCollector takes what the exec's nested clients are handed
	// (dagql.ObservedCollector), handed over like CallerRecipe.
	ObservedCollector *dagql.ObservedCollector `json:"-"`

	// OnQuery, if set, is called for each query a Dagger client in the exec
	// makes, before it is served. Handed over like CallerRecipe.
	OnQuery func() `json:"-"`

	// ServiceAliases groups binding aliases by the address the running
	// service registered. These names contain session and module domains
	// and must never enter an exec cache key.
	ServiceAliases map[string][]string `json:"-"`

	// ContentPreferredDigest returns the content-preferred digest of the call
	// that owns this execution. The executor reads it when the execution ends,
	// when the inputs are evaluated, and records it on exec.run.
	//
	// json:"-" is load-bearing for the same reason as ProfArgs above: this
	// run-time-only value must never perturb an exec cache key.
	ContentPreferredDigest func() digest.Digest `json:"-"`
}

// SystemEnvEntry returns a SystemEnvNames entry for the env var name. With a
// fallback, the entry is "name=fallback": an env var name cannot contain "=",
// so entries without a fallback keep their old form.
func SystemEnvEntry(name string, fallback *string) string {
	if fallback == nil {
		return name
	}
	return name + "=" + *fallback
}

// systemEnvPrefix prefixes the engine's own environment variables that set
// the system env variables of its execs.
const systemEnvPrefix = "_DAGGER_ENGINE_SYSTEMENV_"

// SystemEnvValue is the value the engine sets for the system env variable
// name, as an exec without its own value gets it.
func SystemEnvValue(name string) (string, bool) {
	return os.LookupEnv(systemEnvPrefix + name)
}

// goModuleEnvNames are the system env variables every exec gets from an engine
// that sets them, as it gets the engine's HTTP proxies: where the go command
// downloads modules from depends on the engine's network, and the code that
// downloads them is often a module its caller can't change. Like the HTTP
// proxies they are not in an exec's cache key: go.sum decides what a download
// holds.
var goModuleEnvNames = []string{
	"GOPROXY",
	"GOPRIVATE",
	"GONOPROXY",
	"GOSUMDB",
	"GONOSUMDB",
}

// ExecSlot is an exec's place under the engine's max parallelism. The exec
// gives it up as soon as its command calls the Dagger API, because from then
// on it mostly waits on the work it asked for, which may need slots of its own.
type ExecSlot struct {
	sem  *semaphore.Weighted
	once sync.Once
}

// AcquireExecSlot waits for a free slot if the engine limits how many execs
// run at once, and returns nil if it doesn't.
func (c *Client) AcquireExecSlot(ctx context.Context) (*ExecSlot, error) {
	if c.ParallelismSem == nil {
		return nil, nil
	}
	if err := c.ParallelismSem.Acquire(ctx, 1); err != nil {
		return nil, fmt.Errorf("wait for exec slot: %w", context.Cause(ctx))
	}
	return &ExecSlot{sem: c.ParallelismSem}, nil
}

// Release gives the slot back. It can be called more than once, and on nil.
func (slot *ExecSlot) Release() {
	if slot == nil {
		return
	}
	slot.once.Do(func() {
		slot.sem.Release(1)
	})
}

func (c *Client) Run(
	ctx context.Context,
	id string,
	rootMount executor.Mount,
	mounts []executor.Mount,
	procInfo executor.ProcessInfo,
	slot *ExecSlot,
	started chan<- struct{},
	causeCtx trace.SpanContext,
	execMD *ExecutionMetadata,
	sessionID string,
	callerClientID string,
	nestedClientMetadata *engine.ClientMetadata,
	nestedClientModule dagql.AnyObjectResult,
	nestedClientFunctionCall dagql.Typed,
) (rerr error) {
	if id == "" {
		id = rand.Text()
	}

	if err := c.validateEntitlements(procInfo.Meta); err != nil {
		return err
	}

	state := newExecState(
		id,
		&procInfo,
		rootMount,
		mounts,
		started,
		causeCtx,
		execMD,
		sessionID,
		callerClientID,
		nestedClientMetadata,
		nestedClientModule,
		nestedClientFunctionCall,
	)
	state.slot = slot

	execIdent := state.id
	if execMD != nil && execMD.CallDigest != "" {
		execIdent = execMD.CallDigest.String()
	}

	var execOp *wcprof.Op
	if wcprof.Enabled(ctx) {
		ctx, execOp = wcprof.BeginOp(ctx, wcprof.OpKindExec, "exec.run", wcprof.OpOpts{
			Ident:    execIdent,
			ClientID: callerClientID,
		})
		state.profExecOpID = execOp.ID()
	}
	state.profUsageWanted = wcprof.Enabled(ctx) || dagql.OTelProfActive(ctx)
	// OTel analog of execOp: exec.run nests the container run under
	// the withExec call_exec span (or the service exec span) via the propagated
	// ctx, so the offline loader reconstructs the same exec shape from a Cloud
	// trace. Gated only on telemetry being active, independent of wcprof. The
	// traceparent a container gets names the call, not exec.run, so its nested
	// clients' spans name exec.run as their causal parent instead (wcprof.parent,
	// via otelExecRunSpanCtx), as native links them to execOp.
	var execRunSpan trace.Span
	if dagql.OTelProfActive(ctx) {
		var attrs []attribute.KeyValue
		if enginetel.HasWorkloadReadings(ctx) {
			attrs = append(attrs,
				attribute.Bool(enginetel.ExecutionInternalAttr, execMD != nil && execMD.Internal),
			)
		}
		ctx, execRunSpan = beginOTelExecRun(ctx, execIdent, attrs...)
		dagql.RecordOpSpan(execOp, execRunSpan)
		state.otelExecRunSpanCtx = execRunSpan.SpanContext()
	}
	err := c.run(ctx, state,
		namedSetupFunc{"setupNetwork", c.setupNetwork},
		namedSetupFunc{"injectInit", c.injectInit},
		namedSetupFunc{"injectDaggerCLI", c.injectDaggerCLI},
		namedSetupFunc{"generateBaseSpec", c.generateBaseSpec},
		namedSetupFunc{"filterEnvs", c.filterEnvs},
		namedSetupFunc{"setupRootfs", c.setupRootfs},
		namedSetupFunc{"setUserGroup", c.setUserGroup},
		namedSetupFunc{"setExitCodePath", c.setExitCodePath},
		namedSetupFunc{"setupStdio", c.setupStdio},
		namedSetupFunc{"setupOTel", c.setupOTel},
		namedSetupFunc{"setupSecretScrubbing", c.setupSecretScrubbing},
		namedSetupFunc{"setProxyEnvs", c.setProxyEnvs},
		namedSetupFunc{"enableGPU", c.enableGPU},
		namedSetupFunc{"createCWD", c.createCWD},
		namedSetupFunc{"setupNestedClient", c.setupNestedClient},
		namedSetupFunc{"setupNewSessionEndpoint", c.setupNewSessionEndpoint},
		namedSetupFunc{"installCACerts", c.installCACerts},
		namedSetupFunc{"runContainer", c.runContainer},
	)
	execOp.EndErr(err)
	if execRunSpan != nil {
		setExecUsageAttrs(execRunSpan, state)
		setExecMemoryEventsAttrs(execRunSpan, state)
		recordExecContentPreferredDigest(execRunSpan, execMD)
		endOTelExecRun(execRunSpan, &err)
	}
	return err
}

// recordExecContentPreferredDigest stamps the owning call's final
// content-preferred digest on exec.run. The execution has
// ended, so every input it mounted is evaluated and has any content identity
// it will learn; a digest read at call completion can predate that.
func recordExecContentPreferredDigest(span trace.Span, execMD *ExecutionMetadata) {
	if execMD == nil || execMD.ContentPreferredDigest == nil {
		return
	}
	if dig := execMD.ContentPreferredDigest(); dig != "" {
		span.SetAttributes(attribute.String(telemetryattrs.ExecutionContentPreferredDigestAttr, dig.String()))
	}
}

// cleanupStepName is the profiling step of the exec cleanup named name:
// "exec.cleanup." and the name, without a mount target it ends with, so
// the steps' names stay a bounded set.
func cleanupStepName(name string) string {
	if i := strings.Index(name, " /"); i >= 0 {
		name = name[:i]
	}
	return "exec.cleanup." + name
}

// namedSetupFunc pairs an executor setup phase with a stable name used for
// profiling and logging.
type namedSetupFunc struct {
	name string
	fn   executorSetupFunc
}

func (c *Client) run(
	ctx context.Context,
	state *execState,
	setupFuncs ...namedSetupFunc,
) (rerr error) {
	c.runningMu.Lock()
	c.running[state.id] = state
	c.runningMu.Unlock()
	defer func() {
		c.runningMu.Lock()
		delete(c.running, state.id)
		c.runningMu.Unlock()

		close(state.done)
		runCleanups := state.cleanups.Run
		if wcprof.Enabled(ctx) {
			// A profiled exec records each cleanup as a step.
			runCleanups = func() error {
				return state.cleanups.RunEach(func(name string, cleanup cleanups.CleanupF) error {
					_, step := dagql.BeginStep(ctx, cleanupStepName(name))
					err := cleanup()
					step.End(err)
					return err
				})
			}
		}
		if err := runCleanups(); err != nil {
			bklog.G(ctx).Errorf("executor run failed to cleanup: %v", err)
			rerr = errors.Join(rerr, &ExecCleanupError{Err: err})
		}
		state.doneErr = rerr

		if state.startedCh != nil {
			state.startedOnce.Do(func() {
				close(state.startedCh)
			})
		}
	}()

	profiling := wcprof.Enabled(ctx)
	for _, f := range setupFuncs {
		phaseCtx := ctx
		var phaseOp *wcprof.Op
		if profiling {
			phaseCtx, phaseOp = wcprof.BeginOp(ctx, wcprof.OpKindExecPhase, "exec."+f.name, wcprof.OpOpts{
				Ident: state.id,
			})
		}
		err := f.fn(phaseCtx, state)
		phaseOp.EndErr(err)
		if err != nil {
			bklog.G(ctx).WithError(err).Error("executor run")
			return err
		}
	}

	return nil
}

// Namespaced is something that has Linux namespaces set up.
// Currently this is either a full-blown container or just a raw
// network namespace that's setns'd into to support service tunneling
// and similar.
type Namespaced interface {
	NamespaceID() string
	Release(context.Context) error
}

// NewDirectNS creates a namespace, that's externally managed.
func NewDirectNS(id string) Namespaced {
	return &networkNamespace{
		id:      id,
		cleanup: &cleanups.Cleanups{},
	}
}

type networkNamespace struct {
	id      string
	cleanup *cleanups.Cleanups
}

var _ Namespaced = (*networkNamespace)(nil)

func (n *networkNamespace) NamespaceID() string {
	return n.id
}

func (n *networkNamespace) Release(_ context.Context) error {
	return n.cleanup.Run()
}

func (c *Client) newNetNS(ctx context.Context, hostname string) (_ *networkNamespace, rerr error) {
	provider, ok := c.NetworkProviders[pb.NetMode_UNSET] // get default CNI provider
	if !ok {
		return nil, fmt.Errorf("no default network provider found")
	}

	cleanup := &cleanups.Cleanups{}
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, cleanup.Run())
		}
	}()

	netNS, err := provider.New(ctx, hostname)
	if err != nil {
		return nil, fmt.Errorf("failed to create network namespace: %w", err)
	}
	cleanup.Add("close netns", netNS.Close)

	state := &execState{
		done:             make(chan struct{}),
		networkNamespace: netNS,
		cleanups:         cleanup,
	}
	cleanup.Add("mark run state done", cleanups.Infallible(func() {
		close(state.done)
	}))

	id := rand.Text()
	c.runningMu.Lock()
	c.running[id] = state
	c.runningMu.Unlock()
	cleanup.Add("delete run state", cleanups.Infallible(func() {
		c.runningMu.Lock()
		delete(c.running, id)
		c.runningMu.Unlock()
	}))

	return &networkNamespace{
		id:      id,
		cleanup: cleanup,
	}, nil
}

func (c *Client) Exec(ctx context.Context, id string, process executor.ProcessInfo) (err error) {
	if err := c.validateEntitlements(process.Meta); err != nil {
		return err
	}

	// first verify the container is running, if we get an error assume the container
	// is in the process of being created and check again every 100ms or until
	// context is canceled.
	var runcState *runc.Container
	var execState *execState
	for {
		c.runningMu.RLock()
		var ok bool
		execState, ok = c.running[id]
		c.runningMu.RUnlock()
		if !ok {
			return fmt.Errorf("container %s not found", id)
		}

		runcState, _ = c.Runc.State(ctx, id)
		if runcState != nil && runcState.Status == "running" {
			break
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-execState.done:
			if execState.doneErr == nil {
				return fmt.Errorf("container %s has stopped", id)
			}
			return fmt.Errorf("container %s has exited with error: %w", id, execState.doneErr)
		case <-time.After(100 * time.Millisecond):
		}
	}

	// load default process spec (for Env, Cwd etc) from bundle
	spec, err := readBundleSpec(runcState.Bundle)
	if err != nil {
		return err
	}

	spec.Process.Terminal = process.Meta.Tty
	spec.Process.Args = process.Meta.Args
	if process.Meta.Cwd != "" {
		spec.Process.Cwd = process.Meta.Cwd
	}

	if len(process.Meta.Env) > 0 {
		spec.Process.Env = process.Meta.Env
		if execState.hasDaggerCLI() {
			spec.Process.Env = appendDaggerCLIToPath(spec.Process.Env)
		}
	}

	if process.Meta.User != "" {
		uid, gid, sgids, err := oci.GetUser(runcState.Rootfs, process.Meta.User)
		if err != nil {
			return err
		}
		spec.Process.User = specs.User{
			UID:            uid,
			GID:            gid,
			AdditionalGids: sgids,
		}
	}

	err = c.exec(ctx, id, spec.Process, process, nil)
	return exitError(ctx, "", nil, err, process.Meta.ValidExitCodes)
}

func (c *Client) exec(ctx context.Context, id string, specsProcess *specs.Process, process executor.ProcessInfo, started func()) error {
	killer, err := newExecProcKiller(c.Runc, id)
	if err != nil {
		return fmt.Errorf("failed to initialize process killer: %w", err)
	}
	defer killer.Cleanup()

	return c.callWithIO(ctx, &process, started, killer, func(ctx context.Context, started chan<- int, io runc.IO, consoleSocket runc.ConsoleSocket, pidfile string) error {
		return startWithTHP(process.Meta.TransparentHugePages, started, func(started chan<- int) error {
			return c.Runc.Exec(ctx, id, *specsProcess, &runc.ExecOpts{
				Started:       started,
				IO:            io,
				ConsoleSocket: consoleSocket,
				PidFile:       pidfile,
			})
		})
	})
}

func (c *Client) validateEntitlements(meta executor.Meta) error {
	return c.Entitlements.Check(entitlements.Values{
		NetworkHost:      meta.NetMode == pb.NetMode_HOST,
		SecurityInsecure: meta.SecurityMode == pb.SecurityMode_INSECURE,
	})
}

// exitError reports how a process ended. memoryEvents, when set, are the
// memory events of the process's execution, where an OOM kill is detected.
func exitError(ctx context.Context, exitCodePath string, memoryEvents *resources.MemoryEvents, err error, validExitCodes []int) error {
	exitErr := &gatewayapi.ExitError{ExitCode: uint32(gatewayapi.UnknownExitStatus), Err: err}

	if err == nil {
		exitErr.ExitCode = 0
	} else {
		var runcExitError *runc.ExitError
		if errors.As(err, &runcExitError) {
			exitErr = &gatewayapi.ExitError{ExitCode: uint32(runcExitError.Status)}
		}
		detectOOM(memoryEvents, exitErr)
	}

	if exitCodePath != "" {
		if err := os.WriteFile(exitCodePath, fmt.Appendf(nil, "%d", exitErr.ExitCode), 0o600); err != nil {
			bklog.G(ctx).Errorf("failed to write exit code %d to %s: %v", exitErr.ExitCode, exitCodePath, err)
		}
	}

	trace.SpanFromContext(ctx).AddEvent(
		"Container exited",
		trace.WithAttributes(attribute.Int("exit.code", int(exitErr.ExitCode))),
	)

	if validExitCodes == nil {
		// no exit codes specified, so only 0 is allowed
		if exitErr.ExitCode == 0 {
			return nil
		}
	} else {
		// exit code in allowed list, so exit cleanly
		if slices.Contains(validExitCodes, int(exitErr.ExitCode)) {
			return nil
		}
	}

	select {
	case <-ctx.Done():
		exitErr.Err = fmt.Errorf("%s: %w", exitErr.Error(), context.Cause(ctx))
		return exitErr
	default:
		return exitErr
	}
}

// detectOOM says in exitErr when the kernel's OOM killer killed a process of
// the execution whose memory events are given. They count the kills in the
// execution's cgroup and all its descendants, including the container's
// cgroup that the runtime has already removed.
func detectOOM(memoryEvents *resources.MemoryEvents, exitErr *gatewayapi.ExitError) {
	if memoryEvents != nil && memoryEvents.OOMKill > 0 {
		exitErr.Err = fmt.Errorf("exit code: %d: out of memory: the kernel's OOM killer killed a process", exitErr.ExitCode)
	}
}

type forwardIO struct {
	stdin          io.ReadCloser
	stdout, stderr io.WriteCloser
}

func (s *forwardIO) Close() error {
	return nil
}

func (s *forwardIO) Set(cmd *exec.Cmd) {
	cmd.Stdin = s.stdin
	cmd.Stdout = withPooledCopy(s.stdout)
	cmd.Stderr = withPooledCopy(s.stderr)
}

// os/exec copies a process's output into a writer that isn't an *os.File
// with io.Copy, which allocates a 32 KiB buffer for each stream of every
// container run. withPooledCopy gives such a writer a ReadFrom that copies
// through a pooled buffer instead; nil and *os.File writers are left as
// they are, for os/exec to handle itself.
func withPooledCopy(w io.WriteCloser) io.Writer {
	if w == nil {
		return nil
	}
	if f, ok := w.(*os.File); ok {
		return f
	}
	return pooledCopyWriter{w}
}

var outputCopyBufPool = sync.Pool{New: func() any {
	buf := make([]byte, 32<<10)
	return &buf
}}

type pooledCopyWriter struct{ io.Writer }

func (w pooledCopyWriter) ReadFrom(r io.Reader) (int64, error) {
	buf := outputCopyBufPool.Get().(*[]byte)
	defer outputCopyBufPool.Put(buf)
	return io.CopyBuffer(w.Writer, r, *buf)
}

func (s *forwardIO) Stdin() io.WriteCloser {
	return nil
}

func (s *forwardIO) Stdout() io.ReadCloser {
	return nil
}

func (s *forwardIO) Stderr() io.ReadCloser {
	return nil
}

// newRunProcKiller returns an abstraction for sending SIGKILL to the
// process inside the container initiated from `runc run`.
func newRunProcKiller(runC *runc.Runc, id string) procKiller {
	return procKiller{runC: runC, id: id}
}

// newExecProcKiller returns an abstraction for sending SIGKILL to the
// process inside the container initiated from `runc exec`.
func newExecProcKiller(runC *runc.Runc, id string) (procKiller, error) {
	// for `runc exec` we need to create a pidfile and read it later to kill
	// the process
	tdir, err := os.MkdirTemp("", "runc")
	if err != nil {
		return procKiller{}, fmt.Errorf("failed to create directory for runc pidfile: %w", err)
	}

	return procKiller{
		runC:    runC,
		id:      id,
		pidfile: filepath.Join(tdir, "pidfile"),
		cleanup: func() {
			os.RemoveAll(tdir)
		},
	}, nil
}

type procKiller struct {
	runC    *runc.Runc
	id      string
	pidfile string
	cleanup func()
}

// Cleanup will delete any tmp files created for the pidfile allocation
// if this killer was for a `runc exec` process.
func (k procKiller) Cleanup() {
	if k.cleanup != nil {
		k.cleanup()
	}
}

// Kill will send SIGKILL to the process running inside the container.
func (k procKiller) Kill(ctx context.Context) error {
	return k.Signal(ctx, syscall.SIGKILL)
}

// Signal will send sig to the process running inside the container.
// If the process was created by `runc run` then we will use `runc kill`,
// which signals the container's init, otherwise for `runc exec` we will read
// the pid from a pidfile and then send the signal directly that process.
func (k procKiller) Signal(ctx context.Context, sig syscall.Signal) (err error) {
	bklog.G(ctx).Tracef("sending %s to process in container %s", sig, k.id)
	defer func() {
		if err != nil {
			bklog.G(ctx).Errorf("failed to send %s to process in container id %s: %+v", sig, k.id, err)
		}
	}()

	// this timeout is generally a no-op, the Kill ctx should already have a
	// shorter timeout but here as a fail-safe for future refactoring.
	ctx, cancel := context.WithCancelCause(ctx)
	ctx, _ = context.WithTimeoutCause(ctx, 10*time.Second, context.DeadlineExceeded)
	defer cancel(nil)

	if k.pidfile == "" {
		// for `runc run` process we use `runc kill` to signal the process
		return k.runC.Kill(ctx, k.id, int(sig), nil)
	}

	// `runc exec` will write the pidfile a few milliseconds after we
	// get the runc pid via the startedCh, so we might need to retry until
	// it appears in the edge case where we want to kill a process
	// immediately after it was created.
	// crun creates the file before writing the pid into it, so an empty file
	// is retried like a missing one.
	var pidData []byte
	for {
		pidData, err = os.ReadFile(k.pidfile)
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("failed to read pidfile from the runtime: %w", err)
		}
		if err == nil && len(strings.TrimSpace(string(pidData))) > 0 {
			break
		}
		select {
		case <-ctx.Done():
			return errors.New("context cancelled before the runtime wrote the pidfile")
		case <-time.After(10 * time.Millisecond):
		}
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidData)))
	if err != nil {
		return fmt.Errorf("read invalid pid from pidfile: %w", err)
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		// error only possible on non-unix hosts
		return fmt.Errorf("failed to find process for pid %d from pidfile: %w", pid, err)
	}
	defer process.Release()
	return process.Signal(sig)
}

// procHandle is to track the process so we can send signals to it
// and handle graceful shutdown.
type procHandle struct {
	// this is for the runc process (not the process in-container)
	monitorProcess *os.Process
	ready          chan struct{}
	ended          chan struct{}
	shutdown       func(error)
	// this this only used when the request context is canceled and we need
	// to kill the in-container process.
	killer procKiller
}

// runcProcessHandle will create a procHandle that will be monitored, where
// on ctx.Done the in-container process will receive a SIGKILL, preceded by a
// SIGTERM when gracefulStop asks for one (see Opts.GracefulStop).  The
// returned context should be used for the go-runc.(Run|Exec) invocations.
// The returned context will only be canceled in the case where the request
// context is canceled and we are unable to send the SIGKILL to the
// in-container process. The goal is to allow for runc to gracefully shutdown
// when the request context is cancelled.
func runcProcessHandle(ctx context.Context, killer procKiller, gracefulStop func() (time.Time, <-chan struct{}, func())) (*procHandle, context.Context) {
	runcCtx, cancel := context.WithCancelCause(context.Background())
	p := &procHandle{
		ready:    make(chan struct{}),
		ended:    make(chan struct{}),
		shutdown: cancel,
		killer:   killer,
	}
	// preserve the logger on the context used for the runc process handling
	runcCtx = bklog.WithLogger(runcCtx, bklog.G(ctx))

	go func() {
		// Wait for pid, even if ctx is already done: a runtime that starts after
		// that still has to be killed.
		select {
		case <-p.ended:
			return // nothing to kill
		case <-p.ready:
		}

		terminated := false
		for {
			select {
			case <-ctx.Done():
				if !terminated {
					terminated = true
					if p.terminate(ctx, gracefulStop) {
						return
					}
				}
				killCtx, timeout := context.WithCancelCause(context.Background())
				killCtx, _ = context.WithTimeoutCause(killCtx, 7*time.Second, context.DeadlineExceeded)
				if err := p.killer.Kill(killCtx); err != nil {
					// If kill fails with "container not running", the container is already dead
					// Short-circuit to prevent infinite loop
					if strings.Contains(err.Error(), "container not running") {
						bklog.G(ctx).Debug("container already dead, stopping kill loop")
						cancel(context.Cause(ctx))
						timeout(context.Canceled)
						return
					}
					select {
					case <-killCtx.Done():
						cancel(context.Cause(ctx))
						timeout(context.Canceled)
						return
					default:
					}
				}
				timeout(context.Canceled)
				select {
				case <-time.After(50 * time.Millisecond):
				case <-p.ended:
					return
				}
			case <-p.ended:
				return
			}
		}
	}()

	return p, runcCtx
}

// terminate sends the in-container process SIGTERM when gracefulStop asks
// for a graceful stop, and waits for it to exit until the stop's deadline or
// force. It reports whether the process exited, so no SIGKILL is needed.
func (p *procHandle) terminate(ctx context.Context, gracefulStop func() (time.Time, <-chan struct{}, func())) bool {
	if gracefulStop == nil {
		return false
	}
	deadline, force, done := gracefulStop()
	if deadline.IsZero() {
		return false
	}
	defer done()
	wait := time.Until(deadline)
	if wait <= 0 {
		return false
	}
	signalCtx, cancel := context.WithTimeoutCause(context.Background(), 7*time.Second, context.DeadlineExceeded)
	err := p.killer.Signal(signalCtx, syscall.SIGTERM)
	cancel()
	if err != nil {
		return false
	}
	bklog.G(ctx).Debugf("sent SIGTERM to process in container %s; SIGKILL in %s", p.killer.id, wait)
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-p.ended:
		return true
	case <-timer.C:
	case <-force:
	}
	return false
}

// Release will free resources with a procHandle.
func (p *procHandle) Release() {
	close(p.ended)
	if p.monitorProcess != nil {
		p.monitorProcess.Release()
	}
}

// Shutdown should be called after the runc process has exited. This will allow
// the signal handling and tty resize loops to exit, terminating the
// goroutines.
func (p *procHandle) Shutdown() {
	if p.shutdown != nil {
		p.shutdown(context.Canceled)
	}
}

// WaitForReady will wait until we have received the runc pid via the go-runc
// Started channel, or until the request context is canceled.  This should
// return without errors before attempting to send signals to the runc process.
func (p *procHandle) WaitForReady(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-p.ready:
		return nil
	}
}

// WaitForStart will record the runc pid reported by go-runc via the channel.
// If the started callback is non-nil it will be called after receiving the pid.
// There is no deadline: starting can legitimately be slow, and canceling ctx
// would fail the exec. ctx ends when the runtime call returns, so this doesn't
// outlive a runtime that never started.
func (p *procHandle) WaitForStart(ctx context.Context, startedCh <-chan int, started func()) error {
	select {
	case <-ctx.Done():
		return errors.New("go-runc started message never received")
	case runcPid, ok := <-startedCh:
		if !ok {
			return errors.New("go-runc failed to send pid")
		}
		if started != nil {
			started()
		}
		var err error
		p.monitorProcess, err = os.FindProcess(runcPid)
		if err != nil {
			// error only possible on non-unix hosts
			return fmt.Errorf("failed to find runc process %d: %w", runcPid, err)
		}
		close(p.ready)
	}
	return nil
}

// handleSignals will wait until the procHandle is ready then will
// send each signal received on the channel to the runc process (not directly
// to the in-container process)
func handleSignals(ctx context.Context, runcProcess *procHandle, signals <-chan syscall.Signal) error {
	if signals == nil {
		return nil
	}
	err := runcProcess.WaitForReady(ctx)
	if err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case sig := <-signals:
			if sig == syscall.SIGKILL {
				// never send SIGKILL directly to runc, it needs to go to the
				// process in-container
				if err := runcProcess.killer.Kill(ctx); err != nil {
					return err
				}
				continue
			}
			if err := runcProcess.monitorProcess.Signal(sig); err != nil {
				bklog.G(ctx).Errorf("failed to signal %s to process: %s", sig, err)
				return err
			}
		}
	}
}

// ttyDrainTimeout bounds how long a TTY process's remaining output is drained
// after the runtime exits, in case something else, such as a background job,
// still holds its terminal open. A variable so tests can shorten it.
var ttyDrainTimeout = 5 * time.Second

type runcCall func(ctx context.Context, started chan<- int, io runc.IO, consoleSocket runc.ConsoleSocket, pidfile string) error

func (c *Client) callWithIO(ctx context.Context, process *executor.ProcessInfo, started func(), killer procKiller, call runcCall) error {
	runcProcess, ctx := runcProcessHandle(ctx, killer, c.GracefulStop)
	defer runcProcess.Release()

	eg, ctx := errgroup.WithContext(ctx)
	defer func() {
		if err := eg.Wait(); err != nil && !errors.Is(err, context.Canceled) {
			bklog.G(ctx).Errorf("runc process monitoring error: %s", err)
		}
	}()
	defer runcProcess.Shutdown()

	startedCh := make(chan int, 1)
	eg.Go(func() error {
		return runcProcess.WaitForStart(ctx, startedCh, started)
	})

	eg.Go(func() error {
		return handleSignals(ctx, runcProcess, process.Signal)
	})

	if !process.Meta.Tty {
		return call(ctx, startedCh, &forwardIO{stdin: process.Stdin, stdout: process.Stdout, stderr: process.Stderr}, nil, killer.pidfile)
	}

	// The runtime creates the process's terminal and sends us its master over
	// this socket, so we copy, resize and drain it ourselves. Without one,
	// crun relays the terminal itself and stops as soon as the process exits,
	// dropping output it has not relayed yet: for a quick command, often all
	// of it.
	consoleSocket, err := runc.NewTempConsoleSocket()
	if err != nil {
		return fmt.Errorf("create console socket: %w", err)
	}
	masterCh := make(chan *os.File, 1)
	receiverDone := make(chan struct{})
	go func() {
		defer close(receiverDone)
		defer close(masterCh)
		received, err := consoleSocket.ReceiveMaster()
		if err != nil {
			// the socket was closed before the runtime sent a terminal
			return
		}
		master, err := pollableTerminal(received)
		if err != nil {
			bklog.G(ctx).Errorf("failed to set up tty: %s", err)
			return
		}
		masterCh <- master
	}()

	callDone := make(chan struct{})
	ttyDone := make(chan struct{})
	var callErr error
	defer func() {
		close(callDone)
		var exitErr *runc.ExitError
		if callErr == nil || errors.As(callErr, &exitErr) {
			// The process likely ran, so the runtime sent its terminal
			// first, but accepting it may still be pending; closing the
			// socket first would drop it. An exit error can also mean the
			// runtime itself failed before sending one; then this waits out
			// the bound.
			select {
			case <-receiverDone:
			case <-time.After(ttyDrainTimeout):
				bklog.G(ctx).Warnf("tty not received after %s", ttyDrainTimeout)
			}
		}
		consoleSocket.Close()
		if process.Stdin != nil {
			process.Stdin.Close()
		}
		<-ttyDone
	}()

	eg.Go(func() error {
		defer close(ttyDone)

		// Keep the latest resize until the terminal exists, so the initial
		// size is applied as soon as it does.
		var pending *executor.WinSize
		var master *os.File
		for master == nil {
			select {
			case m, ok := <-masterCh:
				if !ok {
					return nil
				}
				master = m
			case resize := <-process.Resize:
				pending = &resize
			}
		}
		defer master.Close()

		applySize := func(resize executor.WinSize) {
			if err := resizeTerminal(master, resize); err != nil {
				bklog.G(ctx).Errorf("failed to resize tty: %s", err)
			}
		}
		if pending != nil {
			applySize(*pending)
		}

		if process.Stdin != nil {
			eg.Go(func() error {
				_, err := io.Copy(master, process.Stdin)
				// stdin might be a pipe, so this is like EOF; the terminal may
				// also be closed first, once the process is done with it
				if errors.Is(err, io.ErrClosedPipe) || errors.Is(err, os.ErrClosed) {
					return nil
				}
				return err
			})
		}

		stdout := io.Discard
		if process.Stdout != nil {
			stdout = process.Stdout
		}
		stdoutDone := make(chan struct{})
		eg.Go(func() error {
			defer close(stdoutDone)
			_, err := io.Copy(stdout, master)
			// the read fails with EIO once the process and everything else
			// holding its terminal have closed it, or once we close the master
			if errors.Is(err, syscall.EIO) || errors.Is(err, os.ErrClosed) {
				return nil
			}
			return err
		})

		for {
			select {
			case resize := <-process.Resize:
				applySize(resize)
			case <-stdoutDone:
				return nil
			case <-callDone:
				// The process has exited. Drain what it printed before
				// closing the terminal.
				select {
				case <-stdoutDone:
				case <-time.After(ttyDrainTimeout):
					bklog.G(ctx).Warnf("tty output not drained after %s", ttyDrainTimeout)
				}
				return nil
			}
		}
	})

	callErr = call(ctx, startedCh, &forwardIO{}, consoleSocket, killer.pidfile)
	return callErr
}

// pollableTerminal returns the terminal master the runtime sent as a file
// whose I/O goes through Go's poller, so closing it interrupts a pending read.
// The runtime sends a blocking descriptor: closing that would leave a read
// stuck for as long as anything, such as a background job, holds the terminal
// open.
func pollableTerminal(received console.Console) (*os.File, error) {
	defer received.Close()
	// Duplicate with close-on-exec set atomically, so no process started
	// meanwhile can inherit the terminal.
	fd, err := unix.FcntlInt(received.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("dup tty: %w", err)
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("set tty non-blocking: %w", err)
	}
	// NewFile makes a non-blocking descriptor pollable.
	return os.NewFile(uintptr(fd), "tty"), nil
}

// resizeTerminal sets a terminal's window size without taking it out of the
// poller, which (*os.File).Fd would do.
func resizeTerminal(f *os.File, size executor.WinSize) error {
	conn, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var ioctlErr error
	err = conn.Control(func(fd uintptr) {
		ioctlErr = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{
			Row: uint16(size.Rows),
			Col: uint16(size.Cols),
		})
	})
	if err != nil {
		return err
	}
	return ioctlErr
}

type nopCloser struct {
	io.Writer
}

func (nopCloser) Close() error { return nil }

// ContextForRequests returns ctx carrying what the requests of a process in the
// exec are made under: the exec's call as their caller, what their part reads
// count as, the collector of what they read, what they are handed
// (dagql.WithObservedCollector), and the work that runs the exec. Metadata that
// has none of them leaves ctx as it is.
func (md *ExecutionMetadata) ContextForRequests(ctx context.Context) context.Context {
	if md == nil {
		return ctx
	}
	if md.CallerRecipe != "" {
		ctx = dagql.ContextWithCallerRecipe(ctx, md.CallerRecipe)
	}
	ctx = dagql.ContextWithReadScope(ctx, md.ReadScope)
	if rc := md.ReadCollector; rc != nil {
		// The function's own code runs in the exec's process.
		ctx = dagql.ContextWithReadCollector(ctx, rc)
	}
	ctx = dagql.WithObservedCollector(ctx, md.ObservedCollector)
	return dagql.ContextWithWaitNode(ctx, md.WaitNode)
}
