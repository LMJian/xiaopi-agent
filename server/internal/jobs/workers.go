package jobs

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

var ErrSuspended = errors.New("run suspended")
var ErrStale = errors.New("stale execution lease")

type Lease struct {
	JobID, UserID, RunID, Token, Kind, Profile string
	Attempt                                    int
	Payload                                    []byte
	Deadline                                   time.Time
}
type Backend interface {
	Claim(context.Context, string) (*Lease, error)
	Renew(context.Context, Lease) error
	Finish(context.Context, Lease, []byte, error) error
	Retry(context.Context, Lease, time.Duration) error
	Recover(context.Context) error
	Sweep(context.Context) error
}
type Handler func(context.Context, Lease) ([]byte, error)
type running struct {
	user, token string
	cancel      context.CancelFunc
}
type Workers struct {
	Backend         Backend
	Handlers        map[string]Handler
	Poll, Heartbeat time.Duration
	mu              sync.Mutex
	active          map[string]running
}

func (w *Workers) Cancel(runID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if v, ok := w.active[runID]; ok {
		v.cancel()
	}
}
func (w *Workers) CancelUser(user string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, v := range w.active {
		if v.user == user {
			v.cancel()
		}
	}
}
func (w *Workers) Start(ctx context.Context) func() {
	if w.Poll <= 0 {
		w.Poll = 200 * time.Millisecond
	}
	if w.Heartbeat <= 0 {
		w.Heartbeat = 2 * time.Second
	}
	w.active = map[string]running{}
	var wg sync.WaitGroup
	queues := []string{"agent-interactive", "agent-shared", "control"}
	for _, queue := range queues {
		wg.Add(1)
		go func(q string) {
			defer wg.Done()
			ticker := time.NewTicker(w.Poll)
			defer ticker.Stop()
			for {
				if ctx.Err() != nil {
					return
				}
				l, e := w.Backend.Claim(ctx, q)
				if e == nil && l != nil {
					w.execute(ctx, *l)
					continue
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}(queue)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(w.Poll)
		defer ticker.Stop()
		for {
			if ctx.Err() != nil {
				return
			}
			if e := w.Backend.Sweep(ctx); e != nil && ctx.Err() == nil {
				slog.Warn("runtime sweep unavailable")
			}
			if e := w.Backend.Recover(ctx); e != nil && ctx.Err() == nil {
				slog.Warn("runtime recovery unavailable")
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return wg.Wait
}
func (w *Workers) execute(parent context.Context, l Lease) {
	parent = WithObservation(parent, l)
	Observe(parent, "job_claimed", "kind", l.Kind, "attempt", l.Attempt)
	started := time.Now()
	ctx, cancel := context.WithDeadline(parent, l.Deadline)
	defer cancel()
	if l.RunID != "" {
		w.mu.Lock()
		w.active[l.RunID] = running{l.UserID, l.Token, cancel}
		w.mu.Unlock()
		defer func() {
			w.mu.Lock()
			if v, ok := w.active[l.RunID]; ok && v.token == l.Token {
				delete(w.active, l.RunID)
			}
			w.mu.Unlock()
		}()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(w.Heartbeat)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if e := w.Backend.Renew(ctx, l); e != nil {
					cancel()
					return
				}
			}
		}
	}()
	key := l.Kind
	if l.Kind == "run" {
		key += "/" + l.Profile
	}
	handler := w.Handlers[key]
	var result []byte
	var e error
	if handler == nil {
		e = errors.New("unsupported profile")
	} else {
		result, e = handler(ctx, l)
	}
	outcome := "succeeded"
	if errors.Is(e, ErrSuspended) {
		outcome = "suspended"
	} else if errors.Is(e, ErrStale) {
		outcome = "stale"
	} else if e != nil {
		outcome = "failed"
	}
	Observe(ctx, "job_execution_finished", "kind", l.Kind, "elapsed_ms", time.Since(started).Milliseconds(), "result", outcome)
	cancel()
	<-done
	if errors.Is(e, ErrSuspended) || errors.Is(e, ErrStale) {
		return
	}
	finishCtx, stop := context.WithTimeout(context.Background(), 2*time.Second)
	defer stop()
	if parent.Err() != nil || ((l.Kind == "account_erase" || l.Kind == "publish" || l.Kind == "notify" || l.Kind == "dispatch") && e != nil) {
		_ = w.Backend.Retry(finishCtx, l, time.Second)
		return
	}
	_ = w.Backend.Finish(finishCtx, l, result, e)
}
