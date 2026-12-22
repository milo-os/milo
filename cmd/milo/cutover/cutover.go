// Package cutover holds the commands that move the API server's objects
// between etcd and CockroachDB.
package cutover

import "github.com/spf13/cobra"

// NewCommand returns the cutover command and its subcommands.
func NewCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cutover",
		Short: "Move the API server's objects between etcd and CockroachDB",
	}
	cmd.AddCommand(newRunCommand(), newRaiseRevisionCommand(), newImportCommand(), newCompareCommand(), newResetCockroachDBCommand(), newRetireCommand())
	return cmd
}
