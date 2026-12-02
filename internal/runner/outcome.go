package runner

// Outcome is the terminal state of a run. The values equal the store's
// runs.state values so they can be written as is.
type Outcome string

// Outcomes (ARCHITECTURE §4).
const (
	Success     Outcome = "success"     // exit 0 and something changed
	NoChange    Outcome = "no_change"   // exit 0 and nothing changed
	Warn        Outcome = "warn"        // rsync exit 24: some files vanished
	Failed      Outcome = "failed"      // any other exit
	Interrupted Outcome = "interrupted" // killed by a signal, stopped, timed out, agent shutdown
)

// OK reports whether the outcome counts as a successful sync (trace file,
// last_success). Warn is not OK: it is reported, but the tree may be
// inconsistent until the next run.
func (o Outcome) OK() bool { return o == Success || o == NoChange }

// Classify maps a finished process to an outcome.
//
//   - interrupted: the process was stopped/timed out by the runner, or it
//     died from a signal (exitCode < 0);
//   - success / no_change: exit 0, decided by stats.Changed(). When no
//     --stats block was seen at all (scripts that run rsync without
//     --stats), exit 0 is success: "nothing changed" cannot be claimed
//     without evidence;
//   - warn: exit 24 (partial transfer due to vanished source files);
//   - failed: everything else.
func Classify(exitCode int, interrupted bool, stats Stats) Outcome {
	switch {
	case interrupted || exitCode < 0:
		return Interrupted
	case exitCode == 0:
		if stats.Found() && stats.Changed() == 0 {
			return NoChange
		}
		return Success
	case exitCode == 24:
		return Warn
	default:
		return Failed
	}
}

// transientExit are rsync exit codes worth retrying (possibly against the
// next upstream): 5 error starting client-server protocol, 10 socket I/O,
// 12 protocol data stream, 23 partial transfer due to error, 30 timeout in
// data send/receive, 35 timeout waiting for daemon connection.
var transientExit = map[int]bool{5: true, 10: true, 12: true, 23: true, 30: true, 35: true}

// IsTransient reports whether an rsync exit code denotes a transient failure
// that a retry may fix. A whole-run timeout is also transient but is not an
// exit code; callers check Result.TimedOut separately.
func IsTransient(exitCode int) bool { return transientExit[exitCode] }

// ExitMeaning returns rsync's description of an exit code ("" if unknown),
// for log lines and error summaries.
func ExitMeaning(code int) string {
	switch code {
	case 0:
		return "success"
	case 1:
		return "syntax or usage error"
	case 2:
		return "protocol incompatibility"
	case 3:
		return "errors selecting input/output files, dirs"
	case 4:
		return "requested action not supported"
	case 5:
		return "error starting client-server protocol"
	case 6:
		return "daemon unable to append to log-file"
	case 10:
		return "error in socket I/O"
	case 11:
		return "error in file I/O"
	case 12:
		return "error in rsync protocol data stream"
	case 13:
		return "errors with program diagnostics"
	case 14:
		return "error in IPC code"
	case 20:
		return "received SIGUSR1 or SIGINT"
	case 21:
		return "some error returned by waitpid()"
	case 22:
		return "error allocating core memory buffers"
	case 23:
		return "partial transfer due to error"
	case 24:
		return "partial transfer due to vanished source files"
	case 25:
		return "the --max-delete limit stopped deletions"
	case 30:
		return "timeout in data send/receive"
	case 35:
		return "timeout waiting for daemon connection"
	}
	return ""
}
