package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/network/standard"
	"github.com/jackc/pgx/v5/pgxpool"
	"log/slog"
	"personal-agent/server/internal/store"
	"time"
)

func Serve(ctx context.Context, addr string, pool *pgxpool.Pool) error {
	h := server.New(server.WithHostPorts(addr), server.WithTransport(standard.NewTransporter), server.WithReadTimeout(5*time.Second), server.WithWriteTimeout(5*time.Second))
	h.Use(func(ctx context.Context, c *app.RequestContext) {
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			c.AbortWithStatusJSON(503, map[string]any{"code": "entropy_unavailable", "message": "request unavailable", "request_id": "unavailable", "retryable": true})
			return
		}
		id := hex.EncodeToString(b)
		c.Set("request_id", id)
		c.Response.Header.Set("X-Request-ID", id)
		c.Next(ctx)
	})
	h.GET("/healthz", func(_ context.Context, c *app.RequestContext) { c.JSON(200, map[string]any{"status": "ok"}) })
	h.GET("/readyz", func(ctx context.Context, c *app.RequestContext) {
		check, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if err := store.Ready(check, pool); err != nil {
			c.JSON(503, map[string]any{"code": "dependency_unavailable", "message": "database or schema not ready", "request_id": c.GetString("request_id"), "retryable": true})
			return
		}
		c.JSON(200, map[string]any{"status": "ready", "schema_version": 1})
	})
	done := make(chan error, 1)
	go func() { done <- h.Run() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := h.Shutdown(shutdown)
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
		slog.Info("service stopped")
		return nil
	}
}
