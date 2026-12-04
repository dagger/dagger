package core

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/dagger/dagger/engine/macexec"
	"github.com/dagger/dagger/engine/session/mac"
	bkgwpb "github.com/dagger/dagger/internal/buildkit/frontend/gateway/pb"
)

func MacTerminal(ctx context.Context, id *call.ID, machine *Mac, tenant *MacTenant, args []string) (rerr error) {
	if len(args) == 0 {
		args = []string{"/bin/zsh"}
	}
	if args[0] == "" || strings.HasPrefix(args[0], "-") {
		return errors.New("a Mac terminal requires a command")
	}
	for _, arg := range args {
		if strings.ContainsRune(arg, 0) {
			return errors.New("Mac terminal arguments cannot contain NUL")
		}
	}
	if tenant != nil && tenant.Affinity != "" && len(tenant.Secrets) > 0 {
		return errors.New("a Mac terminal cannot share an exclusive lease with secret variables")
	}
	term, _, err := prepTerminal(ctx, id, nil)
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

	var workspace *macexec.WorkspaceInput
	if tenant != nil {
		workspace, err = packMacWorkspace(ctx, tenant.Workspace)
		if err != nil {
			return err
		}
		defer func() {
			if workspace != nil {
				rerr = errors.Join(rerr, workspace.Close())
			}
		}()
	}
	client, lease, err := ResolveMacState(ctx, machine)
	if err != nil {
		return err
	}
	stream, err := client.Terminal(ctx)
	if err != nil {
		return err
	}
	start := &mac.TerminalStart{
		Environment: lease.Environment, State: lease.State, Replay: lease.Replay,
		Args: args, InitialSize: size,
	}
	if tenant != nil {
		start.Affinity, start.Workdir, start.Env = tenant.Affinity, tenant.Workdir, tenant.Env
	}
	if err := stream.Send(&mac.TerminalRequest{Message: &mac.TerminalRequest_Start{Start: start}}); err != nil {
		return fmt.Errorf("start Mac terminal: %w", macTerminalSendError(stream, err))
	}
	if workspace != nil {
		sendErr := sendMacTerminalArchive(stream, workspace)
		closeErr := workspace.Close()
		workspace = nil
		if sendErr != nil {
			return errors.Join(fmt.Errorf("stage Mac terminal workspace: %w", macTerminalSendError(stream, sendErr)), closeErr)
		}
		if closeErr != nil {
			return closeErr
		}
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
