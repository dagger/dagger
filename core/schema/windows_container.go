package schema

import (
	"context"
	"fmt"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/session/sockets"
)

type windowsSchema struct{}
type windowsExecArgs struct{ Args []string }

func (*windowsSchema) Install(srv *dagql.Server) {
	srv.InstallObject(dagql.NewClass[*core.WindowsContainer](srv).View(serviceEndpointsView))
	dagql.Fields[*core.Query]{
		dagql.Func("windows", func(_ context.Context, _ *core.Query, a struct {
			Exclusive bool `default:"false"`
		}) (*core.WindowsContainer, error) {
			return core.NewWindowsContainer(a.Exclusive), nil
		}).View(serviceEndpointsView).WithInput(dagql.PerClientInput).
			Doc("Create an empty Windows workspace. The client selects the Windows provider.").
			Args(dagql.Arg("exclusive").Doc("Reserve a private VM for this command sequence. Commands keep their standard user privileges.")),
	}.Install(srv)
	args := dagql.Arg("args").Doc("Executable and arguments. Use an explicit shell for pipes and redirection.")
	dagql.Fields[*core.WindowsContainer]{
		dagql.Func("withExec", func(_ context.Context, c *core.WindowsContainer, a windowsExecArgs) (*core.WindowsContainer, error) {
			return c.WithCommand(a.Args, false)
		}).Doc("Run a command as a standard Windows user.").Args(args),
		dagql.Func("withSystemExec", func(_ context.Context, c *core.WindowsContainer, a windowsExecArgs) (*core.WindowsContainer, error) {
			return c.WithCommand(a.Args, true)
		}).Doc("Run this command as administrator in a private VM. The provider must allow system commands.").Args(args),
		dagql.Func("stdout", windowsStdout).DoNotCache("Runs the command sequence on the current client's Windows provider.").NotReplayable("Requires a Windows provider.").
			Doc("Run the command sequence and return the last command's standard output."),
	}.Install(srv)
}

func windowsStdout(ctx context.Context, c *core.WindowsContainer, _ struct{}) (dagql.String, error) {
	srv := dagql.CurrentDagqlServer(ctx)
	var sock dagql.ObjectResult[*core.Socket]
	err := srv.Select(ctx, srv.Root(), &sock, dagql.Selector{Field: "host"}, dagql.Selector{
		Field: "__hostProviderSocket", View: call.View(hostProviderView),
		Args: []dagql.NamedInput{{Name: "name", Value: dagql.String(sockets.Windows)}, {Name: "configured", Value: dagql.Boolean(true)}},
	})
	if err != nil {
		return "", fmt.Errorf("select a Windows provider with --windows-provider: %w", err)
	}
	out, err := c.Stdout(ctx, sock.Self())
	return dagql.String(out), err
}
