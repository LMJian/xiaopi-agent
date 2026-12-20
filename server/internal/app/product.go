package app

import (
	"context"
	"strconv"
	"strings"

	hertz "github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/fault"
	"personal-agent/server/internal/jobs"
	"personal-agent/server/internal/product"
)

func actor(ctx context.Context, c *hertz.RequestContext, a *auth.Service, device bool) (auth.Principal, error) {
	header := string(c.Request.Header.Peek("Authorization"))
	if !strings.HasPrefix(header, "Bearer ") {
		return auth.Principal{}, fault.Unauthorized
	}
	p, err := a.Authenticate(ctx, strings.TrimPrefix(header, "Bearer "))
	if err != nil {
		return p, err
	}
	if device {
		if p.DeviceID == "" {
			return p, fault.Unauthorized
		}
		if p.DeviceID != c.Param("id") {
			return p, fault.NotFound
		}
	} else if p.DeviceID != "" {
		return p, fault.Unauthorized
	}
	return p, nil
}
func read[T any](a *auth.Service, device bool, code int, handler func(context.Context, *hertz.RequestContext, auth.Principal) (T, error)) hertz.HandlerFunc {
	return func(ctx context.Context, c *hertz.RequestContext) {
		p, err := actor(ctx, c, a, device)
		if err != nil {
			respond(c, code, nil, err)
			return
		}
		value, err := handler(ctx, c, p)
		respond(c, code, value, err)
	}
}
func write[T any, U any](a *auth.Service, device bool, code int, handler func(context.Context, *hertz.RequestContext, auth.Principal, T) (U, error)) hertz.HandlerFunc {
	return read(a, device, code, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal) (U, error) {
		var in T
		var empty U
		if err := bind(c, &in); err != nil {
			return empty, err
		}
		return handler(ctx, c, p, in)
	})
}

func productRoutes(h *server.Hertz, a *auth.Service, s *product.Service) {
	h.POST("/v1/goals", write(a, false, 201, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal, in product.CreateGoal) (product.Goal, error) {
		return s.CreateGoal(ctx, p, in)
	}))
	h.GET("/v1/goals", read(a, false, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal) (product.Object, error) {
		return s.Goals(ctx, p, c.Query("cursor"))
	}))
	h.GET("/v1/goals/:id", read(a, false, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal) (product.Goal, error) {
		return s.Goal(ctx, p, c.Param("id"))
	}))
	h.PATCH("/v1/goals/:id", write(a, false, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal, in product.UpdateGoal) (product.Goal, error) {
		return s.UpdateGoal(ctx, p, c.Param("id"), in)
	}))
	h.GET("/v1/suggestions", read(a, false, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal) (product.Object, error) {
		return s.Suggestions(ctx, p, c.Query("cursor"))
	}))
	h.POST("/v1/conversation-digests", write(a, false, 202, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal, in product.CreateDigest) (product.Object, error) {
		return s.CreateDigest(jobs.WithRequestID(ctx, c.GetString("request_id")), p, in)
	}))
	h.POST("/v1/conversations", write(a, false, 201, func(ctx context.Context, _ *hertz.RequestContext, p auth.Principal, in struct {
		ID string `json:"client_conversation_id"`
	}) (product.Conversation, error) {
		return s.CreateConversation(ctx, p, in.ID)
	}))
	h.GET("/v1/conversations", read(a, false, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal) (product.Object, error) {
		return s.Conversations(ctx, p, c.Query("cursor"))
	}))
	h.POST("/v1/conversations/:id/messages", write(a, false, 202, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal, in product.PostMessage) (product.Accepted, error) {
		return s.Post(jobs.WithRequestID(ctx, c.GetString("request_id")), p, c.Param("id"), in)
	}))
	h.POST("/v1/conversations/:id/runs/:run_id/retry", write(a, false, 202, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal, _ struct{}) (product.RetryReplyResult, error) {
		return s.RetryReply(jobs.WithRequestID(ctx, c.GetString("request_id")), p, c.Param("id"), c.Param("run_id"))
	}))
	h.GET("/v1/conversations/:id", read(a, false, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal) (product.Object, error) {
		return s.Snapshot(ctx, p, c.Param("id"), c.Query("cursor"), c.Query("after"))
	}))
	h.GET("/v1/conversations/:id/messages/:message_id", read(a, false, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal) (product.Message, error) {
		return s.Message(ctx, p, c.Param("id"), c.Param("message_id"))
	}))
	h.DELETE("/v1/conversations/:id/history", write(a, false, 202, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal, in product.DeleteHistory) (product.Object, error) {
		return s.ClearHistory(ctx, p, c.Param("id"), in)
	}))
	h.GET("/v1/conversations/:id/events", func(ctx context.Context, c *hertz.RequestContext) {
		p, err := actor(ctx, c, a, false)
		if err != nil {
			respond(c, 200, nil, err)
			return
		}
		cursor := c.Query("after")
		if cursor == "" {
			cursor = string(c.Request.Header.Peek("Last-Event-ID"))
		}
		var seq int64
		if cursor != "" {
			seq, err = strconv.ParseInt(cursor, 10, 64)
			if err != nil || seq < 0 {
				respond(c, 200, nil, fault.Invalid)
				return
			}
		}
		events, err := s.Events(ctx, p, c.Param("id"), seq)
		if err != nil {
			respond(c, 200, nil, err)
			return
		}
		c.Response.Header.Set("Cache-Control", "no-store")
		c.Data(200, "text/event-stream; charset=utf-8", product.SSE(events))
	})
	h.GET("/v1/activities", read(a, false, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal) (product.Object, error) {
		return s.Activities(ctx, p, c.Query("cursor"))
	}))
	h.GET("/v1/tasks", read(a, false, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal) (product.Object, error) {
		return s.Tasks(ctx, p, c.Query("cursor"), c.Query("status"))
	}))
	h.GET("/v1/tasks/:id", read(a, false, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal) (product.Task, error) {
		return s.Task(ctx, p, c.Param("id"))
	}))
	h.GET("/v1/tasks/:id/timeline", read(a, false, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal) (product.Object, error) {
		return s.TaskTimeline(ctx, p, c.Param("id"), c.Query("after_seq"), c.Query("limit"))
	}))
	h.PATCH("/v1/tasks/:id", write(a, false, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal, in product.UpdateTask) (product.Object, error) {
		return s.TaskIntent(ctx, p, c.Param("id"), in)
	}))

	h.GET("/v1/approvals", read(a, false, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal) (product.Object, error) {
		return s.Approvals(ctx, p, c.Query("state"), c.Query("cursor"))
	}))
	h.POST("/v1/approvals/:id/decision", write(a, false, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal, in product.Decision) (product.Object, error) {
		return s.Decide(ctx, p, c.Param("id"), in)
	}))
	h.GET("/v1/operations/:id", read(a, false, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal) (product.Operation, error) {
		return s.Operation(ctx, p, c.Param("id"))
	}))
	h.GET("/v1/devices/:id/commands", read(a, true, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal) (product.Object, error) {
		return s.Commands(ctx, p)
	}))
	h.POST("/v1/devices/:id/commands/:command_id/start", write(a, true, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal, in product.CommandStart) (product.Object, error) {
		return s.StartCommand(ctx, p, c.Param("command_id"), in)
	}))
	h.POST("/v1/devices/:id/commands/:command_id/result", write(a, true, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal, in product.CommandResult) (product.Operation, error) {
		return s.Result(ctx, p, c.Param("command_id"), in)
	}))

	h.POST("/v1/memories/export", func(ctx context.Context, c *hertz.RequestContext) {
		c.Response.Header.Set("Cache-Control", "no-store")
		p, err := actor(ctx, c, a, false)
		var in product.ExportMemories
		if err == nil {
			err = bind(c, &in)
		}
		var data []byte
		if err == nil {
			data, err = s.ExportMemories(ctx, p, in)
		}
		if err != nil {
			respond(c, 200, nil, err)
			return
		}
		c.Response.Header.Set("Content-Disposition", `attachment; filename="xiaopi-memories.md"`)
		c.Data(200, "text/markdown; charset=utf-8", data)
	})
	h.GET("/v1/memories/:id/sources", read(a, false, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal) (product.Object, error) {
		return s.MemorySources(ctx, p, c.Param("id"))
	}))
	h.GET("/v1/memories", read(a, false, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal) (product.Object, error) {
		return s.Memories(ctx, p, c.Query("cursor"))
	}))
	h.PATCH("/v1/memories/:id", write(a, false, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal, in product.UpdateMemory) (any, error) {
		return s.MutateMemory(ctx, p, c.Param("id"), in, false)
	}))
	h.DELETE("/v1/memories/:id", write(a, false, 202, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal, in product.UpdateMemory) (any, error) {
		return s.MutateMemory(ctx, p, c.Param("id"), in, true)
	}))

	h.POST("/v1/tasks", write(a, false, 201, func(ctx context.Context, _ *hertz.RequestContext, p auth.Principal, in product.CreateTask) (product.Object, error) {
		return s.CreateTask(ctx, p, in)
	}))
	h.GET("/v1/devices/:id/listeners", read(a, true, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal) (product.Object, error) {
		var version int64
		if raw := c.Query("since_revision"); raw != "" {
			parsed, err := strconv.ParseInt(raw, 10, 64)
			if err != nil {
				return nil, fault.Invalid
			}
			version = parsed
		}
		return s.Listeners(ctx, p, version)
	}))
	h.POST("/v1/devices/:id/listeners/receipts", write(a, true, 200, func(ctx context.Context, _ *hertz.RequestContext, p auth.Principal, in product.ListenerReceipt) (product.Object, error) {
		return s.Receipt(ctx, p, in)
	}))
	h.POST("/v1/devices/:id/events", write(a, true, 202, func(ctx context.Context, _ *hertz.RequestContext, p auth.Principal, in []product.DeviceEvent) ([]product.Object, error) {
		return s.Ingest(ctx, p, in)
	}))
	h.PATCH("/v1/devices/:id/notification-token", write(a, true, 200, func(ctx context.Context, _ *hertz.RequestContext, p auth.Principal, in product.NotificationToken) (product.Object, error) {
		return s.SaveNotificationToken(ctx, p, in)
	}))
	h.POST("/v1/devices/:id/message-receipts", write(a, true, 200, func(ctx context.Context, _ *hertz.RequestContext, p auth.Principal, in []product.MessageReceipt) ([]product.Object, error) {
		return s.MessageReceipts(ctx, p, in)
	}))

	h.POST("/v1/operations/:id/resolution", write(a, false, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal, in product.Resolution) (product.Operation, error) {
		return s.Resolve(ctx, p, c.Param("id"), in)
	}))
	h.GET("/v1/conversations/:id/messages/:message_id/memory-references", read(a, false, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal) (product.MemoryReferences, error) {
		c.Response.Header.Set("Cache-Control", "no-store")
		return s.MessageMemoryReferences(ctx, p, c.Param("id"), c.Param("message_id"))
	}))
	h.GET("/v1/proactive-topics/task-review/preview", read(a, false, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal) (product.TopicPreview, error) {
		c.Response.Header.Set("Cache-Control", "no-store")
		return s.PreviewTopic(ctx, p)
	}))
	h.GET("/v1/proactive-topics", read(a, false, 200, func(ctx context.Context, _ *hertz.RequestContext, p auth.Principal) (product.Object, error) {
		return s.Topics(ctx, p)
	}))
	h.PATCH("/v1/proactive-topics/:topic_key", write(a, false, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal, in product.TopicSettings) (product.Topic, error) {
		return s.SetTopic(ctx, p, c.Param("topic_key"), in)
	}))
	h.POST("/v1/proactive-topics/:topic_key/feedback", write(a, false, 200, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal, in product.Feedback) (product.Object, error) {
		return s.TopicFeedback(ctx, p, c.Param("topic_key"), in)
	}))
	h.GET("/v1/grants", read(a, false, 200, func(ctx context.Context, _ *hertz.RequestContext, p auth.Principal) (product.Object, error) {
		return s.Grants(ctx, p)
	}))
	h.DELETE("/v1/grants/:id", write(a, false, 202, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal, in product.Decision) (product.Object, error) {
		return s.RevokeGrant(ctx, p, c.Param("id"), in)
	}))

	h.POST("/v1/tasks/:id/occurrences/:occurrence_id/retry", write(a, false, 202, func(ctx context.Context, c *hertz.RequestContext, p auth.Principal, in product.RetryTask) (product.Object, error) {
		return s.RetryTask(ctx, p, c.Param("id"), c.Param("occurrence_id"), in)
	}))

}
