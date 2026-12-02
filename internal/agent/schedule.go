package agent

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/scheduler"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// schedulerLoop evaluates the schedule at start and every Options.Tick.
func (a *Agent) schedulerLoop(ctx context.Context) {
	t := time.NewTicker(a.opts.Tick)
	defer t.Stop()
	for {
		if err := a.scheduleTick(ctx); err != nil && ctx.Err() == nil {
			a.log.Error("scheduler tick", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// scheduleTick runs scheduler.Decide once and applies the decisions:
// enqueue decisions become queued runs (or, in shadow mode, finished
// "shadow" rows that never execute) and next_run_at is persisted. A failure
// for one mirror is logged and the remaining mirrors are still evaluated;
// the joined errors are returned.
func (a *Agent) scheduleTick(ctx context.Context) error {
	cfg := a.cfg.Load()
	now := a.now().UTC()
	_ = a.refreshPanelAccess(cfg) // logs problems itself
	if err := a.ensureMirrorStates(ctx, cfg); err != nil {
		return err
	}
	states, err := a.store.ListMirrorStates(ctx)
	if err != nil {
		return err
	}
	active, err := a.store.ListActive(ctx)
	if err != nil {
		return err
	}
	st := make(map[string]scheduler.State, len(states))
	persisted := make(map[string]int64, len(states))
	for _, s := range states {
		x := scheduler.State{Paused: s.Paused}
		if s.NextRunAt > 0 {
			x.NextRunAt = time.Unix(s.NextRunAt, 0).UTC()
		}
		st[s.MirrorID] = x
		persisted[s.MirrorID] = s.NextRunAt
	}
	for _, r := range active {
		x := st[r.MirrorID]
		x.Active = true
		st[r.MirrorID] = x
	}

	enqueued := 0
	var errs []error
	for _, d := range scheduler.Decide(now, cfg.Mirrors, st, scheduler.OptionsFrom(cfg.Global)) {
		var next int64
		if !d.NextRun.IsZero() {
			next = d.NextRun.Unix()
		}
		// next_run_at is saved only after the due fire is safely queued:
		// if the enqueue fails (or the agent dies in between) the stored
		// next_run_at still points at the due fire, so the next tick
		// retries it instead of losing it.
		persist := func() error {
			if next == persisted[d.MirrorID] {
				return nil
			}
			if err := a.store.SetNextRun(ctx, d.MirrorID, next); err != nil {
				return fmt.Errorf("mirror %s: save next run: %w", d.MirrorID, err)
			}
			return nil
		}
		switch d.Action {
		case scheduler.Enqueue:
			m, _ := cfg.MirrorByID(d.MirrorID)
			trigger := store.TriggerSchedule
			if d.Shadow {
				trigger = store.TriggerShadow
			}
			id, err := a.enqueue(ctx, store.NewRun{
				MirrorID: d.MirrorID, Trigger: trigger, Priority: d.Priority,
				Upstream: firstUpstream(m), QueuedAt: now.Unix(), RequestedBy: "scheduler",
			})
			if err != nil && !errors.Is(err, store.ErrAlreadyActive) {
				errs = append(errs, fmt.Errorf("mirror %s: enqueue fire %s (retried next tick): %w",
					d.MirrorID, d.Fire.Format(time.RFC3339), err))
				continue
			}
			if perr := persist(); perr != nil {
				errs = append(errs, perr)
			}
			if err != nil { // already active
				continue
			}
			enqueued++
			level, msg := "info", "run enqueued"
			if d.Shadow {
				msg = "shadow: would run (not executed)"
			}
			a.log.Info(msg, "mirror", d.MirrorID, "run", id, "reason", d.Reason, "fire", d.Fire, "late", d.Late.String())
			a.event(id, level, "scheduled ("+string(d.Reason)+") for "+d.Fire.Format(time.RFC3339))
		default:
			if err := persist(); err != nil {
				errs = append(errs, err)
			}
		}
		if d.Action == scheduler.Skip {
			switch d.Reason {
			case scheduler.ReasonMissed:
				a.log.Warn("schedule missed: fire older than misfire window, skipped", "mirror", d.MirrorID, "fire", d.Fire, "late", d.Late.String())
			case scheduler.ReasonBadSchedule:
				a.log.Error("bad schedule", "mirror", d.MirrorID, "err", d.Err)
			default:
				a.log.Debug("schedule skipped", "mirror", d.MirrorID, "reason", d.Reason, "fire", d.Fire)
			}
		}
	}
	if enqueued > 0 {
		a.nudge()
	}
	return errors.Join(errs...)
}

// firstUpstream is the upstream of a first attempt ("" for script mirrors).
func firstUpstream(m config.Mirror) string {
	if p, _ := config.LookupProfile(m.Profile); p.Script || len(m.Upstreams) == 0 {
		return ""
	}
	return m.Upstreams[0]
}
