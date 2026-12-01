package product

import (
	"testing"
	"time"

	"personal-agent/server/internal/agent"
)

func TestNextCapacityClassificationAndRetryIdentity(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	// More than one candidate page of background work must not hide an interactive Run.
	background := make([]string, 40)
	for i := range background {
		run, err := s.runtime.Create(ctx, user, agent.Spec{Aggregate: "backlog:" + id(), Profile: proactiveProfile, Deadline: time.Now().Add(5 * time.Minute), MaxSteps: 1, MaxCost: 1000})
		check(t, err)
		background[i] = run
	}
	foreground, err := s.runtime.Create(ctx, user, agent.Spec{Aggregate: "foreground:" + id(), Profile: "main", Deadline: time.Now().Add(5 * time.Minute), MaxSteps: 1, MaxCost: 1000})
	check(t, err)
	reserved, err := s.runtime.Claim(ctx, "agent-interactive")
	check(t, err)
	if reserved == nil || reserved.RunID != foreground {
		t.Fatal("background candidate page hid interactive work")
	}
	shared, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if shared == nil || shared.RunID != background[0] {
		t.Fatal("shared loop did not prefer oldest background")
	}
	other, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if other != nil {
		t.Fatal("classification bypassed two-agent per-user cap")
	}
	check(t, s.runtime.Finish(ctx, *reserved, nil, nil))
	check(t, s.runtime.Finish(ctx, *shared, nil, nil))
	// The finite classified backlog preserves original deadlines and FIFO order.
	for _, want := range background[1:] {
		reserved, err = s.runtime.Claim(ctx, "agent-interactive")
		check(t, err)
		if reserved != nil {
			t.Fatal("reserved loop claimed background work")
		}
		lease, err := s.runtime.Claim(ctx, "agent-shared")
		check(t, err)
		if lease == nil || lease.RunID != want {
			t.Fatal("finite background backlog did not drain in order")
		}
		check(t, s.runtime.Finish(ctx, *lease, nil, nil))
	}
	run, err := s.runtime.Create(ctx, user, agent.Spec{Aggregate: "shared-assist:" + id(), Profile: "main", Deadline: time.Now().Add(time.Minute), MaxSteps: 1, MaxCost: 1000})
	check(t, err)
	lease, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if lease == nil || lease.RunID != run {
		t.Fatal("idle shared loop did not help interactive work")
	}
	check(t, s.runtime.Retry(ctx, *lease, 0))
	// A retry retains the same Job, Run, budget and classification.
	replay, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if replay == nil || replay.JobID != lease.JobID || replay.RunID != run || replay.Attempt != 2 {
		t.Fatal("retry changed durable identity")
	}
	check(t, s.runtime.Finish(ctx, *replay, nil, nil))
}

func TestNextClaimSkipsLockedUserWithoutLosingJob(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	accepted, err := s.Post(ctx, user, conversation.ID, PostMessage{ClientID: id(), Content: "Synthetic claim polling request"})
	check(t, err)
	locked, err := s.pool.Begin(ctx)
	check(t, err)
	defer locked.Rollback(ctx)
	var owner string
	check(t, locked.QueryRow(ctx, `SELECT user_id::text FROM user_control WHERE user_id=$1 FOR UPDATE`, user.UserID).Scan(&owner))
	lease, err := s.runtime.Claim(ctx, "agent-interactive")
	check(t, err)
	if lease != nil {
		t.Fatal("claim bypassed the user-control lock")
	}
	released := make(chan error, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		released <- locked.Commit(ctx)
	}()
	work(t, ctx, s, "agent-shared", s.Main)
	check(t, <-released)
	work(t, ctx, s, "control", s.Publish)
	if acceptanceCount(t, ctx, s, `SELECT attempt FROM jobs WHERE run_id=$1 AND dedupe_key='start:'||$1::text`, accepted.RunID) != 1 ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM messages WHERE source_run_id=$1 AND role='assistant'`, accepted.RunID) != 1 {
		t.Fatal("polling changed the original job identity, attempt budget or publication count")
	}
}
