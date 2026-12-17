package core

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/dagger/dagger/engine/macexec"
	"github.com/dagger/dagger/engine/session/mac"
	bkgwpb "github.com/dagger/dagger/internal/buildkit/frontend/gateway/pb"
	telemetry "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/metadata"
)

func MacTerminal(ctx context.Context, id *call.ID, container *MacContainer, args []string, disableDaggerInDagger bool) (rerr error) {
	if len(args) == 0 {
		args = []string{"/bin/zsh"}
	}
	if err := validateMacTerminalCommand(args); err != nil {
		return err
	}
	// Evaluate before opening the terminal. A pending command can itself open
	// a failure shell, and the CLI can attach to only one terminal at a time.
	if err := EvaluateMacContainer(ctx, container); err != nil {
		return err
	}
	machine, err := MacContainerMachine(ctx, container)
	if err != nil {
		return err
	}
	workspace, err := packMacWorkspace(ctx, container.Workspace)
	if err != nil {
		return err
	}
	defer func() {
		if workspace != nil {
			rerr = errors.Join(rerr, workspace.Close())
		}
	}()
	state, err := resolveMacState(ctx, machine)
	if err != nil {
		return err
	}
	defer func() { rerr = errors.Join(rerr, state.close()) }()
	if err := state.stageCopies(ctx); err != nil {
		return err
	}
	client, lease := state.client, state.lease
	ctx, bindings, detach, err := startMacServiceBindings(ctx, container.Services)
	if err != nil {
		return err
	}
	defer detach()
	var nested *macNestedSession
	if !disableDaggerInDagger {
		ctx, nested, err = startMacNestedSession(ctx)
		if err != nil {
			return err
		}
		defer nested.close()
	}
	return relayMacTerminal(ctx, id, nil, func(ctx context.Context, size *mac.TerminalSize) (macTerminalConnection, error) {
		start := &mac.TerminalStart{
			Environment: lease.Environment, State: lease.State, Replay: lease.Replay,
			Args: args, InitialSize: size,
			WorkspaceRoot: container.Root, Workdir: container.Workdir, Env: container.Env,
			ReportProgress:    true,
			ServiceEndpoints:  bindings,
			EndpointVariables: macexec.EndpointVariables(container.ServiceEndpoints),
		}
		if nested != nil {
			start.NestedSessionToken = nested.token
			start.NestedSessionClientId = nested.clientID
		}
		stream, err := openMacTerminalStream(ctx, client, start)
		if err != nil {
			return macTerminalConnection{}, err
		}
		conn := macTerminalConnection{stream: stream, workspace: workspace, bindings: bindings, nested: nested != nil}
		workspace = nil
		if nested != nil || len(bindings) != 0 {
			conn.relayClient = client
		}
		return conn, nil
	})
}

func macFailureShell(ctx context.Context, client mac.InteractiveClient, leaseID string, action macexec.Action, execErr error, args []string) error {
	if len(args) == 0 {
		args = []string{"/bin/sh"}
	}
	if err := validateMacTerminalCommand(args); err != nil {
		return err
	}
	curCall := dagql.CurrentCall(ctx)
	if curCall == nil {
		return errors.New("cannot open a Mac failure shell without a current call")
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return err
	}
	id, err := cache.RecipeIDForCall(ctx, curCall)
	if err != nil {
		return err
	}
	return relayMacTerminal(ctx, id, execErr, func(ctx context.Context, size *mac.TerminalSize) (macTerminalConnection, error) {
		stream, err := openMacFailureShell(ctx, client, leaseID, action, args, size)
		return macTerminalConnection{stream: stream}, err
	})
}

func openMacFailureShell(ctx context.Context, client mac.InteractiveClient, leaseID string, action macexec.Action, args []string, size *mac.TerminalSize) (mac.Interactive_TerminalClient, error) {
	ctx = metadata.AppendToOutgoingContext(ctx, mac.DebugLeaseHeader, leaseID)
	return openMacTerminalStream(ctx, client, &mac.TerminalStart{
		Args: args, InitialSize: size,
		WorkspaceRoot: action.Root, Workdir: action.Workdir, Env: action.Env,
	})
}

func validateMacTerminalCommand(args []string) error {
	if len(args) == 0 || args[0] == "" || strings.HasPrefix(args[0], "-") {
		return errors.New("a Mac terminal requires a command")
	}
	for _, arg := range args {
		if strings.ContainsRune(arg, 0) {
			return errors.New("Mac terminal arguments cannot contain NUL")
		}
	}
	return nil
}

func openMacTerminalStream(ctx context.Context, client mac.InteractiveClient, start *mac.TerminalStart) (mac.Interactive_TerminalClient, error) {
	stream, err := client.Terminal(ctx)
	if err != nil {
		return nil, err
	}
	if err := stream.Send(&mac.TerminalRequest{Message: &mac.TerminalRequest_Start{Start: start}}); err != nil {
		return nil, fmt.Errorf("start Mac terminal: %w", macTerminalSendError(stream, err))
	}
	return stream, nil
}

type macTerminalConnection struct {
	stream      mac.Interactive_TerminalClient
	workspace   *macexec.WorkspaceInput
	relayClient mac.MachinesClient
	bindings    []*mac.ServiceBinding
	nested      bool
}

func relayMacTerminal(
	ctx context.Context,
	id *call.ID,
	execErr error,
	open func(context.Context, *mac.TerminalSize) (macTerminalConnection, error),
) (rerr error) {
	term, _, err := prepTerminal(ctx, id, execErr)
	if err != nil {
		return err
	}
	exitCode := bkgwpb.UnknownExitStatus
	ctx, cancel := context.WithCancelCause(ctx)
	var forwarders sync.WaitGroup
	defer func() {
		if cause := context.Cause(ctx); cause != nil {
			rerr = cause
		}
		cancel(nil)
		rerr = errors.Join(rerr, term.Close(exitCode))
		forwarders.Wait()
	}()
	size, err := initialMacTerminalSize(ctx, term)
	if err != nil {
		return err
	}
	forwarders.Go(func() {
		select {
		case err, open := <-term.ErrCh:
			if !open || err == nil {
				err = errors.New("Mac terminal client disconnected")
			}
			cancel(err)
		case <-ctx.Done():
		}
	})
	conn, err := open(ctx, size)
	if err != nil {
		return err
	}
	stream := conn.stream
	if len(conn.bindings) != 0 {
		if err := confirmTerminalServiceBindings(stream, cancel); err != nil {
			return errors.Join(err, conn.workspace.Close())
		}
	}
	// Read boot progress during the upload. A cold provider does not
	// read the archive until the VM boots, so Send can block on flow control.
	staged := stageMacTerminalWorkspace(conn, cancel, &forwarders)
	waitForArchive := func() bool {
		select {
		case <-staged:
			return ctx.Err() == nil
		case <-ctx.Done():
			return false
		}
	}

	var sendMu sync.Mutex
	send := func(req *mac.TerminalRequest) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return stream.Send(req)
	}
	forwarders.Go(func() {
		if waitForArchive() {
			forwardMacTerminalInput(term.Stdin, send)
		}
	})
	forwarders.Go(func() {
		if waitForArchive() {
			forwardMacTerminalSize(ctx, term, send)
		}
	})
	var stopRelay func()
	defer func() {
		if stopRelay != nil {
			stopRelay()
		}
	}()
	var onReady func(*mac.TerminalReady) error
	if conn.relayClient != nil {
		headers, err := stream.Header()
		if err != nil {
			return err
		}
		if len(headers.Get(mac.TerminalProgressHeader)) == 0 {
			stopRelay, err = macexec.StartNestedTerminalRelay(ctx, cancel, conn.relayClient, stream)
			if err != nil {
				return err
			}
		} else {
			onReady = func(ready *mac.TerminalReady) error {
				var err error
				stopRelay, err = macexec.StartReadyTerminalRelay(ctx, cancel, conn.relayClient, ready, conn.bindings, conn.nested)
				return err
			}
		}
	}
	// Record provisioning progress on the public call. PTY output stays on the terminal.
	logCtx := trace.ContextWithSpanContext(ctx, dagql.UserFacingSpanContext(ctx))
	progress := io.MultiWriter(term.Stderr, telemetry.NewWriter(logCtx, InstrumentationLibrary))
	code, err := receiveMacTerminalOutput(stream, term.Stdout, progress, onReady)
	if code >= 0 {
		exitCode = code
	}
	return err
}

// Withhold the archive until the provider confirms it can run a bound command.
// Legacy providers can wait for the archive before sending any headers.
func confirmTerminalServiceBindings(stream mac.Interactive_TerminalClient, cancel context.CancelCauseFunc) error {
	timer := time.AfterFunc(time.Minute, func() {
		cancel(errors.New("timed out waiting for the Mac provider to confirm terminal service bindings"))
	})
	defer timer.Stop()
	headers, err := stream.Header()
	if err != nil {
		return err
	}
	if slices.Contains(headers.Get(mac.ServiceBindingHeader), "1") && slices.Contains(headers.Get(mac.TerminalProgressHeader), "1") {
		return nil
	}
	if len(headers.Get(mac.TerminalProgressHeader)) == 0 {
		// A startup failure can send only transport headers. Read the provider's status.
		if _, err := stream.Recv(); err != nil && !errors.Is(err, io.EOF) {
			return err
		}
	}
	return errors.New("update the Mac provider to use terminal service bindings")
}

func stageMacTerminalWorkspace(conn macTerminalConnection, cancel context.CancelCauseFunc, forwarders *sync.WaitGroup) <-chan struct{} {
	staged := make(chan struct{})
	forwarders.Go(func() {
		defer close(staged)
		if conn.workspace == nil {
			return
		}
		sendErr := sendMacTerminalArchive(conn.stream, conn.workspace)
		closeErr := conn.workspace.Close()
		// Recv reports the real server status after a Send returns EOF.
		if errors.Is(sendErr, io.EOF) {
			return
		}
		if err := errors.Join(sendErr, closeErr); err != nil {
			cancel(fmt.Errorf("stage Mac terminal workspace: %w", err))
		}
	})
	return staged
}

func initialMacTerminalSize(ctx context.Context, term *engineutil.TerminalClient) (*mac.TerminalSize, error) {
	select {
	case size, open := <-term.ResizeCh:
		if !open || size.Rows == 0 || size.Cols == 0 {
			return nil, errors.New("a Mac terminal requires an interactive terminal")
		}
		return &mac.TerminalSize{Rows: size.Rows, Cols: size.Cols}, nil
	case err := <-term.ErrCh:
		if err == nil {
			err = errors.New("a Mac terminal requires an interactive terminal")
		}
		return nil, err
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

func macTerminalSendError(stream mac.Interactive_TerminalClient, err error) error {
	// gRPC reports a server rejection on Recv, including when an early
	// rejection interrupts the archive upload and Send returns EOF.
	if errors.Is(err, io.EOF) {
		if _, recvErr := stream.Recv(); recvErr != nil {
			return recvErr
		}
	}
	return err
}

type macTerminalArchiveWriter struct {
	stream mac.Interactive_TerminalClient
}

func (w macTerminalArchiveWriter) Write(p []byte) (int, error) {
	const chunkSize = 32 * 1024
	for start := 0; start < len(p); start += chunkSize {
		chunk := p[start:min(start+chunkSize, len(p))]
		if err := w.stream.Send(&mac.TerminalRequest{Message: &mac.TerminalRequest_Archive{Archive: chunk}}); err != nil {
			return start, err
		}
	}
	return len(p), nil
}

func sendMacTerminalArchive(stream mac.Interactive_TerminalClient, workspace *macexec.WorkspaceInput) error {
	buffer := bufio.NewWriterSize(macTerminalArchiveWriter{stream}, 32*1024)
	if err := workspace.WriteArchive(buffer); err != nil {
		return err
	}
	if err := buffer.Flush(); err != nil {
		return err
	}
	return stream.Send(&mac.TerminalRequest{Message: &mac.TerminalRequest_ArchiveEnd{ArchiveEnd: true}})
}

func forwardMacTerminalInput(stdin io.Reader, send func(*mac.TerminalRequest) error) {
	buffer := make([]byte, 4*1024)
	for {
		n, err := stdin.Read(buffer)
		if n > 0 {
			if err := send(&mac.TerminalRequest{Message: &mac.TerminalRequest_Input{Input: buffer[:n]}}); err != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func forwardMacTerminalSize(ctx context.Context, term *engineutil.TerminalClient, send func(*mac.TerminalRequest) error) {
	for {
		select {
		case size, open := <-term.ResizeCh:
			if !open {
				return
			}
			resize := &mac.TerminalSize{Rows: size.Rows, Cols: size.Cols}
			if err := send(&mac.TerminalRequest{Message: &mac.TerminalRequest_Resize{Resize: resize}}); err != nil {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

func receiveMacTerminalOutput(stream mac.Interactive_TerminalClient, stdout, stderr io.Writer, onReady func(*mac.TerminalReady) error) (int, error) {
	code := -1
	for {
		res, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			if code < 0 {
				return code, errors.New("Mac terminal disconnected before sending its exit status")
			}
			return code, nil
		}
		if err != nil {
			return code, fmt.Errorf("Mac terminal: %w", err)
		}
		switch msg := res.GetMessage().(type) {
		case *mac.TerminalResponse_Progress:
			if err := writeMacTerminalProgress(stderr, msg.Progress); err != nil {
				return code, err
			}
		case *mac.TerminalResponse_Ready:
			if onReady != nil {
				if err := onReady(msg.Ready); err != nil {
					return code, err
				}
				onReady = nil
			}
		case *mac.TerminalResponse_Output:
			if onReady != nil {
				return code, errors.New("the Mac provider did not confirm the terminal relay")
			}
			if _, err := stdout.Write(msg.Output); err != nil {
				return code, err
			}
		case *mac.TerminalResponse_Exit:
			if onReady != nil {
				return code, errors.New("the Mac provider did not confirm the terminal relay")
			}
			code = int(msg.Exit)
		}
	}
}

func writeMacTerminalProgress(stderr io.Writer, progress *mac.TerminalProgress) error {
	switch {
	case progress.GetBytesTotal() > 0:
		total := progress.GetBytesTotal()
		done := min(progress.GetBytesDone(), total)
		_, err := fmt.Fprintf(stderr, "%s (%d%%)\r\n", progress.GetStage(), uint64(100*float64(done)/float64(total)))
		return err
	case progress.GetBytesDone() > 0:
		_, err := fmt.Fprintf(stderr, "%s (%d MiB)\r\n", progress.GetStage(), progress.GetBytesDone()/(1<<20))
		return err
	default:
		_, err := fmt.Fprint(stderr, progress.GetStage()+"\r\n")
		return err
	}
}
