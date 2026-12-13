package daggercmd

import (
	"context"
	"fmt"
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
	startCmd.Flags().StringArray("port", nil, "Forward `HOST:SERVICE` ports (repeatable; host 0 selects a free port; overrides dagger.toml)")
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
		portFlags, err := cmd.Flags().GetStringArray("port")
		if err != nil {
			return err
		}
		portOverrides, err := parseStartPortOverrides(portFlags)
		if err != nil {
			return err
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
				return runServices(ctx, dag, services, portOverrides)
			},
		)
	},
}

func runServices(ctx context.Context, dag *dagger.Client, services *core.Artifacts, portOverrides []core.PortForward) (rerr error) {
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
	servicePorts := make([]startServicePorts, len(results))
	for i, result := range results {
		if result.Value == nil || result.Value.Type != "Service" {
			return fmt.Errorf("%s did not return a Service", result.Artifact.URI)
		}
		servicePorts[i].uri = result.Artifact.URI
		name := strings.Join(result.Artifact.Path, "/")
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
			servicePorts[i].configured = append(servicePorts[i].configured, core.PortForward{Frontend: frontend, Backend: mapping.BackendPort, Protocol: core.NetworkProtocolTcp})
		}
		// Overrides identify services by their declared ports, even when the
		// workspace config forwards those ports to different host ports.
		if len(servicePorts[i].configured) == 0 || len(portOverrides) > 0 {
			var response struct {
				Node struct {
					Ports []struct {
						Port     int
						Protocol string
					}
				}
			}
			err := dag.Do(ctx, &dagger.Request{Query: `query($id: ID!) {
				node(id: $id) { ... on Service { ports(declared: true) { port protocol } } }
			}`, Variables: map[string]any{"id": result.Value.ID}}, &dagger.Response{Data: &response})
			if err != nil {
				return err
			}
			for _, port := range response.Node.Ports {
				servicePorts[i].declared = append(servicePorts[i].declared, core.PortForward{
					Frontend: port.Port,
					Backend:  port.Port,
					Protocol: core.NetworkProtocol(port.Protocol),
				})
			}
		}
	}
	tunnelOpts, err := startServicePortMappings(servicePorts, portOverrides)
	if err != nil {
		return err
	}
	jobs, runCtx := errgroup.WithContext(ctx)
	for i, result := range results {
		jobs.Go(func() (err error) {
			serviceCtx, span := Tracer().Start(runCtx, result.Artifact.URI, trace.WithAttributes(attribute.String(telemetryattrs.ServiceNameAttr, result.Artifact.URI), attribute.Bool(telemetry.UIRollUpLogsAttr, true)))
			defer telemetry.EndWithCause(span, &err)
			service := core.Ref[*core.Service](core.NewQuery(dag), result.Value.ID)
			tunnel, err := core.NewQuery(dag).Host().Tunnel(service, tunnelOpts[i]).Start(serviceCtx)
			if err != nil {
				return err
			}
			ports, err := tunnel.Ports(serviceCtx)
			if err != nil {
				return err
			}
			urls := make([]string, 0, len(ports))
			for _, port := range ports {
				number, err := port.Port(serviceCtx)
				if err != nil {
					return err
				}
				scheme := "http"
				if number == 443 {
					scheme = "https"
				}
				urls = append(urls, fmt.Sprintf("%s://localhost:%d", scheme, number))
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
