package product

import (
	"errors"
	"io"
	"personal-agent/server/internal/testutil"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"personal-agent/server/internal/fault"
)

func TestNextGoalIndependentMaintenanceAndAccountErase(t *testing.T) {
	ctx, s, user, device := fixture(t)
	_, _, _ = acceptanceCalendar(t, ctx, s, user)
	bad := nextDueGoal(t, s, user)
	email := id() + "@example.invalid"
	_, err := testutil.CreateAccount(ctx, s.auth.Pool, email)
	check(t, err)
	login, err := testutil.SignIn(ctx, s.auth.Pool, email)
	check(t, err)
	other, err := s.auth.Authenticate(ctx, login["access_token"].(string))
	check(t, err)
	good := nextDueGoal(t, s, other)
	_, err = s.Goal(ctx, other, bad.ID)
	if !errors.Is(err, fault.NotFound) {
		t.Fatal("foreign Goal visible")
	}
	_, err = s.UpdateGoal(ctx, other, bad.ID, UpdateGoal{Version: 1, Command: "pause", Key: id()})
	if !errors.Is(err, fault.NotFound) {
		t.Fatal("foreign Goal writable")
	}
	_, err = s.pool.Exec(ctx, `UPDATE goal_review_windows SET due_at=due_at-interval '1 minute' WHERE goal_id=$1`, bad.ID)
	check(t, err)
	topic, err := s.SetTopic(ctx, user, topicKey, TopicSettings{Enabled: true, Zone: "UTC", Cooldown: 7200, Scopes: []string{"tasks.completed"}})
	check(t, err)
	_, err = s.pool.Exec(ctx, `UPDATE topic_settings SET next_due=now()-interval '1 second' WHERE task_id=$1`, topic.ID)
	check(t, err)
	remove := acceptanceFault(t, "runs", "BEFORE", "INSERT", "NEW.aggregate_key='goal:"+bad.ID+":1'")
	if err = s.maintain(ctx); err == nil {
		t.Fatal("Goal dependency failure became successful empty maintenance")
	}
	remove()
	good, err = s.Goal(ctx, other, good.ID)
	check(t, err)
	bad, err = s.Goal(ctx, user, bad.ID)
	check(t, err)
	if good.Windows[0].State != "running" || bad.Windows[0].State != "scheduled" || acceptanceCount(t, ctx, s, `SELECT count(*) FROM tasks WHERE id=$1 AND active_run_id IS NOT NULL`, topic.ID) != 1 {
		t.Fatal("one failing goal prevented independent Goal or existing topic progress")
	}
	// Session revocation records actual attempt invalidation, then account erasure
	// removes Goal/window metadata and timeline without recreating it.
	check(t, s.auth.Logout(ctx, user))
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM task_timeline_events WHERE reason='identity_revoked'`) == 0 {
		t.Fatal("logout did not record current task invalidation")
	}
	_, err = s.ExportMemories(ctx, user, ExportMemories{})
	if !errors.Is(err, fault.Unauthorized) {
		t.Fatal("revoked Session exported memory")
	}
	var ownerEmail string
	check(t, s.pool.QueryRow(ctx, `SELECT email FROM users WHERE id=$1`, user.UserID).Scan(&ownerEmail))
	login, err = testutil.SignIn(ctx, s.auth.Pool, ownerEmail)
	check(t, err)
	renewed, err := s.auth.Authenticate(ctx, login["access_token"].(string))
	check(t, err)
	check(t, s.auth.DeleteAccount(ctx, renewed))
	check(t, s.Erase(ctx, user.UserID))
	check(t, s.Erase(ctx, user.UserID))
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM goals WHERE user_id=$1`, user.UserID) != 0 || acceptanceCount(t, ctx, s, `SELECT count(*) FROM goal_review_windows WHERE user_id=$1`, user.UserID) != 0 || acceptanceCount(t, ctx, s, `SELECT count(*) FROM task_timeline_events WHERE user_id=$1`, user.UserID) != 0 {
		t.Fatal("account erase retained Goal or timeline data")
	}
	if _, err = s.Listeners(ctx, device, 0); err == nil {
		t.Fatal("erased identity retained device reads")
	}
}
func TestNextGoalTemporaryClassificationAndTimezoneStatus(t *testing.T) {
	for _, code := range []string{"40001", "40P01", "08000", "08006"} {
		if !goalTemporary(&pgconn.PgError{Code: code}) {
			t.Fatalf("transient producer outcome rejected %s", code)
		}
	}
	for _, err := range []error{&pgconn.PgError{Code: "23505"}, &pgconn.PgError{Code: "P0001"}, errors.New("invalid projection")} {
		if goalTemporary(err) {
			t.Fatal("permanent producer outcome retried")
		}
	}
	if !goalTemporary(io.EOF) || !goalTemporary(io.ErrUnexpectedEOF) {
		t.Fatal("temporary disconnect not recognized")
	}
	_, err := goalWindows(time.Now(), "Invalid/Timezone")
	status, _, _ := fault.Public(err)
	if status != 400 {
		t.Fatal("invalid IANA zone did not return 400")
	}
}
