package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Weekly-digest schedule: a minimal 5-field cron (minute hour day-of-month
// month day-of-week), implemented in-house — the digest only needs "does this
// minute match" and "latest fire time at or before now", which does not justify
// a new dependency. Times are the server's local time, the same clock the
// admin sees in the console.
//
// Supported syntax per field: "*" (every value), "*/n" (every n-th), "a",
// "a-b", "a-b/n", and comma lists of those ("1,15", "1-5,10"). Month /
// weekday names (JAN, MON) are NOT supported — numbers only. Day-of-week: 0
// and 7 both mean Sunday. Day-of-month and day-of-week follow the standard
// Vixie rule: when both are restricted, a day matches if EITHER matches; when
// only one is restricted, that one governs.

type cronField struct {
	values     map[int]bool
	restricted bool // false only for a bare "*"
}

type cronSchedule struct {
	minute cronField
	hour   cronField
	dom    cronField
	month  cronField
	dow    cronField
}

func parseCronField(s string, min, max int) (cronField, error) {
	f := cronField{values: map[int]bool{}}
	if s == "*" {
		for v := min; v <= max; v++ {
			f.values[v] = true
		}
		return f, nil
	}
	f.restricted = true
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return f, fmt.Errorf("字段 %q 中有空项", s)
		}
		base, stepStr, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			n, err := strconv.Atoi(stepStr)
			if err != nil || n <= 0 {
				return f, fmt.Errorf("字段 %q 的步长 %q 不正确", s, stepStr)
			}
			step = n
		}
		lo, hi := min, max
		if base != "*" {
			if a, b, ok := strings.Cut(base, "-"); ok {
				var err error
				if lo, err = strconv.Atoi(a); err != nil {
					return f, fmt.Errorf("字段 %q 的范围起点 %q 不是数字", s, a)
				}
				if hi, err = strconv.Atoi(b); err != nil {
					return f, fmt.Errorf("字段 %q 的范围终点 %q 不是数字", s, b)
				}
			} else {
				v, err := strconv.Atoi(base)
				if err != nil {
					return f, fmt.Errorf("字段 %q 的值 %q 不是数字", s, base)
				}
				lo, hi = v, v
			}
		}
		if lo < min || hi > max || lo > hi {
			return f, fmt.Errorf("字段 %q 超出范围 %d–%d", s, min, max)
		}
		for v := lo; v <= hi; v += step {
			f.values[v] = true
		}
	}
	if len(f.values) == 0 {
		return f, fmt.Errorf("字段 %q 没有匹配任何值", s)
	}
	return f, nil
}

func parseCronExpr(expr string) (cronSchedule, error) {
	var sched cronSchedule
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return sched, fmt.Errorf("cron 表达式需要 5 个字段（分 时 日 月 周），当前 %d 个", len(fields))
	}
	var err error
	if sched.minute, err = parseCronField(fields[0], 0, 59); err != nil {
		return sched, fmt.Errorf("分钟：%v", err)
	}
	if sched.hour, err = parseCronField(fields[1], 0, 23); err != nil {
		return sched, fmt.Errorf("小时：%v", err)
	}
	if sched.dom, err = parseCronField(fields[2], 1, 31); err != nil {
		return sched, fmt.Errorf("日：%v", err)
	}
	if sched.month, err = parseCronField(fields[3], 1, 12); err != nil {
		return sched, fmt.Errorf("月：%v", err)
	}
	if sched.dow, err = parseCronField(fields[4], 0, 7); err != nil {
		return sched, fmt.Errorf("周：%v", err)
	}
	// Day-of-week 7 is Sunday, same as 0.
	if sched.dow.values[7] {
		sched.dow.values[0] = true
		delete(sched.dow.values, 7)
	}
	return sched, nil
}

// everFires reports whether the expression can fire at all. A day-of-month
// that no month in the set ever reaches (e.g. "31 2", February 31) parses
// fine but never matches; rejecting it at save time beats a digest that
// silently never sends. A restricted day-of-week always fires (every month
// has a Monday), and February counts as 29 days so leap-day expressions
// (29 2) stay accepted.
func (s cronSchedule) everFires() bool {
	if s.dow.restricted {
		return true
	}
	if !s.dom.restricted {
		return true
	}
	for month := range s.month.values {
		maxDom := 31
		switch month {
		case 2:
			maxDom = 29
		case 4, 6, 9, 11:
			maxDom = 30
		}
		for d := range s.dom.values {
			if d <= maxDom {
				return true
			}
		}
	}
	return false
}

// validateDigestCronInterval rejects schedules that fire more often than
// once a day. The digest is a periodic summary, not an alert stream: a
// minutely/hourly cron would re-send overlapping windows all day. The
// check is structural, and exact: every fire day carries the same set of
// times-of-day, so more than one distinct time-of-day means two fires on
// the same day (gap < 24h), while a single time-of-day means every gap
// is a whole number of days (>= 24h; DST shifts a local day by an hour,
// which must not reject a plain daily schedule). Sparser-than-weekly
// schedules (monthly, leap-day) are allowed; the digest window follows
// the actual interval, capped at digestMaxWindowDays.
func validateDigestCronInterval(s cronSchedule) error {
	if len(s.minute.values)*len(s.hour.values) > 1 {
		return fmt.Errorf("推送间隔不能小于 1 天（每天最多推送一次），请把分钟与小时各设为单个值")
	}
	return nil
}

// matches reports whether t (minute precision) is a fire time.
func (s cronSchedule) matches(t time.Time) bool {
	if !s.minute.values[t.Minute()] || !s.hour.values[t.Hour()] || !s.month.values[int(t.Month())] {
		return false
	}
	domMatch := s.dom.values[t.Day()]
	dowMatch := s.dow.values[int(t.Weekday())]
	switch {
	case !s.dom.restricted && !s.dow.restricted:
		return true
	case s.dom.restricted && !s.dow.restricted:
		return domMatch
	case !s.dom.restricted && s.dow.restricted:
		return dowMatch
	default:
		return domMatch || dowMatch
	}
}

// prevFire returns the latest fire time at or before t, searching back at
// most maxBack. It is how the ticker finds the fire time it owes when the
// server was briefly down at the scheduled minute.
func (s cronSchedule) prevFire(t time.Time, maxBack time.Duration) (time.Time, bool) {
	cur := t.Truncate(time.Minute)
	limit := int(maxBack / time.Minute)
	for i := 0; i <= limit; i++ {
		if s.matches(cur) {
			return cur, true
		}
		cur = cur.Add(-time.Minute)
	}
	return time.Time{}, false
}

// nextFire returns the first fire time strictly after t, searching forward at
// most maxAhead. It powers the "下次推送" display in the admin console.
func (s cronSchedule) nextFire(t time.Time, maxAhead time.Duration) (time.Time, bool) {
	cur := t.Truncate(time.Minute).Add(time.Minute)
	limit := int(maxAhead / time.Minute)
	for i := 0; i <= limit; i++ {
		if s.matches(cur) {
			return cur, true
		}
		cur = cur.Add(time.Minute)
	}
	return time.Time{}, false
}
