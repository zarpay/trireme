package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/user"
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
			var mu sync.Mutex
			out := lockedWriter{w: cmd.OutOrStdout(), mu: &mu}
			errOut := lockedWriter{w: cmd.ErrOrStderr(), mu: &mu}
			return serve(cmd.Context(), d, every, dryRun, out, errOut)
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Plan and record decisions, but launch nothing")
	cmd.Flags().DurationVar(&every, "every", 5*time.Second, "Time between passes")
	return cmd
}

func serve(ctx context.Context, d deps, every time.Duration, dryRun bool, out, errOut io.Writer) error {
	lockPath, err := config.StatePath("trireme.lock")
	if err != nil {
		return err
	}
	unlock, err := state.Lock(lockPath)
	if err != nil {
		return err
	}
	defer unlock()
	owner, err := currentOwner()
	if err != nil {
		return err
	}
	layers, err := config.Default()
	if err != nil {
		return err
	}
	p, err := openBoat(d, layers, owner, errOut)
	if err != nil {
		return err
	}
	defer p.Close()
	dbPath, err := config.StatePath("trireme.db")
	if err != nil {
		return err
	}
	store, err := state.Open(dbPath)
	if err != nil {
		return err
	}
	defer store.Close()
	catalogPath, err := config.CachePath("catalog.json")
	if err != nil {
		return err
	}

	engine := pool.New(pool.Options{
		Jobs:        takt.New(d.takt),
		Provider:    p,
		Store:       store,
		Now:         d.now,
		Config:      layers,
		CatalogPath: catalogPath,
		DryRun:      dryRun,
		Owner:       owner,
		Notify:      func(ev state.Event) { fmt.Fprintln(out, describeEvent(ev, dryRun)) },
	})
	defer engine.Wait()
	mode := "launching machines"
	if dryRun {
		mode = "dry run"
	}
	if err := engine.Start(ctx, mode); err != nil {
		return err
	}
	fmt.Fprintf(out, "Trireme: %s, a pass every %s\n", mode, every)

	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		if _, err := engine.Pass(ctx); err != nil && ctx.Err() == nil {
			fmt.Fprintf(errOut, "pass failed: %v\n", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func currentOwner() (provider.Owner, error) {
	u, err := user.Current()
	if err != nil {
		return provider.Owner{}, fmt.Errorf("reading the current user: %w", err)
	}
	host, err := os.Hostname()
	if err != nil {
		return provider.Owner{}, fmt.Errorf("reading the host name: %w", err)
	}
	path, err := config.StatePath("instance-id")
	if err != nil {
		return provider.Owner{}, err
	}
	id, err := state.InstanceID(path)
	if err != nil {
		return provider.Owner{}, err
	}
	return provider.Owner{User: u.Username, Host: host, Instance: id}, nil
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
