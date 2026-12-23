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

var (
	startListMode      bool
	startAllInterfaces bool
	startForwards      []string
)

func init() {
	registerCommandArtifactFlags(startCmd)
	startCmd.Flags().StringArrayVar(&startForwards, "forward", nil, "Forward `LISTENER:ENDPOINT` by service port or name (repeatable)")
	startCmd.Flags().BoolVarP(&startListMode, "list", "l", false, "List available services")
	startCmd.Flags().BoolVar(&startAllInterfaces, "all-interfaces", false, "Listen on all host interfaces (default 127.0.0.1)")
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
				services, err := commandArtifactTargets(ctx, dag, ws, cmd, all)
				if err != nil {
					return err
				}
				if startListMode {
					return listArtifactSelection(ctx, dag, services, cmd)
				}
				return runServices(ctx, engineClient, services)
			},
		)
	},
}

func runServices(ctx context.Context, ec *client.Client, services *core.Artifacts) (rerr error) {
	dag := ec.Dagger()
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
	targets := make([]startTarget, len(results))
	for i, result := range results {
		if result.Value == nil || result.Value.Type != "Service" {
			return fmt.Errorf("%s did not return a Service", result.Artifact.URI)
		}
		eps, err := serviceEndpoints(ctx, dag, result.Value.ID)
		if err != nil {
			return err
		}
		targets[i] = startTarget{
			uri: result.Artifact.URI, path: strings.Join(result.Artifact.Path, "/"),
			service: core.Ref[*core.Service](core.NewQuery(dag), result.Value.ID), endpoints: eps,
		}
	}
	if err := configureStartForwards(cfg, targets, startForwards); err != nil {
		return err
	}
	if err := prepareStartTargets(core.NewQuery(dag), targets); err != nil {
		return err
	}

	jobs, runCtx := errgroup.WithContext(ctx)
	for _, target := range targets {
		jobs.Go(func() (err error) {
			serviceCtx, span := Tracer().Start(runCtx, target.uri, trace.WithAttributes(attribute.String(telemetryattrs.ServiceNameAttr, target.uri), attribute.Bool(telemetry.UIRollUpLogsAttr, true)))
			defer telemetry.EndWithCause(span, &err)
			urls, err := target.runLocalForwards(serviceCtx, jobs, ec)
			if err != nil {
				return err
			}
			if len(target.endpoints) > 0 {
				tunnel, err := core.NewQuery(dag).Host().Tunnel(target.tunnel, core.HostTunnelOpts{AllInterfaces: startAllInterfaces}).Start(serviceCtx)
				if err != nil {
					return err
				}
				for _, ep := range target.endpoints {
					addr, err := tunnel.Address(serviceCtx, ep.Name)
					if err != nil {
						return err
					}
					urls = append(urls, ep.scheme(addr)+"://"+addr)
				}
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

// Reserve fixed listeners before selecting any automatic host ports.
func prepareStartTargets(query *core.Query, targets []startTarget) error {
	claimed := map[int]string{}
	for _, t := range targets {
		for _, b := range t.forwards {
			if b.port == 0 {
				continue
			}
			if owner, taken := claimed[b.port]; taken {
				return fmt.Errorf("%s: host port %d already mapped by %s", t.uri, b.port, owner)
			}
			if b.host == "" && !hostPortFree(b.port) {
				return fmt.Errorf("%s: service needs port %d, which another process uses", t.uri, b.port)
			}
			claimed[b.port] = t.uri
		}
	}
	for i := range targets {
		if err := targets[i].prepare(query, claimed); err != nil {
			return fmt.Errorf("%s: %w", targets[i].uri, err)
		}
	}
	return nil
}

// Only automatic host ports can fall back to a free port.
func automaticHostPort(uri string, ep startEndpoint, claimed map[int]string) (int, error) {
	port := *ep.TCPPort
	if owner, taken := claimed[port]; port != 0 && (taken || !hostPortFree(port)) {
		if ep.ForwardLevel == core.ForwardLevelTcpSamePort {
			if owner == "" {
				owner = "another process"
			}
			return 0, fmt.Errorf("endpoint %q needs port %d, which %s uses", ep.Name, port, owner)
		}
		port = 0
	}
	if port != 0 {
		claimed[port] = uri
	}
	return port, nil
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
