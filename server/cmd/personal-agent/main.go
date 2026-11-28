package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"personal-agent/server/internal/app"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/config"
	"personal-agent/server/internal/store"
	"strings"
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
	if !(len(os.Args) == 2 && (os.Args[1] == "serve" || os.Args[1] == "migrate")) && !(len(os.Args) == 3 && os.Args[1] == "create-user") {
		return fmt.Errorf("usage: personal-agent serve|migrate|create-user EMAIL")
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
	case "create-user":
		body, err := io.ReadAll(io.LimitReader(os.Stdin, 130))
		if err != nil {
			return err
		}
		id, err := auth.New(pool).CreateUser(ctx, os.Args[2], strings.TrimSuffix(string(body), "\n"))
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(map[string]string{"user_id": id})
	case "serve":
		return app.Serve(ctx, cfg.HTTPAddr, pool, cfg.DataKey)
	case "migrate":
		timeout, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		return store.Migrate(timeout, pool)
	default:
		return fmt.Errorf("unknown command")
	}
}
