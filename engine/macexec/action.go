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
	Args, Outputs []string
	Workdir       string
	Env           map[string]string
	SkipCache     bool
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
func (a Action) Validate() error {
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
	seen := map[string]bool{}
	for _, p := range a.Outputs {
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
func Run(ctx context.Context, client mac.MachinesClient, lease *mac.LeaseRequest, action Action, src, dest string) (rerr error) {
	if err := action.Validate(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, ready, err := acquireLease(ctx, client, lease)
	if err != nil {
		return fmt.Errorf("acquire Mac: %w", err)
	}
	defer func() {
		if ctx.Err() != nil {
			return
		}
		if err := stream.CloseSend(); err != nil {
			rerr = errors.Join(rerr, err)
			return
		}
		if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
			rerr = errors.Join(rerr, fmt.Errorf("release Mac: %w", err))
		}
	}()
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
	if len(lease.Secrets) > 0 {
		action.Args = append([]string{"/bin/sh", "-c", `. "$1"; shift; exec "$@"`, "mac", "/private/tmp/dagger-mac-" + ready.Id + "/secrets"}, action.Args...)
	}
	return execute(ctx, conn, action, state, lease.Secrets, src, dest)
}

func acquireLease(ctx context.Context, client mac.MachinesClient, lease *mac.LeaseRequest) (_ mac.Machines_LeaseClient, _ *mac.LeaseResponse, rerr error) {
	ctx, span := startMacSpan(ctx, "Acquire Mac worker")
	defer endMacSpan(span, &rerr)
	stream, err := client.Lease(ctx)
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

func execute(ctx context.Context, conn *grpc.ClientConn, a Action, state string, secrets map[string]string, src, dest string) (rerr error) {
	ctx, span := startMacSpan(ctx, "Mac action")
	defer endMacSpan(span, &rerr)
	c, err := rc.NewClientFromConnection(ctx, "", conn, conn, &rc.TreeSymlinkOpts{Preserved: true})
	if err != nil {
		return err
	}
	if !c.SupportsCommandOutputPaths() {
		return errors.New("the Mac worker must support REAPI output_paths")
	}
	remote := rexec.Client{GrpcClient: c, FileMetadataCache: filemetadata.NewSingleFlightCache()}
	wd := a.Workdir
	if wd == "." {
		wd = ""
	}
	cmd := &command.Command{Args: a.Args, ExecRoot: src, WorkingDir: wd, OutputFiles: a.Outputs, Timeout: 30 * time.Minute,
		Platform:  map[string]string{"dagger.mac.state": state},
		InputSpec: &command.InputSpec{Inputs: []string{"."}, EnvironmentVariables: a.Env, SymlinkBehavior: command.PreserveSymlink}}
	logs := outerr.NewRecordingOutErr()
	ec, err := remote.NewContext(ctx, cmd, &command.ExecutionOptions{AcceptCached: !a.SkipCache, DoNotCache: a.SkipCache, DownloadOutErr: true}, logs)
	if err != nil {
		return err
	}
	ec.GetCachedResult()
	if ec.Result == nil {
		ec.ExecuteRemotely()
	}
	recordActionMetadata(ctx, ec.Metadata, ec.Result, a.SkipCache)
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
	out, err := ec.GetFlattenedOutputs()
	if err != nil {
		return err
	}
	var outputBytes int64
	for _, entry := range out {
		if !entry.IsEmptyDirectory && entry.SymlinkTarget == "" {
			outputBytes += entry.Digest.Size
		}
	}
	span.SetAttributes(
		attribute.Int("dagger.io/mac.output.entries", len(out)),
		attribute.Int64("dagger.io/mac.output.bytes", outputBytes),
	)
	if err = writeOutputs(ctx, c, a, dest, out); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dest, "stdout"), []byte(stdout), 0600)
}

// Write regular nodes first and links last. The output directory is new and
// private. A returned link can never become a parent of a local file write.
func writeOutputs(ctx context.Context, c *rc.Client, a Action, dest string, out map[string]*rc.TreeOutput) error {
	root := filepath.Join(dest, "outputs", filepath.FromSlash(a.Workdir))
	if err := os.MkdirAll(root, 0755); err != nil {
		return err
	}
	var links []string
	for p, node := range out {
		if err := LocalPath(p, false); err != nil {
			return err
		}
		if !slices.ContainsFunc(a.Outputs, func(decl string) bool { return p == decl || strings.HasPrefix(p, decl+"/") }) {
			return fmt.Errorf("undeclared Mac output %q", p)
		}
		for parent := path.Dir(p); parent != "."; parent = path.Dir(parent) {
			if n := out[parent]; n != nil {
				return fmt.Errorf("output %q has a non-directory ancestor", p)
			}
		}
		target := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return err
		}
		switch {
		case node.SymlinkTarget != "":
			links = append(links, p)
		case node.IsEmptyDirectory:
			if err := os.MkdirAll(target, 0755); err != nil {
				return err
			}
		default:
			if _, err := c.ReadBlobToFile(ctx, node.Digest, target); err != nil {
				return err
			}
			mode := os.FileMode(0644)
			if node.IsExecutable {
				mode = 0755
			}
			if err := os.Chmod(target, mode); err != nil {
				return err
			}
		}
	}
	for _, p := range links {
		if err := os.Symlink(out[p].SymlinkTarget, filepath.Join(root, filepath.FromSlash(p))); err != nil {
			return err
		}
	}
	return nil
}
