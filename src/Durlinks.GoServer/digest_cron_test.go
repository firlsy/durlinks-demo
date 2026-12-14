package main

import (
	"testing"
	"time"
)

func mustParseCron(t *testing.T, expr string) cronSchedule {
	t.Helper()
	s, err := parseCronExpr(expr)
	if err != nil {
		t.Fatalf("parseCronExpr(%q) 失败：%v", expr, err)
	}
	return s
}

func TestParseCronExpr(t *testing.T) {
	if _, err := parseCronExpr("0 9 * * 1"); err != nil {
		t.Errorf("默认表达式解析失败：%v", err)
	}
	for _, bad := range []string{
		"",
		"0 9 * *",
		"0 9 * * 1 2",
		"60 9 * * 1",
		"0 24 * * 1",
		"0 9 0 * *",
		"0 9 * 13 *",
		"0 9 * * 8",
		"0 9 * * x",
		"0 9 * * */0",
		"0 9 * * 1-",
		"0 9 * * ,",
		"0 9 * * 5-2",
	} {
		if _, err := parseCronExpr(bad); err == nil {
			t.Errorf("parseCronExpr(%q) 应该失败", bad)
		}
	}
}

func TestCronScheduleMatchesDefault(t *testing.T) {
	s := mustParseCron(t, "0 9 * * 1")
	monday := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC) // 2026-12-10 是周四，12-07 是周一
	if monday.Weekday() != time.Monday {
		t.Fatalf("测试日期假设错误：2026-12-07 不是周一")
	}
	if !s.matches(monday) {
		t.Errorf("周一 9:00 应该匹配")
	}
	if s.matches(monday.Add(time.Minute)) {
		t.Errorf("周一 9:01 不应该匹配")
	}
	if s.matches(monday.AddDate(0, 0, 1)) {
		t.Errorf("周二 9:00 不应该匹配")
	}
	if s.matches(monday.AddDate(0, 0, -1)) {
		t.Errorf("周日 9:00 不应该匹配")
	}
}

func TestCronDowSevenIsSunday(t *testing.T) {
	s := mustParseCron(t, "0 9 * * 7")
	sunday := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	if sunday.Weekday() != time.Sunday {
		t.Fatalf("测试日期假设错误：2026-12-06 不是周日")
	}
	if !s.matches(sunday) {
		t.Errorf("周日 9:00（dow=7）应该匹配")
	}
	if s.matches(sunday.AddDate(0, 0, 1)) {
		t.Errorf("周一 9:00（dow=7）不应该匹配")
	}
}

func TestCronDomDowOrRule(t *testing.T) {
	s := mustParseCron(t, "0 9 15 * 1")
	// 15 号即使不是周一也匹配（2026-12-15 是周二）。
	if !s.matches(time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("15 号应该匹配")
	}
	// 周一即使不是 15 号也匹配。
	if !s.matches(time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("周一应该匹配")
	}
	// 既不是 15 号也不是周一：不匹配。
	if s.matches(time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("周二 8 号不应该匹配")
	}
}

func TestCronStepsAndLists(t *testing.T) {
	s := mustParseCron(t, "0 9-17/2 * * *")
	for _, h := range []int{9, 11, 13, 15, 17} {
		if !s.matches(time.Date(2026, 12, 7, h, 0, 0, 0, time.UTC)) {
			t.Errorf("%d 点应该匹配", h)
		}
	}
	for _, h := range []int{10, 12, 18} {
		if s.matches(time.Date(2026, 12, 7, h, 0, 0, 0, time.UTC)) {
			t.Errorf("%d 点不应该匹配", h)
		}
	}
	s = mustParseCron(t, "0 0 1,15 * *")
	if !s.matches(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) || !s.matches(time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("1 号和 15 号应该匹配")
	}
	if s.matches(time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("2 号不应该匹配")
	}
}

func TestCronPrevNextFire(t *testing.T) {
	s := mustParseCron(t, "0 9 * * 1")
	monday := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	if got, ok := s.prevFire(monday.Add(30*time.Minute), 8*24*time.Hour); !ok || !got.Equal(monday) {
		t.Errorf("周一 9:30 的上次触发 = %v,%v, want %v,true", got, ok, monday)
	}
	if got, ok := s.prevFire(monday.Add(-time.Hour), 8*24*time.Hour); !ok || !got.Equal(monday.AddDate(0, 0, -7)) {
		t.Errorf("周一 8:00 的上次触发 = %v,%v, want 上周一 9:00,true", got, ok)
	}
	if got, ok := s.nextFire(monday, 366*24*time.Hour); !ok || !got.Equal(monday.AddDate(0, 0, 7)) {
		t.Errorf("周一 9:00 的下次触发 = %v,%v, want 下周一 9:00,true", got, ok)
	}
	if _, ok := s.prevFire(monday.Add(-30*time.Minute), 30*time.Minute); ok {
		t.Errorf("周一 8:30 往前 30 分钟内不应该找到触发点")
	}
}

// everFires: an expression that parses but can never fire (a day no month in
// the set ever reaches) is rejected at save time, not silently stored.
func TestCronEverFires(t *testing.T) {
	for _, tc := range []struct {
		expr string
		want bool
	}{
		{"0 9 * * 1", true},    // default weekly digest
		{"0 0 31 2 *", false},  // February 31 does not exist
		{"0 0 30 2 *", false},  // February 30 does not exist
		{"0 0 31 4 *", false},  // April has 30 days
		{"0 9 29 2 *", true},   // leap day exists in leap years
		{"0 0 31 2 1", true},   // dom impossible, but Mondays still fire (Vixie OR rule)
		{"0 0 31 1,4 *", true}, // January has 31 days
		{"* * * * *", true},
	} {
		s := mustParseCron(t, tc.expr)
		if got := s.everFires(); got != tc.want {
			t.Errorf("%q everFires = %v, want %v", tc.expr, got, tc.want)
		}
	}
}
