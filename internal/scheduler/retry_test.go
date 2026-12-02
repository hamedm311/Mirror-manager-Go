package scheduler

import (
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

func TestNextRetry(t *testing.T) {
	bo := []time.Duration{15 * time.Minute, 60 * time.Minute}
	tests := []struct {
		name     string
		attempt  int
		exit     int
		timedOut bool
		backoff  []time.Duration
		max      int
		want     time.Duration
		ok       bool
	}{
		{"exit 23 first attempt", 1, 23, false, bo, 2, 15 * time.Minute, true},
		{"exit 5", 1, 5, false, bo, 2, 15 * time.Minute, true},
		{"exit 10", 1, 10, false, bo, 2, 15 * time.Minute, true},
		{"exit 12", 1, 12, false, bo, 2, 15 * time.Minute, true},
		{"exit 30", 1, 30, false, bo, 2, 15 * time.Minute, true},
		{"exit 35", 1, 35, false, bo, 2, 15 * time.Minute, true},
		{"timeout", 1, -1, true, bo, 2, 15 * time.Minute, true},
		{"timeout with exit 20", 1, 20, true, bo, 2, 15 * time.Minute, true},
		{"exit 1 permanent", 1, 1, false, bo, 2, 0, false},
		{"exit 24 is warn, not retried", 1, 24, false, bo, 2, 0, false},
		{"exit 20 stop not retried", 1, 20, false, bo, 2, 0, false},
		{"signal not retried", 1, -1, false, bo, 2, 0, false},
		{"exit 0 never", 1, 0, false, bo, 2, 0, false},
		{"max attempts reached", 2, 23, false, bo, 2, 0, false},
		{"beyond max", 7, 23, false, bo, 2, 0, false},
		{"second backoff", 2, 23, false, bo, 3, 60 * time.Minute, true},
		{"last backoff repeats", 5, 23, false, bo, 10, 60 * time.Minute, true},
		{"single attempt allowed", 1, 23, true, bo, 1, 0, false},
		{"default backoff", 1, 10, false, nil, 3, 15 * time.Minute, true},
		{"default backoff second", 2, 10, false, nil, 3, 60 * time.Minute, true},
		{"default max attempts is 2", 1, 10, false, bo, 0, 15 * time.Minute, true},
		{"default max attempts stops at 2", 2, 10, false, bo, 0, 0, false},
		{"attempt 0 treated as 1", 0, 10, false, bo, 2, 15 * time.Minute, true},
		{"negative backoff clamped", 1, 10, false, []time.Duration{-time.Minute}, 2, 0, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := NextRetry(tc.attempt, tc.exit, tc.timedOut, tc.backoff, tc.max)
			if got != tc.want || ok != tc.ok {
				t.Errorf("NextRetry = %v, %v; want %v, %v", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestNextUpstream(t *testing.T) {
	ups := []string{"rsync://a/x/", "rsync://b/x/", "rsync://c/x/"}
	tests := []struct {
		name   string
		ups    []string
		failed string
		want   string
	}{
		{"first attempt", ups, "", "rsync://a/x/"},
		{"after first", ups, "rsync://a/x/", "rsync://b/x/"},
		{"after middle", ups, "rsync://b/x/", "rsync://c/x/"},
		{"wraps", ups, "rsync://c/x/", "rsync://a/x/"},
		{"unknown (config changed)", ups, "rsync://gone/x/", "rsync://a/x/"},
		{"single upstream retried", ups[:1], "rsync://a/x/", "rsync://a/x/"},
		{"none", nil, "rsync://a/x/", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := NextUpstream(tc.ups, tc.failed); got != tc.want {
				t.Errorf("NextUpstream = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPlanRetry(t *testing.T) {
	m := mirror("debian", "0 */12 * * *")
	script := config.Mirror{ID: "ubuntu", Profile: "script", Script: "/root/archive.sh", Enabled: true, Schedule: "10 */6 * * *"}
	finished := time.Date(2026, 12, 2, 10, 0, 0, 0, time.FixedZone("IRST", 3*3600+1800))
	pol := RetryPolicy{Backoff: []time.Duration{15 * time.Minute, time.Hour}, MaxAttempts: 3}

	r, ok := PlanRetry(m, finished, 1, m.Upstreams[0], 10, false, pol)
	if !ok || r.Attempt != 2 || r.Upstream != m.Upstreams[1] || !r.NotBefore.Equal(finished.Add(15*time.Minute)) || r.NotBefore.Location() != time.UTC {
		t.Errorf("rsync retry 1: %+v %v", r, ok)
	}
	r, ok = PlanRetry(m, finished, 2, m.Upstreams[1], -1, true, pol)
	if !ok || r.Attempt != 3 || r.Upstream != m.Upstreams[0] || !r.NotBefore.Equal(finished.Add(time.Hour)) {
		t.Errorf("rsync retry 2 (timeout, wrap): %+v %v", r, ok)
	}
	if _, ok := PlanRetry(m, finished, 3, m.Upstreams[0], 10, false, pol); ok {
		t.Error("retry beyond max attempts")
	}
	if _, ok := PlanRetry(m, finished, 1, m.Upstreams[0], 1, false, pol); ok {
		t.Error("retry of a permanent failure")
	}
	r, ok = PlanRetry(script, finished, 1, "", 23, false, pol)
	if !ok || r.Upstream != "" || r.Attempt != 2 {
		t.Errorf("script retry: %+v %v", r, ok)
	}
}

func TestPolicyFrom(t *testing.T) {
	var g config.Global
	g.Limits.MaxAttempts = 4
	g.Limits.RetryBackoff = []config.Duration{{Duration: time.Minute}, {Duration: 2 * time.Minute}}
	p := PolicyFrom(g)
	if p.MaxAttempts != 4 || len(p.Backoff) != 2 || p.Backoff[1] != 2*time.Minute {
		t.Errorf("PolicyFrom = %+v", p)
	}
}
