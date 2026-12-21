package schema

import (
	"context"
	"errors"
	"maps"
	"strings"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/session/mac"
	"github.com/dagger/dagger/engine/session/sockets"
	"github.com/dagger/dagger/engine/session/windowsvm/workspace"
)

type windowsSchema struct{}
type windowsArgs struct {
	Arch           string `default:""`
	WindowsVersion string `default:""`
	Exclusive      bool   `default:"false"`
	Provider       dagql.Optional[core.WindowsProviderID]
}
type windowsExecArgs struct {
	Args                          []string
	ExperimentalPrivilegedNesting bool `default:"false"`
	NoCache                       bool `default:"false"`
	TimeoutSeconds                int  `default:"0"`
}

func (*windowsSchema) Install(srv *dagql.Server) {
	srv.InstallObject(dagql.NewClass[*core.WindowsContainer](srv).View(nativeProvidersView))
	srv.InstallObject(dagql.NewClass[*core.WindowsProvider](srv).View(nativeProvidersView))
	dagql.Fields[*core.Query]{
		dagql.Func("windowsProvider", func(ctx context.Context, _ *core.Query, a struct{ Socket core.SocketID }) (*core.WindowsProvider, error) {
			sock, err := a.Socket.Load(ctx, dagql.CurrentDagqlServer(ctx))
			if err != nil {
				return nil, err
			}
			return &core.WindowsProvider{ProviderSocket: core.ProviderSocket{Socket: sock}}, nil
		}).View(nativeProvidersView).Doc("Use a trusted socket serving dagger.windows.Provider."),
		dagql.Func("windows", newWindowsContainer).View(nativeProvidersView).WithInput(dagql.PerClientInput).
			Doc("Create an empty Windows workspace. The client selects the Windows provider.").
			Args(dagql.Arg("arch").Doc("Required CPU architecture. The current provider supports amd64."),
				dagql.Arg("windowsVersion").Doc("Require an exact Windows version including the build, for example 10.0.20348."),
				dagql.Arg("provider").Doc("Send commands, files and secret variables to this trusted provider instead of the client default."),
				dagql.Arg("exclusive").Doc("Reserve a private VM for this sequence. Commands keep standard user privileges.")),
	}.Install(srv)
	dagql.Fields[*core.WindowsProvider]{
		dagql.Func("socket", func(ctx context.Context, p *core.WindowsProvider, _ struct{}) (dagql.ObjectResult[*core.Socket], error) {
			return dedicatedProviderSocket(ctx, p.Socket, sockets.Windows)
		}).WithInput(dagql.PerCallInput).Doc("The dedicated execution socket of a local Windows provider."),
	}.Install(srv)
	execArgs := []dagql.Argument{
		dagql.Arg("args").Doc("Executable and arguments. Use an explicit shell for pipes and redirection."),
		dagql.Arg("experimentalPrivilegedNesting").Doc("Install the Windows CLI and connect this command to a nested Dagger session in a private VM."),
		dagql.Arg("timeoutSeconds").Doc("Command timeout in seconds. Zero selects 1800 seconds. Maximum 7200."),
		dagql.Arg("noCache").Doc("Run a fresh sequence even if this client already evaluated it."),
	}
	dagql.Fields[*core.WindowsContainer]{
		dagql.Func("withExec", func(_ context.Context, c *core.WindowsContainer, a windowsExecArgs) (*core.WindowsContainer, error) {
			return c.WithCommand(a.Args, false, a.TimeoutSeconds, a.ExperimentalPrivilegedNesting)
		}).WithInput(dagql.PerCallWhen("noCache", dagql.PerClientInput)).Doc("Run a command as a standard Windows user.").Args(execArgs...),
		dagql.Func("withSystemExec", func(_ context.Context, c *core.WindowsContainer, a windowsExecArgs) (*core.WindowsContainer, error) {
			return c.WithCommand(a.Args, true, a.TimeoutSeconds, a.ExperimentalPrivilegedNesting)
		}).WithInput(dagql.PerCallWhen("noCache", dagql.PerClientInput)).Doc("Run this command as administrator in a private VM. The provider must allow system commands.").Args(execArgs...),
		dagql.Func("withWorkdir", func(ctx context.Context, c *core.WindowsContainer, a struct{ Path string }) (*core.WindowsContainer, error) {
			p, err := workspace.Path(c.Workdir, a.Path)
			if err != nil {
				return nil, err
			}
			cp := *c
			cp.Workdir = p
			if p != "." {
				src, err := windowsOverlay(ctx, c)
				if err != nil {
					return nil, err
				}
				cp.Overlay, err = macSelectDirectory(ctx, src, "withNewDirectory", macPathArg(p), dagql.NamedInput{Name: "permissions", Value: dagql.Int(0755)})
				if err != nil {
					return nil, err
				}
			}
			return &cp, nil
		}).Doc("Set the working directory relative to the current workspace directory. Create it if necessary."),
		dagql.Func("withDirectory", func(ctx context.Context, c *core.WindowsContainer, a macDirectoryArgs) (*core.WindowsContainer, error) {
			return windowsCopy(ctx, c, a.Path, "withDirectory", a.Directory)
		}).Doc("Copy a directory into the Windows workspace."),
		dagql.Func("withFile", func(ctx context.Context, c *core.WindowsContainer, a macFileArgs) (*core.WindowsContainer, error) {
			return windowsCopy(ctx, c, a.Path, "withFile", a.File)
		}).Doc("Copy a file into the Windows workspace."),
		dagql.Func("withEnvVariable", func(_ context.Context, c *core.WindowsContainer, a struct{ Name, Value string }) (*core.WindowsContainer, error) {
			if strings.ContainsRune(a.Value, 0) {
				return nil, errors.New("environment values cannot contain NUL")
			}
			cp, err := windowsVariable(c, a.Name)
			if err != nil {
				return nil, err
			}
			cp.Env[a.Name] = a.Value
			return cp, nil
		}).Doc("Set a Windows environment variable for subsequent commands."),
		dagql.Func("withSecretVariable", func(ctx context.Context, c *core.WindowsContainer, a struct {
			Name   string
			Secret core.SecretID
		}) (*core.WindowsContainer, error) {
			cp, err := windowsVariable(c, a.Name)
			if err != nil {
				return nil, err
			}
			secret, err := a.Secret.Load(ctx, dagql.CurrentDagqlServer(ctx))
			if err != nil {
				return nil, err
			}
			cp.Secrets[a.Name] = secret
			return cp, nil
		}).Doc("Pass a secret as an environment variable to subsequent commands on the trusted provider."),
		dagql.Func("withServiceBinding", func(ctx context.Context, c *core.WindowsContainer, a containerWithServiceBindingArgs) (*core.WindowsContainer, error) {
			service, err := a.Service.Load(ctx, dagql.CurrentDagqlServer(ctx))
			if err != nil {
				return nil, err
			}
			return c.WithServiceBinding(ctx, service, a.Alias)
		}).Doc("Bind a TCP service by name. Commands with services use a private Windows VM."),
		dagql.Func("withServiceEndpointVariable", func(_ context.Context, c *core.WindowsContainer, a struct {
			Name, Alias string
			Port        int
			Scheme      string `default:""`
		}) (*core.WindowsContainer, error) {
			if !mac.ValidServiceAlias(a.Alias) || a.Port < 1 || a.Port > 65535 || a.Scheme != "" && !macEndpointScheme.MatchString(a.Scheme) {
				return nil, errors.New("invalid Windows service endpoint")
			}
			cp, err := windowsVariable(c, a.Name)
			if err != nil {
				return nil, err
			}
			cp.Endpoints[a.Name] = core.WindowsEndpoint{Alias: strings.ToLower(a.Alias), Port: a.Port, Scheme: a.Scheme}
			return cp, nil
		}).Doc("Set an environment variable to the address of a bound TCP service."),
		dagql.NodeFunc("terminal", func(ctx context.Context, c dagql.ObjectResult[*core.WindowsContainer], a struct {
			Cmd                           []string `default:"[]"`
			ExperimentalPrivilegedNesting bool     `default:"false"`
		}) (dagql.ObjectResult[*core.WindowsContainer], error) {
			id, err := c.ID()
			if err != nil {
				return c, err
			}
			dir, err := windowsWorkspace(ctx, c)
			if err != nil {
				return c, err
			}
			return c, c.Self().Terminal(ctx, id, dir, a.Cmd, a.ExperimentalPrivilegedNesting)
		}).DoNotCache("Interactive Windows session").NotReplayable("Requires an active terminal.").Doc("Open a standard-user console in a private VM with the current workspace. Omit secret variables and discard changes on exit.").Args(execArgs[1]),
		dagql.NodeFunc("__windowsAction", windowsAction).WithInput(dagql.PerClientInput, core.MacExecutionParentInput).NotReplayable("Needs the client's Windows provider.").PassthroughTelemetry(),
		dagql.NodeFunc("sync", func(ctx context.Context, c dagql.ObjectResult[*core.WindowsContainer], _ struct{}) (dagql.ObjectResult[*core.WindowsContainer], error) {
			if !c.Self().HasCommands() {
				return c, nil
			}
			_, err := windowsResult(ctx, c)
			return c, err
		}).DoNotCache(syncDoNotCacheReason).Doc("Run the command sequence and wait for completion."),
		dagql.NodeFunc("stdout", func(ctx context.Context, c dagql.ObjectResult[*core.WindowsContainer], _ struct{}) (out dagql.String, err error) {
			action, err := windowsResult(ctx, c)
			if err != nil {
				return out, err
			}
			err = dagql.CurrentDagqlServer(ctx).Select(ctx, action, &out, dagql.Selector{Field: "file", Args: []dagql.NamedInput{macPathArg("stdout")}}, dagql.Selector{Field: "contents"})
			return out, err
		}).DoNotCache("Read this client's Windows result.").Doc("Read standard output from the last command."),
		dagql.NodeFunc("directory", func(ctx context.Context, c dagql.ObjectResult[*core.WindowsContainer], a struct{ Path string }) (dir dagql.ObjectResult[*core.Directory], err error) {
			p, err := workspace.Path(c.Self().Workdir, a.Path)
			if err != nil {
				return dir, err
			}
			dir, err = windowsWorkspace(ctx, c)
			if err != nil || p == "." {
				return dir, err
			}
			return macSelectDirectory(ctx, dir, "directory", macPathArg(p))
		}).DoNotCache("Read this client's Windows workspace.").Doc("Read a Windows workspace directory. Use . for the working directory."),
		dagql.NodeFunc("file", func(ctx context.Context, c dagql.ObjectResult[*core.WindowsContainer], a struct{ Path string }) (file dagql.ObjectResult[*core.File], err error) {
			p, err := workspace.Path(c.Self().Workdir, a.Path)
			if err != nil {
				return file, err
			}
			dir, err := windowsWorkspace(ctx, c)
			if err != nil {
				return file, err
			}
			err = dagql.CurrentDagqlServer(ctx).Select(ctx, dir, &file, dagql.Selector{Field: "file", Args: []dagql.NamedInput{macPathArg(p)}})
			return file, err
		}).DoNotCache("Read this client's Windows workspace.").Doc("Read a file for export or use by another module."),
	}.Install(srv)
}

func windowsVariable(c *core.WindowsContainer, name string) (*core.WindowsContainer, error) {
	if !macEnvName.MatchString(name) {
		return nil, errors.New("invalid environment variable name")
	}
	cp := *c
	cp.Endpoints = maps.Clone(c.Endpoints)
	if cp.Endpoints == nil {
		cp.Endpoints = map[string]core.WindowsEndpoint{}
	}
	for key := range cp.Endpoints {
		if strings.EqualFold(key, name) {
			delete(cp.Endpoints, key)
		}
	}
	cp.Env = maps.Clone(c.Env)
	if cp.Env == nil {
		cp.Env = map[string]string{}
	}
	cp.Secrets = maps.Clone(c.Secrets)
	if cp.Secrets == nil {
		cp.Secrets = map[string]dagql.ObjectResult[*core.Secret]{}
	}
	for key := range cp.Env {
		if strings.EqualFold(key, name) {
			delete(cp.Env, key)
		}
	}
	for key := range cp.Secrets {
		if strings.EqualFold(key, name) {
			delete(cp.Secrets, key)
		}
	}
	return &cp, nil
}
func windowsOverlay(ctx context.Context, c *core.WindowsContainer) (dagql.ObjectResult[*core.Directory], error) {
	if c.Overlay.Self() != nil {
		return c.Overlay, nil
	}
	return macSelectDirectory(ctx, dagql.CurrentDagqlServer(ctx).Root(), "directory")
}
func windowsCopy(ctx context.Context, c *core.WindowsContainer, dest, field string, source dagql.Input) (*core.WindowsContainer, error) {
	p, err := workspace.Path(c.Workdir, dest)
	if err != nil {
		return nil, err
	}
	if p == "." && field == "withFile" {
		return nil, errors.New("file requires a destination name")
	}
	dir, err := windowsOverlay(ctx, c)
	if err != nil {
		return nil, err
	}
	cp := *c
	cp.Overlay, err = macSelectDirectory(ctx, dir, field, macPathArg(p), dagql.NamedInput{Name: "source", Value: source})
	return &cp, err
}
func windowsAction(ctx context.Context, c dagql.ObjectResult[*core.WindowsContainer], _ struct{}) (res dagql.ObjectResult[*core.Directory], err error) {
	dir, err := c.Self().Run(ctx)
	if err != nil {
		return res, err
	}
	res, err = dagql.NewObjectResultForCurrentCall(ctx, dagql.CurrentDagqlServer(ctx), dir)
	if err != nil {
		return res, err
	}
	return core.BindMacSession(ctx, res, true)
}
func windowsResult(ctx context.Context, c dagql.ObjectResult[*core.WindowsContainer]) (dagql.ObjectResult[*core.Directory], error) {
	if err := core.ObservePrivateMac(ctx); err != nil {
		return dagql.ObjectResult[*core.Directory]{}, err
	}
	return macSelectDirectory(ctx, c, "__windowsAction")
}
func windowsWorkspace(ctx context.Context, c dagql.ObjectResult[*core.WindowsContainer]) (dagql.ObjectResult[*core.Directory], error) {
	if !c.Self().HasCommands() {
		return windowsOverlay(ctx, c.Self())
	}
	dir, err := windowsResult(ctx, c)
	if err != nil {
		return dir, err
	}
	dir, err = macSelectDirectory(ctx, dir, "directory", macPathArg("workspace"))
	if err != nil || c.Self().Overlay.Self() == nil {
		return dir, err
	}
	id, err := c.Self().Overlay.ID()
	if err != nil {
		return dir, err
	}
	return macSelectDirectory(ctx, dir, "withDirectory", macPathArg("."), dagql.NamedInput{Name: "source", Value: dagql.NewID[*core.Directory](id)})
}

func newWindowsContainer(ctx context.Context, _ *core.Query, a windowsArgs) (*core.WindowsContainer, error) {
	if a.Arch != "" && a.Arch != "amd64" && a.Arch != "x86_64" {
		return nil, errors.New("running Windows requires amd64")
	}
	c := &core.WindowsContainer{Exclusive: a.Exclusive, Version: a.WindowsVersion}
	c.Workdir = "."
	if a.Provider.Valid {
		p, err := a.Provider.Value.Load(ctx, dagql.CurrentDagqlServer(ctx))
		if err != nil {
			return nil, err
		}
		c.Provider = p
	}
	return c, nil
}
