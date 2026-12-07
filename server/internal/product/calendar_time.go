package product

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	calendarQuotedTitle = regexp.MustCompile(`「[^」]*」|“[^”]*”|"[^"]*"`)
	calendarEpoch       = regexp.MustCompile(`\b[0-9]{13}\b`)
	calendarOffsetTime  = regexp.MustCompile(`\b[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:Z|[+-][0-9]{2}:[0-9]{2})(?:\b|$)`)
	calendarDate        = regexp.MustCompile(`\b([0-9]{4})-([0-9]{1,2})-([0-9]{1,2})\b|([0-9]{4})年([0-9]{1,2})月([0-9]{1,2})日|今天|明天|后天|(?i:\btoday\b|\btomorrow\b|\bthe day after tomorrow\b)`)
	calendarClock       = regexp.MustCompile(`\b[0-9]{1,2}:[0-9]{2}(?::[0-9]{2})?\b`)
	calendarLink        = regexp.MustCompile(`(?i)^\s*(?:到|至|[-–—~～]|to\b|开始|start\b)`)
	calendarEnd         = regexp.MustCompile(`(?i)^\s*(?:结束|end\b)`)
	calendarStartField  = regexp.MustCompile(`(?i)^\s*[,;，；]?\s*(?:开始|start)\s*:\s*$`)
	calendarEndField    = regexp.MustCompile(`(?i)^\s*[,;，；]?\s*(?:结束|end)\s*:\s*$`)
	calendarMeridiem    = regexp.MustCompile(`(?i)\b(?:a\.?m\.?|p\.?m\.?)\b|凌晨|清晨|早上|上午|中午|下午|傍晚|晚上|午夜`)
	calendarZone        = regexp.MustCompile(`北京时间|(?i:\bBeijing time\b)|\b(?:[A-Za-z][A-Za-z0-9_+\-]*/)+[A-Za-z0-9_+\-]+\b|\b(?:UTC|GMT)\b(?:[+-][0-9:]+)?`)
)

func calendarTimes(input string, receivedAt time.Time) (int64, int64) {
	input = strings.NewReplacer("：", ":", "－", "-").Replace(calendarQuotedTitle.ReplaceAllString(input, " "))
	if matches := calendarEpoch.FindAllString(input, -1); len(matches) == 2 && !calendarDate.MatchString(input) && !calendarClock.MatchString(input) {
		start, _ := strconv.ParseInt(matches[0], 10, 64)
		end, _ := strconv.ParseInt(matches[1], 10, 64)
		return start, end
	}
	if matches := calendarOffsetTime.FindAllString(input, -1); len(matches) == 2 &&
		!calendarClock.MatchString(calendarOffsetTime.ReplaceAllString(input, " ")) &&
		!calendarDate.MatchString(calendarOffsetTime.ReplaceAllString(input, " ")) &&
		!calendarEpoch.MatchString(input) {
		start, e1 := time.Parse(time.RFC3339, matches[0])
		end, e2 := time.Parse(time.RFC3339, matches[1])
		if e1 == nil && e2 == nil {
			return start.UnixMilli(), end.UnixMilli()
		}
		return 0, 0
	}
	dates := calendarDate.FindAllStringSubmatchIndex(input, -1)
	clocks := calendarClock.FindAllStringIndex(input, -1)
	if len(dates) < 1 || len(dates) > 2 || len(clocks) != 2 || dates[0][1] > clocks[0][0] ||
		calendarEpoch.MatchString(input) || calendarOffsetTime.MatchString(input) || calendarMeridiem.MatchString(input) {
		return 0, 0
	}
	between := input[clocks[0][1]:clocks[1][0]]
	if len(dates) == 2 {
		if dates[1][0] < clocks[0][1] || dates[1][1] > clocks[1][0] {
			return 0, 0
		}
		between = input[clocks[0][1]:dates[1][0]] + " " + input[dates[1][1]:clocks[1][0]]
	}
	after := input[clocks[1][1]:]
	labeled := calendarStartField.MatchString(input[dates[0][1]:clocks[0][0]]) && calendarEndField.MatchString(between)
	if !labeled && (!calendarLink.MatchString(between) ||
		(strings.Contains(between, "开始") || strings.HasPrefix(strings.ToLower(strings.TrimSpace(between)), "start")) && !calendarEnd.MatchString(after)) {
		return 0, 0
	}
	var zone string
	for _, match := range calendarZone.FindAllString(input, -1) {
		switch strings.ToLower(match) {
		case "北京时间", "beijing time":
			match = "Asia/Shanghai"
		case "gmt":
			match = "UTC"
		}
		if zone != "" && zone != match {
			return 0, 0
		}
		zone = match
	}
	if zone == "" {
		return 0, 0
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return 0, 0
	}
	startDay, ok := calendarDay(input, dates[0], receivedAt.In(loc))
	if !ok {
		return 0, 0
	}
	endDay := startDay
	if len(dates) == 2 {
		endDay, ok = calendarDay(input, dates[1], receivedAt.In(loc))
		if !ok {
			return 0, 0
		}
	}

	start, ok := calendarLocalTime(startDay, input[clocks[0][0]:clocks[0][1]], loc)
	if !ok {
		return 0, 0
	}
	endClock := input[clocks[1][0]:clocks[1][1]]
	if endClock == "24:00" || endClock == "24:00:00" {
		endDay = endDay.AddDate(0, 0, 1)
		endClock = "00:00"
	}
	end, ok := calendarLocalTime(endDay, endClock, loc)
	if !ok {
		return 0, 0
	}
	return start.UnixMilli(), end.UnixMilli()
}

func calendarDay(input string, date []int, receivedAt time.Time) (time.Time, bool) {
	if date[2] == -1 && date[8] == -1 {
		year, month, day := receivedAt.Date()
		switch strings.ToLower(input[date[0]:date[1]]) {
		case "明天", "tomorrow":
			day++
		case "后天", "the day after tomorrow":
			day += 2
		}
		return time.Date(year, month, day, 0, 0, 0, 0, time.UTC), true
	}
	index := 2
	if date[index] == -1 {
		index = 8
	}
	year, _ := strconv.Atoi(input[date[index]:date[index+1]])
	month, _ := strconv.Atoi(input[date[index+2]:date[index+3]])
	day, _ := strconv.Atoi(input[date[index+4]:date[index+5]])
	wall := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	return wall, wall.Year() == year && int(wall.Month()) == month && wall.Day() == day
}

func calendarLocalTime(date time.Time, clock string, loc *time.Location) (time.Time, bool) {
	layout := "15:04"
	if strings.Count(clock, ":") == 2 {
		layout = "15:04:05"
	}
	value, err := time.Parse(layout, clock)
	if err != nil {
		return time.Time{}, false
	}
	hour, min, second := value.Clock()
	year, month, day := date.Date()
	wall := time.Date(year, month, day, hour, min, second, 0, time.UTC)
	event := time.Date(year, month, day, hour, min, second, 0, loc)
	_, offset := event.Zone()
	if !event.Add(time.Duration(offset) * time.Second).Equal(wall) {
		return time.Time{}, false
	}
	for _, delta := range []time.Duration{-24 * time.Hour, 24 * time.Hour} {
		_, otherOffset := event.Add(delta).Zone()
		if otherOffset != offset {
			alternate := wall.Add(-time.Duration(otherOffset) * time.Second)
			if _, actual := alternate.In(loc).Zone(); actual == otherOffset {
				return time.Time{}, false
			}
		}
	}
	return event, true
}
