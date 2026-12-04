// Package macexec executes a workspace action against one leased Buildbarn worker.
package macexec

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/filemetadata"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/outerr"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/rexec"
	"github.com/dagger/dagger/engine/session/mac"
	"github.com/dagger/dagger/internal/buildkit/session/sshforward"
	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

type Action struct {
	Args, Outputs  []string
	Workdir        string
	Env            map[string]string
	SkipCache      bool
	TimeoutSeconds int `json:",omitempty"`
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
	if err := LocalPath(a.Workdir, true); err != nil {
		return err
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

// Run holds the control stream open until all output bytes are in the engine.
// Disconnecting before a clean release makes the provider discard or fence the Mac.
func Run(ctx context.Context, client mac.MachinesClient, lease *mac.LeaseRequest, action Action, src *WorkspaceInput, dest string) (rerr error) {
	if err := action.Validate(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, ready, err := acquireLease(ctx, client, lease)
	if err != nil {
		return fmt.Errorf("acquire Mac: %w", err)
	}
	header, err := stream.Header()
	if err != nil {
		return fmt.Errorf("read Mac lease headers: %w", err)
	}
	shared := slices.Contains(header.Get(mac.SharedLeaseHeader), "1")
	defer func() { rerr = errors.Join(rerr, finishLease(ctx, stream, shared, rerr == nil)) }()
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
		return err
	}
	defer conn.Close()
	state := lease.State
	if state == "" {
		state = lease.Environment
	}
	secretFile := ""
	if len(lease.Secrets) > 0 {
		secretFile = ready.GetSecretFile()
		if secretFile == "" {
			return errors.New("provider did not supply the Mac secret file")
		}
	}
	mode := actionBatch
	switch {
	case shared:
		mode = actionShared
	case lease.Exclusive:
		mode = actionMeasured
	}
	return execute(ctx, conn, action, state, lease.Secrets, secretFile, src, dest, mode)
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
	ctx, span := startMacSpan(ctx, "Acquire Mac worker")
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
)

func execute(ctx context.Context, conn *grpc.ClientConn, a Action, state string, secrets map[string]string, secretFile string, src *WorkspaceInput, dest string, mode actionMode) (rerr error) {
	ctx, span := startMacSpan(ctx, "Mac action")
	defer endMacSpan(span, &rerr)
	c, err := rc.NewClientFromConnection(ctx, "", conn, conn)
	if err != nil {
		return err
	}
	if !c.SupportsCommandOutputPaths() {
		return errors.New("the Mac worker must support REAPI output_paths")
	}
	remote := rexec.Client{GrpcClient: c, FileMetadataCache: filemetadata.NewSingleFlightCache()}
	timeout := a.TimeoutSeconds
	if timeout == 0 {
		timeout = DefaultTimeoutSeconds
	}
	measureSimulator := mode == actionMeasured
	if measureSimulator {
		a.SkipCache = true
	}
	args := []string{"/usr/bin/perl", "workspace.pl", a.Workdir, secretFile, string(mode), strconv.Itoa(len(a.Outputs))}
	args = append(args, a.Outputs...)
	args = append(args, a.Args...)
	var outputs []string
	if len(a.Outputs) > 0 {
		outputs = []string{outputArchive}
	}
	if measureSimulator {
		outputs = append(outputs, simulatorUsageFile)
	}
	cmd := &command.Command{Args: args, ExecRoot: src.dir, OutputFiles: outputs, Timeout: time.Duration(timeout) * time.Second,
		Platform:  map[string]string{"dagger.mac.state": state},
		InputSpec: &command.InputSpec{Inputs: []string{"input.tar", "input.paths", "workspace.pl", "simulator.pl"}, EnvironmentVariables: a.Env}}
	logs := outerr.NewRecordingOutErr()
	ec, err := remote.NewContext(ctx, cmd, &command.ExecutionOptions{AcceptCached: !a.SkipCache, DoNotCache: a.SkipCache, DownloadOutErr: true}, logs)
	if err != nil {
		return err
	}
	ec.GetCachedResult()
	if ec.Result == nil {
		ec.ExecuteRemotely()
	}
	var simulator *simulatorUsage
	if measureSimulator && ec.Result.Status != command.CacheHitResultStatus {
		simulator = readSimulatorUsage(ctx, c, ec.Metadata)
	}
	recordActionMetadata(ctx, ec.Metadata, ec.Result, a.SkipCache, simulator)
	scrub := func(b []byte) string {
		s := string(b)
		for _, v := range secrets {
			if v != "" {
				s = strings.ReplaceAll(s, v, "***")
			}
		}
		return s
	}
	if !ec.Result.IsOk() {
		return errors.Join(fmt.Errorf("command on Mac exited %d (%s)\n%s", ec.Result.ExitCode, ec.Result.Status, scrub(logs.Stderr())), ec.Result.Err)
	}
	return downloadOutputs(ctx, c, a, ec, dest, scrub(logs.Stdout()))
}

func downloadOutputs(ctx context.Context, c *rc.Client, a Action, ec *rexec.Context, dest, stdout string) (rerr error) {
	ctx, span := startMacSpan(ctx, "Download Mac outputs")
	defer endMacSpan(span, &rerr)
	if len(a.Outputs) > 0 {
		digest, ok := ec.Metadata.OutputFileDigests[outputArchive]
		if !ok {
			return errors.New("worker did not return the Mac output archive")
		}
		p := filepath.Join(dest, outputArchive)
		if _, err := c.ReadBlobToFile(ctx, digest, p); err != nil {
			return err
		}
		entries, bytes, err := validateWorkspaceOutputs(ctx, p, actionOutputPaths(a))
		if err != nil {
			return err
		}
		span.SetAttributes(
			attribute.Int("dagger.io/mac.output.entries", entries),
			attribute.Int64("dagger.io/mac.output.bytes", bytes),
			attribute.Int64("dagger.io/mac.output.archive.bytes", digest.Size),
		)
	}
	return os.WriteFile(filepath.Join(dest, "stdout"), []byte(stdout), 0600)
}

func actionOutputPaths(a Action) []string {
	paths := make([]string, len(a.Outputs))
	for i, name := range a.Outputs {
		paths[i] = path.Join(a.Workdir, name)
	}
	return paths
}
