package product

import (
	"slices"
	"testing"
	"time"
)

func TestCalendarDraftRetainsIndependentDatesAndRequiresUserEvidence(t *testing.T) {
	at := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	var draft calendarDraft
	draft.collect(calendarInput{End: "2027-01-03T00:00:00"},
		"「跨日讨论」 2027-01-02 23:00 开始，Asia/Shanghai", "start", at)
	_, missing, invalid := draft.parameters()
	if !slices.Equal(missing, []string{"end_local"}) || len(invalid) != 0 {
		t.Fatalf("model-supplied end without user evidence completed the draft: missing=%v invalid=%v", missing, invalid)
	}
	draft.collect(calendarInput{}, "结束日期 2027-01-03", "end-date", at)
	draft.collect(calendarInput{}, "结束时间 00:00", "end-clock", at)
	args, missing, invalid := draft.parameters()
	wantStart := time.Date(2027, 1, 2, 15, 0, 0, 0, time.UTC).UnixMilli()
	wantEnd := time.Date(2027, 1, 2, 16, 0, 0, 0, time.UTC).UnixMilli()
	if len(missing)+len(invalid) != 0 || args.Start != wantStart || args.End != wantEnd {
		t.Fatalf("separate end date replaced or lost the start date: args=%#v missing=%v invalid=%v", args, missing, invalid)
	}
}

func TestCalendarTimes(t *testing.T) {
	// Shanghai is already December 1 when the message is received in UTC.
	receivedAt := time.Date(2026, 11, 30, 17, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		input string
		start string
		end   string
	}{
		{"安排「明天 23:00」；北京时间 2026-11-29 19:00 开始，19:05 结束，时区 Asia/Shanghai", "2026-11-29T11:00:00Z", "2026-11-29T11:05:00Z"},
		{"北京时间明天 19:10 到 19:15", "2026-12-02T11:10:00Z", "2026-12-02T11:15:00Z"},
		{"the day after tomorrow 19:10–19:15 UTC", "2026-12-02T19:10:00Z", "2026-12-02T19:15:00Z"},
		{"2026-12-07 23:00-24:00 Asia/Shanghai 测试日程", "2026-12-07T15:00:00Z", "2026-12-07T16:00:00Z"},
		{"日期：2026-12-07；开始：23:00；结束：24:00；时区：Asia/Shanghai", "2026-12-07T15:00:00Z", "2026-12-07T16:00:00Z"},
		{"北京时间 2026-12-07 23:00 到 2026-12-08 00:00", "2026-12-07T15:00:00Z", "2026-12-07T16:00:00Z"},
		{"日期：2026-12-07；开始：23:00；结束：2026-12-08 00:00；时区：Asia/Shanghai", "2026-12-07T15:00:00Z", "2026-12-07T16:00:00Z"},
		{"2026-12-31 23:00–24:00:00 UTC", "2026-12-31T23:00:00Z", "2027-01-01T00:00:00Z"},
		{"2026-11-29T19:00:00+08:00 to 2026-11-29T19:05:00+08:00", "2026-11-29T11:00:00Z", "2026-11-29T11:05:00Z"},
		{"from 1795950000000 to 1795950300000", "2026-11-29T11:00:00Z", "2026-11-29T11:05:00Z"},
		{"2026-02-30 19:00–19:05 UTC", "", ""},
		{"2026-02-28 23:00–2026-02-30 24:00 UTC", "", ""},
		{"2026-12-07 23:00–24:01 UTC", "", ""},
		{"2026-12-07 24:00–2026-12-08 00:30 UTC", "", ""},
		{"2026-12-07 23:00 或 2026-12-08 00:00 UTC", "", ""},
		{"2026-11-29 19:00–19:05", "", ""},
		{"明天 19:00 或 19:05 北京时间", "", ""},
		{"明天 7:00 PM to 7:05 PM 北京时间", "", ""},
		{"明天晚上 7:00 到 7:05 北京时间", "", ""},
		{"明天 19:00–19:05 北京时间 UTC", "", ""},
		{"2027-03-14 02:10–02:15 America/New_York", "", ""},
		{"2027-11-07 01:10–01:15 America/New_York", "", ""},
	} {
		t.Run(tc.input, func(t *testing.T) {
			start, end := calendarTimes(tc.input, receivedAt)
			var gotStart, gotEnd string
			if start != 0 || end != 0 {
				gotStart = time.UnixMilli(start).UTC().Format(time.RFC3339)
				gotEnd = time.UnixMilli(end).UTC().Format(time.RFC3339)
			}
			if gotStart != tc.start || gotEnd != tc.end {
				t.Fatalf("got %s to %s, want %s to %s", gotStart, gotEnd, tc.start, tc.end)
			}
		})
	}
}
