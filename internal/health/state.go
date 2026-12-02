package health

import (
	"fmt"
	"time"
)

// State is a mirror health verdict. The values equal the mirror_state.health
// column values of internal/store.
type State string

// Health states.
const (
	Healthy State = "healthy"
	Lagging State = "lagging"
	Stale   State = "stale"
	Broken  State = "broken"
	Unknown State = "unknown"
)

const (
	// DefaultMaxAge is used when Observation.MaxAge is zero (config always
	// fills it: 2× the schedule period, at least 6 h).
	DefaultMaxAge = 6 * time.Hour
	// StaleFailures is the number of consecutive failed syncs that makes a
	// mirror stale regardless of upstream.
	StaleFailures = 3
	// MtimeTolerance absorbs rounding between the local mtime and the
	// second-resolution time printed by rsync.
	MtimeTolerance = 2 * time.Second
)

// Observation is everything Evaluate decides on.
type Observation struct {
	Now    time.Time
	MaxAge time.Duration

	// VolumeErr is a volume / preflight failure (→ broken).
	VolumeErr error

	// Local is the local sentinel's mtime; zero when none was found.
	Local    time.Time
	Sentinel string // its path relative to the mirror root
	LocalErr error  // why no sentinel was found (detail only)

	// Upstream is the upstream sentinel's mtime; zero when unknown.
	Upstream    time.Time
	UpstreamErr error // why upstream is unknown (detail only)

	LastSuccess         time.Time // zero = never (or unknown)
	ConsecutiveFailures int
}

// Evaluate is the health state machine (pure). The returned detail is a
// short English explanation stored with the verdict.
func Evaluate(o Observation) (State, string) {
	maxAge := o.MaxAge
	if maxAge <= 0 {
		maxAge = DefaultMaxAge
	}
	if o.VolumeErr != nil {
		return Broken, "volume: " + o.VolumeErr.Error()
	}
	if o.ConsecutiveFailures >= StaleFailures {
		return Stale, fmt.Sprintf("%d consecutive failed syncs", o.ConsecutiveFailures)
	}
	successAge := time.Duration(-1) // unknown
	if !o.LastSuccess.IsZero() {
		successAge = o.Now.Sub(o.LastSuccess)
	}
	successOld := successAge > maxAge

	if o.Local.IsZero() {
		why := "no local sentinel"
		if o.LocalErr != nil {
			why += ": " + o.LocalErr.Error()
		}
		if successOld {
			return Stale, fmt.Sprintf("%s; last success %s ago > max_age %s", why, roundDur(successAge), roundDur(maxAge))
		}
		return Unknown, why
	}
	if o.Upstream.IsZero() {
		why := "upstream unknown"
		if o.UpstreamErr != nil {
			why += ": " + o.UpstreamErr.Error()
		}
		if successOld {
			return Stale, fmt.Sprintf("%s; last success %s ago > max_age %s", why, roundDur(successAge), roundDur(maxAge))
		}
		// A recent successful sync is not proof of freshness by itself.
		return Unknown, fmt.Sprintf("%s (local %s %s)", why, o.Sentinel, utc(o.Local))
	}

	behind := o.Upstream.Sub(o.Local)
	if behind <= MtimeTolerance {
		return Healthy, fmt.Sprintf("%s matches upstream (%s)", o.Sentinel, utc(o.Upstream))
	}
	// Upstream changed at o.Upstream at the latest, and we do not have it:
	// we have been behind for at least now-upstream.
	behindFor := o.Now.Sub(o.Upstream)
	detail := fmt.Sprintf("%s: upstream %s, local %s (behind %s)", o.Sentinel, utc(o.Upstream), utc(o.Local), roundDur(behind))
	switch {
	case behindFor > maxAge:
		return Stale, detail + fmt.Sprintf("; upstream changed %s ago > max_age %s", roundDur(behindFor), roundDur(maxAge))
	case successOld:
		return Stale, detail + fmt.Sprintf("; last success %s ago > max_age %s", roundDur(successAge), roundDur(maxAge))
	default:
		return Lagging, detail
	}
}

func utc(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05Z") }

func roundDur(d time.Duration) string {
	switch {
	case d >= time.Hour:
		return d.Round(time.Minute).String()
	case d >= time.Minute:
		return d.Round(time.Second).String()
	default:
		return d.String()
	}
}
