package daggercmd

import (
	"context"
	"fmt"

	"dagger.io/dagger/core"
	"github.com/dagger/dagger/engine/client"
	"github.com/spf13/cobra"
)

var workspaceMainUnset bool

var workspaceMainCmd = &cobra.Command{
	Use:     "main [NAME]",
	Aliases: []string{"entrypoint"},
	Annotations: map[string]string{
		hiddenAliasesAnnotation: "entrypoint",
	},
	Short: "Get or set the workspace main module",
	Long: `Print the installed name of the workspace main module.
Print nothing if the workspace has no main module.

With NAME, set main = true for that module in dagger.toml and clear the previous selection.
Use --unset to clear the selection. NAME must be an exact installed name.
Call functions of the main module without the module name.`,
	Args: func(cmd *cobra.Command, args []string) error {
		if err := cobra.MaximumNArgs(1)(cmd, args); err != nil {
			return err
		}
		if workspaceMainUnset && len(args) != 0 {
			return fmt.Errorf("--unset cannot be used with NAME")
		}
		if len(args) == 1 && args[0] == "" {
			return fmt.Errorf("NAME must be an installed module name")
		}
		return nil
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		write := workspaceMainUnset || len(args) == 1
		if write && workspaceEnv != "" {
			return fmt.Errorf("workspace main does not support --env; it is set in the base workspace config")
		}
		return withEngine(cmd.Context(), client.Params{
			SkipWorkspaceModules:           true,
			SuppressCompatWorkspaceWarning: true,
		}, func(ctx context.Context, engineClient *client.Client) error {
			ws := core.NewQuery(engineClient.Dagger()).CurrentWorkspace()
			if !write {
				name, err := ws.Main(ctx)
				if err != nil || name == "" {
					return err
				}
				_, err = fmt.Fprintln(cmd.OutOrStdout(), name)
				return err
			}
			name := ""
			if len(args) == 1 {
				name = args[0]
			}
			return writeWorkspaceMain(ctx, ws, name)
		})
	},
}

func init() {
	workspaceMainCmd.Flags().BoolVar(&workspaceMainUnset, "unset", false, "Clear the workspace main module selection")
	workspaceCmd.AddCommand(workspaceMainCmd)
}

func writeWorkspaceMain(ctx context.Context, ws *core.Workspace, name string) error {
	if name == "" {
		return ws.WithoutMain().Export(ctx)
	}
	return ws.WithMain(name).Export(ctx)
}
