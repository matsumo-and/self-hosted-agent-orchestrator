package cron

import (
	"testing"
	"time"
)

func TestNext(t *testing.T) {
	tokyo, _ := time.LoadLocation("Asia/Tokyo")
	base := time.Date(2026, 12, 15, 10, 30, 20, 0, tokyo) // a Tuesday
	cases := []struct{ expr, want string }{
		{"* * * * *", "2026-12-15 10:31"},
		{"0 * * * *", "2026-12-15 11:00"},
		{"30 10 * * *", "2026-12-16 10:30"}, // strictly after
		{"*/15 * * * *", "2026-12-15 10:45"},
		{"0 9 * * 1-5", "2026-12-16 09:00"},
		{"0 9 * * 6,0", "2026-12-19 09:00"},
		{"0 9 * * 7", "2026-12-20 09:00"},
		{"0 0 1 * *", "2027-01-01 00:00"},
		{"0 0 29 2 *", "2028-02-29 00:00"},
		{"0 12 1 * 1", "2026-12-21 12:00"},   // dom OR dow when both restricted
		{"5/20 * * * *", "2026-12-15 10:45"}, // 5,25,45
		{"0 8-18/5 * * *", "2026-12-15 13:00"},
	}
	for _, c := range cases {
		s, err := Parse(c.expr)
		if err != nil {
			t.Fatalf("%s: %v", c.expr, err)
		}
		if got := s.Next(base).Format("2006-01-02 15:04"); got != c.want {
			t.Errorf("%s: %s, want %s", c.expr, got, c.want)
		}
	}
	if s, _ := Parse("0 0 30 2 *"); !s.Next(base).IsZero() {
		t.Error("an impossible date must return zero")
	}
}

func TestParseErrors(t *testing.T) {
	for _, expr := range []string{"", "* * * *", "* * * * * *", "60 * * * *", "* 24 * * *", "* * 0 * *",
		"* * * 13 *", "* * * * 8", "5-1 * * * *", "*/0 * * * *", "a * * * *", "@daily", "1,,2 * * * *"} {
		if _, err := Parse(expr); err == nil {
			t.Errorf("%q must fail", expr)
		}
	}
}

func TestNextHalfHourOffsetZone(t *testing.T) {
	kolkata, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Skip(err)
	}
	s, _ := Parse("0 11 * * *")
	got := s.Next(time.Date(2026, 12, 15, 9, 0, 0, 0, kolkata))
	if got.Format("2006-01-02 15:04") != "2026-12-15 11:00" {
		t.Fatalf("got %v", got)
	}
}

func TestDayStepIsUnrestrictedLikeVixie(t *testing.T) {
	s, _ := Parse("0 0 */2 * 1") // "*/2" in day-of-month: only Mondays restrict
	got := s.Next(time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC))
	if got.Format("2006-01-02") != "2026-12-21" {
		t.Fatalf("got %v", got)
	}
}

func TestFallBackRunsOnce(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip(err)
	}
	s, _ := Parse("30 1 * * *") // 01:30 occurs twice on 2026-11-01
	first := s.Next(time.Date(2026, 11, 1, 0, 0, 0, 0, ny))
	second := s.Next(first)
	if first.Day() != 1 || second.Day() != 2 {
		t.Fatalf("runs %v then %v", first, second)
	}
}

func TestMinInterval(t *testing.T) {
	base := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	for expr, want := range map[string]time.Duration{
		"* * * * *":    time.Minute,
		"0,5 * * * *":  5 * time.Minute,
		"0 3 * * *":    24 * time.Hour,
		"*/15 * * * *": 15 * time.Minute,
	} {
		s, _ := Parse(expr)
		if got := s.MinInterval(base, 50); got != want {
			t.Errorf("%s: %v, want %v", expr, got, want)
		}
	}
}

func TestNextAcrossDST(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip(err)
	}
	s, _ := Parse("30 2 * * *") // 02:30 does not exist on 2026-03-08
	got := s.Next(time.Date(2026, 3, 7, 12, 0, 0, 0, ny))
	if got.IsZero() || !got.After(time.Date(2026, 3, 7, 12, 0, 0, 0, ny)) {
		t.Fatalf("got %v", got)
	}
}
