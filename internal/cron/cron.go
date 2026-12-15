// Package cron parses standard 5-field cron expressions
// (minute hour day-of-month month day-of-week) and computes run times.
//
// Supported per field: "*", numbers, ranges "a-b", lists "a,b", and steps
// "*/n" or "a-b/n". Day-of-week is 0-6 (Sunday 0; 7 is also Sunday). As in
// Vixie cron, when both day-of-month and day-of-week are restricted, a day
// matches if either does. Names (MON, JAN) and macros (@daily) are not
// supported.
package cron

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Schedule is a parsed expression.
type Schedule struct {
	minute, hour, dom, month, dow uint64 // bit sets
	domStar, dowStar              bool
}

type field struct {
	name     string
	min, max int
}

var fields = [5]field{{"minute", 0, 59}, {"hour", 0, 23}, {"day of month", 1, 31}, {"month", 1, 12}, {"day of week", 0, 7}}

// Parse parses a 5-field expression.
func Parse(expr string) (*Schedule, error) {
	parts := strings.Fields(expr)
	if len(parts) != 5 {
		return nil, errors.New("cron expression must have 5 fields: minute hour day-of-month month day-of-week")
	}
	var sets [5]uint64
	for i, p := range parts {
		set, err := parseField(p, fields[i])
		if err != nil {
			return nil, err
		}
		sets[i] = set
	}
	if sets[4]&(1<<7) != 0 { // 7 is Sunday
		sets[4] |= 1
		sets[4] &^= 1 << 7
	}
	return &Schedule{minute: sets[0], hour: sets[1], dom: sets[2], month: sets[3], dow: sets[4],
		// As in Vixie cron, a field starting with "*" (also "*/2") counts as unrestricted.
		domStar: strings.HasPrefix(parts[2], "*"), dowStar: strings.HasPrefix(parts[4], "*")}, nil
}

func parseField(s string, f field) (uint64, error) {
	var set uint64
	for _, item := range strings.Split(s, ",") {
		rng, stepStr, hasStep := strings.Cut(item, "/")
		lo, hi := f.min, f.max
		switch {
		case rng == "*":
		case strings.Contains(rng, "-"):
			a, b, _ := strings.Cut(rng, "-")
			var err error
			if lo, err = num(a, f); err != nil {
				return 0, err
			}
			if hi, err = num(b, f); err != nil {
				return 0, err
			}
			if lo > hi {
				return 0, fmt.Errorf("%s: range %s is reversed", f.name, rng)
			}
		default:
			v, err := num(rng, f)
			if err != nil {
				return 0, err
			}
			lo, hi = v, v
			if hasStep {
				hi = f.max // "a/n" means a, a+n, ... up to the maximum
			}
		}
		step := 1
		if hasStep {
			n, err := strconv.Atoi(stepStr)
			if err != nil || n < 1 || n > f.max {
				return 0, fmt.Errorf("%s: invalid step %q", f.name, stepStr)
			}
			step = n
		}
		for v := lo; v <= hi; v += step {
			set |= 1 << uint(v)
		}
	}
	return set, nil
}

func num(s string, f field) (int, error) {
	v, err := strconv.Atoi(s)
	if err != nil || v < f.min || v > f.max {
		return 0, fmt.Errorf("%s: %q is not a number in %d-%d", f.name, s, f.min, f.max)
	}
	return v, nil
}

func (s *Schedule) dayMatches(t time.Time) bool {
	dom := s.dom&(1<<uint(t.Day())) != 0
	dow := s.dow&(1<<uint(t.Weekday())) != 0
	if s.domStar || s.dowStar {
		return dom && dow
	}
	return dom || dow
}

// Next returns the first run time strictly after t, in t's location, or the
// zero time if there is none within five years (e.g. "0 0 30 2 *").
//
// Times are matched on the wall clock of t's location: a time skipped by a
// daylight-saving change does not run that day, and a time that occurs twice
// when clocks go back runs once.
func (s *Schedule) Next(t time.Time) time.Time {
	loc := t.Location()
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
	for range 5*366 + 1 {
		y, mo, d := day.Date()
		if s.month&(1<<uint(mo)) != 0 && s.dayMatches(day) {
			for h := 0; h < 24; h++ {
				if s.hour&(1<<uint(h)) == 0 {
					continue
				}
				for m := 0; m < 60; m++ {
					if s.minute&(1<<uint(m)) == 0 {
						continue
					}
					c := time.Date(y, mo, d, h, m, 0, 0, loc)
					if c.Hour() != h || c.Minute() != m || c.Day() != d {
						continue // does not exist on this day (DST gap)
					}
					if c.After(t) {
						return c
					}
				}
			}
		}
		day = time.Date(y, mo, d+1, 0, 0, 0, 0, loc)
	}
	return time.Time{}
}

// MinInterval returns the shortest time between consecutive runs among the
// next n runs after t, or 0 when there are fewer than two.
func (s *Schedule) MinInterval(t time.Time, n int) time.Duration {
	var minGap time.Duration
	prev := s.Next(t)
	for i := 0; i < n && !prev.IsZero(); i++ {
		next := s.Next(prev)
		if next.IsZero() {
			break
		}
		if gap := next.Sub(prev); minGap == 0 || gap < minGap {
			minGap = gap
		}
		prev = next
	}
	return minGap
}
