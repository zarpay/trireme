package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/zarpay/trireme/internal/config"
	"github.com/zarpay/trireme/internal/state"
)

func machinesCmd(d deps) *cobra.Command {
	return &cobra.Command{
		Use:   "machines",
		Short: "List the machines in the pool",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return machines(cmd.Context(), d.now(), cmd.OutOrStdout())
		},
	}
}

func machines(ctx context.Context, now time.Time, out io.Writer) error {
	path := config.StatePath("trireme.db")
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintln(out, "Trireme has not run yet. Start it with: trireme serve")
		return nil
	}
	store, err := state.Open(path)
	if err != nil {
		return err
	}
	defer store.Close()
	list, err := store.Machines(ctx)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Fprintln(out, "The pool has no machines.")
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "WORKER\tPROVIDER\tTYPE\tSTATE\tAGE\tIDLE\tID")
	for _, m := range list {
		id := m.ProviderID
		if id == "" {
			id = "-"
		}
		idle := "-"
		if m.State == state.MachineReady {
			idle = now.Sub(m.IdleSince()).Round(time.Second).String()
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", m.Name, m.Provider, m.Type, m.State, now.Sub(m.CreatedAt).Round(time.Second), idle, id)
	}
	return w.Flush()
}
