package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/health"
	"github.com/hamedm311/Mirror-manager-Go/internal/notify"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
	"github.com/hamedm311/Mirror-manager-Go/internal/volume"
)

// notifyTimeout bounds one whole notification (dedup, store, every channel).
const notifyTimeout = 2 * time.Minute

// setNotifier (re)builds the notifier from cfg, re-reading the secret
// files. A channel whose secret is unusable is disabled and reported in
// /v1/status warnings; the others keep working.
func (a *Agent) setNotifier(cfg *config.Config) {
	o := a.opts.Notify
	o.Store, o.Now, o.Logger = a.store, a.opts.Now, a.log
	n, err := notify.New(cfg.Global.Notify, o)
	msg := ""
	if err != nil {
		msg = err.Error()
		a.log.Error("notification channels", "err", err)
	}
	a.notifyErr.Store(&msg)
	a.notifier.Store(n)
}

func (a *Agent) notifyProblem() string {
	if p := a.notifyErr.Load(); p != nil {
		return *p
	}
	return ""
}

// sendNotification delivers ev synchronously (health and volume loops,
// which need the stored row before their next decision).
func (a *Agent) sendNotification(ctx context.Context, ev notify.Event) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), notifyTimeout)
	defer cancel()
	if _, err := a.notifier.Load().Notify(ctx, ev); err != nil {
		a.log.Error("notify", "event", ev.Kind, "subject", ev.Subject, "err", err)
	}
}

// notifyAsync delivers ev in the background (run workers must not hold
// their limiter slot while a channel times out). Run waits for it.
func (a *Agent) notifyAsync(ev notify.Event) {
	a.bg.Add(1)
	go func() {
		defer a.bg.Done()
		a.sendNotification(context.Background(), ev)
	}()
}

// notifyRunFailed reports a run that failed and will not be retried.
func (a *Agent) notifyRunFailed(m config.Mirror, r store.Run, outcome string, exit int, errText string) {
	detail := fmt.Sprintf("run %d, attempt %d: %s", r.ID, r.Attempt, outcome)
	if exit >= 0 {
		detail += fmt.Sprintf(" (exit %d)", exit)
	}
	if errText != "" {
		detail += ": " + truncate(errText, 300)
	}
	ev := notify.Event{Kind: notify.RunFailed, Subject: m.ID, Name: m.Name, Detail: detail}
	if st, err := a.store.GetMirrorState(context.Background(), m.ID); err == nil && st.LastSuccessAt > 0 {
		ev.ClearedAt = time.Unix(st.LastSuccessAt, 0)
	}
	a.notifyAsync(ev)
}

// ---- health ----

// requestHealth queues a health check of one mirror (after a successful
// sync); the health loop runs it soon, still one mirror at a time.
func (a *Agent) requestHealth(id string) {
	a.mu.Lock()
	a.healthPending[id] = true
	a.mu.Unlock()
	select {
	case a.healthWake <- struct{}{}:
	default:
	}
}

func (a *Agent) healthInterval() time.Duration {
	if a.opts.HealthInterval > 0 {
		return a.opts.HealthInterval
	}
	if d := a.cfg.Load().Global.Health.Interval.Duration; d > 0 {
		return d
	}
	return time.Hour
}

// healthLoop runs a full pass over the enabled mirrors every health
// interval (first one HealthStartDelay after start) and the post-sync
// checks in between. It is the only goroutine running checks, so at most
// one mirror is checked at a time.
func (a *Agent) healthLoop(ctx context.Context) {
	t := time.NewTimer(a.opts.HealthStartDelay)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.healthWake:
			a.runHealthRequests(ctx)
		case <-t.C:
			a.healthPass(ctx)
			t.Reset(a.healthInterval())
		}
	}
}

func (a *Agent) healthPass(ctx context.Context) {
	cfg := a.cfg.Load()
	start := a.now()
	n := 0
	for _, m := range cfg.Mirrors {
		if ctx.Err() != nil {
			return
		}
		if !m.Enabled {
			continue
		}
		a.CheckHealth(ctx, m.ID)
		n++
		a.runHealthRequests(ctx) // post-sync checks do not wait for the pass
	}
	a.log.Info("health pass done", "mirrors", n, "took", a.now().Sub(start).Round(time.Second).String())
}

func (a *Agent) runHealthRequests(ctx context.Context) {
	a.mu.Lock()
	ids := make([]string, 0, len(a.healthPending))
	for id := range a.healthPending {
		ids = append(ids, id)
	}
	clear(a.healthPending)
	a.mu.Unlock()
	slices.Sort(ids)
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		a.CheckHealth(ctx, id)
	}
}

// CheckHealth checks one configured mirror now, records the verdict
// (health_checks row, mirror_state.health) and sends mirror_stale /
// mirror_recovered notifications. Stale/broken is re-notified on every
// check and dedup decides (so it repeats once per dedup_window while the
// problem lasts); paused mirrors are recorded but not notified. A recovery
// is sent when the mirror is healthy again after a notified stale/broken.
func (a *Agent) CheckHealth(ctx context.Context, mirrorID string) (health.Result, error) {
	cfg := a.cfg.Load()
	m, ok := cfg.MirrorByID(mirrorID)
	if !ok {
		return health.Result{}, fmt.Errorf("health: unknown mirror %q", mirrorID)
	}
	vol, _ := cfg.Global.VolumeByID(m.Volume) // validated; a zero volume fails preflight
	st, err := a.store.GetMirrorState(ctx, m.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return health.Result{}, err
	}
	in := health.Input{Mirror: m, Volume: vol, ConsecutiveFailures: st.ConsecutiveFailures}
	if st.LastSuccessAt > 0 {
		in.LastSuccess = time.Unix(st.LastSuccessAt, 0)
	}
	chk := health.Checker{
		Preflight: a.insp.Preflight,
		Lister:    health.Lister{RsyncBin: cfg.Global.RsyncBin, Run: a.opts.HealthRunner},
		Now:       a.now,
	}
	res := chk.Check(ctx, in)
	if ctx.Err() != nil {
		return res, ctx.Err() // cancelled mid-check: the verdict is meaningless
	}
	log := a.log.With("mirror", m.ID)
	now := a.now().Unix()
	hc := store.HealthCheck{MirrorID: m.ID, TS: now, State: string(res.State), Detail: truncate(res.Detail, 1000)}
	if !res.Local.IsZero() {
		hc.LocalMtime = res.Local.Unix()
	}
	if !res.Upstream.IsZero() {
		hc.UpstreamMtime = res.Upstream.Unix()
	}
	if _, err := a.store.InsertHealthCheck(ctx, hc); err != nil {
		return res, err
	}
	if err := a.store.UpdateHealth(ctx, m.ID, string(res.State), hc.Detail, now); err != nil {
		return res, err
	}
	if st.Health != string(res.State) {
		log.Info("health changed", "from", st.Health, "to", res.State, "detail", res.Detail)
	} else {
		log.Debug("health checked", "state", res.State, "detail", res.Detail, "took", res.Took)
	}
	switch res.State {
	case health.Stale, health.Broken:
		if st.Paused {
			break
		}
		sev := notify.Warn
		if res.State == health.Broken {
			sev = notify.Crit
		}
		a.sendNotification(ctx, notify.Event{Kind: notify.MirrorStale, Subject: m.ID, Name: m.Name,
			Severity: sev, State: string(res.State), Detail: res.Detail})
	case health.Healthy:
		out, err := a.notifier.Load().Outstanding(ctx, m.ID)
		if err != nil {
			log.Error("health: recovery lookup", "err", err)
		} else if out {
			a.sendNotification(ctx, notify.Event{Kind: notify.MirrorRecovered, Subject: m.ID, Name: m.Name, Detail: res.Detail})
		}
	}
	return res, nil
}

// ---- volumes ----

// volumeLoop samples every configured volume VolumeStartDelay after start
// and then every VolumeInterval.
func (a *Agent) volumeLoop(ctx context.Context) {
	t := time.NewTimer(max(a.opts.VolumeStartDelay, 0))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		a.SampleVolumes(ctx)
		t.Reset(a.opts.VolumeInterval)
	}
}

// SampleVolumes records the state of every configured volume (volumes row
// and, when mounted, a volume_samples point) and notifies volume_unmounted
// (not mounted, or a different filesystem), volume_low (warn_pct /
// crit_pct reached, or below min_free) and volume_recovered (healthy again
// after one of those).
func (a *Agent) SampleVolumes(ctx context.Context) {
	cfg := a.cfg.Load()
	for _, v := range cfg.Global.Volumes {
		if ctx.Err() != nil {
			return
		}
		s := a.insp.Sample(v)
		now := a.now().Unix()
		row := store.VolumeRow{ID: v.ID, Mount: v.Mount, UUID: s.UUID, Mounted: s.Mounted, OK: s.OK,
			Detail: s.Detail, TotalBytes: int64(s.Total), FreeBytes: int64(s.Free), CheckedAt: now}
		if err := a.store.UpsertVolume(ctx, row); err != nil {
			a.log.Error("volume sample", "volume", v.ID, "err", err)
			continue
		}
		if s.Mounted && s.Total > 0 {
			if err := a.store.AddVolumeSample(ctx, store.VolumeSample{VolumeID: v.ID, TS: now,
				TotalBytes: int64(s.Total), FreeBytes: int64(s.Free)}); err != nil {
				a.log.Error("volume sample", "volume", v.ID, "err", err)
			}
		}
		a.mu.Lock()
		warnOpts := len(s.MissingOpts) > 0 && !a.optsWarned[v.ID]
		if a.optsWarned == nil {
			a.optsWarned = map[string]bool{}
		}
		a.optsWarned[v.ID] = len(s.MissingOpts) > 0
		a.mu.Unlock()
		if warnOpts {
			a.log.Warn("volume mounted without hardening options; add them to its fstab line (RUNBOOK)",
				"volume", v.ID, "mount", v.Mount, "missing", strings.Join(s.MissingOpts, ","))
		}
		name := v.ID + " (" + v.Mount + ")"
		switch {
		case !s.Mounted || errors.Is(s.Err, volume.ErrNotMounted) || errors.Is(s.Err, volume.ErrWrongFilesystem):
			a.sendNotification(ctx, notify.Event{Kind: notify.VolumeUnmounted, Subject: v.ID, Name: name,
				Severity: notify.Crit, Detail: s.Detail})
		case s.Level == volume.LevelWarn || s.Level == volume.LevelCrit:
			detail := fmt.Sprintf("%.1f%% used, %s free of %s", s.UsedPct, config.Size(s.Free), config.Size(s.Total))
			if s.Err != nil {
				detail += "; " + s.Detail
			}
			a.sendNotification(ctx, notify.Event{Kind: notify.VolumeLow, Subject: v.ID, Name: name,
				Severity: s.Level, Detail: detail})
		default:
			a.volumeRecovered(ctx, v.ID, name, fmt.Sprintf("%.1f%% used, %s free", s.UsedPct, config.Size(s.Free)))
		}
	}
}

// volumeRecovered sends volume_recovered when a volume_unmounted or
// volume_low of the volume is outstanding (notified and not yet followed by
// a recovery); the recovery also resets their dedup, so a new incident is
// reported at once.
func (a *Agent) volumeRecovered(ctx context.Context, id, name, detail string) {
	n := a.notifier.Load()
	for _, kind := range []string{notify.VolumeUnmounted, notify.VolumeLow} {
		out, err := n.OutstandingKind(ctx, kind, id)
		if err != nil {
			a.log.Error("volume: recovery lookup", "volume", id, "err", err)
			return
		}
		if out {
			a.log.Info("volume recovered", "volume", id, "after", kind)
			a.sendNotification(ctx, notify.Event{Kind: notify.VolumeRecovered, Subject: id, Name: name, Detail: detail})
			return
		}
	}
}
