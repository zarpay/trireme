package cli

import (
	"net/http"
	"time"

	"github.com/spf13/cobra"

	"github.com/zarpay/trireme/internal/jobsystem/takt"
	"github.com/zarpay/trireme/internal/service"
)

// Version is set at build time by the release.
var Version = "dev"

type deps struct {
	client *http.Client
	now    func() time.Time
	takt   takt.Runner
}

func New(client *http.Client, now func() time.Time, runTakt takt.Runner) *cobra.Command {
	d := deps{client: client, now: now, takt: runTakt}
	root := &cobra.Command{
		Use:           "trireme",
		Short:         "Keep a pool of cloud machines for a job system",
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       Version,
	}
	root.AddCommand(catalogCmd(d), serveCmd(d), statusCmd(), machinesCmd(d), logsCmd(), serviceCmd(service.Command()))
	return root
}
