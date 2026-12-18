package schema

import (
	"context"
	"fmt"
	"runtime/debug"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/slog"
)

type serviceSchema struct{}

var _ SchemaResolvers = &serviceSchema{}

func (s *serviceSchema) Install(srv *dagql.Server) {
	dagql.Fields[*core.Container]{
		dagql.NodeFunc("asService", s.containerAsServiceLegacy).
			View(BeforeVersion("v0.15.0")).
			Doc(`Turn the container into a Service.`,
				`Be sure to set any exposed ports before this conversion.`),

		dagql.NodeFunc("asService", s.containerAsService).
			View(AfterVersion("v0.15.0")).
			Doc(`Turn the container into a Service.`,
				`Be sure to set any exposed ports before this conversion.`).
			Args(
				dagql.Arg("args").Doc(
					`Command to run instead of the container's default command (e.g., ["go", "run", "main.go"]).`,
					`If empty, the container's default command is used.`),
				dagql.Arg("useEntrypoint").Doc(
					`If the container has an entrypoint, prepend it to the args.`),
				disableNestingArg,
				legacyNestingArg,
				deprecatedNestingArg,
				newSessionNestingArg,
				dagql.Arg("insecureRootCapabilities").Doc(
					`Execute the command with all root capabilities. This is similar to
					running a command with "sudo" or executing "docker run" with the
					"--privileged" flag. Containerization does not provide any security
					guarantees when using this option. It should only be used when
					absolutely necessary and only with trusted commands.`),
				dagql.Arg("expand").Doc(
					`Replace "${VAR}" or "$VAR" in the args according to the current `+
						`environment variables defined in the container (e.g. "/$VAR/foo").`),
				dagql.Arg("noInit").Doc(
					`If set, skip the automatic init process injected into containers by default.`,
					`This should only be used if the user requires that their exec process be the
					pid 1 process in the container. Otherwise it may result in unexpected behavior.`,
				),
			),

		dagql.NodeFunc("asStdioServer", s.containerAsStdioServer).
			View(serviceEndpointsView).
			Doc(`Turn the container into a stdio server: an endpoint that starts a new process for each connection.`,
				`The connection is the stdin and the stdout of the process. Its stderr goes to the logs.`,
				`When the process exits with an error, the connection is aborted with that error.`).
			Args(
				dagql.Arg("args").Doc(
					`Command to run instead of the container's default command (e.g., ["node", "mcp-server.js"]).`,
					`If empty, the container's default command is used.`),
				dagql.Arg("useEntrypoint").Doc(
					`If the container has an entrypoint, prepend it to the args.`),
				disableNestingArg,
				// Keep the shared asService field confined to legacy views.
				// asStdioServer exists only in newer views.
				legacyNestingArg,
				newSessionNestingArg,
				dagql.Arg("insecureRootCapabilities").Doc(
					`Execute the command with all root capabilities. This is similar to
					running a command with "sudo" or executing "docker run" with the
					"--privileged" flag. Containerization does not provide any security
					guarantees when using this option. It should only be used when
					absolutely necessary and only with trusted commands.`),
				dagql.Arg("expand").Doc(
					`Replace "${VAR}" or "$VAR" in the args according to the current `+
						`environment variables defined in the container (e.g. "/$VAR/foo").`),
				dagql.Arg("noInit").Doc(
					`If set, skip the automatic init process injected into containers by default.`),
			),

		dagql.NodeFunc("up", s.containerUpLegacy).
			View(BeforeVersion("v0.15.2")).
			DoNotCache("Starts a host tunnel, possibly with ports that change each time it's started.").
			Doc(`Starts a Service and creates a tunnel that forwards traffic from the caller's network to that service.`,
				`Be sure to set any exposed ports before calling this api.`).
			Args(
				dagql.Arg("ports").Doc(`List of frontend/backend port mappings to forward.`,
					`Frontend is the port accepting traffic on the host, backend is the service port.`),
				dagql.Arg("random").Doc(`Bind each tunnel port to a random port on the host.`),
				dagql.Arg("allInterfaces").View(serviceEndpointsView).Doc(`Listen on all host interfaces (0.0.0.0). Other machines can then connect to the forwarded ports.`),
			),

		dagql.NodeFunc("up", s.containerUp).
			View(AfterVersion("v0.15.2")).
			DoNotCache("Starts a host tunnel, possibly with ports that change each time it's started.").
			Doc(`Starts a Service and creates a tunnel that forwards traffic from the caller's network to that service.`,
				`Be sure to set any exposed ports before calling this api.`).
			Args(
				dagql.Arg("random").Doc(`Bind each tunnel port to a random port on the host.`),
				dagql.Arg("ports").Doc(`List of frontend/backend port mappings to forward.`,
					`Frontend is the port accepting traffic on the host, backend is the service port.`),
				dagql.Arg("args").Doc(
					`Command to run instead of the container's default command (e.g., ["go", "run", "main.go"]).`,
					`If empty, the container's default command is used.`),
				dagql.Arg("useEntrypoint").Doc(
					`If the container has an entrypoint, prepend it to the args.`),
				disableNestingArg,
				legacyNestingArg,
				deprecatedNestingArg,
				newSessionNestingArg,
				dagql.Arg("insecureRootCapabilities").Doc(
					`Execute the command with all root capabilities. This is similar to
					running a command with "sudo" or executing "docker run" with the
					"--privileged" flag. Containerization does not provide any security
					guarantees when using this option. It should only be used when
					absolutely necessary and only with trusted commands.`),
				dagql.Arg("expand").Doc(
					`Replace "${VAR}" or "$VAR" in the args according to the current `+
						`environment variables defined in the container (e.g. "/$VAR/foo").`),
				dagql.Arg("noInit").Doc(
					`If set, skip the automatic init process injected into containers by default.`,
					`This should only be used if the user requires that their exec process be the
					pid 1 process in the container. Otherwise it may result in unexpected behavior.`,
				),
				dagql.Arg("allInterfaces").View(serviceEndpointsView).Doc(`Listen on all host interfaces (0.0.0.0). Other machines can then connect to the forwarded ports.`),
			),
	}.Install(srv)

	servicePorts := func(declaredDoc string) dagql.Field[*core.Service] {
		return dagql.NodeFunc("ports", s.ports).
			WithInput(dagql.PerCallInput).
			Doc(`Retrieves the list of ports provided by the service.`).
			Args(dagql.Arg("declared").Doc(declaredDoc).View(AfterVersion("v1.0.0-0")))
	}
	dagql.Fields[*core.Service]{
		Syncer[*core.Service]().
			Doc(`Forces evaluation of the pipeline in the engine.`),

		dagql.NodeFunc("hostname", s.hostname).
			Doc(`Retrieves a hostname which can be used by clients to reach this container.`),

		dagql.Func("withHostname", s.withHostname).
			Doc(`Configures a hostname which can be used by clients within the session to reach this container.`).
			Args(
				dagql.Arg("hostname").Doc(`The hostname to use.`),
			),

		servicePorts("Return only container ports declared before startup. Other service types return an empty list.").View(BeforeVersion(macAPIViewVersion)),
		servicePorts("Return ports declared before startup, including exposed container ports and the Mac desktop VNC port. Returns an empty list for tunnels.").View(AfterVersion(macAPIViewVersion)),

		dagql.NodeFunc("endpoint", s.endpoint).
			View(BeforeVersion(engine.ServiceEndpointsVersion)).
			DoNotCache("A tunnel service's endpoint can change if tunnel service is restarted.").
			Doc(`Retrieves an endpoint that clients can use to reach this container.`,
				`If no port is specified, the first exposed port is used. If none exist an error is returned.`,
				`If a scheme is specified, a URL is returned. Otherwise, a host:port pair is returned.`).
			Args(
				dagql.Arg("port").Doc(`The exposed port number for the endpoint`),
				dagql.Arg("scheme").Doc(`Return a URL with the given scheme, eg. http for http://`),
			),

		dagql.NodeFunc("start", s.start).
			DoNotCache("Imperatively mutates runtime state.").
			Doc(`Start the service and wait for its health checks to succeed.`,
				`Services bound to a Container do not need to be manually started.`),

		dagql.NodeFunc("up", s.up).
			DoNotCache("Starts a host tunnel, possibly with ports that change each time it's started.").
			Doc(`Creates a tunnel that forwards traffic from the caller's network to this service.`).
			Args(
				dagql.Arg("ports").Doc(`List of frontend/backend port mappings to forward.`,
					`Frontend is the port accepting traffic on the host, backend is the service port.`),
				dagql.Arg("random").Doc(`Bind each tunnel port to a random port on the host.`),
				dagql.Arg("allInterfaces").View(serviceEndpointsView).Doc(`Listen on all host interfaces (0.0.0.0). Other machines can then connect to the forwarded ports.`),
			),

		dagql.NodeFunc("stop", s.stop).
			DoNotCache("Imperatively mutates runtime state.").
			Doc(`Stop the service.`).
			Args(
				dagql.Arg("kill").Doc(`Immediately kill the service without waiting for a graceful exit`),
			),

		dagql.NodeFunc("terminal", s.terminal).
			DoNotCache("Imperatively mutates runtime state.").Reevaluate(),
	}.Install(srv)
}

func (s *serviceSchema) containerAsServiceLegacy(ctx context.Context, parent dagql.ObjectResult[*core.Container], _ struct{}) (inst dagql.ObjectResult[*core.Service], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	var cur dagql.AnyObjectResult = parent
	var withExecCall *dagql.ResultCall
	var postExecCalls []*dagql.ResultCall
	for cur != nil {
		call, err := cur.ResultCall()
		if err != nil {
			return inst, err
		}
		if call.Field == "withExec" {
			withExecCall = call
			break
		}
		postExecCalls = append(postExecCalls, call)
		cur, err = cur.Receiver(ctx, srv)
		if err != nil {
			return inst, err
		}
	}
	if withExecCall == nil {
		if err := evaluateContainerMetadata(ctx, parent); err != nil {
			return inst, err
		}
		// no withExec found, so just rely on the entrypoint!
		svc, err := parent.Self().AsService(ctx, parent, core.ContainerAsServiceArgs{
			UseEntrypoint: true,
		})
		if err != nil {
			return inst, err
		}
		return dagql.NewObjectResultForCurrentCall(ctx, srv, svc)
	}

	// load the withExec receiver and use it as the base container, then reapply
	// any later container-returning selectors on top so the final service keeps
	// post-withExec mutations such as WithExposedPort.
	receiver, err := cur.Receiver(ctx, srv)
	if err != nil {
		return inst, err
	}
	if receiver == nil {
		return inst, fmt.Errorf("withExec receiver is nil")
	}
	ctr, ok := receiver.(dagql.ObjectResult[*core.Container])
	if !ok {
		return inst, fmt.Errorf("expected %T, but got %T", ctr, receiver)
	}

	// extract the withExec args
	withExecField, ok := ctr.ObjectType().FieldSpec(withExecCall.Field, withExecCall.View)
	if !ok {
		return inst, fmt.Errorf("could not find %s on %s", withExecCall.Field, ctr.Type().NamedType)
	}
	inputs, err := withExecField.Args.InputsFromResultCallArgs(ctx, withExecCall.Args, withExecCall.View)
	if err != nil {
		return inst, err
	}
	var withExecArgs containerExecArgs
	err = withExecField.Args.Decode(inputs, &withExecArgs, withExecCall.View)
	if err != nil {
		return inst, err
	}

	rebuilt := ctr
	for i := len(postExecCalls) - 1; i >= 0; i-- {
		call := postExecCalls[i]
		field, ok := rebuilt.ObjectType().FieldSpec(call.Field, call.View)
		if !ok {
			return inst, fmt.Errorf("could not find %s on %s", call.Field, rebuilt.Type().NamedType)
		}
		inputs, err := field.Args.InputsFromResultCallArgs(ctx, call.Args, call.View)
		if err != nil {
			return inst, err
		}
		selectorArgs := make([]dagql.NamedInput, 0, len(inputs))
		for _, argSpec := range field.Args.Inputs(call.View) {
			input, ok := inputs[argSpec.Name]
			if !ok {
				continue
			}
			selectorArgs = append(selectorArgs, dagql.NamedInput{
				Name:  argSpec.Name,
				Value: input,
			})
		}
		var next dagql.ObjectResult[*core.Container]
		if err := srv.Select(ctx, rebuilt, &next, dagql.Selector{
			Field: call.Field,
			Args:  selectorArgs,
			Nth:   int(call.Nth),
			View:  call.View,
		}); err != nil {
			return inst, err
		}
		rebuilt = next
	}

	if err := evaluateContainerMetadata(ctx, rebuilt); err != nil {
		return inst, err
	}
	expandedArgs := make([]string, len(withExecArgs.Args))
	for i, arg := range withExecArgs.Args {
		expandedArg, err := expandEnvVar(ctx, rebuilt.Self(), arg, withExecArgs.Expand)
		if err != nil {
			return inst, err
		}
		expandedArgs[i] = expandedArg
	}

	// create a service based on that withExec, but run it against the rebuilt
	// container state after reapplying the post-withExec container mutations.
	svc, err := rebuilt.Self().AsService(ctx, rebuilt, core.ContainerAsServiceArgs{
		Args:                          expandedArgs,
		UseEntrypoint:                 withExecArgs.UseEntrypoint,
		ExperimentalPrivilegedNesting: withExecArgs.ExperimentalPrivilegedNesting,
		InsecureRootCapabilities:      withExecArgs.InsecureRootCapabilities,
		NoInit:                        withExecArgs.NoInit,
	})
	if err != nil {
		return inst, err
	}
	if withExecArgs.ExecMD.Self != nil {
		svc.ExecMD = withExecArgs.ExecMD.Self
	}
	if withExecArgs.ModuleContext.Valid {
		moduleContext, err := withExecArgs.ModuleContext.Value.Load(ctx, srv)
		if err != nil {
			return inst, fmt.Errorf("load service module context: %w", err)
		}
		svc.ModuleContext = moduleContext
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, svc)
}

func (s *serviceSchema) containerAsService(ctx context.Context, parent dagql.ObjectResult[*core.Container], args core.ContainerAsServiceArgs) (*core.Service, error) {
	if core.Supports(ctx, defaultNestingVersion) {
		var err error
		args.ExperimentalPrivilegedNesting, err = v1Nesting(args.DisableDaggerInDagger, args.DaggerInDaggerNewSession)
		if err != nil {
			return nil, err
		}
	}
	// A service needs only the container config. The service evaluates the
	// filesystem when it starts.
	if err := evaluateContainerMetadata(ctx, parent); err != nil {
		return nil, err
	}

	expandedArgs := make([]string, len(args.Args))
	for i, arg := range args.Args {
		expandedArg, err := expandEnvVar(ctx, parent.Self(), arg, args.Expand)
		if err != nil {
			return nil, err
		}

		expandedArgs[i] = expandedArg
	}
	args.Args = expandedArgs

	return parent.Self().AsService(ctx, parent, args)
}

func (s *serviceSchema) containerUp(ctx context.Context, ctr dagql.ObjectResult[*core.Container], args struct {
	UpArgs
	core.ContainerAsServiceArgs
}) (res dagql.Nullable[core.Void], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return res, fmt.Errorf("failed to get Dagger server: %w", err)
	}

	inputs := asServiceInputs(ctx, args.ContainerAsServiceArgs)

	var svc dagql.ObjectResult[*core.Service]
	curCall := dagql.CurrentCall(ctx)
	if curCall == nil {
		return res, fmt.Errorf("current call is nil")
	}
	err = srv.Select(ctx, ctr, &svc,
		dagql.Selector{
			Field: "asService",
			View:  curCall.View,
			Args:  inputs,
		},
	)
	if err != nil {
		return res, err
	}

	return s.up(ctx, svc, args.UpArgs)
}

// asServiceInputs returns the arguments of Container.asService for args.
func asServiceInputs(ctx context.Context, args core.ContainerAsServiceArgs) []dagql.NamedInput {
	var inputs []dagql.NamedInput
	if args.Args != nil {
		inputs = append(inputs, dagql.NamedInput{
			Name:  "args",
			Value: dagql.ArrayInput[dagql.String](dagql.NewStringArray(args.Args...)),
		})
	}
	if args.UseEntrypoint {
		inputs = append(inputs, dagql.NamedInput{
			Name:  "useEntrypoint",
			Value: dagql.Boolean(true),
		})
	}
	if core.Supports(ctx, defaultNestingVersion) {
		inputs = append(inputs, dagql.NamedInput{
			Name: "disableDaggerInDagger", Value: dagql.Boolean(args.DisableDaggerInDagger),
		})
		if args.DaggerInDaggerNewSession {
			inputs = append(inputs, dagql.NamedInput{
				Name: "daggerInDaggerNewSession", Value: dagql.Boolean(true),
			})
		}
	} else if args.ExperimentalPrivilegedNesting {
		inputs = append(inputs, dagql.NamedInput{
			Name:  "experimentalPrivilegedNesting",
			Value: dagql.Boolean(true),
		})
	}
	if args.InsecureRootCapabilities {
		inputs = append(inputs, dagql.NamedInput{
			Name:  "insecureRootCapabilities",
			Value: dagql.Boolean(true),
		})
	}
	if args.Expand {
		inputs = append(inputs, dagql.NamedInput{
			Name:  "expand",
			Value: dagql.Boolean(true),
		})
	}
	if args.NoInit {
		inputs = append(inputs, dagql.NamedInput{
			Name:  "noInit",
			Value: dagql.Boolean(true),
		})
	}
	return inputs
}

func (s *serviceSchema) containerUpLegacy(ctx context.Context, ctr dagql.ObjectResult[*core.Container], args UpArgs) (res dagql.Nullable[core.Void], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return res, fmt.Errorf("failed to get Dagger server: %w", err)
	}

	var svc dagql.ObjectResult[*core.Service]
	curCall := dagql.CurrentCall(ctx)
	if curCall == nil {
		return res, fmt.Errorf("current call is nil")
	}
	err = srv.Select(ctx, ctr, &svc,
		dagql.Selector{
			Field: "asService",
			View:  curCall.View,
		},
	)
	if err != nil {
		return res, err
	}
	return s.up(ctx, svc, args)
}

func (s *serviceSchema) hostname(ctx context.Context, parent dagql.ObjectResult[*core.Service], args struct{}) (res dagql.Result[dagql.String], _ error) {
	parentDig, err := parent.ContentPreferredDigest(ctx)
	if err != nil {
		return res, fmt.Errorf("service digest: %w", err)
	}
	hn, err := parent.Self().Hostname(ctx, parentDig)
	if err != nil {
		return res, err
	}
	str := dagql.NewString(hn)
	return dagql.NewResultForCurrentCall(ctx, str)
}

func (s *serviceSchema) withHostname(ctx context.Context, parent *core.Service, args struct {
	Hostname string
}) (*core.Service, error) {
	return parent.WithHostname(args.Hostname), nil
}

func (s *serviceSchema) ports(ctx context.Context, parent dagql.ObjectResult[*core.Service], args struct {
	Declared bool `default:"false"`
}) (res dagql.Result[dagql.Array[core.Port]], _ error) {
	if args.Declared {
		ports := dagql.Array[core.Port]{}
		ports = append(ports, parent.Self().DeclaredPorts()...)
		return dagql.NewResultForCurrentCall(ctx, ports)
	}
	parentDig, err := parent.ContentPreferredDigest(ctx)
	if err != nil {
		return res, fmt.Errorf("service digest: %w", err)
	}
	ports, err := parent.Self().Ports(ctx, parentDig)
	if err != nil {
		return res, fmt.Errorf("failed to get service ports: %w", err)
	}
	return dagql.NewResultForCurrentCall(ctx, dagql.Array[core.Port](ports))
}

type serviceEndpointArgs struct {
	Port   dagql.Optional[dagql.Int]
	Scheme string `default:""`
}

func (s *serviceSchema) endpoint(ctx context.Context, parent dagql.ObjectResult[*core.Service], args serviceEndpointArgs) (res dagql.Result[dagql.String], _ error) {
	parentDig, err := parent.ContentPreferredDigest(ctx)
	if err != nil {
		return res, fmt.Errorf("service digest: %w", err)
	}
	str, err := parent.Self().Endpoint(ctx, parentDig, args.Port.Value.Int(), args.Scheme)
	if err != nil {
		return res, err
	}
	return dagql.NewResultForCurrentCall(ctx, dagql.NewString(str))
}

func (s *serviceSchema) start(ctx context.Context, parent dagql.ObjectResult[*core.Service], args struct{}) (res dagql.Result[core.ServiceID], _ error) {
	defer func() {
		if err := recover(); err != nil {
			debug.PrintStack()
			panic(err)
		}
	}()

	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return res, err
	}
	svcs, err := query.Services(ctx)
	if err != nil {
		return res, err
	}
	if _, err := svcs.StartResult(ctx, parent, parent.Self().TunnelUpstream.Self() != nil); err != nil {
		return res, err
	}

	parentID, err := parent.ID()
	if err != nil {
		return res, fmt.Errorf("service ID: %w", err)
	}
	id := dagql.NewID[*core.Service](parentID)
	return dagql.NewResultForCurrentCall(ctx, id)
}

type serviceStopArgs struct {
	Kill bool `default:"false"`
}

func (s *serviceSchema) stop(ctx context.Context, parent dagql.ObjectResult[*core.Service], args serviceStopArgs) (res dagql.Result[core.ServiceID], _ error) {
	parentDig, err := parent.ContentPreferredDigest(ctx)
	if err != nil {
		return res, fmt.Errorf("service digest: %w", err)
	}
	if err := parent.Self().Stop(ctx, parentDig, args.Kill); err != nil {
		return res, err
	}
	parentID, err := parent.ID()
	if err != nil {
		return res, fmt.Errorf("service ID: %w", err)
	}
	id := dagql.NewID[*core.Service](parentID)
	return dagql.NewResultForCurrentCall(ctx, id)
}

type serviceTerminalArgs struct {
	core.ExecTerminalArgs
}

func (s *serviceSchema) terminal(ctx context.Context, parent dagql.ObjectResult[*core.Service], args serviceTerminalArgs) (res dagql.ObjectResult[*core.Service], _ error) {
	ctr := parent.Self().Container
	if ctr.Self() == nil {
		return res, fmt.Errorf("terminal not supported on non-container services")
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return res, err
	}
	if err := cache.Evaluate(ctx, ctr); err != nil {
		return res, err
	}

	if len(args.Cmd) == 0 {
		args.Cmd = ctr.Self().DefaultTerminalCmd.Args
	}
	if len(args.Cmd) == 0 {
		args.Cmd = []string{"sh"}
	}

	err = parent.Self().Terminal(ctx, parent, &args.ExecTerminalArgs)
	if err != nil {
		return res, err
	}

	return parent, nil
}

type UpArgs struct {
	AllInterfaces bool                                  `default:"false"`
	Ports         []dagql.InputObject[core.PortForward] `default:"[]"`
	Random        bool                                  `default:"false"`
}

const InstrumentationLibrary = "dagger.io/engine.schema"

func (s *serviceSchema) up(ctx context.Context, svc dagql.ObjectResult[*core.Service], args UpArgs) (res dagql.Nullable[core.Void], _ error) {
	void := dagql.Null[core.Void]()

	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return res, fmt.Errorf("failed to get Dagger server: %w", err)
	}
	svcID, err := svc.ID()
	if err != nil {
		return res, fmt.Errorf("service ID: %w", err)
	}

	if svc.Self().Composite {
		return s.upEndpoints(ctx, svc, args)
	}

	useNative := !args.Random && len(args.Ports) == 0

	var hostSvc dagql.Result[*core.Service]
	err = srv.Select(ctx, srv.Root(), &hostSvc,
		dagql.Selector{
			Field: "host",
		},
		dagql.Selector{
			Field: "tunnel",
			// The form of Host.tunnel that returns a Service.
			View: call.View("v1.0.0-beta.32"),
			Args: []dagql.NamedInput{
				{Name: "service", Value: dagql.NewID[*core.Service](svcID)},
				{Name: "ports", Value: dagql.ArrayInput[dagql.InputObject[core.PortForward]](args.Ports)},
				{Name: "native", Value: dagql.Boolean(useNative)},
				{Name: "allInterfaces", Value: dagql.Boolean(args.AllInterfaces)},
			},
		},
	)
	if err != nil {
		return res, fmt.Errorf("failed to select host service: %w", err)
	}
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return res, err
	}
	svcs, err := query.Services(ctx)
	if err != nil {
		return res, fmt.Errorf("failed to get host services: %w", err)
	}
	hostSvcDig, err := hostSvc.ContentPreferredDigest(ctx)
	if err != nil {
		return res, fmt.Errorf("host service digest: %w", err)
	}
	runningSvc, err := svcs.Start(ctx, hostSvcDig, hostSvc.Self(), true)
	if err != nil {
		return res, fmt.Errorf("failed to start host service: %w", err)
	}

	slog := slog.SpanLogger(ctx, InstrumentationLibrary)

	host := "localhost"
	if serviceEndpointsView.Contains(srv.View) {
		host = "127.0.0.1"
	}
	for _, port := range runningSvc.Ports {
		httpKey, httpMsg := "http_url", "http://%s:%d"
		if port.Port == 443 {
			httpKey, httpMsg = "https_url", "https://%s:%d"
		}
		slog.Info(
			"tunnel started",
			"port", port.Port,
			"protocol", port.Protocol.Network(),
			httpKey, fmt.Sprintf(httpMsg, host, port.Port),
			"description", *port.Description,
		)
	}

	// wait for the request to be canceled
	<-ctx.Done()

	return void, nil
}

// upService translates the existing Service.up flags into endpoint selections.
// With --random and no mappings, change every TCP binding to port zero.
func upService(ctx context.Context, srv *dagql.Server, source dagql.ObjectResult[*core.Service], ports []core.PortForward) (dagql.ObjectResult[*core.Service], error) {
	var result dagql.ObjectResult[*core.Service]
	eps, err := core.ServiceEndpoints(ctx, source)
	if err != nil {
		return result, err
	}
	if len(ports) == 0 {
		result = source
		for _, ep := range eps {
			if ep.Endpoint.EffectiveTCPPort() == nil {
				continue
			}
			if err := srv.Select(ctx, result, &result, dagql.Selector{Field: "withTcpPort", Args: []dagql.NamedInput{
				{Name: "name", Value: dagql.String(ep.Name)}, {Name: "port", Value: dagql.Int(0)},
			}}); err != nil {
				return result, err
			}
		}
		return result, nil
	}
	if err := srv.Select(ctx, srv.Root(), &result, dagql.Selector{Field: "service"}); err != nil {
		return result, err
	}
	for _, ep := range eps {
		if ep.Endpoint.ForwardLevel == core.ForwardLevelIP {
			if err := srv.Select(ctx, source, &source, dagql.Selector{Field: "withoutEndpoint", Args: []dagql.NamedInput{{Name: "name", Value: dagql.String(ep.Name)}}}); err != nil {
				return result, err
			}
		}
	}
	seen := map[int]bool{}
	for i, pf := range ports {
		if pf.Protocol != "" && pf.Protocol != core.NetworkProtocolTCP {
			return result, fmt.Errorf("only TCP ports can be forwarded")
		}
		port := 0
		if pf.Frontend != nil {
			port = *pf.Frontend
		}
		if port != 0 && seen[port] {
			return result, fmt.Errorf("duplicate mapped frontend port %d", port)
		}
		seen[port] = true
		var endpoint dagql.ObjectResult[*core.ServiceEndpoint]
		if err := srv.Select(ctx, source, &endpoint,
			dagql.Selector{Field: "endpointByPort", Args: []dagql.NamedInput{{Name: "port", Value: dagql.Int(pf.Backend)}}},
			dagql.Selector{Field: "withTcpPort", Args: []dagql.NamedInput{{Name: "port", Value: dagql.Int(port)}}},
		); err != nil {
			return result, err
		}
		id, err := endpoint.ID()
		if err != nil {
			return result, err
		}
		// A backend may have several bindings, including several free ports.
		if err := srv.Select(ctx, result, &result, dagql.Selector{Field: "withEndpoint", Args: []dagql.NamedInput{
			{Name: "name", Value: dagql.String(fmt.Sprintf("binding-%d", i))},
			{Name: "endpoint", Value: dagql.NewID[*core.ServiceEndpoint](id)},
		}}); err != nil {
			return result, err
		}
	}
	return result, nil
}

// upEndpoints makes the TCP endpoints of a service available on the host,
// with a HostTunnel, until the request is canceled.
func (s *serviceSchema) upEndpoints(ctx context.Context, svc dagql.ObjectResult[*core.Service], args UpArgs) (res dagql.Nullable[core.Void], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return res, err
	}
	if len(args.Ports) > 0 || args.Random {
		svc, err = upService(ctx, srv, svc, collectInputsSlice(args.Ports))
		if err != nil {
			return res, err
		}
	}
	svcID, err := svc.ID()
	if err != nil {
		return res, err
	}
	var tunnel dagql.ObjectResult[*core.HostTunnel]
	if err := srv.Select(ctx, srv.Root(), &tunnel,
		dagql.Selector{Field: "host"},
		dagql.Selector{
			Field: "tunnel",
			View:  call.View(engine.ServiceEndpointsVersion),
			Args: []dagql.NamedInput{
				{Name: "service", Value: dagql.NewID[*core.Service](svcID)},
				{Name: "allInterfaces", Value: dagql.Boolean(args.AllInterfaces)},
			},
		},
	); err != nil {
		return res, fmt.Errorf("host tunnel: %w", err)
	}
	running, err := startHostTunnel(ctx, tunnel)
	if err != nil {
		return res, err
	}
	slog := slog.SpanLogger(ctx, InstrumentationLibrary)
	for name, addr := range running.EndpointAddrs {
		slog.Info("tunnel started", "endpoint", name, "address", addr)
	}
	<-ctx.Done()
	return dagql.Null[core.Void](), nil
}

func (s *serviceSchema) containerAsStdioServer(ctx context.Context, ctr dagql.ObjectResult[*core.Container], args core.ContainerAsServiceArgs) (*core.ServiceEndpoint, error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	curCall := dagql.CurrentCall(ctx)
	if curCall == nil {
		return nil, fmt.Errorf("current call is nil")
	}
	var svc dagql.ObjectResult[*core.Service]
	if err := srv.Select(ctx, ctr, &svc, dagql.Selector{
		Field: "asService",
		View:  curCall.View,
		Args:  asServiceInputs(ctx, args),
	}); err != nil {
		return nil, err
	}
	return core.NewServiceEndpoint(&core.Socket{Kind: core.SocketKindStdioServer, Service: svc}), nil
}
