package daggercmd

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/engine/client"
	"github.com/spf13/cobra"
)

func newWindowsCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "windows", Short: "Use Windows VMs", GroupID: "toolbox"}
	setup := &cobra.Command{
		Use: "setup", Short: "Start and test a VM on the local Windows provider",
		Long:    "Run this on the Linux x86_64 host that supplies Windows VMs. Start the provider with a prepared disk first. Dagger checks activation at boot and runs a command as a standard user.",
		Example: "  dagger windows setup", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" || client.NestedSession() {
				return errors.New("run setup directly on the Linux x86_64 Windows VM host")
			}
			if !client.HasLocalWindowsProvider() {
				return errors.New("start the Windows provider with a prepared disk at ~/.dagger-windows/windows.sock in a private directory (mode 0700)")
			}
			return withMachineEngine(cmd, func(ctx context.Context, dag *dagger.Client) error {
				out, err := core.NewQuery(dag).Windows().WithExec([]string{"cmd.exe", "/c", "ver && whoami.exe"}, core.WindowsContainerWithExecOpts{NoCache: true}).Stdout(ctx)
				if err != nil {
					return err
				}
				_, err = fmt.Fprintln(cmd.OutOrStdout(), strings.TrimSpace(out))
				return err
			})
		},
	}
	setCommandCapabilities(setup, mayCallEngine, mayRenderPipeline)
	cmd.AddCommand(setup)
	return cmd
}
