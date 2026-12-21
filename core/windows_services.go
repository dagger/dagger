package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/dagger/dagger/engine/session/mac"
	vm "github.com/dagger/dagger/engine/session/windowsvm"
	"github.com/opencontainers/go-digest"
)

type WindowsEndpoint struct {
	Alias, Scheme string
	Port          int
}

func (c *WindowsContainer) WithServiceBinding(ctx context.Context, service dagql.ObjectResult[*Service], alias string) (*WindowsContainer, error) {
	if !mac.ValidServiceAlias(alias) {
		return nil, fmt.Errorf("invalid Windows service alias %q", alias)
	}
	if service.Self() == nil || service.Self().TunnelUpstream.Self() != nil {
		return nil, errors.New("bind the original TCP service to Windows")
	}
	alias = strings.ToLower(alias)
	b, _, err := newServiceBinding(ctx, service, alias)
	if err != nil {
		return nil, err
	}
	cp := *c
	cp.Services = slices.Clone(c.Services)
	for i, old := range cp.Services {
		if slices.Contains(old.Aliases, alias) {
			cp.Services[i] = b
			return &cp, nil
		}
	}
	cp.Services = append(cp.Services, b)
	return &cp, nil
}

type windowsRoute func(context.Context) (net.Conn, error)
type windowsRelay struct {
	routes   []windowsRoute
	terminal *engineutil.TerminalClient
}

func (r windowsRelay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.NotFound(w, req)
		return
	}
	if req.URL.Path == "/resize" && r.terminal != nil {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		enc := json.NewEncoder(flushWindows{w})
		for {
			select {
			case size, ok := <-r.terminal.ResizeCh:
				if !ok || enc.Encode([2]uint32{size.Cols, size.Rows}) != nil {
					return
				}
			case <-req.Context().Done():
				return
			}
		}
	}
	if req.URL.Path == "/terminal" && r.terminal != nil {
		term := r.terminal
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		done := make(chan struct{})
		go func() { _, _ = io.Copy(term.Stdout, req.Body); close(done) }()
		go func() {
			select {
			case <-req.Context().Done():
			case <-done:
			}
			term.Stdin.Close()
		}()
		_, _ = io.Copy(flushWindows{w}, term.Stdin)
		<-done
		return
	}
	idx, err := strconv.Atoi(strings.TrimPrefix(req.URL.Path, "/"))
	if err != nil || idx < 0 || idx >= len(r.routes) {
		http.NotFound(w, req)
		return
	}
	conn, err := r.routes[idx](req.Context())
	if err != nil {
		http.Error(w, "service unavailable", http.StatusBadGateway)
		return
	}
	defer conn.Close()
	stop := context.AfterFunc(req.Context(), func() { conn.Close() })
	defer stop()
	w.WriteHeader(http.StatusOK)
	w.(http.Flusher).Flush()
	go func() {
		_, _ = io.Copy(conn, req.Body)
		if c, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = c.CloseWrite()
		}
	}()
	_, _ = io.Copy(flushWindows{w}, conn)
}

type flushWindows struct{ http.ResponseWriter }

func (w flushWindows) Write(data []byte) (int, error) {
	n, err := w.ResponseWriter.Write(data)
	w.ResponseWriter.(http.Flusher).Flush()
	return n, err
}

func (s windowsStep) startServices(ctx context.Context, cmd *vm.Command, relay *windowsRelay, cancel context.CancelCauseFunc) (func(), error) {
	if len(s.Services) == 0 && len(s.Endpoints) == 0 {
		return func() {}, nil
	}
	q, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	services, err := q.Services(ctx)
	if err != nil {
		return nil, err
	}
	bk, err := q.Engine(ctx)
	if err != nil {
		return nil, err
	}
	// Keep individual aliases on the container for replacement, but start
	// each service only once per step.
	var targets ServiceBindings
	seen := map[digest.Digest]int{}
	for _, b := range s.Services {
		key, err := b.Service.ContentPreferredDigest(ctx)
		if err != nil {
			return nil, err
		}
		if i, ok := seen[key]; ok {
			for _, alias := range b.Aliases {
				targets[i].Aliases = targets[i].Aliases.With(alias)
			}
			continue
		}
		seen[key] = len(targets)
		b.Aliases = slices.Clone(b.Aliases)
		targets = append(targets, b)
	}
	detach, running, err := services.StartBindings(ctx, targets)
	if err != nil {
		return nil, err
	}
	bindings, destinations, err := macServiceRoutes(targets, running)
	if err != nil {
		detach()
		return nil, err
	}
	resolved := map[string]bool{}
	for i, service := range bindings {
		for _, port := range service.Ports {
			dest := destinations[service.Alias][port]
			relay.routes = append(relay.routes, func(ctx context.Context) (net.Conn, error) { return bk.Dialer.DialContext(ctx, "tcp", dest) })
			addr := uint32(i + 1)
			cmd.Listeners = append(cmd.Listeners, &vm.Listener{Names: service.Names, Address: addr, Port: port})
			for name, ep := range s.Endpoints {
				if ep.Port != int(port) || !slices.Contains(service.Names, ep.Alias) {
					continue
				}
				value := fmt.Sprintf("127.77.0.%d:%d", addr, port)
				if ep.Scheme != "" {
					value = ep.Scheme + "://" + value
				}
				if cmd.Env == nil {
					cmd.Env = map[string]string{}
				}
				cmd.Env[name] = value
				resolved[name] = true
			}
		}
	}
	if len(resolved) != len(s.Endpoints) {
		detach()
		return nil, errors.New("the Windows endpoint must name a bound TCP service and exposed port")
	}
	_, stop := monitorServiceBindings(ctx, targets, running, cancel)
	return func() { stop(); detach() }, nil
}

// The shell is a fresh standard user. The caller supplies the evaluated
// workspace. Secret variables are intentionally omitted.
func (c *WindowsContainer) Terminal(ctx context.Context, id *call.ID, workspace dagql.ObjectResult[*Directory], args []string, nested bool) (rerr error) {
	if len(args) == 0 {
		args = []string{"cmd.exe"}
	}
	t := *c
	t.Overlay = workspace
	t.steps = nil
	t.Secrets = nil
	t.Exclusive = true
	shell, err := t.WithCommand(args, false, 7200, nested)
	if err != nil {
		return err
	}
	term, _, err := prepTerminal(ctx, id, nil)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer func() {
		code := 0
		if rerr != nil {
			code = 1
		}
		rerr = errors.Join(rerr, term.Close(code))
	}()
	go func() {
		select {
		case <-term.ErrCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	return shell.withProvider(ctx, func(ctx context.Context, p vm.ProviderClient) error { return shell.execute(ctx, p, "", term) })
}
