package daggercmd

import (
	"context"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/engine/client"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/engine/telemetryattrs"
	telemetry "github.com/dagger/otel-go"
	"github.com/spf13/cobra"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"
)

var (
	startListMode      bool
	startAllInterfaces bool
	// noForwardFlag is start's --no-forward.
	noForwardFlag bool
)

func init() {
	registerCommandArtifactFlags(startCmd)
	startCmd.Flags().BoolVarP(&startListMode, "list", "l", false, "List available services")
	startCmd.Flags().BoolVar(&startAllInterfaces, "all-interfaces", false, "Listen on all host interfaces (default 127.0.0.1)")
	startCmd.Flags().BoolVar(&detachFlag, "detach", false, "Run the services and forward their ports in the background, in a detached session (experimental)")
	startCmd.Flags().BoolVar(&noForwardFlag, "no-forward", false, "With --detach, only start the services, leaving no local process; forward them later with 'dagger --session ID start --detach' (experimental)")
}

var startCmd = &cobra.Command{
	Use:     "start [MATRIX | LINK]... [OPTIONS]",
	Aliases: []string{"up"},
	Short:   "Run your project's services for local development — databases, APIs, dev servers, etc.",
	Args:    cobra.ArbitraryArgs,
	Annotations: map[string]string{
		showFinalProgressKey: "true",
		// "up" is the former name of this command.
		hiddenAliasesAnnotation: "up",
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		if noForwardFlag && !detachFlag && !inBackground {
			return fmt.Errorf("--no-forward requires --detach")
		}
		if detachFlag && !startListMode {
			return runDetached(cmd.OutOrStdout())
		}
		if !startListMode {
			previous := opts.RootFilter
			opts.RootFilter = (*dagui.DB).ServiceDisplaySpans
			defer func() { opts.RootFilter = previous }()
		}
		params, err := artifactClientParams(client.Params{SkipWorkspaceModules: true}, args)
		if err != nil {
			return err
		}
		params = backgroundClientParams(params)
		return withArtifactEngine(
			cmd.Context(),
			params,
			func(ctx context.Context, engineClient *client.Client) error {
				dag := engineClient.Dagger()
				ws := core.NewQuery(dag).CurrentWorkspace()
				all, err := commandArtifactsWithFlags(ctx, dag, ws, cmd, args, true)
				if err != nil {
					return err
				}
				services, err := commandArtifactTargets(ctx, dag, ws, cmd, all)
				if err != nil {
					return err
				}
				if startListMode {
					return listArtifactSelection(ctx, dag, services, cmd)
				}
				return runServices(ctx, dag, services, cmd)
			},
		)
	},
}

func runServices(ctx context.Context, dag *dagger.Client, services *core.Artifacts, _ *cobra.Command) (rerr error) {
	ctx = artifactExecutionContext(ctx)
	ctx, zoomSpan := Tracer().Start(ctx, "services", telemetry.Passthrough())
	// The report uses this span's failure to include the cause and its logs.
	defer telemetry.EndWithCause(zoomSpan, &rerr)
	Frontend.SetPrimary(dagui.SpanID{SpanID: zoomSpan.SpanContext().SpanID()})
	slog.SetDefault(slog.SpanLogger(ctx, InstrumentationLibrary))
	// Services hold their slot until they stop, so a limit would leave queued
	// services waiting forever.
	results, err := evaluateArtifacts(ctx, dag, services, false, 0)
	if err != nil {
		return err
	}
	if err := artifactResultErrors(results); err != nil {
		return err
	}
	if len(results) == 0 {
		return fmt.Errorf("no services found")
	}
	if noForwardFlag {
		return startServices(ctx, dag, results)
	}
	cfg, err := artifactWorkspaceConfig(ctx, core.NewQuery(dag).CurrentWorkspace())
	if err != nil {
		return err
	}
	// Reserve explicit host ports first. An automatic port must not take a
	// port that a later service needs. Several host ports can map to one
	// backend port, so keep the host port as the key.
	tunnels := make([]*core.Service, len(results))
	endpoints := make([][]startEndpoint, len(results))
	claimed := map[int]string{}
	mappings := make([]map[int]int, len(results))
	for i, result := range results {
		if result.Value == nil || result.Value.Type != "Service" {
			return fmt.Errorf("%s did not return a Service", result.Artifact.URI)
		}
		name := strings.Join(result.Artifact.Path, "/")
		mappings[i] = map[int]int{}
		for host, mapping := range cfg.Ports {
			backend := strings.ReplaceAll(mapping.BackendService, ":", "/")
			for moduleName, module := range cfg.Modules {
				if module.Main {
					backend = strings.TrimPrefix(backend, moduleName+"/")
				}
			}
			if backend != name {
				continue
			}
			frontend, err := strconv.Atoi(host)
			if err != nil {
				return err
			}
			if owner, taken := claimed[frontend]; taken {
				return fmt.Errorf("%s: host port %d already mapped by %s", result.Artifact.URI, frontend, owner)
			}
			mappings[i][frontend] = mapping.BackendPort
			claimed[frontend] = result.Artifact.URI
		}
	}

	query := core.NewQuery(dag)
	for i, result := range results {
		service := core.Ref[*core.Service](query, result.Value.ID)
		eps, err := serviceEndpoints(ctx, dag, result.Value.ID)
		if err != nil {
			return err
		}
		if len(mappings[i]) > 0 {
			// A mapping selects among endpoints that can be forwarded over TCP.
			for _, ep := range eps {
				if ep.ForwardLevel == core.ForwardLevelIp {
					service = service.WithoutEndpoint(ep.Name)
				}
			}
			tunnels[i], endpoints[i], err = mappedStartService(ctx, query, service, mappings[i])
			if err != nil {
				return fmt.Errorf("%s: %w", result.Artifact.URI, err)
			}
			continue
		}
		tunnels[i], endpoints[i], err = automaticStartService(result.Artifact.URI, service, eps, claimed)
		if err != nil {
			return err
		}
	}
	// A detached start has started once every port forward listens.
	var readyMu sync.Mutex
	var readyURLs []string
	var listening sync.WaitGroup
	listening.Add(len(results))
	go func() {
		listening.Wait()
		reportBackgroundStarted(readyURLs)
	}()
	jobs, runCtx := errgroup.WithContext(ctx)
	for i, result := range results {
		jobs.Go(func() (err error) {
			serviceCtx, span := Tracer().Start(runCtx, result.Artifact.URI, trace.WithAttributes(attribute.String(telemetryattrs.ServiceNameAttr, result.Artifact.URI), attribute.Bool(telemetry.UIRollUpLogsAttr, true)))
			defer telemetry.EndWithCause(span, &err)
			// Start the service on its own, so that it belongs to the session
			// rather than to this client's port forward, and keeps running
			// when this client leaves. The tunnel below forwards the service
			// with the host's port choices applied (tunnels[i]); the backends
			// of both are the same running containers.
			if _, err := core.Ref[*core.Service](query, result.Value.ID).Start(serviceCtx); err != nil {
				return err
			}
			tunnel, err := core.NewQuery(dag).Host().Tunnel(tunnels[i], core.HostTunnelOpts{AllInterfaces: startAllInterfaces}).Start(serviceCtx)
			if err != nil {
				return err
			}
			urls := make([]string, 0, len(endpoints[i]))
			for _, ep := range endpoints[i] {
				addr, err := tunnel.Address(serviceCtx, ep.Name)
				if err != nil {
					return err
				}
				urls = append(urls, ep.scheme(addr)+"://"+addr)
			}
			span.SetAttributes(attribute.StringSlice(telemetryattrs.ServiceURLsAttr, urls))
			readyMu.Lock()
			readyURLs = append(readyURLs, urls...)
			readyMu.Unlock()
			listening.Done()
			_, ready := Tracer().Start(serviceCtx, "ready "+strings.Join(urls, " "), trace.WithAttributes(attribute.StringSlice(telemetryattrs.ServiceURLsAttr, urls)))
			defer ready.End()
			<-serviceCtx.Done()
			return nil
		})
	}
	err = jobs.Wait()
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// automaticStartService reserves ports for the TCP endpoints that can
// run behind a host tunnel. Port zero requests a free port at startup.
func automaticStartService(uri string, service *core.Service, eps []startEndpoint, claimed map[int]string) (*core.Service, []startEndpoint, error) {
	var selected []startEndpoint
	for _, ep := range eps {
		// A host tunnel forwards only TCP, and refuses IP endpoints.
		if ep.ForwardLevel == core.ForwardLevelIp && ep.TCPPort != nil {
			service = service.WithoutEndpoint(ep.Name)
			continue
		}
		if ep.TCPPort == nil {
			continue
		}
		port := *ep.TCPPort
		if owner, taken := claimed[port]; port != 0 && (taken || !hostPortFree(port)) {
			if ep.ForwardLevel == core.ForwardLevelTcpSamePort {
				if owner == "" {
					owner = "another process"
				}
				return nil, nil, fmt.Errorf("%s: endpoint %q needs port %d, which %s uses", uri, ep.Name, port, owner)
			}
			port = 0
		}
		if port != 0 {
			claimed[port] = uri
		}
		if port != *ep.TCPPort {
			service = service.WithTCPPort(ep.Name, port)
		}
		selected = append(selected, ep)
	}
	if len(selected) == 0 {
		return nil, nil, fmt.Errorf("%s has no TCP endpoints", uri)
	}
	return service, selected, nil
}

// mappedStartService exposes only the endpoints the workspace requested.
// Give each mapping its own name so that HostTunnel.address can report
// each listener even when they share a backend.
func mappedStartService(ctx context.Context, query *core.Query, source *core.Service, mappings map[int]int) (*core.Service, []startEndpoint, error) {
	service := query.Service()
	selected := make([]startEndpoint, 0, len(mappings))
	for _, host := range slices.Sorted(maps.Keys(mappings)) {
		backend := mappings[host]
		if host != 0 && !hostPortFree(host) {
			return nil, nil, fmt.Errorf("service needs port %d, which another process uses", host)
		}
		endpoint := source.EndpointByPort(backend)
		protocol, err := endpoint.AppProtocol(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("cannot map host port %d to service port %d: %w", host, backend, err)
		}
		ep := startEndpoint{TCPPort: &backend, AppProtocol: &protocol}
		if host != backend {
			endpoint = endpoint.WithTCPPort(host)
		}
		ep.Name = "tcp-" + strconv.Itoa(host)
		service = service.WithEndpoint(ep.Name, endpoint)
		selected = append(selected, ep)
	}
	return service, selected, nil
}

// startEndpoint is an endpoint of a service that dagger start runs.
type startEndpoint struct {
	Name         string
	TCPPort      *int
	AppProtocol  *string
	ForwardLevel core.ForwardLevel
}

// scheme is the URL scheme of the endpoint: its appProtocol, or a guess from
// its port.
func (ep startEndpoint) scheme(addr string) string {
	if ep.AppProtocol != nil && *ep.AppProtocol != "" {
		return *ep.AppProtocol
	}
	if strings.HasSuffix(addr, ":443") || (ep.TCPPort != nil && *ep.TCPPort == 443) {
		return "https"
	}
	return "http"
}

func serviceEndpoints(ctx context.Context, dag *dagger.Client, id core.ID) ([]startEndpoint, error) {
	var res struct {
		Node struct {
			Endpoints []string
		}
	}
	err := dag.Do(ctx, &dagger.Request{
		Query:     `query($id: ID!) { node(id: $id) { ... on Service { endpoints } } }`,
		Variables: map[string]any{"id": id},
	}, &dagger.Response{Data: &res})
	if err != nil {
		return nil, err
	}
	eps := make([]startEndpoint, 0, len(res.Node.Endpoints))
	for _, name := range res.Node.Endpoints {
		var res struct {
			Node struct {
				Endpoint startEndpoint
			}
		}
		err := dag.Do(ctx, &dagger.Request{
			Query: `query($id: ID!, $name: String!) { node(id: $id) { ... on Service {
				endpoint: endpointByName(name: $name) { tcpPort appProtocol forwardLevel }
			} } }`,
			Variables: map[string]any{"id": id, "name": name},
		}, &dagger.Response{Data: &res})
		if err != nil {
			return nil, fmt.Errorf("endpoint %q: %w", name, err)
		}
		ep := res.Node.Endpoint
		ep.Name = name
		eps = append(eps, ep)
	}
	return eps, nil
}

// hostPortFree reports whether a TCP port of the host is free.
func hostPortFree(port int) bool {
	host := "127.0.0.1"
	if startAllInterfaces {
		host = "0.0.0.0"
	}
	l, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}

// startServices starts the services in the session and leaves them running,
// with no forwarding.
func startServices(ctx context.Context, dag *dagger.Client, results []artifactValueResult) error {
	jobs, ctx := errgroup.WithContext(ctx)
	for _, result := range results {
		if result.Value == nil || result.Value.Type != "Service" {
			return fmt.Errorf("%s did not return a Service", result.Artifact.URI)
		}
		jobs.Go(func() error {
			_, err := core.Ref[*core.Service](core.NewQuery(dag), result.Value.ID).Start(ctx)
			return err
		})
	}
	if err := jobs.Wait(); err != nil {
		return err
	}
	reportStartedWithoutProcess()
	return nil
}
