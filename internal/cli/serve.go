package cli

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/zarpay/trireme/internal/config"
	"github.com/zarpay/trireme/internal/jobsystem/takt"
	"github.com/zarpay/trireme/internal/pool"
	"github.com/zarpay/trireme/internal/provider"
	"github.com/zarpay/trireme/internal/state"
)

func serveCmd(d deps) *cobra.Command {
	var dryRun bool
	var every time.Duration
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Watch the job system and launch machines for work that waits",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if every <= 0 {
				return fmt.Errorf("--every is %s, it must be more than 0", every)
			}
			return serve(cmd.Context(), d, every, dryRun, cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Plan and record decisions, but launch nothing")
	cmd.Flags().DurationVar(&every, "every", 5*time.Second, "Time between passes")
	return cmd
}

func serve(ctx context.Context, d deps, every time.Duration, dryRun bool, out, errOut io.Writer) error {
	unlock, err := state.Lock(config.StatePath("trireme.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	o, err := currentOwner()
	if err != nil {
		return err
	}
	var mu sync.Mutex
	print := func(w io.Writer, format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(w, format, args...)
	}
	providers, err := configuredProviders(d, o, lockedWriter{w: errOut, mu: &mu})
	if err != nil {
		return err
	}
	defer closeAll(providers)
	store, err := state.Open(config.StatePath("trireme.db"))
	if err != nil {
		return err
	}
	defer store.Close()

	opts := pool.Options{
		Providers:   providers,
		Store:       store,
		Now:         d.now,
		Config:      config.Default(),
		CatalogPath: config.CachePath("catalog.json"),
		DryRun:      dryRun,
		Owner:       o,
		Notify:      func(ev state.Event) { print(out, "%s\n", describeEvent(ev, dryRun)) },
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	// Exiting would leave the machines of an earlier run to the provider's
	// stop, mid-job, so serve keeps them alive until Takt can be used.
	jobs, err := takt.New(ctx, d.takt)
	waiting := pool.New(opts)
	for said := ""; err != nil; {
		if err.Error() != said {
			print(errOut, "takt cannot be used: %v; keeping machines alive and trying again every %s\n", err, every)
			said = err.Error()
		}
		if err := waiting.KeepAlive(ctx); err != nil {
			print(errOut, "keeping machines alive failed: %v\n", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		jobs, err = takt.New(ctx, d.takt)
	}
	opts.Jobs = jobs
	engine := pool.New(opts)
	defer engine.Wait()
	mode := "launching machines"
	if dryRun {
		mode = "dry run"
	}
	started := fmt.Sprintf("%s against takt %s, coordinator %s", mode, jobs.Version, jobs.CoordinatorVersion)
	if err := engine.Start(ctx, started); err != nil {
		return err
	}
	print(out, "Trireme: %s, a pass every %s\n", started, every)

	for {
		res, err := engine.Pass(ctx)
		if err != nil && ctx.Err() == nil {
			print(errOut, "pass failed: %v\n", err)
		}
		for _, ev := range res.Recorded {
			print(out, "%s\n", describeEvent(ev, dryRun))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// closeAll stops what providers keep running, such as forwards, so that
// nothing outlives serve.
func closeAll(providers []provider.Provider) {
	for _, p := range providers {
		if c, ok := p.(io.Closer); ok {
			c.Close()
		}
	}
}

type lockedWriter struct {
	w  io.Writer
	mu *sync.Mutex
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
