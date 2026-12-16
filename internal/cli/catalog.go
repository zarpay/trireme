package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/user"
	"slices"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/zarpay/trireme/internal/catalog"
	"github.com/zarpay/trireme/internal/config"
	"github.com/zarpay/trireme/internal/provider"
	"github.com/zarpay/trireme/internal/provider/boat"
)

func catalogCmd(d deps) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "catalog",
		Short: "Machine types, sizes and prices of each provider",
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "refresh",
		Short: "Fetch the catalogue from each provider",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return refreshCatalog(cmd.Context(), d, cmd.OutOrStdout())
		},
	})
	return cmd
}

func refreshCatalog(ctx context.Context, d deps, out io.Writer) error {
	path := config.CachePath("catalog.json")
	c, err := refresh(ctx, d, path)
	if err != nil {
		return fmt.Errorf("catalog refresh failed: %w (%s)", err, lastGood(path))
	}
	fmt.Fprintf(out, "Wrote %s\n\n", path)
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for _, name := range slices.Sorted(maps.Keys(c.Providers)) {
		for _, t := range c.Providers[name] {
			fmt.Fprintf(w, "%s\t%s\t%d vCPU\t%d GB\t$%.3f/h\t%s\n", name, t.Name, t.VCPU, t.MemoryGB, t.HourlyUSD, availability(t))
		}
	}
	return w.Flush()
}

func refresh(ctx context.Context, d deps, path string) (catalog.Catalog, error) {
	providers, err := configuredProviders(d, owner{}, io.Discard)
	if err != nil {
		return catalog.Catalog{}, err
	}
	return catalog.Refresh(ctx, path, providers, d.now())
}

// owner is who this Trireme runs as. Its machines carry these labels.
type owner struct {
	user string
	host string
}

func currentOwner() (owner, error) {
	u, err := user.Current()
	if err != nil {
		return owner{}, fmt.Errorf("reading the current user: %w", err)
	}
	host, err := os.Hostname()
	if err != nil {
		return owner{}, fmt.Errorf("reading the host name: %w", err)
	}
	return owner{user: u.Username, host: host}, nil
}

func configuredProviders(d deps, o owner, log io.Writer) ([]provider.Provider, error) {
	cfg, err := config.Load(config.UserPath())
	if err != nil {
		return nil, err
	}
	providers := []provider.Provider{}
	if b := cfg.Providers.Boat; b != nil {
		token, err := boat.Token(config.Home())
		if err != nil {
			return nil, fmt.Errorf("boat: %w", err)
		}
		providers = append(providers, boat.New(boat.Options{
			Org:         b.Org,
			Environment: b.Environment,
			Token:       token,
			Client:      d.client,
			User:        o.user,
			Host:        o.host,
			Log:         log,
		}))
	}
	if len(providers) == 0 {
		return nil, fmt.Errorf("no providers in %s: add a [providers.boat] section", config.UserPath())
	}
	return providers, nil
}

func lastGood(path string) string {
	c, err := catalog.Load(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "there is no catalogue yet"
	}
	if err != nil {
		return fmt.Sprintf("the catalogue at %s is unreadable", path)
	}
	return fmt.Sprintf("kept the catalogue from %s", c.RefreshedAt.Format("2006-01-02 15:04 MST"))
}

func availability(t provider.MachineType) string {
	if t.Available {
		return "available"
	}
	if t.Reason == "" {
		return "not available"
	}
	return "not available: " + t.Reason
}
