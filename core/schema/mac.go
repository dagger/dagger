package schema

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/macexec"
	"github.com/dagger/dagger/engine/session/mac"
)

type macSchema struct{}

const macAPIViewVersion = "v1.0.0-beta.32"
const macMachineInternalView = dagql.ExactView("internal-mac-machine")

const (
	macDestinationDoc   = "Destination relative to the working directory, or an absolute VM path. Paths outside the workspace change the VM filesystem."
	macReadPathDoc      = "Path relative to the working directory, or an absolute VM path."
	macEnvNameDoc       = "Environment variable name, for example HOME. Use letters, digits, and underscores, starting with a letter or underscore."
	macNestedSessionDoc = "Omit the nested Dagger session and its CLI. By default the VM can call the parent Dagger engine."
)

func (s macSchema) Install(srv *dagql.Server) {
	view := AfterVersion(macAPIViewVersion)
	execArgs := []dagql.Argument{
		dagql.Arg("args").Doc("Executable and arguments. Use an explicit shell such as /bin/sh -c for pipes or variable expansion."),
		dagql.Arg("noCache").Doc("Run even if Dagger has a cached result for these inputs."),
		dagql.Arg("timeoutSeconds").Doc("Command timeout in seconds. Zero selects the default of 1800 seconds. Maximum 7200."),
		dagql.Arg("disableDaggerInDagger").Doc(macNestedSessionDoc),
	}
	srv.InstallObject(dagql.NewClass[*core.Mac](srv).View(macMachineInternalView))
	srv.InstallObject(dagql.NewClass[*core.MacContainer](srv).View(view))
	dagql.Fields[*core.Query]{
		dagql.FuncWithDynamicInputs("__macAction", core.RunCachedMacAction, core.ValidateMacActionInput).IsPersistable().NotReplayable("Mac actions require a resolved provider").PassthroughTelemetry(),
		dagql.NodeFunc("__macPrivateWorkspace", core.MacPrivateWorkspaceMarker).WithInput(dagql.PerClientInput).PassthroughTelemetry(),
		dagql.NodeFunc("__macProvisioningResource", core.MacProvisioningResourceMarker).WithInput(dagql.PerCallInput).
			NotReplayable("Requires a live Mac provisioning authority.").PassthroughTelemetry(),
		dagql.Func("__macMachine", s.machine).View(macMachineInternalView).WithInput(dagql.PerClientInput).PassthroughTelemetry(),
		dagql.FuncWithDynamicInputs("mac", s.container, s.observeContainer).View(view).WithInput(dagql.PerClientInput).
			Doc("Create an empty native macOS workspace. Dagger acquires a matching VM when an operation needs it.").
			Args(
				dagql.Arg("arch").Doc("Required VM CPU architecture, for example arm64. Leave empty to accept any available architecture."),
				dagql.Arg("macOSVersion").Doc("Required macOS version. Leave empty to accept any available version. The built-in image provider accepts 15 or 15.3.1. Other providers match the configured version exactly."),
				dagql.Arg("xcodeVersion").Doc("Required Xcode version. Configure a VM with this version installed. The built-in image does not supply Xcode. Leave empty if Xcode is optional."),
			),
	}.Install(srv)
	dagql.Fields[*core.Mac]{
		dagql.Func("__macWithCopy", s.guestCopy).View(macMachineInternalView).PassthroughTelemetry(),
	}.Install(srv)
	dagql.Fields[*core.MacContainer]{
		dagql.Func("withDirectory", s.withDirectory).
			Doc("Copy the contents of a Dagger directory into the Mac filesystem. Entries at other paths are preserved.").
			Args(dagql.Arg("path").Doc(macDestinationDoc), dagql.Arg("directory").Doc("Directory whose contents to copy.")),
		dagql.Func("withFile", s.withFile).
			Doc("Copy a Dagger file into the Mac filesystem. Include the filename in the destination.").
			Args(dagql.Arg("path").Doc(macDestinationDoc), dagql.Arg("file").Doc("File whose contents to copy.")),
		dagql.Func("withWorkdir", s.workdir).
			Doc("Set the working directory for later commands, terminals, and path arguments. It starts at the workspace root.").
			Args(dagql.Arg("path").Doc("Absolute VM path or path relative to the current working directory. Missing workspace directories are created.")),
		dagql.Func("withEnvVariable", s.env).
			Doc("Set a literal environment variable for later commands and terminals. Replaces any previous setting for this name.").
			Args(dagql.Arg("name").Doc(macEnvNameDoc), dagql.Arg("value").Doc("Literal value. Use withSecretVariable for credentials.")),
		dagql.Func("withServiceBinding", s.withServiceBinding).
			Doc("Bind a service for later commands. Use withServiceEndpointVariable to give a command its VM address and allocated TCP port. Service bindings bypass command result caching.").
			Args(
				dagql.Arg("alias").Doc("Hostname in the VM for the service. An empty alias uses the service hostname. Binding the same alias again replaces its target."),
				dagql.Arg("service").Doc("Dagger service with at least one exposed TCP port. If using host.tunnel elsewhere, pass the original service here."),
			),
		dagql.Func("withServiceEndpointVariable", s.withServiceEndpointVariable).
			Doc("Set a command variable to a bound service endpoint. Each command gets its own listener port. For a Docker client, use name DOCKER_HOST, alias docker, port 2375, and scheme tcp.").
			Args(
				dagql.Arg("name").Doc(macEnvNameDoc),
				dagql.Arg("alias").Doc("Name of the service binding in this container, or its bound hostname."),
				dagql.Arg("port").Doc("Exposed TCP port on the service. Read the allocated VM port from the variable at runtime."),
				dagql.Arg("scheme").Doc("URL scheme, for example tcp or http. An empty scheme returns host:port."),
			),
		dagql.FuncWithDynamicInputs("withSecretVariable", s.secret, observePrivateMac[*core.MacContainer]).
			Doc("Pass a secret to later withExec commands as an environment variable. A terminal omits secret variables.").
			Args(dagql.Arg("name").Doc(macEnvNameDoc), dagql.Arg("secret").Doc("Secret whose value the command receives.")),
		dagql.FuncWithDynamicInputs("withExec", s.exec, s.observeExec).WithInput(dagql.PerCallWhen("noCache", dagql.PerClientInput), core.MacExecutionParentInput).
			Doc("Run a command as the unprivileged VM user in the working directory. Keep changes to the workspace and discard other VM changes. Eligible commands can share a VM. Use TMPDIR for temporary files.").
			Args(append(slices.Clone(execArgs), dagql.Arg("outputs").Doc("Paths to keep, relative to a working directory inside the workspace. A missing path removes the original entry. An empty list keeps the original workspace. If omitted, keep the full workspace."))...),
		dagql.FuncWithDynamicInputs("withSystemExec", s.systemExec, s.observeSystemExec).WithInput(dagql.PerCallWhen("noCache", dagql.PerClientInput), core.MacExecutionParentInput).
			Doc("Run a command as root inside a private VM in the working directory. Keep workspace and VM filesystem changes. Requires a provider that permits root and VM state capture. Secret variables are not supported.").
			Args(execArgs...),
		dagql.NodeFuncWithDynamicInputs("sync", s.sync, observeMacOutputs).DoNotCache(syncDoNotCacheReason).
			Doc("Evaluate pending commands and validate staged files. Return this container, or the first error."),
		dagql.NodeFunc("terminal", s.terminal).
			DoNotCache("Opens an interactive terminal.").Reevaluate().NotReplayable("Requires an interactive client.").
			Doc("Open an interactive shell in the working directory. Edits are discarded on exit. Bound services and their endpoint variables are available. Secret variables are omitted.").
			Args(
				dagql.Arg("cmd").Doc("Executable and arguments for the interactive session. An empty list opens /bin/zsh."),
				dagql.Arg("disableDaggerInDagger").Doc(macNestedSessionDoc),
			),
		dagql.NodeFuncWithDynamicInputs("desktop", macContainerDesktop, observePrivateMac[*core.MacContainer]).WithInput(dagql.PerClientInput).
			Doc("Return the macOS desktop as a VNC service on TCP port 5900. Tunnel it to connect a VNC viewer. Desktop edits are discarded when the service stops. Requires a container without service bindings."),
		dagql.FuncWithDynamicInputs("directory", s.directory, observeMacOutputs).Doc("Read a directory from the resulting Mac filesystem as a Dagger Directory. Use . for the working directory.").
			Args(dagql.Arg("path").Doc(macReadPathDoc)),
		dagql.FuncWithDynamicInputs("file", s.file, observeMacOutputs).Doc("Read a file from the resulting Mac filesystem as a Dagger File for export or use by another module.").
			Args(dagql.Arg("path").Doc(macReadPathDoc)),
		dagql.FuncWithDynamicInputs("stdout", s.stdout, observeMacOutputs).Doc("Read standard output from the last command. Fails if no command has run."),
	}.Install(srv)
	dagql.Fields[*core.Directory]{
		dagql.NodeFunc("__macContainerAction", core.MacContainerAction).WithInput(dagql.PerClientInput, core.MacExecutionParentInput).PassthroughTelemetry(),
		dagql.NodeFunc("__macContainerWorkspace", core.MacContainerWorkspace).WithInput(dagql.PerClientInput, core.MacExecutionParentInput).PassthroughTelemetry(),
	}.Install(srv)
}

type macArgs struct {
	Arch         string `default:""`
	MacOSVersion string `name:"macOSVersion" default:""`
	XcodeVersion string `default:""`
}

func (a macArgs) requirements() mac.Requirements {
	return mac.Requirements{Arch: a.Arch, MacosVersion: a.MacOSVersion, XcodeVersion: a.XcodeVersion}
}

func (macSchema) machine(_ context.Context, _ *core.Query, a macArgs) (*core.Mac, error) {
	return &core.Mac{Requirements: a.requirements()}, nil
}

func (macSchema) container(ctx context.Context, _ *core.Query, a macArgs) (*core.MacContainer, error) {
	srv := dagql.CurrentDagqlServer(ctx)
	var machine dagql.ObjectResult[*core.Mac]
	err := srv.Select(ctx, srv.Root(), &machine, dagql.Selector{Field: "__macMachine", View: call.View(macMachineInternalView), Args: []dagql.NamedInput{
		{Name: "arch", Value: dagql.String(a.Arch)},
		{Name: "macOSVersion", Value: dagql.String(a.MacOSVersion)},
		{Name: "xcodeVersion", Value: dagql.String(a.XcodeVersion)},
	}})
	if err != nil {
		return nil, err
	}
	workspace, err := macSelectDirectory(ctx, srv.Root(), "directory")
	if err != nil {
		return nil, err
	}
	return core.NewMacContainer(machine, workspace), nil
}

func (macSchema) observeContainer(ctx context.Context, _ dagql.ObjectResult[*core.Query], a macArgs, _ *dagql.CallRequest) error {
	requirements := a.requirements()
	requirements.PrivateMachine = true
	return core.ObserveMacBase(ctx, &requirements)
}

func observeMacOutputs[A any](ctx context.Context, c dagql.ObjectResult[*core.MacContainer], _ A, _ *dagql.CallRequest) error {
	return core.ObserveMacContainerOutputs(ctx, c.Self())
}

func observePrivateMac[T dagql.Typed, A any](ctx context.Context, _ dagql.ObjectResult[T], _ A, _ *dagql.CallRequest) error {
	return core.ObservePrivateMac(ctx)
}

type MacExecArgs struct {
	Args                  []string
	NoCache               bool `default:"false"`
	TimeoutSeconds        int  `default:"0"`
	DisableDaggerInDagger bool `default:"false"`
}

func (a MacExecArgs) coreArgs() core.MacContainerExecArgs {
	return core.MacContainerExecArgs{
		Args: a.Args, NoCache: a.NoCache, TimeoutSeconds: a.TimeoutSeconds,
		DisableDaggerInDagger: a.DisableDaggerInDagger,
	}
}

type macWorkspaceExecArgs struct {
	MacExecArgs
	Outputs dagql.Optional[dagql.ArrayInput[dagql.String]]
}

func (macSchema) exec(ctx context.Context, c *core.MacContainer, a macWorkspaceExecArgs) (*core.MacContainer, error) {
	args := a.coreArgs()
	if a.Outputs.Valid {
		args.Outputs = make([]string, len(a.Outputs.Value))
		for i, output := range a.Outputs.Value {
			args.Outputs[i] = string(output)
		}
	}
	return core.MacContainerExec(ctx, c, args)
}

func (macSchema) observeExec(ctx context.Context, c dagql.ObjectResult[*core.MacContainer], a macWorkspaceExecArgs, req *dagql.CallRequest) error {
	// Earlier versions of withExec captured the VM filesystem by default.
	if err := req.SetImplicitInput(ctx, "macContainerExecVersion", dagql.Int(2)); err != nil {
		return err
	}
	return core.ObserveMacContainerExec(ctx, c.Self(), a.coreArgs(), false)
}

func (macSchema) systemExec(ctx context.Context, c *core.MacContainer, a MacExecArgs) (*core.MacContainer, error) {
	return core.MacContainerSystemExec(ctx, c, a.coreArgs())
}

func (macSchema) observeSystemExec(ctx context.Context, c dagql.ObjectResult[*core.MacContainer], a MacExecArgs, _ *dagql.CallRequest) error {
	return core.ObserveMacContainerExec(ctx, c.Self(), a.coreArgs(), true)
}

func (macSchema) sync(ctx context.Context, c dagql.ObjectResult[*core.MacContainer], _ struct{}) (dagql.ObjectResult[*core.MacContainer], error) {
	return c, core.SyncMacContainer(ctx, c.Self())
}

type macTerminalArgs struct {
	core.ExecTerminalArgs
	DisableDaggerInDagger bool `default:"false"`
}

func (macSchema) terminal(ctx context.Context, c dagql.ObjectResult[*core.MacContainer], args macTerminalArgs) (dagql.ObjectResult[*core.MacContainer], error) {
	if err := core.ObservePrivateMac(ctx); err != nil {
		return c, err
	}
	id, err := c.ID()
	if err != nil {
		return c, err
	}
	return c, core.MacTerminal(ctx, id, c.Self(), args.Cmd, args.DisableDaggerInDagger)
}

// workspacePath returns a relative path for an entry inside the workspace
// or the absolute VM path for an entry outside it.
func workspacePath(root, workdir, name string) (string, error) {
	if strings.ContainsRune(name, 0) {
		return "", errors.New("Mac paths cannot contain NUL")
	}
	if !path.IsAbs(name) {
		if !path.IsAbs(workdir) {
			workdir = path.Join(root, workdir)
		}
		name = path.Join(workdir, name)
	}
	name = path.Clean(name)
	if name == "/tmp" || strings.HasPrefix(name, "/tmp/") {
		name = "/private" + name
	}
	if name == root {
		return ".", nil
	}
	if relative, ok := strings.CutPrefix(name, root+"/"); ok {
		return relative, nil
	}
	return name, nil
}

func macPathArg(p string) dagql.NamedInput {
	return dagql.NamedInput{Name: "path", Value: dagql.String(p)}
}

func macSelectDirectory(ctx context.Context, src dagql.AnyObjectResult, field string, args ...dagql.NamedInput) (dst dagql.ObjectResult[*core.Directory], err error) {
	err = dagql.CurrentDagqlServer(ctx).Select(ctx, src, &dst, dagql.Selector{Field: field, Args: args})
	return
}

type macDirectoryArgs struct {
	Path      string
	Directory core.DirectoryID
}

type macFileArgs struct {
	Path string
	File core.FileID
}

func (macSchema) withDirectory(ctx context.Context, c *core.MacContainer, a macDirectoryArgs) (*core.MacContainer, error) {
	return macStageCopy(ctx, c, a.Path, "withDirectory", a.Directory)
}

func (macSchema) withFile(ctx context.Context, c *core.MacContainer, a macFileArgs) (*core.MacContainer, error) {
	return macStageCopy(ctx, c, a.Path, "withFile", a.File)
}

func macStageCopy(ctx context.Context, c *core.MacContainer, dest, field string, source dagql.Input) (*core.MacContainer, error) {
	p, err := workspacePath(c.Root, c.Workdir, dest)
	if err != nil {
		return nil, err
	}
	if field == "withFile" && (p == "." || p == "/") {
		return nil, errors.New("file requires a destination name")
	}
	cp := *c
	if !path.IsAbs(p) {
		cp.Workspace, err = macSelectDirectory(ctx, c.Workspace, field, macPathArg(p), dagql.NamedInput{Name: "source", Value: source})
		return &cp, err
	}

	srv := dagql.CurrentDagqlServer(ctx)
	overlay, err := macSelectDirectory(ctx, srv.Root(), "directory")
	if err != nil {
		return nil, err
	}
	overlay, err = macSelectDirectory(ctx, overlay, field, macPathArg(strings.TrimPrefix(p, "/")), dagql.NamedInput{Name: "source", Value: source})
	if err != nil {
		return nil, err
	}
	id, err := overlay.ID()
	if err != nil {
		return nil, err
	}
	err = srv.Select(ctx, c.Machine, &cp.Machine, dagql.Selector{
		Field: "__macWithCopy", View: call.View(macMachineInternalView),
		Args: []dagql.NamedInput{{Name: "source", Value: dagql.NewID[*core.Directory](id)}},
	})
	return &cp, err
}

func (macSchema) guestCopy(ctx context.Context, m *core.Mac, a struct{ Source core.DirectoryID }) (*core.Mac, error) {
	overlay, err := a.Source.Load(ctx, dagql.CurrentDagqlServer(ctx))
	if err != nil {
		return nil, err
	}
	cp := *m
	cp.SystemCopies = append(slices.Clip(m.SystemCopies), core.MacSystemCopy{AfterCommands: len(m.System), Overlay: overlay})
	return &cp, nil
}

func (macSchema) workdir(ctx context.Context, c *core.MacContainer, a struct{ Path string }) (*core.MacContainer, error) {
	p, err := workspacePath(c.Root, c.Workdir, a.Path)
	if err != nil {
		return nil, err
	}
	cp := *c
	cp.Workdir = p
	if p != "." && !path.IsAbs(p) {
		cp.Workspace, err = macSelectDirectory(ctx, c.Workspace, "withNewDirectory", macPathArg(p), dagql.NamedInput{Name: "permissions", Value: dagql.Int(0755)})
	}
	return &cp, err
}

var macEnvName = regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_]*$")
var macEndpointScheme = regexp.MustCompile("^[A-Za-z][A-Za-z0-9+.-]*$")

func macWithEnv(t *core.MacContainer, name string) (*core.MacContainer, error) {
	if !macEnvName.MatchString(name) {
		return nil, fmt.Errorf("invalid environment variable name %q", name)
	}
	cp := *t
	cp.Env = maps.Clone(t.Env)
	cp.Secrets = maps.Clone(t.Secrets)
	cp.ServiceEndpoints = maps.Clone(t.ServiceEndpoints)
	delete(cp.ServiceEndpoints, name)
	delete(cp.Env, name)
	delete(cp.Secrets, name)
	return &cp, nil
}

func (macSchema) env(_ context.Context, t *core.MacContainer, a struct{ Name, Value string }) (*core.MacContainer, error) {
	if strings.ContainsRune(a.Value, 0) {
		return nil, errors.New("environment variable values cannot contain NUL")
	}
	cp, err := macWithEnv(t, a.Name)
	if err != nil {
		return nil, err
	}
	cp.Env[a.Name] = a.Value
	return cp, nil
}

func (macSchema) withServiceBinding(ctx context.Context, c *core.MacContainer, args containerWithServiceBindingArgs) (*core.MacContainer, error) {
	service, err := args.Service.Load(ctx, dagql.CurrentDagqlServer(ctx))
	if err != nil {
		return nil, err
	}
	return c.WithServiceBinding(ctx, service, args.Alias)
}

func (macSchema) withServiceEndpointVariable(_ context.Context, c *core.MacContainer, args struct {
	Name, Alias string
	Port        int
	Scheme      string `default:""`
}) (*core.MacContainer, error) {
	if !mac.ValidServiceAlias(args.Alias) {
		return nil, fmt.Errorf("invalid Mac service alias %q", args.Alias)
	}
	if args.Port < 1 || args.Port > 65535 {
		return nil, fmt.Errorf("invalid Mac service TCP port %d", args.Port)
	}
	if args.Scheme != "" && !macEndpointScheme.MatchString(args.Scheme) {
		return nil, fmt.Errorf("invalid Mac service endpoint scheme %q", args.Scheme)
	}
	cp, err := macWithEnv(c, args.Name)
	if err != nil {
		return nil, err
	}
	if cp.ServiceEndpoints == nil {
		cp.ServiceEndpoints = make(map[string]macexec.ServiceEndpoint)
	}
	cp.ServiceEndpoints[args.Name] = macexec.ServiceEndpoint{
		Alias: strings.ToLower(args.Alias), Port: uint32(args.Port), Scheme: args.Scheme,
	}
	return cp, nil
}

func (macSchema) secret(ctx context.Context, t *core.MacContainer, a struct {
	Name   string
	Secret core.SecretID
}) (*core.MacContainer, error) {
	cp, err := macWithEnv(t, a.Name)
	if err != nil {
		return nil, err
	}
	secret, err := a.Secret.Load(ctx, dagql.CurrentDagqlServer(ctx))
	if err != nil {
		return nil, err
	}
	if cp.Secrets == nil {
		cp.Secrets = make(map[string]dagql.ObjectResult[*core.Secret])
	}
	cp.Secrets[a.Name] = secret
	return cp, nil
}

func (macSchema) directory(ctx context.Context, c *core.MacContainer, a struct{ Path string }) (dir dagql.ObjectResult[*core.Directory], err error) {
	p, err := workspacePath(c.Root, c.Workdir, a.Path)
	if err != nil || p == "." {
		return c.Workspace, err
	}
	src := c.Workspace
	if path.IsAbs(p) {
		src, err = core.MacContainerGuestPath(ctx, c, p)
		if err != nil {
			return dir, err
		}
		p = "result"
	}
	return macSelectDirectory(ctx, src, "directory", macPathArg(p))
}

func (macSchema) file(ctx context.Context, c *core.MacContainer, a struct{ Path string }) (f dagql.ObjectResult[*core.File], err error) {
	p, err := workspacePath(c.Root, c.Workdir, a.Path)
	if err != nil {
		return f, err
	}
	if p == "." || p == "/" {
		return f, errors.New("file requires a name")
	}
	src := c.Workspace
	if path.IsAbs(p) {
		src, err = core.MacContainerGuestPath(ctx, c, p)
		if err != nil {
			return f, err
		}
		p = "result"
	}
	err = dagql.CurrentDagqlServer(ctx).Select(ctx, src, &f, dagql.Selector{Field: "file", Args: []dagql.NamedInput{macPathArg(p)}})
	return
}

func (macSchema) stdout(ctx context.Context, t *core.MacContainer, _ struct{}) (out dagql.String, err error) {
	if t.LastAction.Self() == nil {
		return "", errors.New("no command output for the Mac container")
	}
	err = dagql.CurrentDagqlServer(ctx).Select(ctx, t.LastAction, &out, dagql.Selector{Field: "file", Args: []dagql.NamedInput{macPathArg("stdout")}}, dagql.Selector{Field: "contents"})
	return
}
