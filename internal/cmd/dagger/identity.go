package daggercmd

import (
	"fmt"

	"github.com/dagger/dagger/internal/clientidentity"
	"github.com/spf13/cobra"
)

func identityCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "identity",
		GroupID: "utility",
		Short:   "Print the public peer ID of this Dagger client",
		Long: `Print the public peer ID of this Dagger client.

The first run creates a private key in the user's Dagger state directory.
Set DAGGER_IDENTITY to the path of an existing private key to use it instead.
This command runs locally and does not connect to an engine.`,
		Args: cobra.NoArgs,
		// Skip the root's update and Cloud checks. The only output is the peer ID.
		PersistentPreRun: func(*cobra.Command, []string) {},
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			key, err := clientidentity.Load()
			if err != nil {
				return err
			}
			fingerprint, err := clientidentity.Fingerprint(key.PublicKey())
			if err != nil {
				return err
			}
			id, err := clientidentity.PeerID(fingerprint)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), id)
			return err
		},
	}
}
