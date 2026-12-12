package daggercmd

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"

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

var startListMode bool

func init() {
	registerCommandArtifactFlags(startCmd)
	startCmd.Flags().BoolVarP(&startListMode, "list", "l", false, "List available services")
}

var startCmd = &cobra.Command{
	Use:     "start [FILTERS] [OPTIONS]",
	Aliases: []string{"up"},
	Short:   "Run your project's services for local development — databases, APIs, dev servers, etc.",
	Args:    cobra.ArbitraryArgs,
	Annotations: map[string]string{
		showFinalProgressKey: "true",
		// "up" is the former name of this command.
		hiddenAliasesAnnotation: "up",
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		if !startListMode {
			previous := opts.RootFilter
			opts.RootFilter = (*dagui.DB).ServiceDisplaySpans
			defer func() { opts.RootFilter = previous }()
		}
		params, err := artifactClientParams(client.Params{SkipWorkspaceModules: true}, args)
		if err != nil {
			return err
		}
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
				services, err := commandArtifactTargets(ctx, dag, cmd, all)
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
	cfg, err := artifactWorkspaceConfig(ctx, core.NewQuery(dag).CurrentWorkspace())
	if err != nil {
		return err
	}
	// Each TCP endpoint gets its own port on the host, or the port that the
	// workspace maps to it. If the port is taken, it gets a random port.
	tunnels := make([]*core.Service, len(results))
	endpoints := make([][]startEndpoint, len(results))
	claimed := map[int]string{}
	for i, result := range results {
		if result.Value == nil || result.Value.Type != "Service" {
			return fmt.Errorf("%s did not return a Service", result.Artifact.URI)
		}
		name := strings.Join(result.Artifact.Path, "/")
		mapped := map[int]int{}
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
			mapped[mapping.BackendPort] = frontend
		}
		service := core.Ref[*core.Service](core.NewQuery(dag), result.Value.ID)
		eps, err := serviceEndpoints(ctx, dag, result.Value.ID)
		if err != nil {
			return err
		}
		for _, ep := range eps {
			// A host tunnel forwards only TCP, and refuses IP endpoints.
			if ep.ForwardLevel == "IP" && ep.TCPPort != nil {
				service = service.WithoutEndpoint(ep.Name)
				continue
			}
			if ep.TCPPort == nil {
				continue
			}
			port := *ep.TCPPort
			frontend, isMapped := mapped[port]
			if isMapped {
				port = frontend
			}
			if owner, taken := claimed[port]; port != 0 && (taken || !hostPortFree(port)) {
				if isMapped || ep.ForwardLevel == "TCP_SAME_PORT" {
					if owner == "" {
						owner = "another process"
					}
					return fmt.Errorf("%s: endpoint %q needs port %d, which %s uses", result.Artifact.URI, ep.Name, port, owner)
				}
				port = 0
			}
			if port != 0 {
				claimed[port] = result.Artifact.URI
			}
			if port != *ep.TCPPort {
				service = service.WithEndpoint(ep.Name, service.Endpoint(ep.Name).WithTCPPort(port))
			}
			endpoints[i] = append(endpoints[i], ep)
		}
		if len(endpoints[i]) == 0 {
			return fmt.Errorf("%s has no TCP endpoints", result.Artifact.URI)
		}
		tunnels[i] = service
	}
	jobs, runCtx := errgroup.WithContext(ctx)
	for i, result := range results {
		jobs.Go(func() (err error) {
			serviceCtx, span := Tracer().Start(runCtx, result.Artifact.URI, trace.WithAttributes(attribute.String(telemetryattrs.ServiceNameAttr, result.Artifact.URI), attribute.Bool(telemetry.UIRollUpLogsAttr, true)))
			defer telemetry.EndWithCause(span, &err)
			tunnel, err := core.NewQuery(dag).Host().Tunnel(tunnels[i]).Start(serviceCtx)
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

// startEndpoint is an endpoint of a service that dagger start runs.
type startEndpoint struct {
	Name         string
	TCPPort      *int
	AppProtocol  *string
	ForwardLevel string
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
				endpoint(name: $name) { tcpPort appProtocol forwardLevel }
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
	l, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}
