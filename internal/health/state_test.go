package health

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestEvaluate(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	h := time.Hour
	tests := []struct {
		name   string
		obs    Observation
		want   State
		detail string
	}{
		{"volume failure is broken", Observation{VolumeErr: errors.New("not mounted"), Local: now, Upstream: now}, Broken, "not mounted"},
		{"three failures are stale even when in sync",
			Observation{Local: now, Upstream: now, ConsecutiveFailures: 3, LastSuccess: now.Add(-h)}, Stale, "3 consecutive"},
		{"two failures and in sync is healthy",
			Observation{Local: now.Add(-h), Upstream: now.Add(-h), ConsecutiveFailures: 2}, Healthy, "matches"},
		{"local equals upstream", Observation{Local: now.Add(-5 * h), Upstream: now.Add(-5 * h)}, Healthy, "matches"},
		{"within tolerance", Observation{Local: now.Add(-5 * h), Upstream: now.Add(-5*h + time.Second)}, Healthy, ""},
		{"local newer than upstream", Observation{Local: now.Add(-h), Upstream: now.Add(-2 * h)}, Healthy, ""},
		{"upstream newer, recent change, recent success",
			Observation{Local: now.Add(-10 * h), Upstream: now.Add(-h), LastSuccess: now.Add(-2 * h)}, Lagging, "behind"},
		{"upstream newer, recent change, no history", Observation{Local: now.Add(-10 * h), Upstream: now.Add(-h)}, Lagging, ""},
		{"upstream newer for longer than max_age",
			Observation{Local: now.Add(-30 * h), Upstream: now.Add(-7 * h), LastSuccess: now.Add(-h)}, Stale, "upstream changed"},
		{"upstream newer, last success too old",
			Observation{Local: now.Add(-30 * h), Upstream: now.Add(-h), LastSuccess: now.Add(-8 * h)}, Stale, "last success"},
		{"custom max_age keeps it lagging",
			Observation{MaxAge: 48 * h, Local: now.Add(-30 * h), Upstream: now.Add(-7 * h), LastSuccess: now.Add(-8 * h)}, Lagging, ""},
		// The old system's "healthy_nochange": a recent no-change sync
		// without an upstream comparison must not count as fresh.
		{"recent success but upstream unknown is unknown",
			Observation{Local: now.Add(-h), UpstreamErr: errors.New("timeout"), LastSuccess: now.Add(-time.Minute)}, Unknown, "timeout"},
		{"old success and upstream unknown is stale",
			Observation{Local: now.Add(-h), UpstreamErr: errors.New("timeout"), LastSuccess: now.Add(-7 * h)}, Stale, ""},
		{"no sentinel, no history", Observation{LocalErr: ErrNoSentinel}, Unknown, "no local sentinel"},
		{"no sentinel, old success", Observation{LocalErr: ErrNoSentinel, LastSuccess: now.Add(-7 * h)}, Stale, ""},
		{"no sentinel, recent success", Observation{LocalErr: ErrNoSentinel, LastSuccess: now.Add(-h)}, Unknown, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.obs.Now = now
			tc.obs.Sentinel = "dists/x/InRelease"
			got, detail := Evaluate(tc.obs)
			if got != tc.want {
				t.Errorf("state = %s (%s), want %s", got, detail, tc.want)
			}
			if !strings.Contains(detail, tc.detail) {
				t.Errorf("detail %q does not contain %q", detail, tc.detail)
			}
		})
	}
}
