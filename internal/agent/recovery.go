package agent

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/lock"
	"github.com/hamedm311/Mirror-manager-Go/internal/runner"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// orphan is a sync process left running by a previous agent.
type orphan struct {
	run   store.Run
	argv0 string // expected program, used to recognise the pid (never "")
	free  func() // releases the limiter slot and the file locks (idempotent)

	stopOnce sync.Once
}

// recover runs once at start. Runs left "running" by a previous agent become
// interrupted when the host rebooted (different boot id), no pid was
// recorded, or the process is gone. A process that is still alive in this
// boot (the agent restarted while its sync survived) keeps the run
// "running": its limiter slot and file locks (mirror lock and legacy cron
// lock, which died with the old agent) are taken again and held until it
// exits, then the run is recorded as interrupted. So neither a second
// mirrord sync nor the old cron job can start next to it, and the volume /
// upstream / global caps keep counting it.
//
// A run whose mirror is no longer configured cannot be recognised (the
// expected program is unknown, so a reused pid would pass): it is recorded
// as interrupted instead of being watched.
func (a *Agent) recover(ctx context.Context) error {
	cfg := a.cfg.Load()
	active, err := a.store.ListActive(ctx)
	if err != nil {
		return err
	}
	argv0 := map[int]string{}
	for _, r := range active {
		if r.State == store.StateRunning && r.PID > 0 {
			argv0[r.PID] = expectedArgv0(cfg, r.MirrorID)
		}
	}
	interrupted, alive, err := a.store.RecoverInterrupted(ctx, a.bootID, a.now().Unix(), func(pid int) bool {
		a0 := argv0[pid]
		if a0 == "" {
			return false // cannot verify the identity of the pid
		}
		return a.opts.IsAlive(pid, a0)
	})
	if err != nil {
		return err
	}
	for _, id := range interrupted {
		a.event(id, "warn", "interrupted: the agent restarted while the run was active")
		a.log.Warn("run interrupted by agent restart", "run", id)
	}
	for _, r := range alive {
		o := &orphan{run: r, argv0: argv0[r.PID]}
		o.free = a.adoptSlots(cfg, r)
		a.log.Warn("sync process from a previous agent is still running; watching it", "run", r.ID, "mirror", r.MirrorID, "pid", r.PID)
		a.event(r.ID, "warn", "agent restarted; the sync process is still running and is watched until it exits")
		a.mu.Lock()
		a.orphans[r.ID] = o
		a.mu.Unlock()
		a.workers.Add(1)
		go a.watchOrphan(o)
	}
	return nil
}

// adoptSlots takes the limiter slot (ignoring the caps: the sync is already
// running) and the mirror + legacy file locks for an orphaned run. A lock
// that cannot be taken is reported loudly: something else (the cron job)
// already overlaps with the orphan. The returned func releases what was
// taken; it is idempotent.
func (a *Agent) adoptSlots(cfg *config.Config, r store.Run) func() {
	m, ok := cfg.MirrorByID(r.MirrorID)
	if !ok {
		return func() {}
	}
	var volID string
	if v, ok := cfg.Global.VolumeByID(m.Volume); ok {
		volID = v.ID
	}
	up := r.Upstream
	if p, _ := config.LookupProfile(m.Profile); p.Script {
		up = ""
	}
	release, ok := a.limiter.Admit(m.ID, volID, upstreamHost(up))
	if !ok {
		release = func() {}
		a.log.Error("orphaned run: limiter slot already held", "run", r.ID, "mirror", m.ID)
	}
	lockPath := filepath.Join(cfg.Global.RunDir, "locks", m.ID+".lock")
	held, err := lock.AcquireAll(lockPath, m.LegacyLock)
	if err != nil {
		msg := "could not re-take the sync locks of the surviving process: " + err.Error()
		if errors.Is(err, lock.ErrLocked) {
			msg += " (another process, e.g. the old cron job, holds it and may overlap with this sync)"
		}
		a.log.Error("orphaned run: "+msg, "run", r.ID, "mirror", m.ID)
		a.event(r.ID, "error", msg)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			if held != nil {
				if err := held.Release(); err != nil {
					a.log.Warn("orphaned run: release locks", "run", r.ID, "err", err)
				}
			}
			release()
		})
	}
}

// expectedArgv0 is the program a sync of mirror id runs (rsync or script);
// "" when the mirror is not configured.
func expectedArgv0(cfg *config.Config, id string) string {
	m, ok := cfg.MirrorByID(id)
	if !ok {
		return ""
	}
	if p, _ := config.LookupProfile(m.Profile); p.Script {
		return m.Script
	}
	if cfg.Global.RsyncBin != "" {
		return cfg.Global.RsyncBin
	}
	return config.DefaultRsyncBin
}

// watchOrphan polls a process left by a previous agent until it exits (then
// its slots are released and the run becomes interrupted) or the agent
// shuts down (the run stays running and the next start recovers it again;
// the locks are released here and taken again by that start).
func (a *Agent) watchOrphan(o *orphan) {
	defer a.workers.Done()
	defer o.free()
	r := o.run
	t := time.NewTicker(a.opts.OrphanPoll)
	defer t.Stop()
	for {
		select {
		case <-a.runCtx.Done():
			return
		case <-t.C:
		}
		if a.opts.IsAlive(r.PID, o.argv0) {
			continue
		}
		a.mu.Lock()
		delete(a.orphans, r.ID)
		a.mu.Unlock()
		o.free()
		msg := "interrupted: the sync outlived an agent restart; its exit status is unknown"
		if cur, err := a.store.GetRun(context.Background(), r.ID); err == nil && cur.StopRequested {
			msg = "stopped (process of a previous agent)"
		}
		if err := a.store.Finish(context.Background(), r.ID, store.RunResult{
			State: store.StateInterrupted, FinishedAt: a.now().Unix(), Error: msg,
		}); err != nil {
			a.log.Error("finish orphaned run", "run", r.ID, "err", err)
		}
		a.event(r.ID, "warn", msg)
		a.nudge()
		return
	}
}

// stopOrphan stops an orphaned run like the runner stops its own: SIGTERM
// to the process group (the runner starts syncs as group leaders, so
// pgid == pid), then SIGKILL after stop_grace if it is still alive. Signals
// are only sent while the pid is still recognised as the sync, so a reused
// pid is never signalled.
func (a *Agent) stopOrphan(o *orphan) {
	r := o.run
	if r.PID <= 1 || !a.opts.IsAlive(r.PID, o.argv0) {
		return
	}
	if err := unix.Kill(-r.PID, unix.SIGTERM); err != nil {
		a.log.Warn("stop orphaned run", "run", r.ID, "pid", r.PID, "err", err)
	}
	o.stopOnce.Do(func() {
		grace := a.cfg.Load().Global.Limits.StopGrace.Duration
		if grace <= 0 {
			grace = runner.DefaultStopGrace
		}
		a.workers.Add(1)
		go func() {
			defer a.workers.Done()
			t := time.NewTimer(grace)
			defer t.Stop()
			select {
			case <-a.runCtx.Done():
				return
			case <-t.C:
			}
			if !a.opts.IsAlive(r.PID, o.argv0) {
				return
			}
			a.log.Warn("orphaned run ignored SIGTERM; sending SIGKILL", "run", r.ID, "pid", r.PID, "grace", grace.String())
			a.event(r.ID, "warn", "did not stop within "+grace.String()+"; SIGKILL sent")
			if err := unix.Kill(-r.PID, unix.SIGKILL); err != nil {
				a.log.Warn("kill orphaned run", "run", r.ID, "pid", r.PID, "err", err)
			}
		}()
	})
}

// event appends a run event, logging (not failing) on error.
func (a *Agent) event(runID int64, level, msg string) {
	if _, err := a.store.AddRunEvent(context.Background(), runID, a.now().Unix(), level, msg); err != nil {
		a.log.Warn("add run event", "run", runID, "err", err)
	}
}
