package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"personal-agent/server/internal/app"
	"personal-agent/server/internal/config"
	"personal-agent/server/internal/store"
	"syscall"
	"time"
)

func main() {
	if err := run(); err != nil {
		slog.Error("command failed", "error", err)
		os.Exit(1)
	}
}
func run() error {
	if len(os.Args) != 2 {
		return fmt.Errorf("usage: personal-agent serve|migrate")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	pool, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	switch os.Args[1] {
	case "serve":
		return app.Serve(ctx, cfg.HTTPAddr, pool)
	case "migrate":
		timeout, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		return store.Migrate(timeout, pool)
	default:
		return fmt.Errorf("unknown command")
	}
}
