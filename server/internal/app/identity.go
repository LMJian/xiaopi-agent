package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/google/uuid"
	"io"
	"personal-agent/server/internal/agent"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/fault"
	"personal-agent/server/internal/jobs"
	"strings"
)

func bind(c *app.RequestContext, v any) error {
	body := c.Request.Body()
	if len(body) > 64*1024 {
		return fault.New(413, "request_too_large")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if decoder.Decode(v) != nil {
		return fault.Invalid
	}
	var extra any
	if e := decoder.Decode(&extra); !errors.Is(e, io.EOF) {
		return fault.Invalid
	}
	return nil
}
func respond(c *app.RequestContext, status int, v any, e error) {
	if e != nil {
		status, code, message := fault.Public(e)
		c.JSON(status, map[string]any{"code": code, "message": message, "request_id": c.GetString("request_id"), "retryable": status == 503})
		return
	}
	if status == 204 {
		c.Status(204)
		return
	}
	c.JSON(status, v)
}
func identityRoutes(h *server.Hertz, a *auth.Service, rt *agent.Runtime, workers *jobs.Workers, cancelRun func(context.Context, auth.Principal, string, int64) error) {
	principal := func(ctx context.Context, c *app.RequestContext, userOnly bool) (auth.Principal, error) {
		header := string(c.Request.Header.Peek("Authorization"))
		if !strings.HasPrefix(header, "Bearer ") {
			return auth.Principal{}, fault.Unauthorized
		}
		p, e := a.Authenticate(ctx, strings.TrimPrefix(header, "Bearer "))
		if e == nil && userOnly && p.DeviceID != "" {
			e = fault.Unauthorized
		}
		return p, e
	}
	pathID := func(c *app.RequestContext) (string, error) {
		id := c.Param("id")
		if _, e := uuid.Parse(id); e != nil {
			return "", fault.NotFound
		}
		return id, nil
	}
	h.POST("/v1/auth/sessions", func(ctx context.Context, c *app.RequestContext) {
		var in struct {
			Email    string `json:"email"`
			Password string `json:"password"`
		}
		e := bind(c, &in)
		var out map[string]any
		if e == nil {
			out, e = a.Login(ctx, in.Email, in.Password)
		}
		respond(c, 201, out, e)
	})
	h.DELETE("/v1/auth/sessions/current", func(ctx context.Context, c *app.RequestContext) {
		p, e := principal(ctx, c, true)
		if e == nil {
			e = a.Logout(ctx, p)
		}
		respond(c, 204, nil, e)
	})
	h.DELETE("/v1/account", func(ctx context.Context, c *app.RequestContext) {
		p, e := principal(ctx, c, true)
		if e == nil {
			e = a.DeleteAccount(ctx, p)
		}
		if e == nil {
			workers.CancelUser(p.UserID)
		}
		respond(c, 202, map[string]any{"status": "erasure_queued"}, e)
	})
	h.POST("/v1/devices/challenges", func(ctx context.Context, c *app.RequestContext) {
		p, e := principal(ctx, c, true)
		var in struct {
			Installation string `json:"installation_id"`
			PublicKey    string `json:"public_key"`
		}
		var out auth.Challenge
		if e == nil {
			e = bind(c, &in)
		}
		if e == nil {
			out, e = a.Challenge(ctx, p, in.Installation, in.PublicKey, "")
		}
		respond(c, 201, out.Response(), e)
	})
	h.POST("/v1/devices", func(ctx context.Context, c *app.RequestContext) {
		p, e := principal(ctx, c, true)
		var in struct {
			Challenge string `json:"challenge_id"`
			Signature string `json:"signature"`
		}
		var out map[string]any
		if e == nil {
			e = bind(c, &in)
		}
		if e == nil {
			out, e = a.Register(ctx, p, in.Challenge, in.Signature, "")
		}
		respond(c, 201, out, e)
	})
	h.POST("/v1/devices/:id/token-challenges", func(ctx context.Context, c *app.RequestContext) {
		id, e := pathID(c)
		var out auth.Challenge
		if e == nil {
			out, e = a.Challenge(ctx, auth.Principal{}, "", "", id)
		}
		respond(c, 201, out.Response(), e)
	})
	h.POST("/v1/devices/:id/tokens", func(ctx context.Context, c *app.RequestContext) {
		id, e := pathID(c)
		var in struct {
			Challenge string `json:"challenge_id"`
			Signature string `json:"signature"`
		}
		var out map[string]any
		if e == nil {
			e = bind(c, &in)
		}
		if e == nil {
			out, e = a.Register(ctx, auth.Principal{}, in.Challenge, in.Signature, id)
		}
		respond(c, 201, out, e)
	})
	h.GET("/v1/devices/:id", func(ctx context.Context, c *app.RequestContext) {
		p, e := principal(ctx, c, false)
		id, ie := pathID(c)
		if e == nil {
			e = ie
		}
		var out map[string]any
		if e == nil {
			out, e = a.Device(ctx, p, id)
		}
		respond(c, 200, out, e)
	})
	h.DELETE("/v1/devices/:id", func(ctx context.Context, c *app.RequestContext) {
		p, e := principal(ctx, c, true)
		id, ie := pathID(c)
		if e == nil {
			e = ie
		}
		if e == nil {
			e = a.RevokeDevice(ctx, p, id)
		}
		respond(c, 204, nil, e)
	})
	h.GET("/v1/runs/:id", func(ctx context.Context, c *app.RequestContext) {
		p, e := principal(ctx, c, true)
		id, ie := pathID(c)
		if e == nil {
			e = ie
		}
		var out agent.Run
		if e == nil {
			out, e = rt.Get(ctx, p, id)
		}
		respond(c, 200, out, e)
	})
	h.POST("/v1/runs/:id/cancel", func(ctx context.Context, c *app.RequestContext) {
		p, e := principal(ctx, c, true)
		id, ie := pathID(c)
		if e == nil {
			e = ie
		}
		var in struct {
			Version int64 `json:"expected_version"`
		}
		if e == nil {
			e = bind(c, &in)
		}
		if e == nil {
			e = cancelRun(ctx, p, id, in.Version)
		}
		if e == nil {
			workers.Cancel(id)
		}
		respond(c, 200, map[string]any{"state": "canceled"}, e)
	})
}
