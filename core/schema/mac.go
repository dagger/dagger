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
	"github.com/dagger/dagger/engine/session/mac"
)

type macSchema struct{}

const macAPIViewVersion = "v1.0.0-beta.32"
const macMachineInternalView = dagql.ExactView("internal-mac-machine")

func (s macSchema) Install(srv *dagql.Server) {
	view := AfterVersion(macAPIViewVersion)
	srv.InstallObject(dagql.NewClass[*core.Mac](srv).View(macMachineInternalView))
	srv.InstallObject(dagql.NewClass[*core.MacContainer](srv).View(view))
	dagql.Fields[*core.Query]{
		dagql.FuncWithDynamicInputs("__macAction", core.RunCachedMacAction, core.ValidateMacActionInput).IsPersistable().NotReplayable("Mac actions require a resolved provider").PassthroughTelemetry(),
		dagql.NodeFunc("__macPrivateWorkspace", core.MacPrivateWorkspaceMarker).WithInput(dagql.PerClientInput).PassthroughTelemetry(),
		dagql.Func("__macMachine", s.machine).View(macMachineInternalView).WithInput(dagql.PerClientInput).PassthroughTelemetry(),
		dagql.FuncWithDynamicInputs("mac", s.container, s.observeContainer).View(view).WithInput(dagql.PerClientInput).
			Doc("Create a Mac container. Acquire a Mac when an action is evaluated."),
	}.Install(srv)
	dagql.Fields[*core.Mac]{
		dagql.Func("__macWithCopy", s.guestCopy).View(macMachineInternalView).PassthroughTelemetry(),
	}.Install(srv)
	dagql.Fields[*core.MacContainer]{
		dagql.Func("withDirectory", s.withDirectory).Doc("Copy a directory to a path on the Mac."),
		dagql.Func("withFile", s.withFile).Doc("Copy a file to a path on the Mac."),
		dagql.Func("withWorkdir", s.workdir).Doc("Set the working directory for later operations. The initial working directory is the container root."),
		dagql.Func("withEnvVariable", s.env).Doc("Set an environment variable for later commands."),
		dagql.Func("withServiceBinding", s.withServiceBinding).
			Doc("Make a service's exposed TCP ports available to Mac commands under the given hostname.").
			Args(dagql.Arg("alias").Doc("A DNS label for the service inside the guest."), dagql.Arg("service").Doc("The service to bind.")),
		dagql.FuncWithDynamicInputs("withSecretVariable", s.secret, observePrivateMac[*core.MacContainer]).Doc("Supply a secret variable to later commands."),
		dagql.FuncWithDynamicInputs("withExec", s.exec, s.observeExec).WithInput(dagql.PerCallWhen("noCache", dagql.PerClientInput), core.MacExecutionParentInput).
			Doc("Run a command on a Mac. Keep container and machine changes unless requested otherwise.").
			Args(
				dagql.Arg("args").Doc("The executable and its arguments."),
				dagql.Arg("noCache").Doc("Run the command without reusing a cached result."),
				dagql.Arg("timeoutSeconds").Doc("Maximum command duration in seconds. Zero uses the default of 1800 seconds."),
				dagql.Arg("asRoot").Doc("Run the command as root. The Mac provider must permit root execution."),
				dagql.Arg("discardMachineChanges").Doc("Discard machine changes from this command."),
				dagql.Arg("discardContainerChanges").Doc("Discard container changes from this command."),
				dagql.Arg("disableDaggerInDagger").Doc("Disable the nested Dagger session and its CLI in the guest."),
			),
		dagql.NodeFunc("sync", s.sync).DoNotCache(syncDoNotCacheReason).Doc("Evaluate pending commands and return this Mac container."),
		dagql.NodeFunc("terminal", s.terminal).
			DoNotCache("Opens an interactive terminal.").Reevaluate().NotReplayable("Requires an interactive client.").
			Doc("Open a native terminal in this Mac container. Discard terminal changes on exit. Secret variables are excluded.").
			Args(
				dagql.Arg("cmd").Doc("Run these arguments instead of the default macOS shell."),
				dagql.Arg("disableDaggerInDagger").Doc("Disable the nested Dagger session and its CLI in the guest."),
			),
		dagql.NodeFuncWithDynamicInputs("desktop", macContainerDesktop, observePrivateMac[*core.MacContainer]).WithInput(dagql.PerClientInput).
			Doc("Expose the Mac desktop as a VNC service on TCP port 5900."),
		dagql.Func("directory", s.directory).Doc("Return a directory from a path on the Mac."),
		dagql.Func("file", s.file).Doc("Return a file from a path on the Mac."),
		dagql.Func("stdout", s.stdout).Doc("Return standard output from the last command."),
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

func observePrivateMac[T dagql.Typed, A any](ctx context.Context, _ dagql.ObjectResult[T], _ A, _ *dagql.CallRequest) error {
	return core.ObservePrivateMac(ctx)
}

type macExecArgs struct {
	Args                    []string
	NoCache                 bool `default:"false"`
	TimeoutSeconds          int  `default:"0"`
	AsRoot                  bool `default:"false"`
	DiscardMachineChanges   bool `default:"false"`
	DiscardContainerChanges bool `default:"false"`
	DisableDaggerInDagger   bool `default:"false"`
}

func (macSchema) exec(ctx context.Context, c *core.MacContainer, a macExecArgs) (*core.MacContainer, error) {
	return core.MacContainerExec(ctx, c, core.MacContainerExecArgs(a))
}

func (macSchema) observeExec(ctx context.Context, c dagql.ObjectResult[*core.MacContainer], a macExecArgs, _ *dagql.CallRequest) error {
	return core.ObserveMacContainerExec(ctx, c.Self(), core.MacContainerExecArgs(a))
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
// or the absolute guest path for an entry outside it.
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

func macWithEnv(t *core.MacContainer, name string) (*core.MacContainer, error) {
	if !macEnvName.MatchString(name) {
		return nil, fmt.Errorf("invalid environment variable name %q", name)
	}
	cp := *t
	cp.Env = maps.Clone(t.Env)
	cp.Secrets = maps.Clone(t.Secrets)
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
	if !mac.ValidServiceAlias(args.Alias) {
		return nil, fmt.Errorf("invalid Mac service alias %q", args.Alias)
	}
	service, err := args.Service.Load(ctx, dagql.CurrentDagqlServer(ctx))
	if err != nil {
		return nil, err
	}
	cp := *c
	cp.Services = slices.Clone(c.Services)
	alias := strings.ToLower(args.Alias)
	binding := core.ServiceBinding{Hostname: alias, Aliases: core.AliasSet{alias}, Service: service}
	for i, existing := range cp.Services {
		if existing.Hostname == alias {
			cp.Services[i] = binding
			return &cp, nil
		}
	}
	cp.Services = append(cp.Services, binding)
	return &cp, nil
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
