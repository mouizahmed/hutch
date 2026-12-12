package cron

import (
	"testing"
	"time"
)

func at(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, time.UTC)
	if err != nil {
		panic(err)
	}
	return t
}

func TestNext(t *testing.T) {
	cases := []struct {
		expr, from, want string
	}{
		{"*/5 * * * *", "2026-12-11 10:02", "2026-12-11 10:05"},
		{"*/5 * * * *", "2026-12-11 10:05", "2026-12-11 10:10"},
		{"0 2 * * *", "2026-12-11 02:00", "2026-12-12 02:00"},
		{"0 2 * * *", "2026-12-11 01:59", "2026-12-11 02:00"},
		{"@daily", "2026-12-31 23:00", "2027-01-01 00:00"},
		{"@hourly", "2026-12-11 10:00", "2026-12-11 11:00"},
		{"30 9 * * mon-fri", "2026-12-11 10:00", "2026-12-14 09:30"}, // Friday → Monday
		{"0 0 * * 7", "2026-12-11 00:00", "2026-12-13 00:00"},        // 7 is Sunday
		{"0 0 1 * *", "2026-12-11 00:00", "2027-01-01 00:00"},
		{"0 0 29 2 *", "2026-03-01 00:00", "2028-02-29 00:00"},
		// Both day fields restricted: either matches.
		{"0 0 15 * fri", "2026-12-11 00:00", "2026-12-15 00:00"},
		{"0 0 13 * fri", "2026-12-11 12:00", "2026-12-13 00:00"},
		{"0 12 * jun *", "2026-12-11 00:00", "2027-06-01 12:00"},
		{"5,10-12 * * * *", "2026-12-11 10:05", "2026-12-11 10:10"},
		{"10-30/10 * * * *", "2026-12-11 10:21", "2026-12-11 10:30"},
		{"5/20 * * * *", "2026-12-11 10:26", "2026-12-11 10:45"},
	}
	for _, c := range cases {
		s, err := Parse(c.expr)
		if err != nil {
			t.Fatalf("Parse(%q): %v", c.expr, err)
		}
		if got := s.Next(at(c.from)); !got.Equal(at(c.want)) {
			t.Errorf("Next(%q, %s) = %s, want %s", c.expr, c.from, got.Format("2006-01-02 15:04"), c.want)
		}
	}
}

func TestNextIgnoresSeconds(t *testing.T) {
	s, _ := Parse("* * * * *")
	from := at("2026-12-11 10:00").Add(59*time.Second + 999*time.Millisecond)
	if got := s.Next(from); !got.Equal(at("2026-12-11 10:01")) {
		t.Fatalf("Next = %s", got)
	}
}

func TestNextKeepsLocation(t *testing.T) {
	loc := time.FixedZone("X", 5*3600+30*60)
	s, _ := Parse("0 2 * * *")
	got := s.Next(time.Date(2026, 12, 11, 3, 0, 0, 0, loc))
	if want := time.Date(2026, 12, 12, 2, 0, 0, 0, loc); !got.Equal(want) || got.Location() != loc {
		t.Fatalf("Next = %s, want %s", got, want)
	}
}

func TestParseErrors(t *testing.T) {
	for _, expr := range []string{
		"", "* * * *", "* * * * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * * 13 *",
		"* * * * 8", "*/0 * * * *", "5-1 * * * *", "a * * * *", "1,,2 * * * *", "0 0 31 2 *", "@often",
	} {
		if _, err := Parse(expr); err == nil {
			t.Errorf("Parse(%q) succeeded", expr)
		}
	}
}
