package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/zarpay/trireme/internal/config"
	"github.com/zarpay/trireme/internal/jobsystem/takt"
	"github.com/zarpay/trireme/internal/pool"
	"github.com/zarpay/trireme/internal/state"
)

func serveCmd(d deps) *cobra.Command {
	var dryRun bool
	var every time.Duration
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Watch the job system and plan machines for work that waits",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !dryRun {
				return errors.New("trireme cannot launch machines yet: run trireme serve --dry-run to see what it would launch")
			}
			if every <= 0 {
				return fmt.Errorf("--every is %s, it must be more than 0", every)
			}
			return serve(cmd.Context(), d, every, cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Plan and record decisions, but launch nothing")
	cmd.Flags().DurationVar(&every, "every", 5*time.Second, "Time between passes")
	return cmd
}

func serve(ctx context.Context, d deps, every time.Duration, out, errOut io.Writer) error {
	jobs, err := takt.New(ctx, d.takt)
	if err != nil {
		return err
	}
	providers, err := configuredProviders(d)
	if err != nil {
		return err
	}
	store, err := state.Open(config.StatePath("trireme.db"))
	if err != nil {
		return err
	}
	defer store.Close()

	engine := pool.New(pool.Options{
		Jobs:        jobs,
		Providers:   providers,
		Store:       store,
		Now:         d.now,
		ConfigPath:  config.UserPath(),
		CatalogPath: config.CachePath("catalog.json"),
		DryRun:      true,
	})
	started := fmt.Sprintf("dry run against takt %s, coordinator %s", jobs.Version, jobs.CoordinatorVersion)
	if err := engine.Start(ctx, started); err != nil {
		return err
	}
	fmt.Fprintf(out, "Trireme: %s, a pass every %s\n", started, every)

	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		res, err := engine.Pass(ctx)
		if err != nil && ctx.Err() == nil {
			fmt.Fprintf(errOut, "pass failed: %v\n", err)
		}
		for _, ev := range res.Recorded {
			fmt.Fprintln(out, describeEvent(ev, true))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
