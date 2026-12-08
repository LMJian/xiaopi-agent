package product

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/agent"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/jobs"
)

type calendarInput struct {
	Mode  string `json:"mode"`
	Title string `json:"title"`
	Start string `json:"start_local"`
	End   string `json:"end_local"`
	Zone  string `json:"time_zone"`
}

type calendarField struct {
	Value  string
	Source string
	At     time.Time
}

type calendarDraft struct {
	Title, Date, EndDate, Start, End, Zone calendarField
}

type calendarProposal struct {
	arguments CalendarArguments
	source    string
	version   int64
}

func (s *Service) visibleCalendarDraft(ctx context.Context, tx pgx.Tx, owner, conversation string, floor, seq int64) (Object, error) {
	var source string
	var version, expiry int64
	var encrypted []byte
	err := tx.QueryRow(ctx, `SELECT d.source_message_id::text,d.version,
        (extract(epoch FROM d.expires_at)*1000)::bigint,d.payload
        FROM calendar_drafts d JOIN messages m ON m.id=d.source_message_id AND m.user_id=d.user_id
        AND m.conversation_id=d.conversation_id AND m.body IS NOT NULL
        WHERE d.user_id=$1 AND d.conversation_id=$2 AND m.seq>$3 AND m.seq<=$4 AND d.expires_at>now()`,
		owner, conversation, floor, seq).Scan(&source, &version, &expiry, &encrypted)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	body, err := s.open(owner, conversation, "calendar-draft", encrypted)
	if err != nil {
		return nil, err
	}
	var draft calendarDraft
	if err := json.Unmarshal(body, &draft); err != nil {
		return nil, err
	}
	_, missing, invalid := draft.parameters()
	if len(missing)+len(invalid) == 0 {
		return nil, nil
	}
	fields := Object{}
	for name, field := range map[string]calendarField{
		"title": draft.Title, "date": draft.Date, "end_date": draft.EndDate, "start_local": draft.Start,
		"end_local": draft.End, "time_zone": draft.Zone,
	} {
		if field.Value != "" {
			fields[name] = field.Value
		}
	}
	return Object{"source_message_id": source, "version": version, "expires_at_ms": expiry,
		"fields": fields, "missing_fields": missing, "invalid_fields": invalid}, nil
}

// A fixed offset from an explicit RFC 3339 input is preserved for display and editing.
func calendarLocation(zone string) (*time.Location, error) {
	if len(zone) == 9 && strings.HasPrefix(zone, "UTC") && (zone[3] == '+' || zone[3] == '-') && zone[6] == ':' {
		hours, hourErr := strconv.Atoi(zone[4:6])
		minutes, minuteErr := strconv.Atoi(zone[7:9])
		if hourErr == nil && minuteErr == nil && hours >= 0 && hours <= 14 && minutes >= 0 && minutes < 60 && (hours < 14 || minutes == 0) {
			offset := hours*3600 + minutes*60
			if zone[3] == '-' {
				offset = -offset
			}
			return time.FixedZone(zone, offset), nil
		}
	}
	return time.LoadLocation(zone)
}

func explicitCalendarZone(input string) string {
	var result string
	for _, value := range calendarZone.FindAllString(input, -1) {
		switch strings.ToLower(value) {
		case "北京时间", "beijing time":
			value = "Asia/Shanghai"
		case "utc", "gmt":
			value = "UTC"
		}
		if result != "" && result != value {
			return ""
		}
		result = value
	}
	return result
}

func calendarDisplayZone(input string) string {
	if zone := explicitCalendarZone(input); zone != "" {
		return zone
	}
	offsets := calendarOffsetTime.FindAllString(input, -1)
	if len(offsets) == 2 && len(offsets[0]) == 25 && len(offsets[1]) == 25 && offsets[0][19:] == offsets[1][19:] {
		return "UTC" + offsets[0][19:]
	}
	return "UTC"
}

func (d *calendarDraft) collect(in calendarInput, message, source string, at time.Time) {
	field := func(value string) calendarField { return calendarField{Value: value, Source: source, At: at} }
	if title := revisedTitle.FindStringSubmatch(message); len(title) > 1 {
		d.Title = field(strings.TrimSpace(title[1]))
	} else if title := strings.TrimSpace(in.Title); title != "" && strings.Contains(message, title) {
		d.Title = field(title)
	}
	input := strings.NewReplacer("：", ":", "－", "-").Replace(calendarQuotedTitle.ReplaceAllString(message, " "))
	if start, end := calendarTimes(input, at); start != 0 && end > start {
		zone := calendarDisplayZone(input)
		loc, err := calendarLocation(zone)
		if err == nil {
			from, to := time.UnixMilli(start).In(loc), time.UnixMilli(end).In(loc)
			d.Start, d.End = field(from.Format(time.RFC3339)), field(to.Format(time.RFC3339))
			d.Date, d.EndDate, d.Zone = field(from.Format(time.DateOnly)), field(to.Format(time.DateOnly)), field(zone)
			return
		}
	}
	if zone := explicitCalendarZone(input); zone != "" {
		if d.Zone.Value != "" && d.Zone.Value != zone {
			d.Start.Value = wallClock(d.Start.Value)
			d.End.Value = wallClock(d.End.Value)
		}
		d.Zone = field(zone)
	} else if calendarZone.MatchString(input) {
		d.Zone = calendarField{}
	}
	onlyEnd := strings.Contains(input, "结束") || strings.Contains(strings.ToLower(input), "end")
	// Collect only components present in this message. A model argument can
	// disambiguate whether the single literal clock is the start or end.
	dates := calendarDate.FindAllString(input, 3)
	if len(dates) == 1 && onlyEnd && d.Date.Value != "" {
		d.EndDate = field(dates[0])
		d.End.Value = wallClock(d.End.Value)
	} else if len(dates) == 1 || len(dates) == 2 {
		d.Date = field(dates[0])
		d.EndDate = calendarField{}
		if len(dates) == 2 {
			d.EndDate = field(dates[1])
		}
		d.Start.Value = wallClock(d.Start.Value)
		d.End.Value = wallClock(d.End.Value)
	}
	if calendarMeridiem.MatchString(input) || calendarOffsetTime.MatchString(input) {
		return
	}
	// Remove explicit zones so an offset cannot be mistaken for a clock.
	input = calendarZone.ReplaceAllString(input, " ")
	clocks := calendarClock.FindAllStringIndex(input, 3)
	switch len(clocks) {
	case 1:
		clock := input[clocks[0][0]:clocks[0][1]]
		if onlyEnd ||
			(wallClock(in.End) == clock && wallClock(in.Start) != clock) {
			d.End = field(clock)
		} else {
			d.Start = field(clock)
		}
	case 2:
		between := calendarDate.ReplaceAllString(input[clocks[0][1]:clocks[1][0]], " ")
		if calendarLink.MatchString(between) || calendarEndField.MatchString(between) {
			d.Start = field(input[clocks[0][0]:clocks[0][1]])
			d.End = field(input[clocks[1][0]:clocks[1][1]])
		}
	}
}

func wallClock(value string) string {
	if len(value) > 10 && value[10] == 'T' {
		return calendarClock.FindString(value[11:])
	}
	return value
}

func calendarDraftTime(value, date calendarField, loc *time.Location, end bool) (time.Time, bool) {
	if parsed, err := time.Parse(time.RFC3339, value.Value); err == nil {
		return parsed, true
	}
	indices := calendarDate.FindStringSubmatchIndex(date.Value)
	if indices == nil {
		return time.Time{}, false
	}
	day, valid := calendarDay(date.Value, indices, date.At.In(loc))
	if !valid {
		return time.Time{}, false
	}
	clock := value.Value
	if end && (clock == "24:00" || clock == "24:00:00") {
		day, clock = day.AddDate(0, 0, 1), "00:00"
	}
	return calendarLocalTime(day, clock, loc)
}

func (d calendarDraft) parameters() (CalendarArguments, []string, []string) {
	args := CalendarArguments{Title: d.Title.Value, TimeZone: d.Zone.Value}
	missing, invalid := []string{}, []string{}
	if args.Title == "" {
		missing = append(missing, "title")
	} else if len(args.Title) > 240 {
		invalid = append(invalid, "title")
	}
	loc, err := calendarLocation(d.Zone.Value)
	if d.Zone.Value == "" {
		missing = append(missing, "time_zone")
	} else if err != nil {
		invalid = append(invalid, "time_zone")
	}
	endDate := d.EndDate
	if endDate.Value == "" {
		endDate = d.Date
	}
	for _, item := range []struct {
		name        string
		value, date calendarField
		out         *int64
		end         bool
	}{{"start_local", d.Start, d.Date, &args.Start, false}, {"end_local", d.End, endDate, &args.End, true}} {
		if item.value.Value == "" || item.date.Value == "" {
			missing = append(missing, item.name)
		} else if err == nil && d.Zone.Value != "" {
			if value, ok := calendarDraftTime(item.value, item.date, loc, item.end); ok {
				*item.out = value.UnixMilli()
			} else {
				invalid = append(invalid, item.name)
			}
		}
	}
	if len(missing) == 0 && len(invalid) == 0 && !args.valid() {
		invalid = append(invalid, "end_local")
	}
	return args, missing, invalid
}

func (s *Service) collectCalendarProposal(ctx context.Context, lease jobs.Lease, in calendarInput, input string, at time.Time) (calendarProposal, string, error) {
	var response string
	proposal, err := withTx(ctx, s.pool, func(tx pgx.Tx) (calendarProposal, error) {
		var out calendarProposal
		if _, err := auth.Lock(ctx, tx, lease.UserID, true); err != nil {
			return out, err
		}
		var conversation string
		var seq int64
		err := tx.QueryRow(ctx, `SELECT cr.conversation_id::text,m.id::text,m.seq FROM conversation_runs cr
 JOIN conversations c ON c.id=cr.conversation_id AND c.user_id=cr.user_id
 JOIN messages m ON m.id=cr.input_message_id AND m.user_id=cr.user_id AND m.body IS NOT NULL
 JOIN user_control uc ON uc.user_id=cr.user_id AND uc.memory_epoch=cr.memory_epoch
 JOIN runs r ON r.id=cr.run_id AND r.state='running' AND r.deadline>now()
 JOIN jobs j ON j.id=r.active_job AND j.state='leased' AND j.lease_token=$3 AND j.lease_until>now()
 WHERE cr.user_id=$1 AND cr.run_id=$2 FOR UPDATE OF c`, lease.UserID, lease.RunID, lease.Token).Scan(&conversation, &out.source, &seq)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return out, agent.ErrStale
			}
			return out, err
		}
		var draft calendarDraft
		var encrypted []byte
		var lastSequence int64
		err = tx.QueryRow(ctx, `SELECT d.version,d.payload,m.seq FROM calendar_drafts d JOIN messages m ON m.id=d.source_message_id
 WHERE d.user_id=$1 AND d.conversation_id=$2 AND d.expires_at>now()`, lease.UserID, conversation).Scan(&out.version, &encrypted, &lastSequence)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return out, err
		}
		if lastSequence > seq {
			return out, agent.ErrStale
		}
		if len(encrypted) > 0 && (in.Mode == "continue" || lastSequence == seq) {
			body, err := s.open(lease.UserID, conversation, "calendar-draft", encrypted)
			if err != nil {
				return out, err
			}
			if err := json.Unmarshal(body, &draft); err != nil {
				return out, err
			}
		}
		draft.collect(in, input, out.source, at)
		args, missing, invalid := draft.parameters()
		out.arguments = args
		if len(missing)+len(invalid) > 0 {
			message, err := json.Marshal(Object{"status": "needs_input", "missing_fields": missing, "invalid_fields": invalid})
			if err != nil {
				return out, err
			}
			response = string(message)
		}
		body, err := json.Marshal(draft)
		if err != nil {
			return out, err
		}
		encrypted, err = s.seal(lease.UserID, conversation, "calendar-draft", body)
		if err != nil {
			return out, err
		}
		err = tx.QueryRow(ctx, `INSERT INTO calendar_drafts(user_id,conversation_id,source_message_id,version,payload,expires_at)
 VALUES($1,$2,$3,1,$4,now()+interval '24 hours') ON CONFLICT(user_id,conversation_id) DO UPDATE
 SET version=calendar_drafts.version+1,source_message_id=EXCLUDED.source_message_id,payload=EXCLUDED.payload,expires_at=EXCLUDED.expires_at
 RETURNING version`, lease.UserID, conversation, out.source, encrypted).Scan(&out.version)
		return out, err
	})
	return proposal, response, err
}
