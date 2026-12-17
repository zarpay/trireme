package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/zarpay/trireme/internal/cli"
	"github.com/zarpay/trireme/internal/config"
	"github.com/zarpay/trireme/internal/jobsystem/takt"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		stop()
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	dirs, err := config.XDG()
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 30 * time.Second}
	return cli.New(client, time.Now, takt.Command(), dirs).ExecuteContext(ctx)
}
