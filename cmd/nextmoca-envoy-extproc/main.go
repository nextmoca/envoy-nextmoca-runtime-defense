// Command nextmoca-envoy-extproc runs the Next Moca Runtime Defense Envoy
// External Processing server, configured from NEXTMOCA_* environment variables.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/nextmoca/envoy-nextmoca-runtime-defense/server"
)

func main() {
	if err := run(); err != nil {
		slog.Error("nextmoca envoy extproc stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := server.LoadConfig(os.Getenv)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return server.Run(ctx, cfg)
}
