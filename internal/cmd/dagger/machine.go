package daggercmd

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/dagger/dagger/engine/session/mac"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
)

func newMachineCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "machine", Short: "Inspect machine reservations", GroupID: "toolbox"}
	cmd.AddCommand(newMachinePSCommand())
	return cmd
}

func newMachinePSCommand() *cobra.Command {
	var jsonOutput, watch bool
	cmd := &cobra.Command{
		Use:     "ps",
		Aliases: []string{"status", "ls", "list"},
		Short:   "List machine reservations on the selected host",
		Long:    "Show Mac reservations on the local host. If DAGGER_MAC_HOST is set, show reservations on that host over SSH.",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			file, ok := out.(*os.File)
			redraw := watch && !jsonOutput && ok && isatty.IsTerminal(file.Fd())
			ctx := cmd.Context()
			for {
				inventory, err := mac.CurrentAllocations(ctx)
				if ctx.Err() != nil {
					return nil
				}
				if err != nil {
					return err
				}
				if redraw {
					fmt.Fprint(out, "\033[H\033[2J")
				}
				if jsonOutput {
					err = json.NewEncoder(out).Encode(inventory)
				} else {
					err = printMacInventory(out, inventory)
					for _, warning := range inventory.Warnings {
						fmt.Fprintln(cmd.ErrOrStderr(), warning)
					}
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
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Print one JSON object per snapshot")
	cmd.Flags().BoolVar(&watch, "watch", false, "Refresh two seconds after each snapshot")
	return cmd
}

func printMacInventory(w io.Writer, inventory mac.AllocationInventory) error {
	if len(inventory.Allocations) == 0 {
		message := "No Mac reservations or SSH pool endpoints found."
		if len(inventory.Warnings) != 0 {
			message = "No Mac records to display. Some sources could not be read."
		}
		_, err := fmt.Fprintln(w, message)
		return err
	}
	table := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "PROVIDER\tMACHINE\tSTATE\tMODE\tACTIVE\tIDLE UNTIL\tTRACE")
	for _, machine := range inventory.Allocations {
		count, until, mode := "-", "-", machine.Mode
		if mode == "" {
			mode = "-"
		}
		if machine.ActiveOperations != nil {
			count = strconv.Itoa(*machine.ActiveOperations)
		}
		if machine.IdleUntil != nil {
			until = machine.IdleUntil.Local().Format(time.RFC3339)
		}
		traceIDs := "-"
		if len(machine.TraceIDs) != 0 {
			traceIDs = strings.Join(machine.TraceIDs, ",")
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			machine.Provider, machine.Name, machine.State, mode, count, until, traceIDs)
	}
	return table.Flush()
}
