package jobs

import (
	"context"
	"log/slog"
)

type observationKey struct{}
type requestKey struct{}

// WithObservation carries identifiers only for the lifetime of one execution.
func WithObservation(ctx context.Context, lease Lease) context.Context {
	return context.WithValue(ctx, observationKey{}, lease)
}

func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestKey{}, id)
}

// Observe accepts metadata, never request bodies, credentials or tool arguments.
func Observe(ctx context.Context, event string, fields ...any) {
	values := make([]any, 0, len(fields)+10)
	if lease, ok := ctx.Value(observationKey{}).(Lease); ok {
		if lease.RunID != "" {
			values = append(values, "run_id", lease.RunID)
		}
		if lease.JobID != "" {
			values = append(values, "job_id", lease.JobID)
		}
		if lease.Profile != "" {
			values = append(values, "profile", lease.Profile)
		}
	}
	if id, ok := ctx.Value(requestKey{}).(string); ok && id != "" {
		values = append(values, "request_id", id)
	}
	slog.InfoContext(ctx, event, append(values, fields...)...)
}
