package lock

import (
	"sort"
	"sync"
)

// Default caps, matching docs/ARCHITECTURE.md §4.
const (
	DefaultMaxGlobal      = 2
	DefaultMaxPerVolume   = 1
	DefaultMaxPerUpstream = 1
)

// Limits are the concurrency caps. A value <= 0 means the default.
type Limits struct {
	Global      int
	PerVolume   int
	PerUpstream int
}

func (l Limits) withDefaults() Limits {
	if l.Global <= 0 {
		l.Global = DefaultMaxGlobal
	}
	if l.PerVolume <= 0 {
		l.PerVolume = DefaultMaxPerVolume
	}
	if l.PerUpstream <= 0 {
		l.PerUpstream = DefaultMaxPerUpstream
	}
	return l
}

// Holder describes one admitted run.
type Holder struct {
	RunKey   string
	Volume   string
	Upstream string
}

// Limiter admits runs under global, per-volume and per-upstream caps. It is
// safe for concurrent use.
type Limiter struct {
	mu       sync.Mutex
	limits   Limits
	held     map[string]Holder // by run key
	volume   map[string]int
	upstream map[string]int
}

// NewLimiter returns a limiter with the given caps.
func NewLimiter(l Limits) *Limiter {
	return &Limiter{
		limits:   l.withDefaults(),
		held:     map[string]Holder{},
		volume:   map[string]int{},
		upstream: map[string]int{},
	}
}

// SetLimits changes the caps (config reload). Runs already admitted keep their
// slots; lower caps only affect future TryAcquire calls.
func (l *Limiter) SetLimits(lim Limits) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.limits = lim.withDefaults()
}

// Limits returns the effective caps.
func (l *Limiter) Limits() Limits {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.limits
}

// TryAcquire admits runKey if every cap has room and runKey is not already
// held. An empty volumeID or upstreamHost skips that dimension. On success it
// returns an idempotent release func; on failure nothing is held.
func (l *Limiter) TryAcquire(runKey, volumeID, upstreamHost string) (release func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if runKey == "" {
		return nil, false
	}
	if _, dup := l.held[runKey]; dup {
		return nil, false
	}
	if len(l.held) >= l.limits.Global {
		return nil, false
	}
	if volumeID != "" && l.volume[volumeID] >= l.limits.PerVolume {
		return nil, false
	}
	if upstreamHost != "" && l.upstream[upstreamHost] >= l.limits.PerUpstream {
		return nil, false
	}
	return l.admitLocked(runKey, volumeID, upstreamHost), true
}

// Admit records runKey as holding its slots without checking the caps (it
// may push a dimension above its cap). It is for runs that are already
// running and must be accounted for, such as a sync that outlived an agent
// restart: later TryAcquire calls then see the slots as taken. It fails only
// for an empty or already held runKey.
func (l *Limiter) Admit(runKey, volumeID, upstreamHost string) (release func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if runKey == "" {
		return nil, false
	}
	if _, dup := l.held[runKey]; dup {
		return nil, false
	}
	return l.admitLocked(runKey, volumeID, upstreamHost), true
}

// admitLocked takes the slots; l.mu must be held.
func (l *Limiter) admitLocked(runKey, volumeID, upstreamHost string) func() {
	h := Holder{RunKey: runKey, Volume: volumeID, Upstream: upstreamHost}
	l.held[runKey] = h
	if volumeID != "" {
		l.volume[volumeID]++
	}
	if upstreamHost != "" {
		l.upstream[upstreamHost]++
	}
	var once sync.Once
	return func() { once.Do(func() { l.release(h) }) }
}

func (l *Limiter) release(h Holder) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.held[h.RunKey]; !ok {
		return // cannot happen: release is guarded by sync.Once
	}
	delete(l.held, h.RunKey)
	decr(l.volume, h.Volume)
	decr(l.upstream, h.Upstream)
}

func decr(m map[string]int, k string) {
	if k == "" {
		return
	}
	if m[k] <= 1 {
		delete(m, k)
		return
	}
	m[k]--
}

// Snapshot returns the currently admitted runs sorted by run key (for the
// status API and the queue & locks page).
func (l *Limiter) Snapshot() []Holder {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Holder, 0, len(l.held))
	for _, h := range l.held {
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RunKey < out[j].RunKey })
	return out
}
