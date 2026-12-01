package product

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"personal-agent/server/internal/agent"
)

// Drop one real PostgreSQL COMMIT reply only after the backend sends ReadyForQuery.
// The production Runtime/Goal handler must discover the committed durable result.
func nextCommitProxy(t *testing.T) (*pgxpool.Pool, *atomic.Bool) {
	t.Helper()
	upstream, err := url.Parse(os.Getenv("TEST_DATABASE_URL"))
	check(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	var drop atomic.Bool
	var mu sync.Mutex
	connections := []net.Conn{}
	var wait sync.WaitGroup
	wait.Add(1)
	go func() {
		defer wait.Done()
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			server, err := net.DialTimeout("tcp", upstream.Host, 2*time.Second)
			if err != nil {
				client.Close()
				continue
			}
			mu.Lock()
			connections = append(connections, client, server)
			mu.Unlock()
			wait.Add(2)
			go func() { defer wait.Done(); defer client.Close(); defer server.Close(); _, _ = io.Copy(server, client) }()
			go func() {
				defer wait.Done()
				defer client.Close()
				defer server.Close()
				for {
					header := make([]byte, 5)
					if _, err := io.ReadFull(server, header); err != nil {
						return
					}
					size := int(binary.BigEndian.Uint32(header[1:])) - 4
					if size < 0 || size > 16*1024*1024 {
						return
					}
					body := make([]byte, size)
					if _, err := io.ReadFull(server, body); err != nil {
						return
					}
					if header[0] == 'C' && string(body) == "COMMIT\x00" && drop.Swap(false) {
						// Consume the success boundary without delivering it to pgx.
						for header[0] != 'Z' {
							if _, err := io.ReadFull(server, header); err != nil {
								return
							}
							size = int(binary.BigEndian.Uint32(header[1:])) - 4
							if size < 0 || size > 16*1024*1024 {
								return
							}
							if _, err := io.CopyN(io.Discard, server, int64(size)); err != nil {
								return
							}
						}
						return
					}
					if _, err := client.Write(append(header, body...)); err != nil {
						return
					}
				}
			}()
		}
	}()
	proxy := *upstream
	proxy.Host = listener.Addr().String()
	query := proxy.Query()
	query.Set("sslmode", "disable")
	proxy.RawQuery = query.Encode()
	pool, err := pgxpool.New(context.Background(), proxy.String())
	check(t, err)
	t.Cleanup(func() {
		pool.Close()
		listener.Close()
		mu.Lock()
		for _, connection := range connections {
			connection.Close()
		}
		mu.Unlock()
		wait.Wait()
	})
	return pool, &drop
}
func TestNextGoalUncertainCommitReusesPreparedReport(t *testing.T) {
	ctx, s, user, device := fixture(t)
	task := nextCompletedCalendar(t, s, user, device)
	_, err := s.pool.Exec(ctx, `UPDATE tasks SET review_ready_at=now()-interval '2 days' WHERE id=$1`, task.ID)
	check(t, err)
	goal := nextDueGoal(t, s, user)
	check(t, s.maintainGoals(ctx))
	lease, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if lease == nil {
		t.Fatal("missing bound goal")
	}
	pool, drop := nextCommitProxy(t)
	runtime := agent.New(pool, s.auth, s.key)
	restarted := New(pool, s.auth, runtime, s.key)
	drop.Store(true)
	_, err = restarted.GoalReview(ctx, *lease)
	if !errors.Is(err, agent.ErrSuspended) || drop.Load() {
		t.Fatalf("lost commit reply was not reconciled %v", err)
	}
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM prepared_outputs WHERE run_id=$1 AND state='pending'`, lease.RunID) != 1 || acceptanceCount(t, ctx, s, `SELECT count(*) FROM jobs WHERE run_id=$1 AND state='done' AND attempt=1`, lease.RunID) != 1 || acceptanceCount(t, ctx, s, `SELECT count(*) FROM jobs WHERE kind='publish' AND payload->>'run_id'=$1`, lease.RunID) != 1 {
		t.Fatal("uncertain commit regenerated computation or publication")
	}
	work(t, ctx, restarted, "control", restarted.Publish)
	goal, err = s.Goal(ctx, user, goal.ID)
	check(t, err)
	if goal.Windows[0].State != "reported" || goal.Reported != 1 {
		t.Fatal("original prepared report was not published")
	}
	check(t, s.maintainGoals(ctx))
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM messages WHERE source_run_id=$1`, lease.RunID) != 1 {
		t.Fatal("recovery repeated committed message")
	}
}
