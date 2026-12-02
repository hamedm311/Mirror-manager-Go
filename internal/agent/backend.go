package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/agentapi"
	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// Login protection (shared by every panel instance because it lives here).
const (
	LoginRateWindow  = 15 * time.Minute
	LoginRateMax     = 10 // failed attempts per IP per window
	LoginMaxFailures = 5  // per account, then locked
	LoginLockFor     = 15 * time.Minute

	// MaxConcurrentHashes bounds parallel argon2id computations (each
	// takes DefaultArgon2.Memory, 64 MiB): a login burst must not exhaust
	// the RAM of the host the syncs run on.
	MaxConcurrentHashes = 2
)

// HashSlotWait is how long a request waits for a hashing slot before it is
// answered "rate_limited" (logins) or "unavailable" (others). A var so
// tests can shorten it.
var HashSlotWait = 5 * time.Second

// errHashBusy is returned by withHashSlot when no slot frees in time.
var errHashBusy = errors.New("agent: password hashing busy")

// withHashSlot runs fn while holding one of the MaxConcurrentHashes slots.
func (a *Agent) withHashSlot(ctx context.Context, fn func()) error {
	t := time.NewTimer(HashSlotWait)
	defer t.Stop()
	select {
	case a.hashSem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return errHashBusy
	}
	defer func() { <-a.hashSem }()
	fn()
	return nil
}

// hashPassword is HashPassword under the hashing semaphore.
func (a *backend) hashPassword(ctx context.Context, pw string) (string, error) {
	var (
		hash string
		err  error
	)
	if serr := a.withHashSlot(ctx, func() { hash, err = HashPassword(pw, DefaultArgon2) }); serr != nil {
		if errors.Is(serr, errHashBusy) {
			return "", agentapi.Errorf(agentapi.CodeUnavailable, "password hashing busy; try again")
		}
		return "", serr
	}
	return hash, err
}

// backend implements agentapi.Backend on top of the Agent. It is a separate
// type because the daemon's own Run(ctx) would clash with Backend.Run.
type backend struct{ *Agent }

var _ agentapi.Backend = (*backend)(nil)

// Backend returns the agentapi.Backend served on the agent socket.
func (a *Agent) Backend() agentapi.Backend { return &backend{a} }

// audit appends an audit entry, logging (not failing) on error.
func (a *backend) audit(ctx context.Context, c agentapi.Caller, action, target, detail string) {
	actor := c.Actor
	if actor == "" {
		actor = "uid:" + strconv.FormatUint(uint64(c.UID), 10)
	}
	if _, err := a.store.AppendAudit(ctx, store.AuditEntry{
		TS: a.now().Unix(), Actor: actor, Action: action, Target: target, Detail: detail, IP: c.IP,
	}); err != nil {
		a.log.Error("audit", "action", action, "err", err)
	}
}

// Status implements agentapi.Backend.
func (a *backend) Status(ctx context.Context, _ agentapi.Caller) (agentapi.StatusResponse, error) {
	cfg := a.cfg.Load()
	active, err := a.store.ListActive(ctx)
	if err != nil {
		return agentapi.StatusResponse{}, err
	}
	resp := agentapi.StatusResponse{
		Version: a.opts.Version, PID: os.Getpid(), StartedAt: a.startedAt.Unix(), BootID: a.bootID,
		Shadow: cfg.Global.Shadow, ConfigLoadedAt: a.cfgLoadedAt.Load(), ConfigError: a.configError(),
		Mirrors: len(cfg.Mirrors), Running: []agentapi.ActiveRun{}, Locks: []agentapi.LockHolder{},
	}
	for _, r := range active {
		if r.State == store.StateQueued {
			resp.Queued++
			continue
		}
		resp.Running = append(resp.Running, agentapi.ActiveRun{
			RunID: r.ID, MirrorID: r.MirrorID, State: r.State, Trigger: r.Trigger, Upstream: r.Upstream,
			QueuedAt: r.QueuedAt, StartedAt: r.StartedAt, PID: r.PID,
		})
	}
	if p := a.panelProblem(); p != "" {
		resp.Warnings = append(resp.Warnings, p)
	}
	for _, h := range a.limiter.Snapshot() {
		resp.Locks = append(resp.Locks, agentapi.LockHolder{RunKey: h.RunKey, Volume: h.Volume, Upstream: h.Upstream})
	}
	if p := a.notifyProblem(); p != "" {
		resp.Warnings = append(resp.Warnings, p)
	}
	resp.Warnings = append(resp.Warnings, a.publishProblems()...)
	if p := a.fetcherProblem(); p != "" {
		resp.Warnings = append(resp.Warnings, p)
	}
	resp.NotifyChannels = a.notifier.Load().Channels()
	if err := a.statusMonitoring(ctx, cfg, &resp); err != nil {
		return agentapi.StatusResponse{}, err
	}
	return resp, nil
}

// statusMonitoring adds the health of every configured mirror and the last
// sample of every configured volume, in config order.
func (a *backend) statusMonitoring(ctx context.Context, cfg *config.Config, resp *agentapi.StatusResponse) error {
	states, err := a.store.ListMirrorStates(ctx)
	if err != nil {
		return err
	}
	byID := make(map[string]store.MirrorState, len(states))
	for _, s := range states {
		byID[s.MirrorID] = s
	}
	for _, m := range cfg.Mirrors {
		s, ok := byID[m.ID]
		if !ok {
			s.Health = store.HealthUnknown
		}
		resp.Health = append(resp.Health, agentapi.MirrorHealth{
			MirrorID: m.ID, Health: s.Health, Detail: s.HealthDetail, CheckedAt: s.LastCheckAt,
			LastSuccessAt: s.LastSuccessAt, ConsecutiveFailures: s.ConsecutiveFailures, Paused: s.Paused,
		})
	}
	vols, err := a.store.ListVolumes(ctx)
	if err != nil {
		return err
	}
	vByID := make(map[string]store.VolumeRow, len(vols))
	for _, v := range vols {
		vByID[v.ID] = v
	}
	for _, cv := range cfg.Global.Volumes {
		v, ok := vByID[cv.ID]
		vs := agentapi.VolumeStatus{ID: cv.ID, Mount: cv.Mount}
		if ok {
			vs.Mounted, vs.OK, vs.Detail, vs.CheckedAt = v.Mounted, v.OK, v.Detail, v.CheckedAt
			vs.TotalBytes, vs.FreeBytes = v.TotalBytes, v.FreeBytes
			if v.TotalBytes > 0 {
				vs.UsedPct = float64(v.TotalBytes-min(v.FreeBytes, v.TotalBytes)) * 100 / float64(v.TotalBytes)
			}
		}
		resp.Volumes = append(resp.Volumes, vs)
	}
	return nil
}

func (a *backend) knownMirror(id string) error {
	if _, ok := a.cfg.Load().MirrorByID(id); !ok {
		return agentapi.Errorf(agentapi.CodeNotFound, "unknown mirror %q", id)
	}
	return nil
}

// Run implements agentapi.Backend: enqueue a manual run (or, in shadow mode,
// record a shadow run that never executes).
func (a *backend) Run(ctx context.Context, c agentapi.Caller, mirrorID string) (agentapi.RunResponse, error) {
	cfg := a.cfg.Load()
	m, ok := cfg.MirrorByID(mirrorID)
	if !ok {
		return agentapi.RunResponse{}, agentapi.Errorf(agentapi.CodeNotFound, "unknown mirror %q", mirrorID)
	}
	if !m.Enabled {
		return agentapi.RunResponse{}, agentapi.Errorf(agentapi.CodeInvalid, "mirror %q is disabled in mirrors.yaml", mirrorID)
	}
	trigger := store.TriggerManual
	if cfg.Global.Shadow {
		trigger = store.TriggerShadow
	}
	id, err := a.store.Enqueue(ctx, store.NewRun{
		MirrorID: m.ID, Trigger: trigger, Priority: m.Priority, Upstream: firstUpstream(m),
		QueuedAt: a.now().Unix(), RequestedBy: c.Actor,
	})
	if errors.Is(err, store.ErrAlreadyActive) {
		return agentapi.RunResponse{}, agentapi.Errorf(agentapi.CodeAlreadyActive, "mirror %q already has a queued or running run", mirrorID)
	}
	if err != nil {
		return agentapi.RunResponse{}, err
	}
	a.audit(ctx, c, "mirror.run", m.ID, fmt.Sprintf("run %d (%s)", id, trigger))
	a.event(id, "info", "requested by "+c.Actor)
	a.nudge()
	state := store.StateQueued
	if trigger == store.TriggerShadow {
		state = store.StateShadow
	}
	return agentapi.RunResponse{RunID: id, MirrorID: m.ID, State: state}, nil
}

// Stop implements agentapi.Backend: cancel the queued run or interrupt the
// running one (SIGTERM to its process group, SIGKILL after stop_grace).
func (a *backend) Stop(ctx context.Context, c agentapi.Caller, mirrorID string) (agentapi.RunResponse, error) {
	r, err := a.store.ActiveRun(ctx, mirrorID)
	if errors.Is(err, store.ErrNotFound) {
		if kerr := a.knownMirror(mirrorID); kerr != nil {
			return agentapi.RunResponse{}, kerr
		}
		return agentapi.RunResponse{}, agentapi.Errorf(agentapi.CodeNotFound, "mirror %q has no queued or running run", mirrorID)
	}
	if err != nil {
		return agentapi.RunResponse{}, err
	}
	r, err = a.store.RequestStop(ctx, r.ID, a.now().Unix())
	if errors.Is(err, store.ErrInvalidState) {
		return agentapi.RunResponse{}, agentapi.Errorf(agentapi.CodeConflict, "run already finished")
	}
	if err != nil {
		return agentapi.RunResponse{}, err
	}
	if r.State == store.StateRunning {
		a.mu.Lock()
		ar := a.active[r.ID]
		o := a.orphans[r.ID]
		a.mu.Unlock()
		switch {
		case ar != nil:
			ar.requestStop()
		case o != nil:
			a.stopOrphan(o)
		}
	}
	a.audit(ctx, c, "mirror.stop", mirrorID, fmt.Sprintf("run %d (%s)", r.ID, r.State))
	a.event(r.ID, "warn", "stop requested by "+c.Actor)
	return agentapi.RunResponse{RunID: r.ID, MirrorID: mirrorID, State: r.State, StopRequested: r.StopRequested}, nil
}

func (a *backend) setPaused(ctx context.Context, c agentapi.Caller, id string, paused bool) (agentapi.PauseResponse, error) {
	if err := a.knownMirror(id); err != nil {
		return agentapi.PauseResponse{}, err
	}
	if err := a.store.SetPaused(ctx, id, paused); err != nil {
		return agentapi.PauseResponse{}, err
	}
	action := "mirror.resume"
	if paused {
		action = "mirror.pause"
	}
	a.audit(ctx, c, action, id, "")
	return agentapi.PauseResponse{MirrorID: id, Paused: paused}, nil
}

// Pause implements agentapi.Backend. A running sync is not interrupted.
func (a *backend) Pause(ctx context.Context, c agentapi.Caller, id string) (agentapi.PauseResponse, error) {
	return a.setPaused(ctx, c, id, true)
}

// Resume implements agentapi.Backend.
func (a *backend) Resume(ctx context.Context, c agentapi.Caller, id string) (agentapi.PauseResponse, error) {
	return a.setPaused(ctx, c, id, false)
}

// Reload implements agentapi.Backend.
func (a *backend) Reload(ctx context.Context, c agentapi.Caller) (agentapi.ReloadResponse, error) {
	res, err := a.ReloadConfig(ctx)
	if err != nil {
		a.audit(ctx, c, "config.reload_failed", "", truncate(err.Error(), 4000))
		return agentapi.ReloadResponse{}, agentapi.Errorf(agentapi.CodeInvalid, "config rejected, previous config stays active: %v", err)
	}
	cfg := a.cfg.Load()
	a.audit(ctx, c, "config.reload", "", fmt.Sprintf("changed=%t", res.Changed))
	return agentapi.ReloadResponse{
		LoadedAt: a.cfgLoadedAt.Load(), Mirrors: len(cfg.Mirrors), OnDemand: len(cfg.OnDemand),
		Changed: res.Changed, Warnings: res.Warnings,
	}, nil
}

// CreateUser implements agentapi.Backend.
func (a *backend) CreateUser(ctx context.Context, c agentapi.Caller, req agentapi.CreateUserRequest) (agentapi.UserInfo, error) {
	if err := CheckPasswordPolicy(req.Password); err != nil {
		return agentapi.UserInfo{}, agentapi.Errorf(agentapi.CodeInvalid, "%v", err)
	}
	hash, err := a.hashPassword(ctx, req.Password)
	if err != nil {
		return agentapi.UserInfo{}, err
	}
	id, err := a.store.CreateUser(ctx, store.User{Name: req.Name, Role: req.Role, PasswordHash: hash, Active: true}, a.now().Unix())
	if errors.Is(err, store.ErrExists) {
		return agentapi.UserInfo{}, agentapi.Errorf(agentapi.CodeConflict, "user %q already exists", req.Name)
	}
	if err != nil {
		return agentapi.UserInfo{}, err
	}
	a.audit(ctx, c, "user.create", req.Name, "role="+req.Role)
	return agentapi.UserInfo{ID: id, Name: req.Name, Role: req.Role}, nil
}

// SetPassword implements agentapi.Backend; all sessions of the user are revoked.
func (a *backend) SetPassword(ctx context.Context, c agentapi.Caller, name string, req agentapi.SetPasswordRequest) (agentapi.SetPasswordResponse, error) {
	if err := CheckPasswordPolicy(req.Password); err != nil {
		return agentapi.SetPasswordResponse{}, agentapi.Errorf(agentapi.CodeInvalid, "%v", err)
	}
	u, err := a.store.GetUserByName(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return agentapi.SetPasswordResponse{}, agentapi.Errorf(agentapi.CodeNotFound, "unknown user %q", name)
	}
	if err != nil {
		return agentapi.SetPasswordResponse{}, err
	}
	sessions, err := a.store.ListUserSessions(ctx, u.ID)
	if err != nil {
		return agentapi.SetPasswordResponse{}, err
	}
	hash, err := a.hashPassword(ctx, req.Password)
	if err != nil {
		return agentapi.SetPasswordResponse{}, err
	}
	if err := a.store.UpdatePassword(ctx, u.ID, hash, a.now().Unix()); err != nil {
		return agentapi.SetPasswordResponse{}, err
	}
	a.dropEnrollTicket(ctx, u.ID)
	a.audit(ctx, c, "user.password", name, fmt.Sprintf("sessions revoked: %d", len(sessions)))
	return agentapi.SetPasswordResponse{SessionsRevoked: int64(len(sessions))}, nil
}

// CreateSession implements agentapi.Backend (absolute lifetime 12 h).
func (a *backend) CreateSession(ctx context.Context, c agentapi.Caller, req agentapi.CreateSessionRequest) (agentapi.CreateSessionResponse, error) {
	u, err := a.store.GetUser(ctx, req.UserID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && !u.Active) {
		return agentapi.CreateSessionResponse{}, agentapi.Errorf(agentapi.CodeNotFound, "unknown or inactive user")
	}
	if err != nil {
		return agentapi.CreateSessionResponse{}, err
	}
	now := a.now().Unix()
	exp := now + int64(SessionLifetime/time.Second)
	err = a.store.CreateSession(ctx, store.Session{
		TokenHash: req.TokenHash, UserID: u.ID, CSRF: req.CSRF, CreatedAt: now, LastSeenAt: now,
		ExpiresAt: exp, IP: req.IP, UserAgent: req.UserAgent,
	})
	if errors.Is(err, store.ErrExists) {
		return agentapi.CreateSessionResponse{}, agentapi.Errorf(agentapi.CodeConflict, "session exists")
	}
	if err != nil {
		return agentapi.CreateSessionResponse{}, err
	}
	a.audit(ctx, c, "session.create", u.Name, "")
	return agentapi.CreateSessionResponse{ExpiresAt: exp}, nil
}

// TouchSession implements agentapi.Backend. An expired (absolute or idle)
// session, or one of an inactive user, is deleted and reported not found.
func (a *backend) TouchSession(ctx context.Context, _ agentapi.Caller, hash string) error {
	s, u, err := a.store.GetSession(ctx, hash)
	if errors.Is(err, store.ErrNotFound) {
		return agentapi.Errorf(agentapi.CodeNotFound, "no such session")
	}
	if err != nil {
		return err
	}
	now := a.now().Unix()
	if !u.Active || now >= s.ExpiresAt || now-s.LastSeenAt >= int64(SessionIdle/time.Second) {
		_ = a.store.DeleteSession(ctx, hash)
		return agentapi.Errorf(agentapi.CodeNotFound, "session expired")
	}
	return a.store.TouchSession(ctx, hash, now)
}

// DeleteSession implements agentapi.Backend (logout).
func (a *backend) DeleteSession(ctx context.Context, c agentapi.Caller, hash string) error {
	err := a.store.DeleteSession(ctx, hash)
	if errors.Is(err, store.ErrNotFound) {
		return agentapi.Errorf(agentapi.CodeNotFound, "no such session")
	}
	if err != nil {
		return err
	}
	a.audit(ctx, c, "session.delete", "", "")
	return nil
}

var (
	dummyHashOnce sync.Once
	dummyHash     string
)

// burnHash spends the same time as a real verification so that unknown
// user names cannot be told apart by timing.
func burnHash(pw string) {
	dummyHashOnce.Do(func() { dummyHash, _ = HashPassword("not-a-real-password", DefaultArgon2) })
	_, _ = VerifyPassword(pw, dummyHash)
}

// ValidateLogin implements agentapi.Backend. The outcome is audited here
// (login.ok / login.failed), so the panel does not need to.
//
// The per-IP attempt is counted and recorded atomically before any hash is
// computed (and removed again on success), so a burst of parallel requests
// cannot all pass the limit; argon2 runs under the hashing semaphore. A
// locked account answers exactly like a wrong password (same code, a hash
// is still computed), so neither the answer nor its timing reveals which
// names exist. The TOTP replay check is one atomic compare-and-set and
// fails closed.
func (a *backend) ValidateLogin(ctx context.Context, c agentapi.Caller, req agentapi.LoginRequest) (agentapi.LoginResponse, error) {
	now := a.now()
	c.IP = req.IP
	attempt, ok, err := a.store.TakeLoginAttempt(ctx, req.IP, now.Add(-LoginRateWindow).Unix(), now.Unix(), LoginRateMax)
	if err != nil {
		return agentapi.LoginResponse{}, err
	}
	if !ok {
		a.audit(ctx, c, "login.rate_limited", req.Name, "")
		return agentapi.LoginResponse{}, agentapi.Errorf(agentapi.CodeRateLimited, "too many failed attempts; try again later")
	}
	// forgive removes this request's attempt (it did not fail).
	forgive := func() {
		if err := a.store.DeleteLoginAttempt(ctx, attempt); err != nil {
			a.log.Error("delete login attempt", "err", err)
		}
	}
	fail := func(u *store.User, why string) (agentapi.LoginResponse, error) {
		if u != nil {
			if _, err := a.store.RecordLoginFailure(ctx, u.ID, LoginMaxFailures, now.Add(LoginLockFor).Unix()); err != nil {
				a.log.Error("record login failure", "err", err)
			}
		}
		a.audit(ctx, c, "login.failed", req.Name, why)
		return agentapi.LoginResponse{}, agentapi.Errorf(agentapi.CodeInvalidCredentials, "invalid user name or password")
	}
	busy := func() (agentapi.LoginResponse, error) {
		a.audit(ctx, c, "login.busy", req.Name, "")
		return agentapi.LoginResponse{}, agentapi.Errorf(agentapi.CodeRateLimited, "too many logins in progress; try again later")
	}
	burn := func() error { return a.withHashSlot(ctx, func() { burnHash(req.Password) }) }

	u, err := a.store.GetUserByName(ctx, req.Name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return agentapi.LoginResponse{}, err
	}
	switch {
	case err != nil: // not found
		if err := burn(); err != nil {
			return busy()
		}
		return fail(nil, "unknown user")
	case !u.Active:
		if err := burn(); err != nil {
			return busy()
		}
		return fail(nil, "inactive user")
	case u.LockedUntil > now.Unix():
		if err := burn(); err != nil {
			return busy()
		}
		a.audit(ctx, c, "login.locked", req.Name, "")
		return agentapi.LoginResponse{}, agentapi.Errorf(agentapi.CodeInvalidCredentials, "invalid user name or password")
	}
	var (
		okPw  bool
		vrErr error
	)
	if err := a.withHashSlot(ctx, func() { okPw, vrErr = VerifyPassword(req.Password, u.PasswordHash) }); err != nil {
		return busy()
	}
	if vrErr != nil {
		a.log.Error("verify password: stored hash unusable", "user", u.Name, "err", vrErr)
	}
	if !okPw {
		return fail(&u, "bad password")
	}
	if u.TOTPSecret != "" {
		if req.TOTP == "" {
			forgive()
			return agentapi.LoginResponse{}, agentapi.Errorf(agentapi.CodeTOTPRequired, "totp code required")
		}
		step, ok := CheckTOTP(u.TOTPSecret, req.TOTP, now)
		if !ok {
			return fail(&u, "bad totp")
		}
		advanced, err := a.store.KVAdvanceInt(ctx, "totp.last_step."+strconv.FormatInt(u.ID, 10), step)
		if err != nil {
			a.log.Error("totp replay check failed; refusing the login", "user", u.Name, "err", err)
			return agentapi.LoginResponse{}, err
		}
		if !advanced {
			return fail(&u, "totp code reused")
		}
	}
	forgive()
	if err := a.store.ResetLoginFailures(ctx, u.ID); err != nil {
		a.log.Error("reset login failures", "err", err)
	}
	a.audit(ctx, c, "login.ok", u.Name, "")
	res := agentapi.LoginResponse{
		User:                   agentapi.UserInfo{ID: u.ID, Name: u.Name, Role: u.Role},
		TOTPEnrollmentRequired: u.Role == store.RoleAdmin && u.TOTPSecret == "",
	}
	if res.TOTPEnrollmentRequired {
		if res.EnrollmentNonce, err = a.issueEnrollTicket(ctx, u.ID); err != nil {
			return agentapi.LoginResponse{}, err
		}
	}
	return res, nil
}

// RecordLoginAttempt implements agentapi.Backend.
func (a *backend) RecordLoginAttempt(ctx context.Context, _ agentapi.Caller, req agentapi.LoginAttemptRequest) error {
	return a.store.RecordLoginAttempt(ctx, req.IP, a.now().Unix())
}

// Audit implements agentapi.Backend.
func (a *backend) Audit(ctx context.Context, c agentapi.Caller, req agentapi.AuditRequest) error {
	_, err := a.store.AppendAudit(ctx, store.AuditEntry{
		TS: a.now().Unix(), Actor: c.Actor, Action: req.Action, Target: req.Target, Detail: req.Detail, IP: c.IP,
	})
	return err
}
