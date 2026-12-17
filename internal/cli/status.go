package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/zarpay/trireme/internal/config"
	"github.com/zarpay/trireme/internal/jobsystem"
	"github.com/zarpay/trireme/internal/pool"
	"github.com/zarpay/trireme/internal/state"
)

const recentDecisions = 10

func statusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show the waiting work and the last decisions",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return status(cmd.Context(), cmd.OutOrStdout())
		},
	}
}

func status(ctx context.Context, out io.Writer) error {
	store, ok, err := openState()
	if err != nil {
		return err
	}
	if !ok {
		fmt.Fprintln(out, "Trireme has not run yet. Start it with: trireme serve --dry-run")
		return nil
	}
	defer store.Close()

	pass, ok, err := store.LastPass(ctx)
	if err != nil {
		return err
	}
	switch {
	case !ok:
		fmt.Fprintln(out, "No pass yet.")
	case len(pass.Waiting) == 0:
		fmt.Fprintf(out, "No work waits (%s).\n", passLabel(pass))
	default:
		fmt.Fprintf(out, "Waiting work (%s):\n\n", passLabel(pass))
		w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "WORK\tNEEDS\tWAITING\tSOURCE\tOUTCOME")
		for _, item := range pass.Waiting {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", item.Work, pool.Needs(jobsystem.Requirements{Cores: item.Cores, MemoryMB: item.MemoryMB, Traits: item.Traits}), pass.At.Sub(item.WaitingSince).Round(time.Second), item.Source, item.Outcome)
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}

	if err := abandoned(ctx, store, out); err != nil {
		return err
	}

	events, err := store.RecentEvents(ctx, recentDecisions)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "\nLast decisions:")
	if len(events) == 0 {
		fmt.Fprintln(out, "\nNone yet.")
		return nil
	}
	fmt.Fprintln(out)
	for _, ev := range events {
		fmt.Fprintln(out, describeEvent(ev, pass.DryRun))
	}
	return nil
}

// abandoned lists the machines Trireme gave up, which stay until someone
// deletes them by hand.
func abandoned(ctx context.Context, store *state.Store, out io.Writer) error {
	list, err := store.Machines(ctx)
	if err != nil {
		return err
	}
	list = slices.DeleteFunc(list, func(m state.Machine) bool { return m.State != state.MachineAbandoned })
	if len(list) == 0 {
		return nil
	}
	fmt.Fprintln(out, "\nTrireme gave these machines up and no longer keeps them alive. Check each, and delete it by hand:")
	fmt.Fprintln(out)
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "WORKER\tPROVIDER\tID\tGIVEN UP")
	for _, m := range list {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", m.Name, m.Provider, m.ProviderID, m.UpdatedAt.Local().Format("2006-01-02 15:04"))
	}
	return w.Flush()
}

func openState() (*state.Store, bool, error) {
	path := config.StatePath("trireme.db")
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	store, err := state.Open(path)
	if err != nil {
		return nil, false, err
	}
	return store, true, nil
}

func passLabel(p state.Pass) string {
	label := "last pass at " + p.At.Local().Format("15:04:05")
	if p.DryRun {
		label += ", dry run"
	}
	return label
}

func describeEvent(ev state.Event, dryRun bool) string {
	at := ev.At.Local().Format("2006-01-02 15:04:05")
	switch ev.Kind {
	case pool.KindPlanLaunch:
		verb := "launch"
		if dryRun {
			verb = "would launch"
		}
		return fmt.Sprintf("%s  %s %s %s%s: %s", at, verb, ev.Provider, ev.Type, forWork(ev), ev.Detail)
	case pool.KindLaunch:
		return fmt.Sprintf("%s  launch %s %s as %s%s: %s", at, ev.Provider, ev.Type, ev.Machine, forWork(ev), ev.Detail)
	case pool.KindCovered:
		return fmt.Sprintf("%s  %s waits for %s: %s", at, ev.Work, ev.Machine, ev.Detail)
	case pool.KindBackoff:
		return fmt.Sprintf("%s  %s waits, %s %s backs off: %s", at, ev.Work, ev.Provider, ev.Type, ev.Detail)
	case pool.KindNameRefused:
		return fmt.Sprintf("%s  %s waits, no free machine name: %s", at, ev.Work, ev.Detail)
	case pool.KindEnlisted, pool.KindProvisioned, pool.KindFailed, pool.KindDeleted, pool.KindDeleteFailed,
		pool.KindRetire, pool.KindKept, pool.KindVanished, pool.KindRemoved, pool.KindLost, pool.KindReconnect, pool.KindOffline, pool.KindAbandoned:
		return fmt.Sprintf("%s  %s %s: %s", at, ev.Machine, ev.Kind, ev.Detail)
	case pool.KindPoolFull:
		return fmt.Sprintf("%s  %s waits, the pool is full: %s", at, ev.Work, ev.Detail)
	case pool.KindNoType:
		return fmt.Sprintf("%s  %s fits no machine type: %s", at, ev.Work, ev.Detail)
	case pool.KindConfigError:
		return fmt.Sprintf("%s  %s waits, its config is broken: %s", at, ev.Work, ev.Detail)
	case pool.KindStart:
		return fmt.Sprintf("%s  started: %s", at, ev.Detail)
	}
	return fmt.Sprintf("%s  %s: %s", at, ev.Kind, ev.Detail)
}

func forWork(ev state.Event) string {
	if ev.Work == "" {
		return ""
	}
	return " for " + ev.Work
}
