package product

import (
	"encoding/json"
	"testing"
	"time"
)

func TestNextTaskContinuationExplicitTimeAndHiddenBaseline(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	conversation, original, approval := acceptanceCalendar(t, ctx, s, user)
	page, err := s.Tasks(ctx, user, "", "")
	check(t, err)
	task := page["items"].([]Task)[0]
	var baseline CalendarArguments
	check(t, json.Unmarshal(approval.Arguments, &baseline))
	_, err = s.Post(ctx, user, conversation.ID, nextContinuation(t, task, "TEST_CALENDAR 改到明晚"))
	check(t, err)
	lease, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if lease == nil {
		t.Fatal("missing persisted continuation")
	}
	received := time.Date(2026, 11, 30, 17, 0, 0, 0, time.UTC)
	for _, example := range []struct {
		input         string
		valid         bool
		title         string
		originalTimes bool
	}{
		{"只改标题为“明天19:00 UTC讨论”", true, "明天19:00 UTC讨论", true},
		{"2027-01-03 10:00 to 10:15 Asia/Shanghai", true, baseline.Title, false},
		{"2027年1月3日 10:00到10:15 Asia/Shanghai", true, baseline.Title, false},
		{"2027-01-03T10:00:00+08:00 to 2027-01-03T10:15:00+08:00", true, baseline.Title, false},
		{"明天 19:00 to 20:00 UTC", false, "", false},
		{"2027-01-03 10:00 Asia/Shanghai", false, "", false},
		{"只改时区 Asia/Shanghai", false, "", false},
		{"2027-03-14 02:10 to 02:15 America/New_York", false, "", false},
		{"2027-11-07 01:10 to 01:15 America/New_York", false, "", false},
	} {
		args, err := s.revisedCalendarArguments(ctx, *lease, example.input, received)
		check(t, err)
		if args.valid() != example.valid || example.valid && args.Title != example.title {
			t.Fatalf("unexpected continuation contract for %q", example.input)
		}
		if example.originalTimes && (args.Start != baseline.Start || args.End != baseline.End) {
			t.Fatal("quoted title changed original absolute time")
		}
	}
	_, err = s.pool.Exec(ctx, `UPDATE messages SET body=NULL WHERE id=$1`, original.UserMessageID)
	check(t, err)
	args, err := s.revisedCalendarArguments(ctx, *lease, "2027-01-03 10:00 to 10:15 Asia/Shanghai", received)
	check(t, err)
	if args.valid() {
		t.Fatal("hidden baseline supplied a missing title")
	}
	args, err = s.revisedCalendarArguments(ctx, *lease, "标题“完整合成标题” 2027-01-03 10:00 to 10:15 Asia/Shanghai", received)
	check(t, err)
	if !args.valid() || args.Title != "完整合成标题" {
		t.Fatal("complete title/time input did not stand alone after source removal")
	}
}
