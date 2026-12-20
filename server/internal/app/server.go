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
	"personal-agent/server/internal/agent"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/jobs"
	"personal-agent/server/internal/product"
	"personal-agent/server/internal/store"
	"time"
)

func Serve(ctx context.Context, addr string, pool *pgxpool.Pool, key []byte, appleProvider auth.AppleProvider) error {
	h := server.New(server.WithHostPorts(addr), server.WithMaxRequestBodySize(64*1024), server.WithTransport(standard.NewTransporter), server.WithReadTimeout(5*time.Second), server.WithWriteTimeout(5*time.Second))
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
	a := auth.New(pool)
	apple, err := auth.NewAppleService(a, key, appleProvider)
	if err != nil {
		return err
	}
	rt := agent.New(pool, a, key)
	business := product.New(pool, a, rt, key)
	workers := &jobs.Workers{Backend: rt, Handlers: map[string]jobs.Handler{
		"run/main":             business.Main,
		"run/digest-v1":        business.Digest,
		"run/event-v1":         business.EventRun,
		"run/proactive-v1":     business.Proactive,
		"run/weekly-review-v1": business.GoalReview,
		"dispatch":             business.Dispatch,
		"publish":              business.Publish,
		"notify":               business.Notify,
		"account_erase": func(ctx context.Context, l jobs.Lease) ([]byte, error) {
			if err := apple.RevokeForErasure(ctx, l.UserID); err != nil {
				return nil, err
			}
			if err := business.Erase(ctx, l.UserID); err != nil {
				return nil, err
			}
			return nil, a.Erase(ctx, l.UserID)
		},
	}}
	workerCtx, stopWorkers := context.WithCancel(ctx)
	waitWorkers := workers.Start(workerCtx)
	waitMaintenance := business.StartMaintenance(workerCtx)
	defer func() { stopWorkers(); waitWorkers(); waitMaintenance() }()
	identityRoutes(h, a, rt, workers, business.CancelRun)
	appleRoutes(h, a, apple, workers)
	productRoutes(h, a, business)
	h.GET("/healthz", func(_ context.Context, c *app.RequestContext) { c.JSON(200, map[string]any{"status": "ok"}) })
	h.GET("/readyz", func(ctx context.Context, c *app.RequestContext) {
		check, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if err := store.Ready(check, pool); err != nil {
			c.JSON(503, map[string]any{"code": "dependency_unavailable", "message": "database or schema not ready", "request_id": c.GetString("request_id"), "retryable": true})
			return
		}
		c.JSON(200, map[string]any{"status": "ready", "schema_version": store.SchemaVersion})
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
