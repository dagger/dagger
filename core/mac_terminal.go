package core

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/dagger/dagger/engine/macexec"
	"github.com/dagger/dagger/engine/session/mac"
	bkgwpb "github.com/dagger/dagger/internal/buildkit/frontend/gateway/pb"
	"google.golang.org/grpc/metadata"
)

func MacTerminal(ctx context.Context, id *call.ID, container *MacContainer, args []string, disableDaggerInDagger bool) (rerr error) {
	if len(container.Services) != 0 {
		return errors.New("Mac terminal does not yet support service bindings")
	}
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
	client, lease, err := ResolveMacState(ctx, machine)
	if err != nil {
		return err
	}
	var nested *macNestedSession
	if !disableDaggerInDagger {
		ctx, nested, err = startMacNestedSession(ctx)
		if err != nil {
			return err
		}
		defer nested.close()
	}
	return relayMacTerminal(ctx, id, nil, func(ctx context.Context, cancel context.CancelCauseFunc, size *mac.TerminalSize) (mac.Interactive_TerminalClient, func(), error) {
		start := &mac.TerminalStart{
			Environment: lease.Environment, State: lease.State, Replay: lease.Replay,
			Args: args, InitialSize: size,
			WorkspaceRoot: container.Root, Workdir: container.Workdir, Env: container.Env,
		}
		if nested != nil {
			start.NestedSessionToken = nested.token
			start.NestedSessionClientId = nested.clientID
		}
		stream, err := openMacTerminalStream(ctx, client, start)
		if err != nil {
			return nil, nil, err
		}
		sendErr := sendMacTerminalArchive(stream, workspace)
		closeErr := workspace.Close()
		workspace = nil
		if sendErr != nil {
			return nil, nil, errors.Join(fmt.Errorf("stage Mac terminal workspace: %w", macTerminalSendError(stream, sendErr)), closeErr)
		}
		if closeErr != nil {
			return nil, nil, closeErr
		}
		if nested != nil {
			stop, err := macexec.StartNestedTerminalRelay(ctx, cancel, client, stream)
			if err != nil {
				return nil, nil, err
			}
			return stream, stop, nil
		}
		return stream, nil, nil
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
	return relayMacTerminal(ctx, id, execErr, func(ctx context.Context, _ context.CancelCauseFunc, size *mac.TerminalSize) (mac.Interactive_TerminalClient, func(), error) {
		stream, err := openMacFailureShell(ctx, client, leaseID, action, args, size)
		return stream, nil, err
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

func relayMacTerminal(
	ctx context.Context,
	id *call.ID,
	execErr error,
	open func(context.Context, context.CancelCauseFunc, *mac.TerminalSize) (mac.Interactive_TerminalClient, func(), error),
) (rerr error) {
	term, _, err := prepTerminal(ctx, id, execErr)
	if err != nil {
		return err
	}
	exitCode := bkgwpb.UnknownExitStatus
	ctx, cancel := context.WithCancelCause(ctx)
	var forwarders sync.WaitGroup
	defer func() {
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
	stream, stopRelay, err := open(ctx, cancel, size)
	if err != nil {
		return err
	}
	if stopRelay != nil {
		defer stopRelay()
	}

	var sendMu sync.Mutex
	send := func(req *mac.TerminalRequest) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return stream.Send(req)
	}
	forwarders.Go(func() {
		forwardMacTerminalInput(term.Stdin, send)
	})
	forwarders.Go(func() {
		forwardMacTerminalSize(ctx, term, send)
	})
	code, err := receiveMacTerminalOutput(stream, term.Stdout)
	if code >= 0 {
		exitCode = code
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return err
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

func receiveMacTerminalOutput(stream mac.Interactive_TerminalClient, stdout io.Writer) (int, error) {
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
		case *mac.TerminalResponse_Output:
			if _, err := stdout.Write(msg.Output); err != nil {
				return code, err
			}
		case *mac.TerminalResponse_Exit:
			code = int(msg.Exit)
		}
	}
}
