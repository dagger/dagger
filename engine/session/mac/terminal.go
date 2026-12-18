package mac

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/creack/pty"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type Client interface {
	MachinesClient
	InteractiveClient
}

func (p *Provider) Terminal(stream Interactive_TerminalServer) (rerr error) {
	ctx, span := p.startRPC(stream.Context(), "Mac terminal lease")
	defer endSpan(span, &rerr)
	ctx, done, err := p.begin(ctx)
	if err != nil {
		return err
	}
	defer done()

	init, err := receive(ctx, stream.Recv)
	if err != nil {
		return err
	}
	req := init.GetStart()
	if err := validateTerminalStart(req); err != nil {
		return err
	}
	if !terminalPTYAvailable {
		return status.Error(codes.Unimplemented, "the Mac provider requires a Unix host for a terminal")
	}
	if ids := metadata.ValueFromIncomingContext(ctx, DebugLeaseHeader); len(ids) != 0 {
		return p.serveFailureTerminal(ctx, ids, req, stream)
	}
	m, _, err := p.lookup(req.Environment, req.State)
	if err != nil {
		return err
	}
	if req.WorkspaceRoot != "" && m.Provider != "lume" && m.Provider != "cua" {
		return status.Error(codes.FailedPrecondition, "Mac containers require a private managed Mac")
	}
	if !m.AllowTerminal {
		return status.Error(codes.PermissionDenied, "set allowTerminal in the Mac configuration to permit a native shell")
	}
	var ready *TerminalReady
	if req.ReportProgress {
		header := metadata.Pairs(TerminalProgressHeader, "1")
		if len(req.ServiceEndpoints) > 0 {
			header.Set(ServiceBindingHeader, "1")
		}
		if err := send(ctx, func() error { return stream.SendHeader(header) }); err != nil {
			return err
		}
		ready = &TerminalReady{}
		progressCtx := ctx
		ctx = withTerminalProgress(ctx, func(progress *TerminalProgress) {
			_ = send(progressCtx, func() error {
				return stream.Send(&TerminalResponse{Message: &TerminalResponse_Progress{Progress: progress}})
			})
		})
		terminalProvisioningStage(ctx, "Allocating a Mac VM")
	}
	ctx, g, release, err := p.acquireInteractiveGuest(ctx, req.Environment, req.State, req.Replay, req.Affinity, req.WorkspaceRoot != "")
	if err != nil {
		return err
	}
	defer func() { rerr = errors.Join(rerr, release()) }()

	if req.Workdir != "" {
		terminalProvisioningStage(ctx, "Staging the Mac workspace")
		archive := &terminalArchive{ctx: ctx, recv: stream.Recv}
		if req.WorkspaceRoot != "" {
			defer func() { rerr = errors.Join(rerr, g.cleanupInteractiveWorkspace(ctx, req.WorkspaceRoot)) }()
		}
		if err := g.stageInteractiveWorkspace(ctx, archive, req.WorkspaceRoot); err != nil {
			return err
		}
	}
	nested := req.NestedSessionToken != ""
	switch {
	case len(req.ServiceEndpoints) > 0:
		terminalProvisioningStage(ctx, "Preparing Mac service bindings")
	case nested:
		terminalProvisioningStage(ctx, "Preparing the nested Dagger session")
	}
	relay, err := g.startServiceRelay(ctx, req.ServiceEndpoints, false, nested)
	if err != nil {
		return err
	}
	if relay != nil {
		defer func() { rerr = errors.Join(rerr, relay.stop()) }()
		env, err := ServiceEndpointEnv(req.Env, req.EndpointVariables, relay.endpoints)
		if err != nil {
			return err
		}
		req.Env = env
		if nested {
			if err := g.stageNestedSession(ctx, req.NestedSessionToken, req.NestedSessionClientId, relay.nestedPort, false); err != nil {
				return err
			}
			defer func() { rerr = errors.Join(rerr, g.stopNestedSession(ctx, false)) }()
		}
		p.mu.Lock()
		p.connections[g.id] = leaseSocket{ctx: ctx, services: relay}
		p.mu.Unlock()
		defer func() {
			p.mu.Lock()
			delete(p.connections, g.id)
			p.mu.Unlock()
		}()
		if ready != nil {
			ready.NestedLease, ready.NestedPort = g.id, relay.nestedPort
			ready.ServiceEndpoints = relay.endpoints
		} else if err := stream.SendHeader(metadata.Pairs(
			NestedSessionLeaseHeader, g.id,
			NestedSessionPortHeader, strconv.FormatUint(uint64(relay.nestedPort), 10),
		)); err != nil {
			return err
		}
	}
	if ready != nil {
		if err := send(ctx, func() error { return stream.Send(&TerminalResponse{Message: &TerminalResponse_Ready{Ready: ready}}) }); err != nil {
			return err
		}
	}
	return g.serveTerminal(ctx, req, stream, false, req.NestedSessionToken)
}

func validateTerminalStart(req *TerminalStart) error {
	if req == nil || !validTerminalSize(req.InitialSize) {
		return status.Error(codes.InvalidArgument, "a Mac terminal requires an initial window size")
	}
	if len(req.Args) == 0 || req.Args[0] == "" || strings.HasPrefix(req.Args[0], "-") {
		return status.Error(codes.InvalidArgument, "a Mac terminal requires a command")
	}
	for _, arg := range req.Args {
		if strings.ContainsRune(arg, 0) {
			return status.Error(codes.InvalidArgument, "Mac terminal arguments cannot contain NUL")
		}
	}
	if req.WorkspaceRoot != "" && !ValidContainerRoot(req.WorkspaceRoot) {
		return status.Error(codes.InvalidArgument, "invalid Mac container workspace root")
	}
	private := req.WorkspaceRoot != "" && req.Affinity == ""
	if err := validateNestedSession(req.NestedSessionToken, req.NestedSessionClientId, private); err != nil {
		return err
	}
	if err := validateTerminalServiceEndpoints(req, private); err != nil {
		return err
	}
	if req.Workdir == "" {
		if len(req.Env) != 0 || req.WorkspaceRoot != "" {
			return status.Error(codes.InvalidArgument, "environment variables require a Mac terminal workspace")
		}
		return nil
	}
	if (req.WorkspaceRoot == "" && path.IsAbs(req.Workdir)) || path.Clean(req.Workdir) != req.Workdir ||
		req.Workdir == ".." || strings.HasPrefix(req.Workdir, "../") || strings.ContainsRune(req.Workdir, 0) {
		return status.Error(codes.InvalidArgument, "invalid Mac terminal working directory")
	}
	for name, value := range req.Env {
		if !envName.MatchString(name) || strings.ContainsRune(value, 0) {
			return status.Error(codes.InvalidArgument, "invalid Mac terminal environment variable")
		}
	}
	return nil
}

var terminalEndpointScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*$`)

func validateTerminalServiceEndpoints(req *TerminalStart, private bool) error {
	if len(req.ServiceEndpoints) == 0 && len(req.EndpointVariables) == 0 {
		return nil
	}
	if !req.ReportProgress {
		return status.Error(codes.FailedPrecondition, "Mac terminal service bindings require a client that supports terminal readiness")
	}
	if req.Workdir == "" {
		return status.Error(codes.InvalidArgument, "Mac terminal service bindings require a workspace")
	}
	if err := validateRequestedServiceEndpoints(req.ServiceEndpoints, private); err != nil {
		return err
	}
	ports := make(map[string][]uint32)
	for _, binding := range req.ServiceEndpoints {
		for _, name := range serviceBindingNames(binding) {
			ports[name] = binding.Ports
		}
	}
	names := make(map[string]bool)
	for _, variable := range req.EndpointVariables {
		name := variable.GetName()
		if !envName.MatchString(name) || names[name] {
			return status.Errorf(codes.InvalidArgument, "invalid or duplicate Mac terminal endpoint variable %q", name)
		}
		if _, exists := req.Env[name]; exists {
			return status.Errorf(codes.InvalidArgument, "Mac terminal endpoint variable %q is already set", name)
		}
		if scheme := variable.GetScheme(); scheme != "" && !terminalEndpointScheme.MatchString(scheme) {
			return status.Errorf(codes.InvalidArgument, "invalid Mac terminal endpoint scheme %q", scheme)
		}
		if !slices.Contains(ports[strings.ToLower(variable.GetAlias())], variable.GetPort()) {
			return status.Errorf(codes.InvalidArgument, "unknown Mac terminal service endpoint %q port %d for environment variable %q", variable.GetAlias(), variable.GetPort(), name)
		}
		names[name] = true
	}
	return nil
}

func validTerminalSize(s *TerminalSize) bool {
	return s != nil && s.Rows > 0 && s.Rows <= 65535 && s.Cols > 0 && s.Cols <= 65535
}

type terminalArchive struct {
	ctx     context.Context
	recv    func() (*TerminalRequest, error)
	pending []byte
	ended   bool
}

func (a *terminalArchive) Read(dst []byte) (int, error) {
	for len(a.pending) == 0 && !a.ended {
		req, err := receive(a.ctx, a.recv)
		if errors.Is(err, io.EOF) {
			return 0, io.ErrUnexpectedEOF
		}
		if err != nil {
			return 0, err
		}
		switch msg := req.GetMessage().(type) {
		case *TerminalRequest_Archive:
			a.pending = msg.Archive
		case *TerminalRequest_ArchiveEnd:
			if !msg.ArchiveEnd {
				return 0, errors.New("invalid Mac terminal archive end")
			}
			a.ended = true
		default:
			return 0, errors.New("unexpected Mac terminal workspace message")
		}
	}
	if a.ended {
		return 0, io.EOF
	}
	n := copy(dst, a.pending)
	a.pending = a.pending[n:]
	return n, nil
}

func (g *guest) stageInteractiveWorkspace(ctx context.Context, archive *terminalArchive, root string) error {
	// Drain stdin after tar's end-of-archive blocks so we consume the end
	// message before the terminal starts reading its input.
	script := "umask 077; mkdir -p " + quote(g.dir) + " && cd " + quote(g.dir) +
		" && /usr/bin/tar -xpf - --no-same-owner -- input.tar input.paths workspace.pl" +
		" && /bin/cat >/dev/null && /usr/bin/perl workspace.pl --stage-only"
	if root != "" {
		parent := path.Dir(root)
		script += " && /bin/mkdir -p -m 700 " + quote(parent) +
			" && test ! -L " + quote(parent) +
			" && test ! -e " + quote(root) + " && test ! -L " + quote(root) +
			" && /bin/mv workspace " + quote(root) +
			" && /usr/bin/touch " + quote(path.Join(parent, ".lease-"+g.id))
	}
	if _, err := g.runOnLease(ctx, "exec "+argv([]string{"/bin/sh", "-c", script}), archive); err != nil {
		return fmt.Errorf("stage Mac desktop or terminal workspace: %w", err)
	}
	if !archive.ended {
		return errors.New("incomplete Mac workspace archive")
	}
	return nil
}

func (g *guest) terminalCommand(req *TerminalStart, asRoot, nested bool) string {
	var script strings.Builder
	script.WriteString("set -e\n")
	if req.Workdir != "" {
		root := req.WorkspaceRoot
		if root == "" {
			root = g.dir + "/workspace"
		}
		if path.IsAbs(req.Workdir) {
			script.WriteString("cd " + quote(req.Workdir) + "\n")
		} else {
			script.WriteString("cd " + quote(root) + "\nroot=$(/bin/pwd -P)\n")
			script.WriteString("cd " + quote("./"+req.Workdir) + "\n")
			script.WriteString("case \"$(/bin/pwd -P)/\" in \"$root\"/*) ;; *) exit 1;; esac\n")
		}
		for _, name := range slices.Sorted(maps.Keys(req.Env)) {
			script.WriteString("export " + name + "=" + quote(req.Env[name]) + "\n")
		}
	}
	if nested {
		script.WriteString(". " + quote(g.nestedSessionEnv()) + "\n")
	}
	script.WriteString("exec " + argv(req.Args))
	command := []string{"/bin/sh", "-c", script.String()}
	if asRoot {
		command = append([]string{"/usr/bin/sudo", "-n", "--"}, command...)
	}
	return g.leaseScript("exec " + argv(command))
}

func (g *guest) serveTerminal(ctx context.Context, req *TerminalStart, stream Interactive_TerminalServer, asRoot bool, nestedToken string) error {
	processCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Retain the provider's SSH host verification and identities. Disable
	// OpenSSH escapes so terminal input only controls the remote process.
	options, err := g.sshOptions()
	if err != nil {
		return err
	}
	options = slices.DeleteFunc(options, func(opt string) bool { return opt == "-T" })
	options = append(options, "-tt", "-e", "none", "--", g.endpoint, g.terminalCommand(req, asRoot, nestedToken != ""))
	cmd := exec.CommandContext(processCtx, g.sshProgram(), options...)
	cmd.Env = append(cmd.Environ(), "TERM=xterm-256color")
	master, err := startTerminalPTY(cmd, req.InitialSize)
	if err != nil {
		return fmt.Errorf("open Mac SSH terminal: %w", err)
	}
	defer master.Close()

	inputDone := make(chan error, 1)
	go func() {
		err := readTerminalInput(processCtx, stream.Recv, master)
		inputDone <- err
		if err != nil {
			cancel()
		}
	}()
	outputErr := sendTerminalOutput(processCtx, stream, master, nestedToken)
	if outputErr != nil {
		cancel()
	}
	exitErr := cmd.Wait()
	cancel()
	master.Close()
	inputErr := <-inputDone
	if err := ctx.Err(); err != nil {
		return err
	}
	if errors.Is(inputErr, io.EOF) {
		return status.Error(codes.Canceled, "Mac terminal input disconnected")
	}
	if inputErr != nil && !errors.Is(inputErr, context.Canceled) {
		return inputErr
	}
	if outputErr != nil {
		return outputErr
	}
	code := 0
	if exitErr != nil {
		var exit *exec.ExitError
		if !errors.As(exitErr, &exit) {
			return fmt.Errorf("wait for Mac terminal: %w", exitErr)
		}
		code = max(1, exit.ExitCode())
	}
	return send(ctx, func() error {
		return stream.Send(&TerminalResponse{Message: &TerminalResponse_Exit{Exit: int32(code)}})
	})
}

func readTerminalInput(ctx context.Context, recv func() (*TerminalRequest, error), master *os.File) error {
	for {
		req, err := receive(ctx, recv)
		if err != nil {
			return err
		}
		switch msg := req.GetMessage().(type) {
		case *TerminalRequest_Input:
			_, err = master.Write(msg.Input)
		case *TerminalRequest_Resize:
			if !validTerminalSize(msg.Resize) {
				return status.Error(codes.InvalidArgument, "invalid Mac terminal size")
			}
			err = pty.Setsize(master, terminalWinsize(msg.Resize))
		default:
			return status.Error(codes.InvalidArgument, "unexpected Mac terminal message")
		}
		if isTerminalEnd(err) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

type terminalOutputWriter struct {
	ctx    context.Context
	stream Interactive_TerminalServer
}

func (w terminalOutputWriter) Write(p []byte) (int, error) {
	if err := send(w.ctx, func() error {
		return w.stream.Send(&TerminalResponse{Message: &TerminalResponse_Output{Output: p}})
	}); err != nil {
		return 0, err
	}
	return len(p), nil
}

func sendTerminalOutput(ctx context.Context, stream Interactive_TerminalServer, master *os.File, nestedToken string) (rerr error) {
	var output io.Writer = terminalOutputWriter{ctx: ctx, stream: stream}
	if nestedToken != "" {
		scrub := NewSessionTokenWriter(output, nestedToken)
		defer func() { rerr = errors.Join(rerr, scrub.Close()) }()
		output = scrub
	}
	buf := make([]byte, 32*1024)
	for {
		n, err := master.Read(buf)
		if n > 0 {
			if _, err := output.Write(buf[:n]); err != nil {
				return err
			}
		}
		if isTerminalEnd(err) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func isTerminalEnd(err error) bool {
	// Linux reports EIO when the PTY's last slave closes.
	return errors.Is(err, io.EOF) || errors.Is(err, os.ErrClosed) || errors.Is(err, syscall.EIO)
}

func terminalWinsize(size *TerminalSize) *pty.Winsize {
	return &pty.Winsize{Rows: uint16(size.Rows), Cols: uint16(size.Cols)}
}
