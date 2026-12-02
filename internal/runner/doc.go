// Package runner executes one sync process (rsync or an allow-listed
// script) for the agent.
//
// Run starts the argv directly (no shell) in a new process group with a
// fixed environment (TZ=UTC, LC_ALL=C, minimal PATH), streams combined
// stdout/stderr line by line into the run log (lines capped at 64 KiB,
// nothing but a short tail kept in memory) and feeds every line to a
// constant-memory --stats parser. Stop, timeout and context cancellation
// send SIGTERM to the whole process group and SIGKILL after the grace
// period; when the leader exits, any process left in its group is killed
// too. The leader is detected with waitid(WNOWAIT) so its pid (the group
// id) cannot be recycled while the group is signalled.
//
// Classify maps exit status and stats to the run outcome (success,
// no_change, warn, failed, interrupted; ARCHITECTURE.md §4), IsTransient
// tells the scheduler which rsync exit codes are worth a retry, and
// WriteTrace writes the Debian/Ubuntu trace file atomically after a
// successful run.
package runner
