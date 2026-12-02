package site

import (
	"context"
	"fmt"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// StripDays is the length of the freshness strip (days, oldest first).
const StripDays = 30

// Live is the runtime state of one configured mirror, read from the database.
type Live struct {
	Health      string // store.Health* ("" = never checked → unknown)
	Paused      bool
	Running     bool
	LastSuccess int64 // unix; 0 = never
	LastCheck   int64
	SizeBytes   *int64
	SizeFiles   *int64
	// Days is the worst health state of each of the last StripDays days in
	// the display timezone, oldest first ("" = no check that day).
	Days []string
}

// healthRank orders states for the strip: the worst state of a day wins;
// unknown only shows when nothing better is known.
var healthRank = map[string]int{
	store.HealthUnknown: 1, store.HealthHealthy: 2, store.HealthLagging: 3, store.HealthStale: 4, store.HealthBroken: 5,
}

// LiveFromStore reads the state of every configured mirror (keyed by mirror
// ID). It only reads, so it works on a read-only store.
func LiveFromStore(ctx context.Context, st *store.Store, cfg *config.Config, now time.Time) (map[string]Live, error) {
	loc := location(cfg.Global.Timezone)
	states, err := st.ListMirrorStates(ctx)
	if err != nil {
		return nil, fmt.Errorf("site: %w", err)
	}
	byID := make(map[string]store.MirrorState, len(states))
	for _, s := range states {
		byID[s.MirrorID] = s
	}
	active, err := st.ListActive(ctx)
	if err != nil {
		return nil, fmt.Errorf("site: %w", err)
	}
	running := map[string]bool{}
	for _, r := range active {
		if r.State == store.StateRunning {
			running[r.MirrorID] = true
		}
	}
	out := make(map[string]Live, len(cfg.Mirrors))
	for _, m := range cfg.Mirrors {
		s := byID[m.ID]
		l := Live{Health: s.Health, Paused: s.Paused, Running: running[m.ID], LastSuccess: s.LastSuccessAt,
			LastCheck: s.LastCheckAt, SizeBytes: s.SizeBytes, SizeFiles: s.SizeFiles}
		checks, err := st.ListHealthChecks(ctx, m.ID, 1000)
		if err != nil {
			return nil, fmt.Errorf("site: %w", err)
		}
		l.Days = DayStrip(checks, now, loc)
		out[m.ID] = l
	}
	return out, nil
}

// DayStrip buckets health checks into the last StripDays calendar days of
// loc (today last) and keeps the worst state of each day.
func DayStrip(checks []store.HealthCheck, now time.Time, loc *time.Location) []string {
	days := make([]string, StripDays)
	n := now.In(loc)
	today := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, loc)
	first := today.AddDate(0, 0, -(StripDays - 1))
	for _, c := range checks {
		t := time.Unix(c.TS, 0).In(loc)
		if t.Before(first) || t.After(n) {
			continue
		}
		d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
		i := int(d.Sub(first).Hours()/24 + 0.5)
		if i < 0 || i >= StripDays {
			continue
		}
		if healthRank[c.State] > healthRank[days[i]] {
			days[i] = c.State
		}
	}
	return days
}

func location(name string) *time.Location {
	if loc, err := time.LoadLocation(name); err == nil {
		return loc
	}
	return time.UTC
}
