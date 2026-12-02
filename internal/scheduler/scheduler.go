package scheduler

import (
	"errors"
	"fmt"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

// Defaults, equal to the config defaults (internal/config/load.go). They
// apply when an Options / RetryPolicy field is zero, e.g. in tests or when
// a Global was not passed through config.ApplyDefaults.
const (
	DefaultMisfireWindow = 30 * time.Minute
	DefaultSlack         = 90 * time.Second // 3 ticks of 30 s
	DefaultMaxAttempts   = 2
	DefaultPriority      = config.DefaultPriority
)

// DefaultBackoff is the retry delay list used when none is configured.
var DefaultBackoff = []time.Duration{15 * time.Minute, 60 * time.Minute}

// maxFireScan bounds the loop that looks for the latest fire inside the
// misfire window (a per-minute schedule with a one-week window is ~10k).
const maxFireScan = 20000

// ErrNeverFires is returned (wrapped) for schedules without a future fire.
// config validation rejects them, so this is only a safety net.
var ErrNeverFires = errors.New("schedule never fires")

// Next returns the first fire of m.Schedule strictly after after, in UTC.
func Next(m config.Mirror, after time.Time) (time.Time, error) {
	s, err := config.ParseSchedule(m.Schedule)
	if err != nil {
		return time.Time{}, fmt.Errorf("mirror %q: %w", m.ID, err)
	}
	n := s.Next(after.UTC())
	if n.IsZero() {
		return time.Time{}, fmt.Errorf("mirror %q: %q: %w", m.ID, m.Schedule, ErrNeverFires)
	}
	return n, nil
}

// Action is what the agent should do for one mirror on this tick.
type Action int

// Actions.
const (
	// None: nothing is due. Persist NextRun.
	None Action = iota
	// Enqueue: insert one run (trigger "schedule", or "shadow" when
	// Decision.Shadow). Persist NextRun.
	Enqueue
	// Skip: a fire was due but is dropped; log Reason. Persist NextRun.
	Skip
)

func (a Action) String() string {
	switch a {
	case None:
		return "none"
	case Enqueue:
		return "enqueue"
	case Skip:
		return "skip"
	}
	return fmt.Sprintf("Action(%d)", int(a))
}

// Reason explains a decision; it is meant for logs and run events.
type Reason string

// Reasons.
const (
	ReasonWaiting     Reason = "waiting"      // None: next fire is in the future
	ReasonFirstSeen   Reason = "first_seen"   // None: no previous next_run_at, start counting from now (no catch-up)
	ReasonDisabled    Reason = "disabled"     // None: enabled: false
	ReasonPaused      Reason = "paused"       // None: operator paused the mirror
	ReasonSchedule    Reason = "schedule"     // Enqueue: fire due, on time (late ≤ Slack)
	ReasonMisfire     Reason = "misfire"      // Enqueue: fire missed (agent down/busy) but younger than the misfire window; all missed fires collapse into this one run
	ReasonMissed      Reason = "missed"       // Skip: the missed fires are all older than the misfire window
	ReasonActive      Reason = "active"       // Skip: a run is already queued or running
	ReasonBadSchedule Reason = "bad_schedule" // Skip: schedule does not parse / never fires (Decision.Err)
)

// State is the runtime state of one mirror as the agent knows it.
type State struct {
	Paused bool
	// Active: a run of this mirror is queued or running.
	Active bool
	// NextRunAt is the fire computed by the previous Decide (persisted as
	// mirror_state.next_run_at). Zero means "never evaluated": the mirror
	// starts counting from now, no catch-up.
	NextRunAt time.Time
}

// Options configure Decide.
type Options struct {
	// MisfireWindow: a missed fire younger than this still triggers one
	// run; 0 means DefaultMisfireWindow.
	MisfireWindow time.Duration
	// Slack: lateness up to which an enqueue is reported as an on-time
	// "schedule" instead of a "misfire"; 0 means DefaultSlack. It only
	// changes Reason, never what is enqueued.
	Slack time.Duration
	// Shadow (global shadow: true) marks every enqueue decision as shadow:
	// the agent records it as a run with state "shadow" and never executes.
	Shadow bool
}

// OptionsFrom builds Options from the global configuration.
func OptionsFrom(g config.Global) Options {
	return Options{MisfireWindow: g.Limits.MisfireWindow.Duration, Shadow: g.Shadow}
}

// Decision is the outcome of Decide for one mirror.
type Decision struct {
	MirrorID string
	Action   Action
	Reason   Reason
	// Fire is the due fire this decision is about (Enqueue: the latest fire
	// inside the misfire window; Skip/missed: the first missed fire; Skip/
	// active: the due fire that is dropped). Zero for None.
	Fire time.Time
	// Late is now - Fire for Enqueue and Skip decisions.
	Late time.Duration
	// NextRun is the next fire strictly after now, to persist as
	// next_run_at. Zero for disabled/paused mirrors and bad schedules.
	NextRun  time.Time
	Priority int
	Shadow   bool
	Err      error
}

// Decide evaluates every mirror at now and returns one Decision per mirror,
// in input order. It is pure: same inputs, same output, no clock reads.
//
// Rules (ARCHITECTURE.md §4): only enabled, non-paused mirrors are
// considered; the next fire is always computed from now, so after downtime
// the missed fires collapse into at most one run, and only if the latest
// missed fire is younger than the misfire window; a mirror with a queued or
// running run never gets a second one.
func Decide(now time.Time, mirrors []config.Mirror, state map[string]State, opt Options) []Decision {
	now = now.UTC()
	window := opt.MisfireWindow
	if window <= 0 {
		window = DefaultMisfireWindow
	}
	slack := opt.Slack
	if slack <= 0 {
		slack = DefaultSlack
	}
	out := make([]Decision, 0, len(mirrors))
	for _, m := range mirrors {
		out = append(out, decideOne(now, m, state[m.ID], window, slack, opt.Shadow))
	}
	return out
}

func decideOne(now time.Time, m config.Mirror, st State, window, slack time.Duration, shadow bool) Decision {
	d := Decision{MirrorID: m.ID, Priority: m.Priority}
	if d.Priority == 0 {
		d.Priority = DefaultPriority
	}
	switch {
	case !m.Enabled:
		d.Reason = ReasonDisabled
		return d
	case st.Paused:
		d.Reason = ReasonPaused
		return d
	}
	s, err := config.ParseSchedule(m.Schedule)
	if err != nil {
		d.Action, d.Reason, d.Err = Skip, ReasonBadSchedule, fmt.Errorf("mirror %q: %w", m.ID, err)
		return d
	}
	d.NextRun = s.Next(now)
	if d.NextRun.IsZero() {
		d.Action, d.Reason = Skip, ReasonBadSchedule
		d.Err = fmt.Errorf("mirror %q: %q: %w", m.ID, m.Schedule, ErrNeverFires)
		return d
	}
	prev := st.NextRunAt.UTC()
	switch {
	case st.NextRunAt.IsZero():
		d.Reason = ReasonFirstSeen
		return d
	case prev.After(now):
		d.Reason = ReasonWaiting
		return d
	}

	// A fire was due at prev (≤ now). Look for fires f with prev ≤ f ≤ now
	// and now - f < window. robfig's Next(t) is strictly after t at second
	// resolution, hence the one-second step back.
	from := prev.Add(-time.Second)
	if ws := now.Add(-window); ws.After(from) {
		from = ws
	}
	fire := s.Next(from)
	if fire.IsZero() || fire.After(now) {
		d.Action, d.Reason, d.Fire, d.Late = Skip, ReasonMissed, prev, now.Sub(prev)
		return d
	}
	for range maxFireScan { // latest fire ≤ now: the one run stands for all of them
		n := s.Next(fire)
		if n.IsZero() || n.After(now) {
			break
		}
		fire = n
	}
	d.Fire, d.Late = fire, now.Sub(fire)
	if st.Active {
		d.Action, d.Reason = Skip, ReasonActive
		return d
	}
	d.Action, d.Reason, d.Shadow = Enqueue, ReasonSchedule, shadow
	if d.Late > slack {
		d.Reason = ReasonMisfire
	}
	return d
}

// Enqueues returns the decisions with Action Enqueue.
func Enqueues(ds []Decision) []Decision {
	var out []Decision
	for _, d := range ds {
		if d.Action == Enqueue {
			out = append(out, d)
		}
	}
	return out
}
