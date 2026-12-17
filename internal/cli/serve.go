package cli

import (
	"context"
	"encoding/json"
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

func boatAccount(layers config.Layers, saved string, errOut io.Writer) (config.Boat, error) {
	account, err := layers.Account()
	if err == nil {
		data, err := json.Marshal(config.Boat{Org: account.Org, Environment: account.Environment})
		if err != nil {
			return config.Boat{}, err
		}
		if err := os.WriteFile(saved, data, 0o600); err != nil {
			return config.Boat{}, fmt.Errorf("saving the Boat account: %w", err)
		}
		return account, nil
	}
	data, readErr := os.ReadFile(saved)
	if readErr != nil {
		return config.Boat{}, err
	}
	var last config.Boat
	if err := json.Unmarshal(data, &last); err != nil {
		return config.Boat{}, fmt.Errorf("reading %s: %w", saved, err)
	}
	fmt.Fprintf(errOut, "%v; using the Boat account from the last start\n", err)
	return last, nil
}

func serve(ctx context.Context, d deps, every time.Duration, dryRun bool, out, errOut io.Writer) error {
	unlock, err := state.Lock(d.dirs.StatePath("trireme.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	owner, err := currentOwner(d.dirs)
	if err != nil {
		return err
	}
	layers := config.Default(d.dirs.Config)
	account, err := boatAccount(layers, d.dirs.StatePath("boat-account.json"), errOut)
	if err != nil {
		return err
	}
	p, err := openBoat(d, account, owner, errOut)
	if err != nil {
		return err
	}
	defer p.Close()
	store, err := state.Open(d.dirs.StatePath("trireme.db"))
	if err != nil {
		return err
	}
	defer store.Close()

	engine := pool.New(pool.Options{
		Jobs:        takt.New(d.takt),
		Provider:    p,
		Store:       store,
		Now:         d.now,
		Config:      layers,
		CatalogPath: d.dirs.CachePath("catalog.json"),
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

func currentOwner(dirs config.Dirs) (provider.Owner, error) {
	u, err := user.Current()
	if err != nil {
		return provider.Owner{}, fmt.Errorf("reading the current user: %w", err)
	}
	host, err := os.Hostname()
	if err != nil {
		return provider.Owner{}, fmt.Errorf("reading the host name: %w", err)
	}
	id, err := state.InstanceID(dirs.StatePath("instance-id"))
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
