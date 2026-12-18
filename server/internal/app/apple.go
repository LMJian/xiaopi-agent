package app

import (
	"context"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/fault"
	"personal-agent/server/internal/jobs"
)

type challengeLimiter struct {
	mu     sync.Mutex
	window time.Time
	total  int
	ips    map[string]int
}

func (l *challengeLimiter) allow(ip string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now = now.Truncate(time.Minute)
	if now.After(l.window) {
		l.window, l.total = now, 0
		// At most 120 addresses are admitted per minute.
		l.ips = make(map[string]int)
	}
	if l.total >= 120 || l.ips[ip] >= 10 {
		return false
	}
	l.ips[ip]++
	l.total++
	return true
}

func appleClientIP(c *app.RequestContext) string {
	ip, _, err := net.SplitHostPort(c.RemoteAddr().String())
	if err != nil {
		return c.RemoteAddr().String()
	}
	// Only the local reverse proxy can supply a forwarded client address.
	if parsed := net.ParseIP(ip); parsed != nil && parsed.IsLoopback() {
		forwarded := strings.TrimSpace(strings.Split(string(c.Request.Header.Peek("X-Forwarded-For")), ",")[0])
		if parsed := net.ParseIP(forwarded); parsed != nil {
			return parsed.String()
		}
	}
	return ip
}

func appleRoutes(h *server.Hertz, identity *auth.Service, apple *auth.AppleService, workers *jobs.Workers) {
	var limiter challengeLimiter
	user := func(ctx context.Context, c *app.RequestContext) (auth.Principal, error) {
		header := string(c.Request.Header.Peek("Authorization"))
		if !strings.HasPrefix(header, "Bearer ") {
			return auth.Principal{}, fault.Unauthorized
		}
		p, err := identity.Authenticate(ctx, strings.TrimPrefix(header, "Bearer "))
		if err == nil && p.DeviceID != "" {
			err = fault.Unauthorized
		}
		return p, err
	}
	h.POST("/v1/auth/apple/challenges", func(ctx context.Context, c *app.RequestContext) {
		ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		if !limiter.allow(appleClientIP(c), time.Now()) {
			respond(c, 429, nil, fault.Limited)
			return
		}
		if len(c.Request.Body()) != 0 {
			respond(c, 201, nil, fault.New(400, "invalid_apple_request"))
			return
		}
		challenge, err := apple.Challenge()
		respond(c, 201, challenge, err)
	})
	h.POST("/v1/auth/apple/sessions", func(ctx context.Context, c *app.RequestContext) {
		ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		var in auth.AppleLogin
		err := bindApple(c, &in)
		var session map[string]any
		if err == nil {
			session, err = apple.Login(ctx, in)
		}
		respond(c, 201, session, err)
	})
	h.GET("/v1/account", func(ctx context.Context, c *app.RequestContext) {
		ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		principal, err := user(ctx, c)
		var result map[string]any
		if err == nil {
			result, err = apple.Account(ctx, principal)
		}
		respond(c, 200, result, err)
	})
	h.POST("/v1/auth/apple/notifications", func(ctx context.Context, c *app.RequestContext) {
		ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		var in struct {
			Payload string `json:"payload"`
		}
		err := bindApple(c, &in)
		var userID string
		if err == nil {
			userID, err = apple.HandleNotification(ctx, in.Payload)
		}
		if err == nil && userID != "" {
			workers.CancelUser(userID)
		}
		respond(c, 204, nil, err)
	})
}

func bindApple(c *app.RequestContext, input any) error {
	err := bind(c, input)
	if err == fault.Invalid {
		return fault.New(400, "invalid_apple_request")
	}
	return err
}
