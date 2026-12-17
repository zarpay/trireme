package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/zarpay/trireme/internal/config"
	"github.com/zarpay/trireme/internal/service"
)

func serviceCmd(run service.Systemctl) *cobra.Command {
	var name string
	cmd := &cobra.Command{
		Use:   "service",
		Short: "Run trireme serve as a systemd user service",
	}
	cmd.PersistentFlags().StringVar(&name, "name", "trireme", "Name of the systemd unit")
	unitDir := func() (string, error) {
		home, err := config.Home()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, "systemd", "user"), nil
	}

	install := &cobra.Command{
		Use:   "install [-- serve flags]",
		Short: "Install the service, enable it and start it",
		Long: "Install writes a systemd user unit that runs trireme serve with the flags after --, " +
			"enables it and starts it. Installing again rewrites the unit and restarts it.",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			if exe, err = filepath.EvalSymlinks(exe); err != nil {
				return err
			}
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			path, missing := service.SearchPath(exec.LookPath, home)
			if len(missing) > 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "Note: %s is not on your PATH, so the service cannot run it.\n", strings.Join(missing, ", "))
			}
			env := []string{"PATH=" + path}
			for _, k := range []string{"MISE_DATA_DIR", "MISE_CONFIG_DIR"} {
				if v := os.Getenv(k); v != "" {
					env = append(env, k+"="+v)
				}
			}
			u := service.Unit{Name: name, Exec: service.Exec(exe, home), Args: args, Env: env}
			dir, err := unitDir()
			if err != nil {
				return err
			}
			unitPath, err := service.Install(cmd.Context(), run, dir, u)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Installed %s and started it.\nIts log: journalctl --user -u %s -f\n", unitPath, name)
			if _, err := os.Stat(filepath.Join("/var/lib/systemd/linger", os.Getenv("USER"))); err != nil {
				fmt.Fprintln(cmd.ErrOrStderr(), "Note: systemd stops it when you log out. To keep it running, run: loginctl enable-linger")
			}
			return nil
		},
	}

	uninstall := &cobra.Command{
		Use:   "uninstall",
		Short: "Stop the service, disable it and remove it",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := unitDir()
			if err != nil {
				return err
			}
			if err := service.Uninstall(cmd.Context(), run, dir, name); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Stopped %s and removed it.\n", name)
			return nil
		},
	}

	cmd.AddCommand(install, uninstall)
	return cmd
}
