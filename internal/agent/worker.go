package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path/filepath"
	"slices"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/lock"
	"github.com/hamedm311/Mirror-manager-Go/internal/runner"
	"github.com/hamedm311/Mirror-manager-Go/internal/scheduler"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// maxErrorBytes bounds runs.error.
const maxErrorBytes = 4096

// claim is what accept acquired for one run.
type claim struct {
	mirror   config.Mirror
	volume   config.Volume
	upstream string
	release  func() // limiter slot
	held     *lock.Held
}

func (c *claim) free() {
	if c == nil {
		return
	}
	if c.held != nil {
		_ = c.held.Release()
	}
	if c.release != nil {
		c.release()
	}
}

// workerLoop claims queued runs whenever woken or every PollInterval.
func (a *Agent) workerLoop(ctx context.Context) {
	t := time.NewTicker(a.opts.PollInterval)
	defer t.Stop()
	for {
		a.dispatch(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-a.wake:
		}
	}
}

type cancelReq struct {
	id     int64
	reason string
}

// dispatch starts every queued run that is due and whose limiter slots and
// file locks are free. Runs of mirrors that are no longer configured, or are
// disabled/paused (except manual runs), are cancelled. In shadow mode
// nothing is started and every queued run is cancelled: in shadow mode new
// requests become shadow runs, so a queued run is a leftover from live mode
// (a retry or manual run before a rollback to shadow) that would otherwise
// start the moment shadow is switched off again. Running runs are left to
// finish (`mirrord ctl stop <id>`).
func (a *Agent) dispatch(ctx context.Context) {
	cfg := a.cfg.Load()
	if cfg.Global.Shadow {
		a.cancelQueuedInShadow(ctx)
		return
	}
	paused := map[string]bool{}
	if states, err := a.store.ListMirrorStates(ctx); err == nil {
		for _, s := range states {
			paused[s.MirrorID] = s.Paused
		}
	} else if ctx.Err() == nil {
		a.log.Error("dispatch: list mirror state", "err", err)
		return
	}
	for ctx.Err() == nil {
		var (
			pending *claim
			cancels []cancelReq
			waits   []cancelReq
		)
		run, found, err := a.store.ClaimNext(ctx, a.now().Unix(), func(r store.Run) bool {
			if pending != nil { // a failed earlier transaction attempt; never hold two
				pending.free()
				pending = nil
			}
			// No DB writes in here: we are inside ClaimNext's transaction.
			c, cancel, wait := a.tryClaim(cfg, r, paused)
			if cancel != "" {
				cancels = append(cancels, cancelReq{r.ID, cancel})
				return false
			}
			if wait != "" {
				waits = append(waits, cancelReq{r.ID, wait})
			}
			if c == nil {
				return false
			}
			pending = c
			return true
		})
		for _, c := range cancels {
			a.cancelQueued(c.id, c.reason)
		}
		for _, w := range waits {
			a.event(w.id, "warn", "waiting: "+w.reason)
		}
		if err != nil || !found {
			pending.free()
			if err != nil && ctx.Err() == nil {
				a.log.Error("dispatch: claim", "err", err)
			}
			return
		}
		a.start(run, pending, cfg)
	}
}

// tryClaim acquires the limiter slot and the file locks for r. It returns
// a nil claim when r must wait or be cancelled (cancel != ""); wait is a
// message to record once when r waits for a lock held outside this agent.
func (a *Agent) tryClaim(cfg *config.Config, r store.Run, paused map[string]bool) (c *claim, cancel, wait string) {
	m, ok := cfg.MirrorByID(r.MirrorID)
	switch {
	case !ok:
		return nil, "mirror is no longer configured", ""
	case !m.Enabled && r.Trigger != store.TriggerManual:
		return nil, "mirror is disabled", ""
	case paused[m.ID] && r.Trigger != store.TriggerManual:
		return nil, "mirror is paused", ""
	}
	vol, ok := cfg.Global.VolumeByID(m.Volume)
	if !ok {
		return nil, "volume " + m.Volume + " is not configured", ""
	}
	up := r.Upstream
	if p, _ := config.LookupProfile(m.Profile); p.Script {
		up = ""
	} else if !slices.Contains(m.Upstreams, up) {
		up = firstUpstream(m)
	}
	release, ok := a.limiter.TryAcquire(m.ID, vol.ID, upstreamHost(up))
	if !ok {
		return nil, "", ""
	}
	lockPath := filepath.Join(cfg.Global.RunDir, "locks", m.ID+".lock")
	held, err := lock.AcquireAll(lockPath, m.LegacyLock)
	if err != nil {
		release()
		a.mu.Lock()
		warned := a.lockWarned[r.ID]
		a.lockWarned[r.ID] = true
		a.mu.Unlock()
		if !warned {
			if errors.Is(err, lock.ErrLocked) {
				a.log.Info("run waits for a lock held elsewhere", "run", r.ID, "mirror", m.ID, "err", err)
			} else {
				a.log.Error("cannot take mirror lock", "run", r.ID, "mirror", m.ID, "err", err)
			}
			return nil, "", err.Error()
		}
		return nil, "", ""
	}
	return &claim{mirror: m, volume: vol, upstream: up, release: release, held: held}, "", ""
}

// upstreamHost is the limiter key of an upstream URL ("" for scripts).
func upstreamHost(u string) string {
	if u == "" {
		return ""
	}
	p, err := url.Parse(u)
	if err != nil {
		return u
	}
	return p.Hostname()
}

// cancelQueuedInShadow cancels every queued run (see dispatch).
func (a *Agent) cancelQueuedInShadow(ctx context.Context) {
	runs, err := a.store.ListActive(ctx)
	if err != nil {
		if ctx.Err() == nil {
			a.log.Error("dispatch: list active runs", "err", err)
		}
		return
	}
	for _, r := range runs {
		if r.State == store.StateQueued {
			a.cancelQueued(r.ID, "shadow mode (the old system runs the mirrors)")
		}
	}
}

func (a *Agent) cancelQueued(id int64, reason string) {
	if _, err := a.store.RequestStop(context.Background(), id, a.now().Unix()); err != nil {
		a.log.Error("cancel queued run", "run", id, "err", err)
		return
	}
	a.event(id, "warn", "cancelled: "+reason)
	a.log.Warn("queued run cancelled", "run", id, "reason", reason)
}

func (a *Agent) start(r store.Run, c *claim, cfg *config.Config) {
	ar := &activeRun{mirrorID: r.MirrorID, stop: make(chan struct{})}
	a.mu.Lock()
	a.active[r.ID] = ar
	delete(a.lockWarned, r.ID)
	a.mu.Unlock()
	a.workers.Add(1)
	go func() {
		defer a.workers.Done()
		defer func() {
			c.free()
			a.mu.Lock()
			delete(a.active, r.ID)
			a.mu.Unlock()
			a.nudge()
		}()
		a.execute(r, c, cfg, ar)
	}()
}

// LogPath returns the log file of run id started at t:
// state_dir/logs/runs/YYYY/MM/DD/run-<id>.log (UTC date).
func LogPath(stateDir string, id int64, t time.Time) string {
	t = t.UTC()
	return filepath.Join(stateDir, "logs", "runs", t.Format("2006"), t.Format("01"), t.Format("02"),
		fmt.Sprintf("run-%d.log", id))
}

// execute runs one claimed run to completion and records everything.
func (a *Agent) execute(r store.Run, c *claim, cfg *config.Config, ar *activeRun) {
	ctx := context.Background() // records must be written even during shutdown
	m := c.mirror
	started := time.Unix(r.StartedAt, 0)
	logPath := LogPath(a.stateDir, r.ID, started)
	log := a.log.With("run", r.ID, "mirror", m.ID)

	if err := a.store.MarkRunning(ctx, r.ID, 0, a.bootID, c.upstream, logPath); err != nil {
		log.Error("mark running", "err", err)
	}
	if c.upstream != r.Upstream && r.Upstream != "" {
		a.event(r.ID, "warn", fmt.Sprintf("upstream %s is no longer configured; using %s", r.Upstream, c.upstream))
	}

	fail := func(msg string) {
		log.Error("run failed before start", "err", msg)
		a.event(r.ID, "error", msg)
		now := a.now().Unix()
		if err := a.store.Finish(ctx, r.ID, store.RunResult{State: store.StateFailed, FinishedAt: now, Error: truncate(msg, maxErrorBytes)}); err != nil {
			log.Error("finish run", "err", err)
		}
		if err := a.store.RecordRunOutcome(ctx, m.ID, store.RunOutcome{At: now}); err != nil {
			log.Error("record outcome", "err", err)
		}
		// Pre-start failures are never retried: this is the final attempt.
		a.notifyRunFailed(m, r, store.StateFailed, -1, msg)
	}

	// An agent shutdown before the process started is not a failure of
	// the mirror (ARCHITECTURE §4: shutdown → interrupted, and the
	// consecutive-failure counter is left alone).
	interrupt := func(msg string) {
		log.Warn("run interrupted before start", "reason", msg)
		a.event(r.ID, "warn", msg)
		if err := a.store.Finish(ctx, r.ID, store.RunResult{State: store.StateInterrupted, FinishedAt: a.now().Unix(),
			Error: truncate(msg, maxErrorBytes)}); err != nil {
			log.Error("finish run", "err", err)
		}
	}
	const shutdownMsg = "interrupted by agent shutdown before the sync started"

	if a.runCtx.Err() != nil {
		interrupt(shutdownMsg)
		return
	}
	if err := a.insp.Preflight(c.volume, m.Path); err != nil {
		if a.runCtx.Err() != nil {
			interrupt(shutdownMsg + " (preflight: " + err.Error() + ")")
			return
		}
		fail("preflight: " + err.Error())
		return
	}
	argv, err := m.Argv(cfg.Global, c.upstream)
	if err != nil {
		fail("argv: " + err.Error())
		return
	}
	// A stop may have arrived between claim and now.
	if cur, err := a.store.GetRun(ctx, r.ID); err == nil && cur.StopRequested {
		ar.requestStop()
	}
	pollDone := make(chan struct{})
	defer close(pollDone)
	go a.pollStop(r.ID, ar, pollDone)

	timeout := m.Timeout.Duration
	if timeout <= 0 {
		timeout = config.DefaultTimeout
	}
	a.event(r.ID, "info", fmt.Sprintf("started attempt %d via %s", r.Attempt, orDash(c.upstream)))
	log.Info("run started", "attempt", r.Attempt, "upstream", c.upstream, "log", logPath)
	res, err := runner.Run(a.runCtx, runner.Spec{
		Argv:      argv,
		Dir:       "/",
		LogPath:   logPath,
		Stop:      ar.stop,
		Timeout:   timeout,
		StopGrace: cfg.Global.Limits.StopGrace.Duration,
		Logger:    log,
		OnStart: func(pid int) {
			if err := a.store.MarkRunning(ctx, r.ID, pid, a.bootID, c.upstream, logPath); err != nil {
				log.Error("mark running", "pid", pid, "err", err)
			}
		},
	})
	if err != nil {
		if a.runCtx.Err() != nil || errors.Is(err, context.Canceled) {
			interrupt(shutdownMsg + " (" + err.Error() + ")")
			return
		}
		fail("start: " + err.Error())
		return
	}
	a.finishRun(r, c, res, log)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// pollStop closes the run's stop channel when stop_requested is set in the
// DB (backup path; the API closes it directly).
func (a *Agent) pollStop(id int64, ar *activeRun, done <-chan struct{}) {
	t := time.NewTicker(a.opts.StopPoll)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
		}
		if r, err := a.store.GetRun(context.Background(), id); err == nil && r.StopRequested {
			ar.requestStop()
			return
		}
	}
}

// finishRun records the result, updates mirror_state, writes the trace and
// plans a retry.
func (a *Agent) finishRun(r store.Run, c *claim, res runner.Result, log *slog.Logger) {
	ctx := context.Background()
	m := c.mirror
	finished := a.now() // the agent clock (injectable) drives every stored time
	rr := store.RunResult{
		State:            string(res.Outcome),
		FinishedAt:       finished.Unix(),
		BytesTransferred: res.Stats.TransferredSize,
		FilesTransferred: res.Stats.FilesTransferred,
		FilesDeleted:     res.Stats.FilesDeleted,
		TotalSize:        res.Stats.TotalSize,
		TotalFiles:       res.Stats.FilesTotal,
		Error:            res.ErrorSummary(maxErrorBytes),
	}
	if res.ExitCode >= 0 {
		ec := int64(res.ExitCode)
		rr.ExitCode = &ec
	}
	if err := a.store.Finish(ctx, r.ID, rr); err != nil {
		log.Error("finish run", "err", err)
	}
	if res.LogErr != nil {
		a.event(r.ID, "warn", "log write error: "+res.LogErr.Error())
	}
	log.Info("run finished", "outcome", res.Outcome, "exit", res.ExitCode, "duration", res.Duration().String(),
		"changed", res.Stats.Changed())

	// Operator stops and agent shutdowns are not failures of the mirror.
	if !res.Stopped && !res.Canceled {
		success := res.Outcome.OK() || res.Outcome == runner.Warn
		o := store.RunOutcome{At: finished.Unix(), Success: success, Changed: res.Stats.Changed() > 0}
		if success {
			o.SizeBytes, o.SizeFiles = res.Stats.TotalSize, res.Stats.FilesTotal
		}
		if err := a.store.RecordRunOutcome(ctx, m.ID, o); err != nil {
			log.Error("record outcome", "err", err)
		}
	}
	if res.Outcome.OK() && m.Trace != nil {
		if err := runner.WriteTrace(m.Path, m.Trace, finished); err != nil {
			a.event(r.ID, "warn", "trace: "+err.Error())
			log.Warn("write trace", "err", err)
		}
	}
	switch {
	case res.Stopped:
		a.event(r.ID, "warn", "stopped on request")
		return
	case res.Canceled:
		a.event(r.ID, "warn", "interrupted by agent shutdown")
		return
	case res.Outcome.OK() || res.Outcome == runner.Warn:
		a.requestHealth(m.ID) // judge freshness against upstream right away
		a.requestSite(false)  // debounced public site rebuild
		return
	}
	exit := res.ExitCode
	if exit < 0 {
		exit = -1
	}
	final := func() { a.notifyRunFailed(m, r, string(res.Outcome), exit, rr.Error) }
	cfg := a.cfg.Load()
	cur, ok := cfg.MirrorByID(m.ID)
	if !ok || !cur.Enabled || cfg.Global.Shadow { // no retry after a switch to shadow mode
		final()
		return
	}
	rt, ok := scheduler.PlanRetry(cur, finished, r.Attempt, c.upstream, exit, res.TimedOut, scheduler.PolicyFrom(cfg.Global))
	if !ok {
		final()
		return
	}
	id, err := a.store.Enqueue(ctx, store.NewRun{
		MirrorID: m.ID, Trigger: store.TriggerRetry, Attempt: rt.Attempt, Priority: cur.Priority,
		Upstream: rt.Upstream, QueuedAt: a.now().Unix(), NotBefore: rt.NotBefore.Unix(), RequestedBy: "retry",
	})
	if err != nil {
		if !errors.Is(err, store.ErrAlreadyActive) {
			log.Error("enqueue retry", "err", err)
			final()
		}
		return
	}
	msg := fmt.Sprintf("retry #%d (run %d) at %s via %s", rt.Attempt, id, rt.NotBefore.UTC().Format(time.RFC3339), orDash(rt.Upstream))
	a.event(r.ID, "info", msg)
	a.event(id, "info", fmt.Sprintf("retry of run %d (%s)", r.ID, res.Outcome))
	log.Info("retry planned", "retry_run", id, "attempt", rt.Attempt, "not_before", rt.NotBefore, "upstream", rt.Upstream)
}
