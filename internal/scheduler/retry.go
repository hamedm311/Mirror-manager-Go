package scheduler

import (
	"slices"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/runner"
)

// RetryPolicy is limits.retry_backoff / limits.max_attempts.
type RetryPolicy struct {
	// Backoff[i] is the delay before attempt i+2; the last entry repeats.
	// Empty means DefaultBackoff.
	Backoff []time.Duration
	// MaxAttempts counts the first attempt; ≤ 0 means DefaultMaxAttempts.
	MaxAttempts int
}

// PolicyFrom builds a RetryPolicy from the global configuration.
func PolicyFrom(g config.Global) RetryPolicy {
	p := RetryPolicy{MaxAttempts: g.Limits.MaxAttempts}
	for _, b := range g.Limits.RetryBackoff {
		p.Backoff = append(p.Backoff, b.Duration)
	}
	return p
}

// NextRetry decides whether a finished attempt (1-based) is retried and
// after which delay. Only transient failures are retried: an rsync exit code
// in runner.IsTransient, or a whole-run timeout. Stops, shutdowns, preflight
// failures and every other exit code are not (callers pass timedOut=false
// and a non-transient exit code for those).
func NextRetry(attempt, exitCode int, timedOut bool, backoff []time.Duration, maxAttempts int) (time.Duration, bool) {
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxAttempts
	}
	attempt = max(attempt, 1)
	if attempt >= maxAttempts {
		return 0, false
	}
	if !timedOut && !runner.IsTransient(exitCode) {
		return 0, false
	}
	if len(backoff) == 0 {
		backoff = DefaultBackoff
	}
	d := backoff[min(attempt-1, len(backoff)-1)]
	return max(d, 0), true
}

// NextUpstream picks the upstream for a retry after failed did not work:
// the one after failed in the configured order, wrapping around. With an
// unknown or empty failed (first attempt) it returns the first upstream; it
// returns "" only when the list is empty. A single upstream is retried.
func NextUpstream(upstreams []string, failed string) string {
	if len(upstreams) == 0 {
		return ""
	}
	i := slices.Index(upstreams, failed)
	if i < 0 {
		return upstreams[0]
	}
	return upstreams[(i+1)%len(upstreams)]
}

// Retry is a planned retry run.
type Retry struct {
	Attempt   int       // attempt number of the retry run
	NotBefore time.Time // earliest start (runs.not_before)
	Upstream  string    // upstream to use (failover); "" for script mirrors
}

// PlanRetry combines NextRetry and NextUpstream for a finished attempt of m
// that used upstream. ok is false when no retry is due.
func PlanRetry(m config.Mirror, finished time.Time, attempt int, upstream string, exitCode int, timedOut bool, p RetryPolicy) (Retry, bool) {
	d, ok := NextRetry(attempt, exitCode, timedOut, p.Backoff, p.MaxAttempts)
	if !ok {
		return Retry{}, false
	}
	r := Retry{Attempt: max(attempt, 1) + 1, NotBefore: finished.UTC().Add(d)}
	if prof, ok := config.LookupProfile(m.Profile); !ok || !prof.Script {
		r.Upstream = NextUpstream(m.Upstreams, upstream)
	}
	return r, true
}
