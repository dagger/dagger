// Package macexec executes a workspace action against one leased Buildbarn worker.
package macexec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	rc "github.com/bazelbuild/remote-apis-sdks/go/pkg/client"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/command"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/digest"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/filemetadata"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/outerr"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/rexec"
	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/dagger/dagger/engine/session/mac"
	"github.com/dagger/dagger/internal/buildkit/session/sshforward"
	telemetry "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

type Action struct {
	Args, Outputs    []string
	Workdir          string
	Env              map[string]string
	ServiceEndpoints map[string]ServiceEndpoint `json:",omitempty"`
	SkipCache        bool
	FullWorkspace    bool   `json:",omitempty"`
	Root             string `json:",omitempty"`
	TimeoutSeconds   int    `json:",omitempty"`
}

// AcquireError is a provider rejection before a Mac ran the action.
type AcquireError struct{ Err error }

func (e *AcquireError) Error() string { return e.Err.Error() }
func (e *AcquireError) Unwrap() error { return e.Err }

func LocalPath(p string, allowRoot bool) error {
	if p == "." && allowRoot {
		return nil
	}
	if p == "" || p == "." || strings.HasPrefix(p, "/") || path.Clean(p) != p || p == ".." || strings.HasPrefix(p, "../") || strings.ContainsRune(p, 0) {
		return fmt.Errorf("expected a clean workspace-relative path, got %q", p)
	}
	return nil
}

const (
	DefaultTimeoutSeconds = 1800
	MaximumTimeoutSeconds = 7200
)

func (a Action) Validate() error {
	if a.TimeoutSeconds < 0 || a.TimeoutSeconds > MaximumTimeoutSeconds {
		return fmt.Errorf("set the Mac command timeout between 0 and %d seconds", MaximumTimeoutSeconds)
	}
	if len(a.Args) == 0 || a.Args[0] == "" {
		return errors.New("provide a command for the Mac action")
	}
	for _, arg := range a.Args {
		if strings.ContainsRune(arg, 0) {
			return errors.New("invalid null byte in a Mac action argument")
		}
	}
	if a.Root != "" && !mac.ValidContainerRoot(a.Root) {
		return errors.New("invalid Mac container workspace root")
	}
	if a.Root != "" && path.IsAbs(a.Workdir) {
		if path.Clean(a.Workdir) != a.Workdir || strings.ContainsRune(a.Workdir, 0) {
			return errors.New("expected a clean absolute Mac working directory")
		}
	} else if err := LocalPath(a.Workdir, true); err != nil {
		return err
	}
	if a.FullWorkspace && len(a.Outputs) > 0 {
		return errors.New("full Mac workspace output cannot include individual paths")
	}
	if len(a.Outputs) > 0 && path.IsAbs(a.Workdir) {
		return errors.New("Mac outputs require a working directory inside the workspace")
	}
	return ValidateOutputPaths(a.Outputs)
}

func ValidateOutputPaths(outputs []string) error {
	seen := map[string]bool{}
	for _, p := range outputs {
		if err := LocalPath(p, false); err != nil {
			return err
		}
		if seen[p] {
			return fmt.Errorf("duplicate output %q", p)
		}
		seen[p] = true
	}
	for p := range seen {
		for parent := path.Dir(p); parent != "."; parent = path.Dir(parent) {
			if seen[parent] {
				return fmt.Errorf("overlapping outputs %q and %q", parent, p)
			}
		}
	}
	return nil
}

type failureShellKey struct{}

type failureShellFunc func(context.Context, mac.InteractiveClient, string, Action, error) error

// WithFailureShell opens an interactive shell on the original failed
// workspace before the provider disposes of it.
func WithFailureShell(ctx context.Context, shell func(context.Context, mac.InteractiveClient, string, Action, error) error) context.Context {
	return context.WithValue(ctx, failureShellKey{}, failureShellFunc(shell))
}

type macCommandFailure struct {
	error
	workspaceHeld bool
}

func (err *macCommandFailure) Unwrap() error { return err.error }

const failureMarker = "failure-shell-exit"

// Run holds the control stream open until all output bytes are in the engine.
// Disconnecting before a clean release makes the provider discard or fence the Mac.
func Run(ctx context.Context, client mac.MachinesClient, lease *mac.LeaseRequest, action Action, src *WorkspaceInput, dest string) error {
	_, err := RunWithState(ctx, client, lease, action, src, dest)
	return err
}

type sharedContainerKey struct{}

// WithSharedContainer allows a provider to put this command on a shared VM
// with its own VM user and workspace.
func WithSharedContainer(ctx context.Context) context.Context {
	return context.WithValue(ctx, sharedContainerKey{}, true)
}

// RunWithState captures the provider state only after the worker outputs have been validated.
func RunWithState(ctx context.Context, client mac.MachinesClient, lease *mac.LeaseRequest, action Action, src *WorkspaceInput, dest string) (_ *mac.State, rerr error) {
	if err := action.Validate(); err != nil {
		return nil, err
	}
	if len(lease.GetServiceBindings()) != 0 {
		return nil, errors.New("Mac service bindings require allocated frontend ports")
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	shell, _ := ctx.Value(failureShellKey{}).(failureShellFunc)
	interactive, canOpenTerminal := client.(mac.InteractiveClient)
	var shellUnavailable error
	if shell != nil {
		switch {
		case len(lease.GetSecrets()) != 0:
			shellUnavailable = errors.New("cannot open a Mac failure shell for a command that uses secrets")
		case !canOpenTerminal || !lease.GetPrivateMachine() || !mac.ValidContainerRoot(action.Root):
			shellUnavailable = errors.New("cannot open a failure shell without a private Mac container workspace")
		}
	}
	wantsShell := shell != nil && shellUnavailable == nil
	optIn, _ := ctx.Value(sharedContainerKey{}).(bool)
	canShare := optIn && shell == nil && lease.GetPrivateMachine() && !lease.GetRoot() &&
		!lease.GetCaptureMachine() && !lease.GetExclusive() && lease.GetAffinity() == "" &&
		len(lease.GetReplay()) == 0 && len(lease.GetSecrets()) == 0 && mac.ValidContainerRoot(action.Root)
	if wantsShell {
		ctx = metadata.AppendToOutgoingContext(ctx, mac.DebugWorkspaceHeader, action.Root)
	}
	if canShare {
		ctx = metadata.AppendToOutgoingContext(ctx, mac.SharedContainerHeader, action.Root, mac.SharedWorkerSlotHeader, "1")
		if hostBlobInputsVerified(ctx) {
			ctx = metadata.AppendToOutgoingContext(ctx, mac.HostBlobsHeader, "1")
		}
	}
	stream, ready, err := acquireLease(ctx, client, lease)
	if err != nil {
		return nil, fmt.Errorf("acquire Mac: %w", err)
	}
	header, err := stream.Header()
	if err != nil {
		return nil, fmt.Errorf("read Mac lease headers: %w", err)
	}
	shared := slices.Contains(header.Get(mac.SharedLeaseHeader), "1")
	isolated := canShare && shared && slices.Equal(header.Get(mac.SharedContainerHeader), []string{"1"})
	if lease.GetPrivateMachine() && !isolated && !slices.Contains(header.Get(mac.PrivateMachineHeader), "1") {
		return nil, errors.New("the Mac provider does not support private VM leases")
	}
	if lease.GetCaptureMachine() && !slices.Contains(header.Get(mac.CaptureMachineHeader), "1") {
		return nil, errors.New("the Mac provider does not support capturing VM changes")
	}
	if lease.GetRoot() && !slices.Contains(header.Get(mac.RootLeaseHeader), "1") {
		return nil, errors.New("the Mac provider did not approve root execution")
	}
	if !lease.GetCaptureMachine() {
		defer func() { rerr = errors.Join(rerr, finishLease(ctx, stream, shared, rerr == nil)) }()
	}
	stopRelay := func() {}
	nested := lease.GetNestedSessionToken() != ""
	if port := ready.GetNestedSessionPort(); nested != (port > 0) || port > 65535 {
		return nil, errors.New("the Mac provider did not approve the nested Dagger session for this lease")
	}
	bindings := lease.GetServiceEndpoints()
	if err := mac.ValidateServiceEndpoints(bindings, ready.GetServiceEndpoints(), ready.GetNestedSessionPort()); err != nil {
		return nil, err
	}
	if err := action.applyServiceEndpoints(ready.GetServiceEndpoints()); err != nil {
		return nil, err
	}
	if len(bindings) > 0 || nested {
		if !lease.GetPrivateMachine() || !slices.Contains(header.Get(mac.ServiceBindingHeader), "1") {
			return nil, errors.New("the Mac provider did not approve service bindings for this lease")
		}
		if !slices.Contains(header.Get(mac.ServiceBindingNamesHeader), "1") {
			for _, binding := range bindings {
				if len(binding.GetNames()) > 1 {
					return nil, errors.New("the Mac provider does not support multiple names per service binding")
				}
			}
		}
		stopRelay, err = startServiceBindingRelay(ctx, cancel, client, ready.GetId(), bindings, ready.GetNestedSessionPort(), false)
		if err != nil {
			return nil, err
		}
		defer func() {
			stopRelay()
			if cause := context.Cause(ctx); cause != nil && !errors.Is(rerr, cause) {
				rerr = errors.Join(rerr, cause)
			}
		}()
	}
	conn, err := grpc.NewClient("passthrough:///mac", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(dialCtx context.Context, _ string) (net.Conn, error) {
		// A gRPC dial context ends after dialing. The tunnel lives for the action.
		tunnelCtx, stop := context.WithCancel(metadata.AppendToOutgoingContext(ctx, "dagger-mac-lease", ready.Id))
		channel, err := client.Connect(tunnelCtx)
		if err != nil {
			stop()
			return nil, err
		}
		a, b := net.Pipe()
		go func() { defer stop(); _ = sshforward.Copy(tunnelCtx, b, channel, channel.CloseSend) }()
		return a, nil
	}))
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	state := lease.State
	if state == "" {
		state = lease.Environment
	}
	secretFile := ""
	if len(lease.Secrets) > 0 || nested {
		secretFile = ready.GetSecretFile()
		if secretFile == "" {
			return nil, errors.New("provider did not supply the Mac secret file")
		}
	}
	mode := actionBatch
	switch {
	case isolated:
		mode = actionShared
	case lease.GetPrivateMachine():
		mode = actionPrivate
	case shared:
		mode = actionShared
	case lease.Exclusive:
		mode = actionMeasured
	}
	if lease.GetPrivateMachine() || lease.GetCaptureMachine() || lease.GetRoot() {
		action.SkipCache = true
	}
	canHold := wantsShell && slices.Equal(header.Get(mac.DebugWorkspaceHeader), []string{action.Root})
	if wantsShell && !canHold {
		shellUnavailable = errors.New("the Mac provider did not offer a failure shell for this workspace")
	}
	var liveOutput macLiveOutput
	if lease.GetPrivateMachine() && len(lease.GetSecrets()) == 0 && slices.Contains(header.Get(mac.LiveOutputHeader), "1") {
		liveOutput = macLiveOutput{client: client, lease: ready.GetId()}
	}
	sharedLeaseID, workerSlot := "", ""
	if isolated {
		sharedLeaseID = ready.GetId()
		if sharedLeaseID == "" {
			return nil, errors.New("the Mac provider returned no shared lease ID")
		}
	}
	if slots := header.Get(mac.SharedWorkerSlotHeader); len(slots) > 0 {
		if len(slots) != 1 || !isolated {
			return nil, errors.New("invalid shared Mac worker response")
		}
		slot, err := strconv.ParseUint(slots[0], 10, 16)
		if err != nil || strconv.FormatUint(slot, 10) != slots[0] {
			return nil, errors.New("invalid shared Mac worker slot")
		}
		workerSlot = slots[0]
	}
	var hostBlobs *macHostBlobs
	if isolated && hostBlobInputsVerified(ctx) && slices.Equal(header.Get(mac.HostBlobsHeader), []string{"1"}) {
		hostBlobs = &macHostBlobs{client: client, lease: ready.GetId(), retainOutputs: !nested && len(bindings) == 0}
	}
	if err := executeAction(ctx, conn, action, state, lease.Secrets, secretFile, lease.GetNestedSessionToken(), src, dest, mode, lease.GetRoot(), canHold, liveOutput, sharedLeaseID, workerSlot, hostBlobs); err != nil {
		var failed *macCommandFailure
		if shell != nil && ctx.Err() == nil && errors.As(err, &failed) {
			switch {
			case shellUnavailable != nil:
				err = errors.Join(err, shellUnavailable)
			case !failed.workspaceHeld:
				err = errors.Join(err, errors.New("the failed Mac workspace is not available for a shell"))
			default:
				err = errors.Join(err, shell(ctx, interactive, ready.GetId(), action, err))
			}
		}
		if lease.GetCaptureMachine() {
			stopRelay()
			// EOF before the capture request tells the provider to dispose of
			// this VM. Wait for cleanup when the client is still connected.
			err = errors.Join(err, finishLease(ctx, stream, false, false))
		}
		return nil, err
	}
	if !lease.GetCaptureMachine() {
		return nil, nil
	}
	stopRelay()
	if cause := context.Cause(ctx); cause != nil {
		return nil, cause
	}
	if err := conn.Close(); err != nil {
		return nil, err
	}
	// A file archive can pass structural checks and still fail to restore
	// metadata on the engine filesystem. Check it before retaining the VM.
	if action.FullWorkspace {
		if err := verifyCapturedWorkspace(ctx, dest); err != nil {
			return nil, errors.Join(err, finishLease(ctx, stream, false, false))
		}
	}
	if err := stream.Send(&mac.LeaseRequest{CaptureMachine: true}); err != nil {
		return nil, err
	}
	if err := stream.CloseSend(); err != nil {
		return nil, err
	}
	response, err := stream.Recv()
	if err != nil {
		return nil, fmt.Errorf("capture Mac VM changes: %w", err)
	}
	captured := response.GetState()
	if captured.GetId() == "" {
		return nil, errors.New("the Mac provider returned no captured VM state")
	}
	if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("unexpected response after capturing Mac VM changes")
		}
		return nil, err
	}
	return captured, nil
}

func finishLease(ctx context.Context, stream mac.Machines_LeaseClient, shared, succeeded bool) error {
	if shared && !succeeded {
		// Run cancels the stream on return. EOF signals clean completion only
		// when both peers agreed to the shared-lease protocol.
		return nil
	}
	select {
	case <-ctx.Done():
		return nil
	default:
	}
	if err := stream.CloseSend(); err != nil {
		return err
	}
	_, err := stream.Recv()
	switch {
	case errors.Is(err, io.EOF):
		return nil
	case err == nil:
		return errors.New("unexpected response after releasing the Mac lease")
	default:
		return fmt.Errorf("release Mac: %w", err)
	}
}

func acquireLease(ctx context.Context, client mac.MachinesClient, lease *mac.LeaseRequest) (_ mac.Machines_LeaseClient, _ *mac.LeaseResponse, rerr error) {
	// The RPC lasts until release. Use the caller's context so the provider's
	// lease span can outlive this span, which measures the wait for a worker.
	_, span := startMacSpan(ctx, "Acquire Mac worker")
	defer endMacSpan(span, &rerr)
	stream, err := client.Lease(metadata.AppendToOutgoingContext(ctx, mac.SafeReuseHeader, "1"))
	if err != nil {
		return nil, nil, err
	}
	if err := stream.Send(lease); err != nil {
		return nil, nil, err
	}
	ready, err := stream.Recv()
	if err != nil {
		return nil, nil, &AcquireError{Err: err}
	}
	return stream, ready, nil
}

type actionMode string

const (
	actionBatch    actionMode = "0"
	actionMeasured actionMode = "1"
	actionShared   actionMode = "shared"
	actionPrivate  actionMode = "private"
)

func execute(ctx context.Context, conn *grpc.ClientConn, a Action, state string, secrets map[string]string, secretFile string, src *WorkspaceInput, dest string, mode actionMode) error {
	return executeAction(ctx, conn, a, state, secrets, secretFile, "", src, dest, mode, false, false, macLiveOutput{}, "", "", nil)
}

func executeAction(ctx context.Context, conn *grpc.ClientConn, a Action, state string, secrets map[string]string, secretFile, nestedToken string, src *WorkspaceInput, dest string, mode actionMode, asRoot, holdFailure bool, live macLiveOutput, sharedLeaseID, workerSlot string, hostBlobs *macHostBlobs) (rerr error) {
	ctx, span := startMacSpan(ctx, "Run on Mac worker")
	defer endMacSpan(span, &rerr)
	c, err := rc.NewClientFromConnection(ctx, "", conn, conn)
	if err != nil {
		return err
	}
	if !c.SupportsCommandOutputPaths() {
		return errors.New("the Mac worker must support REAPI output_paths")
	}
	// Keep the archive and its CAS digest unchanged. Legacy providers that do
	// not advertise Zstd continue to use the uncompressed ByteStream.
	capabilities, _ := c.GetCapabilities(ctx)
	cacheCapabilities := capabilities.GetCacheCapabilities()
	compressed := slices.Contains(cacheCapabilities.GetSupportedCompressors(), repb.Compressor_ZSTD)
	if compressed {
		c.CompressedBytestreamThreshold = 1024 * 1024
	}
	params := cacheCapabilities.GetRepMaxCdcParams()
	if !cacheCapabilities.GetSpliceBlobSupport() || params == nil {
		hostBlobs = nil
	}
	span.SetAttributes(attribute.Bool("dagger.io/mac.reapi.compressed_bytestream", compressed))
	remote := rexec.Client{GrpcClient: c, FileMetadataCache: filemetadata.NewSingleFlightCache()}
	timeout := a.TimeoutSeconds
	if timeout == 0 {
		timeout = DefaultTimeoutSeconds
	}
	measureSimulator := mode == actionMeasured || mode == actionPrivate
	if measureSimulator {
		a.SkipCache = true
	}
	outputCount := strconv.Itoa(len(a.Outputs))
	if a.FullWorkspace {
		outputCount = "all"
	}
	args := []string{"/usr/bin/perl", "workspace.pl"}
	if a.Root != "" {
		args = append(args, "--container-root", a.Root)
	}
	if holdFailure {
		args = append(args, "--hold-failure")
	}
	args = append(args, a.Workdir, secretFile, string(mode), outputCount)
	args = append(args, a.Outputs...)
	if asRoot {
		args = append([]string{"/usr/bin/sudo", "-n", "--preserve-env", "--"}, args...)
	}
	args = append(args, a.Args...)
	platform := map[string]string{"dagger.mac.state": state}
	if sharedLeaseID != "" {
		args, err = sharedWorkspaceCommand(a.Root, sharedLeaseID, args, workerSlot != "")
		if err != nil {
			return err
		}
		env := make(map[string]string, len(a.Env)+2)
		maps.Copy(env, a.Env)
		if workerSlot != "" {
			platform[mac.SharedWorkerSlotProperty] = workerSlot
			env[mac.SharedWorkerLeaseEnv] = sharedLeaseID
			span.SetAttributes(attribute.String("dagger.mac.worker.slot", workerSlot))
		}
		if _, set := env["HOME"]; !set {
			env["HOME"] = "/private/tmp/dagger-mac-" + sharedLeaseID + "/home"
		}
		a.Env = env
	}
	var outputs []string
	if a.FullWorkspace || len(a.Outputs) > 0 {
		outputs = []string{outputArchive}
	}
	if measureSimulator {
		outputs = append(outputs, simulatorUsageFile)
	}
	if holdFailure {
		outputs = append(outputs, failureMarker)
	}
	cmd := &command.Command{Args: args, ExecRoot: src.dir, OutputFiles: outputs, Timeout: time.Duration(timeout) * time.Second,
		Platform:  platform,
		InputSpec: &command.InputSpec{Inputs: []string{"input.tar", "input.paths", "workspace.pl", "simulator.pl"}, EnvironmentVariables: a.Env}}
	logs := outerr.NewRecordingOutErr()
	ec, err := remote.NewContext(ctx, cmd, &command.ExecutionOptions{AcceptCached: !a.SkipCache, DoNotCache: a.SkipCache, DownloadOutErr: true}, logs)
	if err != nil {
		return err
	}
	logCtx := ctx
	if origin := PublicCallSpan(ctx); origin.IsValid() {
		logCtx = trace.ContextWithSpanContext(ctx, origin)
	}
	stdio := telemetry.SpanStdio(logCtx, instrumentation)
	defer stdio.Close()
	var outWriter, errWriter io.Writer = stdio.Stdout, stdio.Stderr
	scrubLive := nestedToken != "" && live.client != nil
	if scrubLive {
		outScrub := mac.NewSessionTokenWriter(outWriter, nestedToken)
		defer outScrub.Close()
		errScrub := mac.NewSessionTokenWriter(errWriter, nestedToken)
		defer errScrub.Close()
		outWriter, errWriter = outScrub, errScrub
	}
	stdout := macOutputStream{name: "stdout", dst: outWriter}
	stderr := macOutputStream{name: "stderr", dst: errWriter}
	var inputMisses []hostBlobChunk
	ec.GetCachedResult()
	if ec.Result == nil {
		if hostBlobs != nil {
			archive := filepath.Join(src.dir, "input.tar")
			// Share the SDK's digest so seeding does not require another hash pass.
			info := remote.FileMetadataCache.Get(archive)
			if info.Err != nil {
				return info.Err
			}
			// A warm worker may still have the complete archive from a prior command.
			needsSeed := true
			if workerSlot != "" {
				missing, err := c.MissingBlobs(ctx, []digest.Digest{info.Digest})
				needsSeed = err != nil || len(missing) != 0
			}
			if needsSeed {
				inputMisses, _ = hostBlobs.seed(ctx, c, archive, info.Digest, params)
			}
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		stopOutput := followMacOutput(ctx, live, &stdout, &stderr)
		ec.ExecuteRemotely()
		stopOutput()
	}
	var simulator *simulatorUsage
	if measureSimulator && ec.Result.Status != command.CacheHitResultStatus {
		simulator = readSimulatorUsage(ctx, c, ec.Metadata)
	}
	recordActionMetadata(ctx, ec.Metadata, ec.Result, a.SkipCache, simulator)
	scrub := func(b []byte) string {
		s := string(b)
		if nestedToken != "" {
			s = strings.ReplaceAll(s, nestedToken, "***")
		}
		for _, v := range secrets {
			if v != "" {
				s = strings.ReplaceAll(s, v, "***")
			}
		}
		return s
	}
	out, errOut := scrub(logs.Stdout()), scrub(logs.Stderr())
	if scrubLive {
		// The live tap accounts for raw byte offsets. Continue at that offset
		// through the same writer so a token split at the boundary is redacted.
		stdout.finish(string(logs.Stdout()))
		stderr.finish(string(logs.Stderr()))
	} else {
		stdout.finish(out)
		stderr.finish(errOut)
	}
	if !ec.Result.IsOk() {
		resultErr := ec.Result.Err
		if resultErr != nil {
			message := resultErr.Error()
			if redacted := scrub([]byte(message)); redacted != message {
				resultErr = errors.New(redacted)
			}
		}
		failure := errors.Join(fmt.Errorf("command on Mac exited %d (%s)\n%s", ec.Result.ExitCode, ec.Result.Status, errOut), resultErr)
		if ec.Result.Status == command.NonZeroExitResultStatus {
			return &macCommandFailure{
				error: failure, workspaceHeld: holdFailure && verifiedFailureMarker(ctx, c, ec.Metadata, ec.Result.ExitCode),
			}
		}
		return failure
	}
	if hostBlobs != nil {
		_ = hostBlobs.retain(ctx, "input", inputMisses)
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return downloadOutputs(ctx, c, a, ec, dest, out, hostBlobs, params)
}

func verifiedFailureMarker(ctx context.Context, client *rc.Client, md *command.Metadata, status int) bool {
	want := strconv.Itoa(status) + "\n"
	digest, ok := md.OutputFileDigests[failureMarker]
	if !ok || digest.Size != int64(len(want)) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	data, _, err := client.ReadBlob(ctx, digest)
	return err == nil && string(data) == want
}

func downloadOutputs(ctx context.Context, c *rc.Client, a Action, ec *rexec.Context, dest, stdout string, hostBlobs *macHostBlobs, params *repb.RepMaxCdcParams) (rerr error) {
	ctx, span := startMacSpan(ctx, "Download Mac outputs")
	defer endMacSpan(span, &rerr)
	if a.FullWorkspace || len(a.Outputs) > 0 {
		digest, ok := ec.Metadata.OutputFileDigests[outputArchive]
		if !ok {
			return errors.New("worker did not return the Mac output archive")
		}
		p := filepath.Join(dest, outputArchive)
		transferCtx, transfer := startMacSpan(ctx, "Transfer Mac output archive")
		moved, err := c.ReadBlobToFile(transferCtx, digest, p)
		if moved != nil {
			transfer.SetAttributes(attribute.Int64("dagger.io/mac.output.downloaded_bytes", moved.RealMoved))
		}
		endMacSpan(transfer, &err)
		if err != nil {
			return err
		}
		validationCtx, validation := startMacSpan(ctx, "Validate Mac output archive")
		entries, bytes, err := validateWorkspaceOutputs(validationCtx, p, a.WorkspaceOutputPaths())
		endMacSpan(validation, &err)
		if err != nil {
			return err
		}
		span.SetAttributes(
			attribute.Int("dagger.io/mac.output.entries", entries),
			attribute.Int64("dagger.io/mac.output.bytes", bytes),
			attribute.Int64("dagger.io/mac.output.archive.bytes", digest.Size),
		)
		if hostBlobs != nil && hostBlobs.retainOutputs {
			_ = hostBlobs.retainArchive(ctx, p, digest, params)
			if err := ctx.Err(); err != nil {
				return err
			}
		}
	}
	return os.WriteFile(filepath.Join(dest, "stdout"), []byte(stdout), 0600)
}

// WorkspaceOutputPaths returns the output paths relative to the workspace root.
func (a Action) WorkspaceOutputPaths() []string {
	if a.FullWorkspace {
		return []string{"."}
	}
	paths := make([]string, len(a.Outputs))
	for i, name := range a.Outputs {
		paths[i] = path.Join(a.Workdir, name)
	}
	return paths
}
