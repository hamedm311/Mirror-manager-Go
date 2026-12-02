package health

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/volume"
)

// Checker runs health checks. The zero value is not usable: set Preflight
// (volume.Inspector.Preflight in production) and Lister.RsyncBin.
type Checker struct {
	// Preflight checks the mirror's volume and destination. Low free space
	// (volume.ErrLowSpace) is not treated as broken.
	Preflight func(vol config.Volume, dest string) error
	Lister    Lister
	Walk      WalkOptions
	Now       func() time.Time // default time.Now
}

// Input is one mirror to check plus its sync history.
type Input struct {
	Mirror              config.Mirror
	Volume              config.Volume
	LastSuccess         time.Time // zero = never/unknown
	ConsecutiveFailures int
}

// Result is the outcome of one check.
type Result struct {
	State       State
	Detail      string
	Sentinel    string    // relative path ("" = none found)
	Local       time.Time // zero = unknown
	Upstream    time.Time // zero = unknown
	UpstreamURL string    // the upstream that was compared ("" = none)
	Walk        WalkStats
	Took        time.Duration
}

// FirstRsyncUpstream is the upstream a check compares against: the mirror's
// first upstream when it is rsync:// ("" otherwise).
func FirstRsyncUpstream(m config.Mirror) string {
	if len(m.Upstreams) == 0 || !strings.HasPrefix(m.Upstreams[0], "rsync://") {
		return ""
	}
	return m.Upstreams[0]
}

// Check inspects one mirror. It never fails: every problem ends up in the
// verdict (broken / unknown) and its detail.
func (c *Checker) Check(ctx context.Context, in Input) Result {
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	start := time.Now()
	m := in.Mirror
	obs := Observation{
		MaxAge:              m.Health.MaxAge.Duration,
		LastSuccess:         in.LastSuccess,
		ConsecutiveFailures: in.ConsecutiveFailures,
	}
	var res Result
	if c.Preflight != nil {
		if err := c.Preflight(in.Volume, m.Path); err != nil && !errors.Is(err, volume.ErrLowSpace) {
			obs.VolumeErr = err
		}
	}
	if obs.VolumeErr == nil {
		s, ws, err := FindSentinel(ctx, m.Path, m.Health.Kind, m.Health.Sentinel, c.Walk)
		res.Walk = ws
		if err != nil {
			obs.LocalErr = err
		} else {
			obs.Local, obs.Sentinel = s.Mtime, s.Rel
			res.Sentinel, res.Local = s.Rel, s.Mtime
			if ws.Truncated != "" {
				obs.Sentinel += fmt.Sprintf(" (partial search: %s)", ws.Truncated)
			}
			if up := FirstRsyncUpstream(m); up == "" {
				obs.UpstreamErr = errors.New("mirror has no rsync:// upstream")
			} else {
				res.UpstreamURL = up
				e, err := c.Lister.Stat(ctx, up, s.Rel)
				if err != nil {
					obs.UpstreamErr = err
				} else {
					obs.Upstream, res.Upstream = e.Mtime, e.Mtime
				}
			}
		}
	}
	obs.Now = now()
	res.State, res.Detail = Evaluate(obs)
	res.Took = time.Since(start)
	return res
}
