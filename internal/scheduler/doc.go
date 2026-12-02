// Package scheduler holds the agent's pure scheduling logic: no clock reads,
// no I/O, every time is passed in.
//
//   - Next computes a mirror's next fire with the robfig/cron standard
//     5-field parser in UTC (via config.ParseSchedule: Sunday is 0 or 7,
//     descriptors and impossible dates are rejected by config validation).
//   - Decide evaluates all mirrors at "now" (the agent calls it on start and
//     every 30 s): disabled and paused mirrors are ignored, the next fire is
//     always computed from now, missed fires collapse into one run only if
//     the latest is younger than the misfire window (else they are skipped
//     and reported), a mirror with a queued/running run never gets a second
//     one, and in shadow mode enqueue decisions are marked shadow.
//   - NextRetry / NextUpstream / PlanRetry plan retries of transient
//     failures with backoff and upstream failover.
package scheduler
