package cli

import (
	"net/http"
	"time"

	"github.com/spf13/cobra"
)

type deps struct {
	client *http.Client
	now    func() time.Time
}

func New(client *http.Client, now func() time.Time) *cobra.Command {
	d := deps{client: client, now: now}
	root := &cobra.Command{
		Use:           "trireme",
		Short:         "Keep a pool of cloud machines for a job system",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(catalogCmd(d))
	return root
}
