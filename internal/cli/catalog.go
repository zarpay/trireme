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
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/zarpay/trireme/internal/catalog"
	"github.com/zarpay/trireme/internal/config"
	"github.com/zarpay/trireme/internal/provider"
	"github.com/zarpay/trireme/internal/provider/boat"
	"github.com/zarpay/trireme/internal/state"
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
	failed := func(err error) error {
		return fmt.Errorf("catalog refresh failed: %w (%s)", err, lastGood(path))
	}
	providers, err := configuredProviders(d, provider.Owner{}, io.Discard)
	if err != nil {
		return failed(err)
	}
	c, err := catalog.Refresh(ctx, path, providers, d.now())
	if err != nil {
		return failed(err)
	}
	fmt.Fprintf(out, "Wrote %s\n\n", path)
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for _, name := range slices.Sorted(maps.Keys(c.Providers)) {
		for _, t := range c.Providers[name] {
			fmt.Fprintf(w, "%s\t%s\t%d vCPU\t%.1f GB\t$%.3f/h\t%s\n", name, t.Name, t.VCPU, float64(t.MemoryMB)/1024, t.HourlyUSD, availability(t))
		}
	}
	return w.Flush()
}

// currentOwner is this Trireme: the user it runs as, its host, and the
// instance id kept beside its records.
func currentOwner() (provider.Owner, error) {
	u, err := user.Current()
	if err != nil {
		return provider.Owner{}, fmt.Errorf("reading the current user: %w", err)
	}
	host, err := os.Hostname()
	if err != nil {
		return provider.Owner{}, fmt.Errorf("reading the host name: %w", err)
	}
	id, err := state.InstanceID(config.StatePath("instance-id"), machineID())
	if err != nil {
		return provider.Owner{}, err
	}
	return provider.Owner{User: u.Username, Host: host, Instance: id}, nil
}

// machineID is systemd's id of this host. A box made from an image gets its
// own unless the image kept it. Without one, Trireme cannot tell a copy of
// its state folder, and skips that check.
func machineID() string {
	data, err := os.ReadFile("/etc/machine-id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// providerKinds opens each provider Trireme knows, by its name in
// [providers.<name>].
var providerKinds = map[string]func(config.Account, provider.Setup) (provider.Provider, error){
	"boat": boat.Open,
}

func configuredProviders(d deps, o provider.Owner, log io.Writer) ([]provider.Provider, error) {
	cfg, err := config.Default().Resolve("")
	if err != nil {
		return nil, err
	}
	setup := provider.Setup{Client: d.client, Owner: o, Log: log}
	accounts := cfg.Accounts()
	providers := make([]provider.Provider, 0, len(accounts))
	for _, name := range slices.Sorted(maps.Keys(accounts)) {
		open, ok := providerKinds[name]
		if !ok {
			return nil, fmt.Errorf("providers.%s: Trireme knows no provider %s; it knows %s", name, name, strings.Join(slices.Sorted(maps.Keys(providerKinds)), ", "))
		}
		p, err := open(accounts[name], setup)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		providers = append(providers, p)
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
