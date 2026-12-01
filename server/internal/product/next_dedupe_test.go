package product

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestNextEvidenceStableSelectionAndBudget(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	var taskIDs []string
	for i := 0; i < 6; i++ {
		task := id()
		taskIDs = append(taskIDs, task)
		body, err := s.seal(user.UserID, task, "instruction", []byte(fmt.Sprintf("synthetic task %d", i)))
		check(t, err)
		_, err = s.pool.Exec(ctx, `INSERT INTO tasks(id,user_id,conversation_id,creation_operation_id,kind,goal_kind,lifecycle_state,instruction,created_at,expires_at) VALUES($1,$2,$3,$4,'one_off','action','completed',$5,'2026-01-01 UTC',now()+interval '1 day')`, task, user.UserID, conversation.ID, id(), body)
		check(t, err)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(taskIDs)))
	var memoryIDs []string
	for i := 0; i < 5; i++ {
		message, memory := id(), id()
		memoryIDs = append(memoryIDs, memory)
		body, err := s.seal(user.UserID, memory, "memory", []byte(fmt.Sprintf("synthetic preference %d", i)))
		check(t, err)
		_, err = s.pool.Exec(ctx, `INSERT INTO messages(id,user_id,conversation_id,role,seq) VALUES($1,$2,$3,'user',$4)`, message, user.UserID, conversation.ID, i+1)
		check(t, err)
		_, err = s.pool.Exec(ctx, `INSERT INTO memories(id,user_id,content,origin,status,source_message_id,source_conversation_id,created_at) VALUES($1,$2,$3,'user_explicit','active',$4,$5,'2026-01-01 UTC')`, memory, user.UserID, body, message, conversation.ID)
		check(t, err)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(memoryIDs)))
	selectEvidence := func() topicEvidenceSet {
		t.Helper()
		e, err := withTx(ctx, s.pool, func(tx pgx.Tx) (topicEvidenceSet, error) {
			return s.selectTopicEvidence(ctx, tx, user.UserID, []string{"memories.user_explicit", "tasks.completed"})
		})
		check(t, err)
		return e
	}
	first := selectEvidence()
	if len(first.references) != 9 || len(first.digest) != 32 {
		t.Fatal("selector did not apply the fixed 5+4 limits")
	}
	for _, ref := range first.references {
		selected := taskIDs[:5]
		if ref[0] == "memory" {
			selected = memoryIDs[:4]
		}
		if !strings.Contains(strings.Join(selected, ","), ref[1].(string)) {
			t.Fatal("equal timestamp boundary was unstable")
		}
	}
	// A deliberately oversized item is skipped after LIMIT. It contributes no
	// reference and is not replaced with the sixth task outside the fixed set.
	oversized, err := s.seal(user.UserID, taskIDs[0], "instruction", []byte(strings.Repeat("中", 1366)))
	check(t, err)
	_, err = s.pool.Exec(ctx, `UPDATE tasks SET instruction=$2 WHERE id=$1`, taskIDs[0], oversized)
	check(t, err)
	second := selectEvidence()
	if len(second.references) != 8 || bytes.Equal(first.digest, second.digest) {
		t.Fatal("excluded body remained in the evidence digest")
	}
	// A different scan strategy cannot alter either the set or canonical digest.
	tx, err := s.pool.Begin(ctx)
	check(t, err)
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, "SET LOCAL enable_indexscan=off")
	check(t, err)
	alternate, err := s.selectTopicEvidence(ctx, tx, user.UserID, []string{"tasks.completed", "memories.user_explicit"})
	check(t, err)
	if !bytes.Equal(second.digest, alternate.digest) {
		t.Fatal("query plan changed canonical evidence")
	}
}

func TestNextDedupePublicationAtomicityAndReplay(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	calls := 0
	s.model.http.Transport = responseFixture(func(r *http.Request) (*http.Response, error) {
		calls++
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		text := "A synthetic next step"
		if bytes.Contains(raw, []byte("review profile")) {
			text = "SEND"
		}
		encoded, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": text}, "finish_reason": "stop"}}, "usage": map[string]int{"prompt_tokens": 10, "completion_tokens": 10}})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(encoded))}, nil
	})
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	task := id()
	body, err := s.seal(user.UserID, task, "instruction", []byte("synthetic completed task"))
	check(t, err)
	_, err = s.pool.Exec(ctx, `INSERT INTO tasks(id,user_id,conversation_id,creation_operation_id,kind,goal_kind,lifecycle_state,instruction,expires_at) VALUES($1,$2,$3,$4,'one_off','action','completed',$5,now()+interval '1 day')`, task, user.UserID, conversation.ID, id(), body)
	check(t, err)
	topic, err := s.SetTopic(ctx, user, topicKey, TopicSettings{Enabled: true, Zone: "UTC", Cooldown: 7200, Scopes: []string{"tasks.completed"}})
	check(t, err)
	schedule := func() {
		t.Helper()
		_, err := s.pool.Exec(ctx, `UPDATE topic_settings SET next_due=now()-interval '1 second',last_publish=NULL WHERE task_id=$1`, topic.ID)
		check(t, err)
		check(t, s.scheduleTopic(ctx, user.UserID, topic.ID))
		work(t, ctx, s, "agent-shared", s.Proactive)
	}
	schedule()
	publication, err := s.runtime.Claim(ctx, "control")
	check(t, err)
	if publication == nil || publication.Kind != "publish" {
		t.Fatal("missing prepared publication")
	}
	remove := acceptanceFault(t, "prepared_outputs", "BEFORE", "UPDATE", "NEW.state='committed'")
	_, err = s.Publish(ctx, *publication)
	if err == nil {
		t.Fatal("expected publication fault")
	}
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM proactive_evidence_publications`) != 0 {
		t.Fatal("rolled back publication left a reservation")
	}
	remove()
	results := make(chan error, 2)
	for range 2 {
		go func() { _, err := s.Publish(ctx, *publication); results <- err }()
	}
	check(t, <-results)
	check(t, <-results)
	check(t, s.runtime.Finish(ctx, *publication, nil, nil))
	if calls != 2 || acceptanceCount(t, ctx, s, `SELECT count(*) FROM proactive_evidence_publications`) != 1 || acceptanceCount(t, ctx, s, `SELECT count(*) FROM messages WHERE role='assistant'`) != 1 {
		t.Fatal("publication replay duplicated a durable result")
	}
	schedule()
	if calls != 2 || acceptanceCount(t, ctx, s, `SELECT count(*) FROM messages WHERE role='assistant'`) != 1 {
		t.Fatal("same evidence consumed another model call or message")
	}
	var active *string
	check(t, s.pool.QueryRow(ctx, `SELECT active_run_id::text FROM tasks WHERE id=$1`, topic.ID).Scan(&active))
	if active != nil {
		t.Fatal("dedupe suppression retained the task slot")
	}
	_, err = s.pool.Exec(ctx, `UPDATE tasks SET version=version+1 WHERE id=$1`, task)
	check(t, err)
	schedule()
	work(t, ctx, s, "control", s.Publish)
	if calls != 4 || acceptanceCount(t, ctx, s, `SELECT count(*) FROM proactive_evidence_publications`) != 2 {
		t.Fatal("new evidence did not enter normal review")
	}
	// Repeated unchanged evidence is suppressed without another model call.
	schedule()
	if calls != 4 || acceptanceCount(t, ctx, s, `SELECT count(*) FROM messages WHERE role='assistant'`) != 2 || acceptanceCount(t, ctx, s, `SELECT count(*) FROM proactive_evidence_publications`) != 2 {
		t.Fatal("unchanged evidence was published twice")
	}
	// A change after preparation must suppress the old proposal in the same
	// publication transaction and free only this Run's task slot.
	_, err = s.pool.Exec(ctx, `UPDATE tasks SET version=version+1 WHERE id=$1`, task)
	check(t, err)
	schedule()
	_, err = s.pool.Exec(ctx, `UPDATE tasks SET version=version+1 WHERE id=$1`, task)
	check(t, err)
	work(t, ctx, s, "control", s.Publish)
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM messages WHERE role='assistant'`) != 2 || acceptanceCount(t, ctx, s, `SELECT count(*) FROM proactive_evidence_publications`) != 2 {
		t.Fatal("changed evidence passed publication revalidation")
	}
	check(t, s.pool.QueryRow(ctx, `SELECT active_run_id::text FROM tasks WHERE id=$1`, topic.ID).Scan(&active))
	if active != nil {
		t.Fatal("publication suppression retained a task slot")
	}
	// Maintenance has a bounded batch, and uncollected expired keys are reusable.
	_, err = s.pool.Exec(ctx, `INSERT INTO proactive_evidence_publications(user_id,task_id,evidence_digest,expires_at) SELECT $1,$2,decode(md5(i::text)||md5(i::text),'hex'),now()-interval '1 day' FROM generate_series(1,205)i`, user.UserID, topic.ID)
	check(t, err)
	check(t, s.maintain(ctx))
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM proactive_evidence_publications WHERE expires_at<=now()`) != 105 {
		t.Fatal("cleanup exceeded or missed its 100-row batch")
	}
	_, err = s.pool.Exec(ctx, `UPDATE users SET active=false WHERE id=$1`, user.UserID)
	check(t, err)
	check(t, s.Erase(ctx, user.UserID))
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM proactive_evidence_publications`) != 0 || acceptanceCount(t, ctx, s, `SELECT count(*) FROM candidates WHERE evidence_digest IS NOT NULL`) != 0 {
		t.Fatal("account erasure retained evidence digests")
	}
}

func TestNextDedupeDeferredEvidenceChange(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	task := id()
	body, err := s.seal(user.UserID, task, "instruction", []byte("synthetic finished task"))
	check(t, err)
	_, err = s.pool.Exec(ctx, `INSERT INTO tasks(id,user_id,conversation_id,creation_operation_id,kind,goal_kind,lifecycle_state,instruction,expires_at) VALUES($1,$2,$3,$4,'one_off','action','completed',$5,now()+interval '1 day')`, task, user.UserID, conversation.ID, id(), body)
	check(t, err)
	topic, err := s.SetTopic(ctx, user, topicKey, TopicSettings{Enabled: true, Zone: "UTC", Cooldown: 7200, Scopes: []string{"tasks.completed"}})
	check(t, err)
	_, err = s.pool.Exec(ctx, `UPDATE topic_settings SET next_due=now()-interval '1 second' WHERE task_id=$1`, topic.ID)
	check(t, err)
	check(t, s.scheduleTopic(ctx, user.UserID, topic.ID))
	work(t, ctx, s, "agent-shared", s.Proactive)
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM candidates WHERE state='deferred'`) != 1 {
		t.Fatal("fixture did not defer")
	}
	_, err = s.pool.Exec(ctx, `UPDATE tasks SET version=version+1 WHERE id=$1`, task)
	check(t, err)
	_, err = s.pool.Exec(ctx, `UPDATE jobs SET available_at=$1 WHERE state='queued' AND queue='agent'`, time.Now().Add(-time.Second))
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Proactive)
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM candidates WHERE state='suppressed'`) != 1 || acceptanceCount(t, ctx, s, `SELECT count(*) FROM prepared_outputs`) != 0 {
		t.Fatal("resume published changed evidence")
	}
}
