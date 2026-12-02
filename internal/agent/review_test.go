package agent

// Regression tests for review findings: orphan locks and limiter slots,
// single-instance guard, scheduler fire loss, shutdown before start, orphan
// SIGKILL escalation, login hardening and panel access.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"

	"github.com/hamedm311/Mirror-manager-Go/internal/agentapi"
	"github.com/hamedm311/Mirror-manager-Go/internal/lock"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
	"github.com/hamedm311/Mirror-manager-Go/internal/volume"
)

// claimRunning enqueues, claims and marks running a run of mirror.
func claimRunning(t *testing.T, a *Agent, e *env, mirror, boot string, pid int) int64 {
	t.Helper()
	ctx := context.Background()
	id, err := a.store.Enqueue(ctx, store.NewRun{MirrorID: mirror, Trigger: store.TriggerManual, QueuedAt: e.now().Unix()})
	must(t, err)
	_, ok, err := a.store.ClaimNext(ctx, e.now().Unix(), func(r store.Run) bool { return r.ID == id })
	must(t, err)
	if !ok {
		t.Fatal("claim")
	}
	must(t, a.store.MarkRunning(ctx, id, pid, boot, "", ""))
	return id
}

func withLegacyLock(t *testing.T, e *env) string {
	t.Helper()
	ms, err := os.ReadFile(e.p("etc/mirrors.yaml"))
	must(t, err)
	p := e.p("cron/m1.lock")
	ms = []byte(strings.Replace(string(ms), "    trace: {file:", "    legacy_lock: "+p+"\n    trace: {file:", 1))
	must(t, os.WriteFile(e.p("etc/mirrors.yaml"), ms, 0o644))
	return p
}

func TestOrphanRetakesLocksAndSlotsAndIsKilledAfterGrace(t *testing.T) {
	e := newEnv(t)
	legacy := withLegacyLock(t, e)
	// A sync left by a previous agent: named rsync (recognised by
	// ProcessAlive), its own process group, ignoring SIGTERM.
	must(t, os.MkdirAll(e.p("orphan"), 0o755))
	must(t, os.WriteFile(e.p("orphan/rsync"), []byte("#!/bin/sh\ntrap '' TERM\nsleep 60\n"), 0o755))
	cmd := exec.Command(e.p("orphan/rsync"))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	must(t, cmd.Start())
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); <-exited })

	a := e.newAgent()
	id := claimRunning(t, a, e, "m1", "boot-1", cmd.Process.Pid)
	must(t, a.Close())

	a = e.newAgent(func(o *Options) { o.IsAlive = ProcessAlive })
	start(t, a)
	waitFor(t, "orphan adopted", 5*time.Second, func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.orphans[id] != nil
	})
	if s := runState(t, a, id).State; s != store.StateRunning {
		t.Fatalf("orphan run state %s", s)
	}
	// The cron job cannot start next to the orphan, nor can a second agent sync.
	for _, p := range []string{legacy, e.p("run/locks/m1.lock")} {
		if l, err := lock.TryLock(p); !errors.Is(err, lock.ErrLocked) {
			if l != nil {
				l.Release()
			}
			t.Errorf("%s not held for the orphan: %v", p, err)
		}
	}
	snap := a.limiter.Snapshot()
	if len(snap) != 1 || snap[0].RunKey != "m1" || snap[0].Volume != "v1" {
		t.Errorf("limiter does not count the orphan: %+v", snap)
	}
	// m2 shares volume v1 (max_per_volume 1): it must wait for the orphan.
	r2, err := a.Backend().Run(context.Background(), ctl, "m2")
	must(t, err)
	time.Sleep(300 * time.Millisecond)
	if s := runState(t, a, r2.RunID).State; s != store.StateQueued {
		t.Fatalf("m2 started on a volume the orphan occupies: %s", s)
	}

	// Stop: SIGTERM is ignored, SIGKILL follows after stop_grace (1 s).
	_, err = a.Backend().Stop(context.Background(), ctl, "m1")
	must(t, err)
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("orphan ignoring SIGTERM was never killed")
	}
	if f := waitTerminal(t, a, id, 5*time.Second); f.State != store.StateInterrupted || !strings.Contains(f.Error, "stopped") {
		t.Errorf("orphan after stop: %+v", f)
	}
	if f := waitTerminal(t, a, r2.RunID, 10*time.Second); f.State != store.StateSuccess {
		t.Errorf("m2 after orphan exit: %+v", f)
	}
	l, err := lock.TryLock(legacy)
	if err != nil {
		t.Fatalf("legacy lock not released after the orphan exited: %v", err)
	}
	l.Release()
}

func TestOrphanOfUnconfiguredMirrorIsNotWatched(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent()
	id := claimRunning(t, a, e, "gone", "boot-1", 4545)
	must(t, a.Close())
	var unverified atomic.Bool
	a = e.newAgent(func(o *Options) {
		o.IsAlive = func(pid int, argv0 string) bool {
			if argv0 == "" {
				unverified.Store(true)
			}
			return true // a reused pid would look alive
		}
	})
	start(t, a)
	waitFor(t, "recovery", 5*time.Second, func() bool { return runState(t, a, id).State == store.StateInterrupted })
	if unverified.Load() {
		t.Error("liveness of an unidentifiable pid was trusted")
	}
	a.mu.Lock()
	n := len(a.orphans)
	a.mu.Unlock()
	if n != 0 {
		t.Errorf("unverifiable process watched as orphan")
	}
}

func TestSecondAgentRefusedBeforeRecovery(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent()
	// The first agent claimed a run and is in preflight: pid still NULL.
	id := claimRunning(t, a, e, "m1", "boot-1", 0)
	o := Options{ConfigDir: e.p("etc"), SocketPath: "-", Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		BootID: func() (string, error) { return "boot-1", nil }, Inspector: e.ins}
	if b, err := New(o); !errors.Is(err, ErrAlreadyRunning) {
		if b != nil {
			b.Close()
		}
		t.Fatalf("second agent: %v, want ErrAlreadyRunning", err)
	}
	if s := runState(t, a, id).State; s != store.StateRunning {
		t.Fatalf("second agent touched the first one's run: %s", s)
	}
	must(t, a.Close())
	b, err := New(o)
	if err != nil {
		t.Fatalf("after the first agent closed: %v", err)
	}
	must(t, b.Close())
}

func TestScheduleEnqueueFailureKeepsTheFire(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(false, `  - id: m5
    name: Mirror m5
    category: debian
    volume: v1
    path: `+e.p("vol/m5")+`
    enabled: true
    upstreams: ["rsync://up5.example/m5"]
    schedule: "* * * * *"
    profile: rsync-archive
    health: {kind: apt}
`)
	a := e.newAgent()
	ctx := context.Background()
	next := func(id string) int64 {
		s, err := a.store.GetMirrorState(ctx, id)
		must(t, err)
		return s.NextRunAt
	}
	must(t, a.scheduleTick(ctx)) // first seen: next fire computed
	due := next("m4")
	if due == 0 {
		t.Fatal("next_run_at not set")
	}
	e.advance(time.Until(time.Unix(due, 0)) + 5*time.Second)

	real := a.enqueue
	a.enqueue = func(ctx context.Context, n store.NewRun) (int64, error) {
		if n.MirrorID == "m4" {
			return 0, errors.New("database is locked")
		}
		return real(ctx, n)
	}
	err := a.scheduleTick(ctx)
	if err == nil || !strings.Contains(err.Error(), "m4") {
		t.Fatalf("tick error = %v, want the m4 enqueue failure", err)
	}
	if got := next("m4"); got != due {
		t.Fatalf("next_run_at advanced to %d although the due fire %d was not queued", got, due)
	}
	if _, err := a.store.ActiveRun(ctx, "m5"); err != nil {
		t.Errorf("m5 not evaluated after m4 failed: %v", err)
	}
	if _, err := a.store.ActiveRun(ctx, "m4"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("m4 run exists: %v", err)
	}

	a.enqueue = real
	must(t, a.scheduleTick(ctx))
	r, err := a.store.ActiveRun(ctx, "m4")
	if err != nil {
		t.Fatalf("due fire lost: %v", err)
	}
	if r.Trigger != store.TriggerSchedule {
		t.Errorf("trigger %s", r.Trigger)
	}
	if got := next("m4"); got <= due {
		t.Errorf("next_run_at not advanced after the enqueue: %d", got)
	}
}

func TestShutdownDuringPreflightIsInterruptedNotFailed(t *testing.T) {
	e := newEnv(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	orig := e.ins.Statfs
	e.ins.Statfs = func(p string) (volume.Space, error) {
		once.Do(func() { close(entered); <-release })
		return orig(p)
	}
	a := e.newAgent()
	stop := start(t, a)
	r, err := a.Backend().Run(context.Background(), ctl, "m1")
	must(t, err)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("preflight not reached")
	}
	stopped := make(chan error, 1)
	go func() { stopped <- stop() }()
	waitFor(t, "runs cancelled", 5*time.Second, func() bool { return a.runCtx.Err() != nil })
	close(release)
	must(t, <-stopped)

	st, err := store.Open(e.p("state/mirrord.db"), true)
	must(t, err)
	defer st.Close()
	f, err := st.GetRun(context.Background(), r.RunID)
	must(t, err)
	if f.State != store.StateInterrupted {
		t.Errorf("run after shutdown in preflight: %+v", f)
	}
	ms, err := st.GetMirrorState(context.Background(), "m1")
	must(t, err)
	if ms.ConsecutiveFailures != 0 {
		t.Errorf("shutdown counted as a mirror failure: %d", ms.ConsecutiveFailures)
	}
}

func newLoginUser(t *testing.T, a *Agent, name, secret string) {
	t.Helper()
	ctx := context.Background()
	u, err := a.Backend().CreateUser(ctx, ctl, agentapi.CreateUserRequest{Name: name, Role: "admin", Password: "a long enough pass"})
	must(t, err)
	if secret != "" {
		must(t, a.store.SetTOTPSecret(ctx, u.ID, secret))
	}
}

func TestLoginBurstFromOneIPIsLimitedAtomically(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent()
	newLoginUser(t, a, "alice", "")
	const n = 30
	var invalid, limited, other atomic.Int32
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := "alice"
			if i%2 == 0 {
				name = fmt.Sprintf("ghost%d", i)
			}
			_, err := a.Backend().ValidateLogin(context.Background(), ctl,
				agentapi.LoginRequest{Name: name, Password: "wrong password!", IP: "192.0.2.99"})
			switch {
			case errors.Is(err, agentapi.ErrInvalidCredentials):
				invalid.Add(1)
			case errors.Is(err, agentapi.ErrRateLimited):
				limited.Add(1)
			default:
				other.Add(1)
				t.Errorf("unexpected: %v", err)
			}
		}()
	}
	wg.Wait()
	if invalid.Load() != LoginRateMax || limited.Load() != n-LoginRateMax {
		t.Fatalf("invalid=%d limited=%d, want %d/%d", invalid.Load(), limited.Load(), LoginRateMax, n-LoginRateMax)
	}
}

func TestHashingIsBoundedBySemaphore(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent()
	newLoginUser(t, a, "alice", "")
	old := HashSlotWait
	HashSlotWait = 50 * time.Millisecond
	defer func() { HashSlotWait = old }()
	for range MaxConcurrentHashes {
		a.hashSem <- struct{}{}
	}
	ctx := context.Background()
	if _, err := a.Backend().ValidateLogin(ctx, ctl, agentapi.LoginRequest{Name: "alice", Password: "a long enough pass", IP: "192.0.2.1"}); !errors.Is(err, agentapi.ErrRateLimited) {
		t.Errorf("login with all hash slots busy: %v", err)
	}
	if _, err := a.Backend().CreateUser(ctx, ctl, agentapi.CreateUserRequest{Name: "bob", Role: "viewer", Password: "a long enough pass"}); !errors.Is(err, agentapi.ErrUnavailable) {
		t.Errorf("create user with all hash slots busy: %v", err)
	}
	for range MaxConcurrentHashes {
		<-a.hashSem
	}
	if _, err := a.Backend().ValidateLogin(ctx, ctl, agentapi.LoginRequest{Name: "alice", Password: "a long enough pass", IP: "192.0.2.1"}); err != nil {
		t.Errorf("login with free slots: %v", err)
	}
}

func TestTOTPCodeAcceptedOnceUnderConcurrency(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent()
	key, err := totp.Generate(totp.GenerateOpts{Issuer: "mirrord", AccountName: "alice"})
	must(t, err)
	newLoginUser(t, a, "alice", key.Secret())
	code, err := totp.GenerateCodeCustom(key.Secret(), e.now(), totpOpts)
	must(t, err)
	var ok atomic.Int32
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := a.Backend().ValidateLogin(context.Background(), ctl, agentapi.LoginRequest{
				Name: "alice", Password: "a long enough pass", TOTP: code, IP: fmt.Sprintf("192.0.2.%d", i+1)})
			if err == nil {
				ok.Add(1)
			} else if !errors.Is(err, agentapi.ErrInvalidCredentials) {
				t.Errorf("unexpected: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 {
		t.Fatalf("one TOTP code accepted %d times", ok.Load())
	}
}

func TestPanelAccessSocketGroupAndRefresh(t *testing.T) {
	e := newEnv(t)
	var (
		mu       sync.Mutex
		panelUID uint32
		found    bool
	)
	setPanel := func(uid uint32, ok bool) { mu.Lock(); panelUID, found = uid, ok; mu.Unlock() }
	orig := panelLookup
	panelLookup = func(string) (uint32, uint32, error) {
		mu.Lock()
		defer mu.Unlock()
		if !found {
			return 0, 0, errors.New("unknown user")
		}
		return panelUID, uint32(os.Getgid()), nil
	}
	defer func() { panelLookup = orig }()

	setPanel(0, false) // panel user not created yet
	a := e.newAgent(func(o *Options) { o.SocketPath = "" })
	start(t, a)
	sock := e.p("run/agent.sock")
	waitFor(t, "socket", 5*time.Second, func() bool { _, err := os.Stat(sock); return err == nil })
	st, err := a.Backend().Status(context.Background(), ctl)
	must(t, err)
	if len(st.Warnings) == 0 || !strings.Contains(st.Warnings[0], "panel user") {
		t.Errorf("status hides the missing panel user: %+v", st.Warnings)
	}
	if a.uidAllowed(4242) {
		t.Fatal("unknown panel uid allowed")
	}

	setPanel(4242, true) // created after the agent started
	must(t, a.scheduleTick(context.Background()))
	if !a.uidAllowed(4242) || !a.uidAllowed(0) {
		t.Fatal("panel uid not picked up without restart")
	}
	for _, p := range []struct {
		path string
		mode os.FileMode
	}{{sock, 0o660}, {filepath.Dir(sock), 0o750}} {
		fi, err := os.Stat(p.path)
		must(t, err)
		if gid := fi.Sys().(*syscall.Stat_t).Gid; int(gid) != os.Getgid() || fi.Mode().Perm() != p.mode {
			t.Errorf("%s: mode %v gid %d, want %v gid %d", p.path, fi.Mode().Perm(), gid, p.mode, os.Getgid())
		}
	}
	st, err = a.Backend().Status(context.Background(), ctl)
	must(t, err)
	if len(st.Warnings) != 0 {
		t.Errorf("warnings after the panel user appeared: %v", st.Warnings)
	}
}
