package daggercmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"dagger.io/dagger"
	"github.com/dagger/dagger/engine/client"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
)

const machineStatusFields = `host provider name state mode activeOperations idleUntil traceIds`

type machineStatus struct {
	Host             string     `json:"host"`
	Provider         string     `json:"provider"`
	Name             string     `json:"name"`
	Mode             string     `json:"mode"`
	State            string     `json:"state"`
	ActiveOperations *int       `json:"activeOperations,omitempty"`
	IdleUntil        *time.Time `json:"idleUntil,omitempty"`
	TraceIDs         []string   `json:"traceIDs,omitempty"`
}

type machineInventory struct {
	Allocations []machineStatus `json:"allocations"`
	Warnings    []string        `json:"warnings"`
}

type machineCapacity struct {
	Host            string   `json:"host"`
	Limit           *int     `json:"limit"`
	ObservedRunning *int     `json:"observedRunning"`
	Waiting         *int     `json:"waiting"`
	Warnings        []string `json:"warnings"`
}

func newMachineCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "machine", Short: "Manage VM reservations", GroupID: "toolbox"}
	cmd.AddCommand(newMachinePSCommand(), newMachineInspectCommand(), newMachineCapacityCommand(), newMachineStopCommand())
	return cmd
}

func newMachinePSCommand() *cobra.Command {
	var jsonOutput, watch bool
	cmd := &cobra.Command{
		Use:     "ps",
		Aliases: []string{"status", "ls", "list"},
		Short:   "List VM reservations on the selected host",
		Long:    "Show VM reservations and owner trace IDs. Set DAGGER_MAC_HOST to select a remote Mac host over SSH.",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Write snapshots as they arrive. The engine frontend replays
			// command output after the session closes.
			out, errOut := cmd.OutOrStdout(), cmd.ErrOrStderr()
			err := withMachineEngine(cmd, func(ctx context.Context, dag *dagger.Client) error {
				return runMachinePS(ctx, dag, out, errOut, jsonOutput, watch)
			})
			if watch && cmd.Context().Err() != nil {
				return nil //nolint:nilerr // Stopping a watch is a successful exit.
			}
			return err
		},
		Annotations: map[string]string{progressDefaultKey: "plain"},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Print one JSON object per snapshot")
	cmd.Flags().BoolVar(&watch, "watch", false, "Refresh two seconds after each snapshot")
	setCommandCapabilities(cmd, mayCallEngine)
	return cmd
}

func runMachinePS(ctx context.Context, dag *dagger.Client, out, errOut io.Writer, jsonOutput, watch bool) error {
	file, ok := out.(*os.File)
	redraw := watch && !jsonOutput && ok && isatty.IsTerminal(file.Fd())
	for {
		var result struct {
			Host struct {
				MachineInventory machineInventory
			}
		}
		err := dag.Do(ctx, &dagger.Request{
			Query: `query { host { machineInventory { allocations: machines { ` + machineStatusFields + ` } warnings } } }`,
		}, &dagger.Response{Data: &result})
		if watch && ctx.Err() != nil {
			return nil //nolint:nilerr // Stopping a watch is a successful exit.
		}
		if err != nil {
			return err
		}
		if redraw {
			if _, err := fmt.Fprint(out, "\033[H\033[2J"); err != nil {
				return err
			}
		}
		inventory := result.Host.MachineInventory
		if jsonOutput {
			err = json.NewEncoder(out).Encode(inventory)
		} else {
			err = printMachineInventory(out, inventory)
			printMachineWarnings(errOut, inventory.Warnings)
		}
		if err != nil || !watch {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(2 * time.Second):
		}
	}
}

func newMachineInspectCommand() *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "inspect NAME",
		Short: "Show details for a VM reservation",
		Long:  "Use the name in the VM column of dagger machine ps. Use dagger trace with an owner trace ID to inspect its call.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withMachineEngine(cmd, func(ctx context.Context, dag *dagger.Client) error {
				var result struct {
					Host struct {
						Machine machineStatus
					}
				}
				if err := dag.Do(ctx, &dagger.Request{
					Query:     `query ($name: String!) { host { machine(name: $name) { ` + machineStatusFields + ` } } }`,
					Variables: map[string]any{"name": args[0]},
				}, &dagger.Response{Data: &result}); err != nil {
					return err
				}
				out := cmd.OutOrStdout()
				if jsonOutput {
					return json.NewEncoder(out).Encode(result.Host.Machine)
				}
				return printMachineInventory(out, machineInventory{Allocations: []machineStatus{result.Host.Machine}})
			})
		},
		Annotations: map[string]string{progressDefaultKey: "plain"},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Print VM details as JSON")
	setCommandCapabilities(cmd, mayCallEngine)
	return cmd
}

func newMachineCapacityCommand() *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "capacity",
		Short: "Show capacity on the selected host",
		Long:  "Show the VM limit, the observed number of running VMs, and the number of requests waiting for capacity.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withMachineEngine(cmd, func(ctx context.Context, dag *dagger.Client) error {
				var result struct {
					Host struct {
						MachineCapacity machineCapacity
					}
				}
				if err := dag.Do(ctx, &dagger.Request{
					Query: `query { host { machineCapacity { host limit observedRunning waiting warnings } } }`,
				}, &dagger.Response{Data: &result}); err != nil {
					return err
				}
				capacity := result.Host.MachineCapacity
				out := cmd.OutOrStdout()
				if jsonOutput {
					return json.NewEncoder(out).Encode(capacity)
				}

				printMachineWarnings(cmd.ErrOrStderr(), capacity.Warnings)
				table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
				fmt.Fprintln(table, "HOST\tVM LIMIT\tOBSERVED RUNNING\tWAITING")
				fmt.Fprintf(table, "%s\t%s\t%s\t%s\n", capacity.Host,
					machineCount(capacity.Limit), machineCount(capacity.ObservedRunning), machineCount(capacity.Waiting))
				return table.Flush()
			})
		},
		Annotations: map[string]string{progressDefaultKey: "plain"},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Print capacity as JSON")
	setCommandCapabilities(cmd, mayCallEngine)
	return cmd
}

func newMachineStopCommand() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "stop NAME",
		Short: "Stop a managed VM",
		Long:  "Use the name in the VM column of dagger machine ps. Stop blocks new work and waits for active work to finish. Use --force to allow interruption of active work.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withMachineEngine(cmd, func(ctx context.Context, dag *dagger.Client) error {
				return stopMachine(ctx, dag, args[0], force)
			})
		},
		Annotations: map[string]string{progressDefaultKey: "plain"},
	}
	cmd.Flags().BoolVar(&force, "force", false, "Allow interruption of active work")
	setCommandCapabilities(cmd, mayCallEngine)
	return cmd
}

func stopMachine(ctx context.Context, dag *dagger.Client, name string, force bool) error {
	return dag.Do(ctx, &dagger.Request{
		Query:     `query ($name: String!, $force: Boolean!) { host { stopMachine(name: $name, force: $force) } }`,
		Variables: map[string]any{"name": name, "force": force},
	}, &dagger.Response{})
}

func withMachineEngine(cmd *cobra.Command, run func(context.Context, *dagger.Client) error) error {
	return withEngine(cmd.Context(), client.Params{
		SkipWorkspaceModules: true,
	}, func(ctx context.Context, ec *client.Client) error {
		return run(ctx, ec.Dagger())
	})
}

func printMachineInventory(w io.Writer, inventory machineInventory) error {
	if len(inventory.Allocations) == 0 {
		message := "No VM reservations or SSH pool endpoints found."
		if len(inventory.Warnings) != 0 {
			message = "No VM records to display. Some sources could not be read."
		}
		_, err := fmt.Fprintln(w, message)
		return err
	}
	table := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "PROVIDER\tVM\tSTATE\tMODE\tACTIVE\tIDLE UNTIL\tTRACE\tHOST")
	for _, machine := range inventory.Allocations {
		until, mode, traceIDs := "-", machine.Mode, "-"
		if mode == "" {
			mode = "-"
		}
		if machine.IdleUntil != nil {
			until = machine.IdleUntil.Local().Format(time.RFC3339)
		}
		if len(machine.TraceIDs) != 0 {
			traceIDs = strings.Join(machine.TraceIDs, ",")
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			machine.Provider, machine.Name, machine.State, mode, machineCount(machine.ActiveOperations), until, traceIDs, machine.Host)
	}
	return table.Flush()
}

func machineCount(count *int) string {
	if count == nil {
		return "-"
	}
	return strconv.Itoa(*count)
}

func printMachineWarnings(w io.Writer, warnings []string) {
	for _, warning := range warnings {
		fmt.Fprintln(w, warning)
	}
}
