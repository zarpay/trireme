package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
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
		Short: "Machine types, sizes and prices of Boat",
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "refresh",
		Short: "Fetch the catalogue from Boat",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return refreshCatalog(cmd.Context(), d, cmd.OutOrStdout())
		},
	})
	return cmd
}

func refreshCatalog(ctx context.Context, d deps, out io.Writer) error {
	path, err := config.CachePath("catalog.json")
	if err != nil {
		return err
	}
	failed := func(err error) error {
		return fmt.Errorf("catalog refresh failed: %w (%s)", err, lastGood(path))
	}
	layers, err := config.Default()
	if err != nil {
		return failed(err)
	}
	p, err := openBoat(d, layers, provider.Owner{}, io.Discard)
	if err != nil {
		return failed(err)
	}
	defer p.Close()
	c, err := catalog.Refresh(ctx, path, p, d.now())
	if err != nil {
		return failed(err)
	}
	fmt.Fprintf(out, "Wrote %s\n\n", path)
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for _, t := range c.Types {
		fmt.Fprintf(w, "%s\t%s\t%d vCPU\t%.1f GB\t$%.3f/h\t%s\n", p.Name(), t.Name, t.VCPU, float64(t.MemoryMB)/1024, t.HourlyUSD, availability(t))
	}
	return w.Flush()
}

func openBoat(d deps, layers config.Layers, owner provider.Owner, log io.Writer) (*boat.Provider, error) {
	cfg, err := layers.Resolve("")
	if err != nil {
		return nil, err
	}
	p, err := boat.Open(cfg.Boat, d.client, owner, log)
	if err != nil {
		return nil, fmt.Errorf("boat: %w", err)
	}
	return p, nil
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
