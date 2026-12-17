package cli

import (
	"net/http"
	"time"

	"github.com/spf13/cobra"

	"github.com/zarpay/trireme/internal/config"
	"github.com/zarpay/trireme/internal/jobsystem/takt"
	"github.com/zarpay/trireme/internal/service"
)

var Version = "dev"

type deps struct {
	client *http.Client
	now    func() time.Time
	takt   takt.Runner
	dirs   config.Dirs
}

func New(client *http.Client, now func() time.Time, runTakt takt.Runner, dirs config.Dirs) *cobra.Command {
	d := deps{client: client, now: now, takt: runTakt, dirs: dirs}
	root := &cobra.Command{
		Use:           "trireme",
		Short:         "Keep a pool of cloud machines for a job system",
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       Version,
	}
	root.AddCommand(catalogCmd(d), serveCmd(d), statusCmd(d), machinesCmd(d), logsCmd(d), serviceCmd(service.Command(), d.dirs.Config))
	return root
}
