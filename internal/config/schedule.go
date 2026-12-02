package config

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

var dowItemRe = regexp.MustCompile(`^([0-9]+)(?:-([0-9]+))?(?:/([0-9]+))?$`)

// ParseSchedule parses a 5-field cron expression (minute hour dom month dow)
// with robfig/cron's standard parser, evaluated in UTC. Descriptors
// ("@daily", "@every") and TZ= prefixes are rejected: schedules are plain
// 5-field UTC cron. Day-of-week 7 is accepted as Sunday (standard cron),
// which robfig/cron alone does not allow.
func ParseSchedule(expr string) (cron.Schedule, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return nil, fmt.Errorf("schedule %q: want 5 cron fields (minute hour day month weekday), got %d", expr, len(fields))
	}
	for _, f := range fields {
		if strings.HasPrefix(f, "@") || strings.Contains(f, "=") {
			return nil, fmt.Errorf("schedule %q: descriptors and TZ= are not allowed", expr)
		}
	}
	dow, err := normalizeDOW(fields[4])
	if err != nil {
		return nil, fmt.Errorf("schedule %q: %w", expr, err)
	}
	fields[4] = dow
	s, err := cron.ParseStandard(strings.Join(fields, " "))
	if err != nil {
		return nil, fmt.Errorf("schedule %q: %w", expr, err)
	}
	if spec, ok := s.(*cron.SpecSchedule); ok {
		spec.Location = time.UTC
	}
	// Impossible combinations such as "0 0 31 2 *" parse fine but never fire
	// (robfig/cron's Next then returns the zero time). Reject them here so
	// the scheduler never has to deal with them. Leap-day schedules
	// ("0 0 29 2 *") fire within robfig's 5-year search horizon and pass.
	if s.Next(scheduleRef).IsZero() {
		return nil, fmt.Errorf("schedule %q never fires", expr)
	}
	return s, nil
}

// normalizeDOW rewrites numeric day-of-week items that mention 7 into an
// explicit list with 7 mapped to 0, e.g. "5-7" -> "5,6,0".
func normalizeDOW(f string) (string, error) {
	items := strings.Split(f, ",")
	for i, it := range items {
		m := dowItemRe.FindStringSubmatch(it)
		if m == nil {
			continue // "*", "*/2", names: robfig handles them
		}
		lo, _ := strconv.Atoi(m[1])
		hi := lo
		if m[2] != "" {
			hi, _ = strconv.Atoi(m[2])
		} else if m[3] != "" {
			hi = max(lo, 6) // "a/s" means a-6/s in robfig/cron
		}
		if lo != 7 && hi != 7 {
			continue
		}
		step := 1
		if m[3] != "" {
			step, _ = strconv.Atoi(m[3])
			if step <= 0 {
				return "", fmt.Errorf("weekday step %q", it)
			}
		}
		if lo > hi {
			return "", fmt.Errorf("weekday range %q", it)
		}
		var vals []string
		for v := lo; v <= hi; v += step {
			s := strconv.Itoa(v % 7)
			if !slices.Contains(vals, s) {
				vals = append(vals, s)
			}
		}
		items[i] = strings.Join(vals, ",")
	}
	return strings.Join(items, ","), nil
}

// scheduleRef is a fixed reference instant (a Monday, 00:00 UTC) so that
// SchedulePeriod is deterministic.
var scheduleRef = time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)

// SchedulePeriod returns the longest gap between consecutive fires of expr
// over a reference window of 8 weeks (enough to cover weekly patterns; month
// specific schedules report the gap seen within the window, or the time
// until the first fire within a year).
func SchedulePeriod(expr string) (time.Duration, error) {
	s, err := ParseSchedule(expr)
	if err != nil {
		return 0, err
	}
	prev := s.Next(scheduleRef)
	if prev.IsZero() || prev.Sub(scheduleRef) > year {
		return 0, fmt.Errorf("schedule %q never fires", expr)
	}
	end := scheduleRef.Add(8 * 7 * day)
	var gap time.Duration
	for i := 0; i < 20000; i++ {
		next := s.Next(prev)
		if next.IsZero() {
			return 0, errors.New("schedule stops firing")
		}
		gap = max(gap, next.Sub(prev))
		if next.After(end) {
			break
		}
		prev = next
	}
	return gap, nil
}
