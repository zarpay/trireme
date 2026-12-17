package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/zarpay/trireme/internal/config"
)

func logsCmd(d deps) *cobra.Command {
	return &cobra.Command{
		Use:   "logs <machine>",
		Short: "Print what a machine's provisioning script printed",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return logs(cmd.Context(), d.dirs, args[0], cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
}

func logs(ctx context.Context, dirs config.Dirs, machine string, out, errOut io.Writer) error {
	store, ok, err := openState(dirs)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("Trireme has not run yet, so no machine has a log")
	}
	defer store.Close()
	l, ok, err := store.LastProvisionLog(ctx, machine)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%s has no provisioning log: it never ran a provisioning script", machine)
	}
	outcome := "succeeded"
	if l.Error != "" {
		outcome = "failed: " + l.Error
	}
	fmt.Fprintf(errOut, "Provisioning of %s at %s took %s and %s\n",
		machine, l.StartedAt.Local().Format("2006-01-02 15:04:05"), l.EndedAt.Sub(l.StartedAt).Round(time.Second), outcome)
	_, err = out.Write(l.Output)
	return err
}
