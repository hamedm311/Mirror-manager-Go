package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/agentapi"
	"github.com/hamedm311/Mirror-manager-Go/internal/lock"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
	"github.com/hamedm311/Mirror-manager-Go/internal/volume"
)

func TestMain(m *testing.M) {
	// Cheap hashing for tests (production default is 64 MiB).
	DefaultArgon2 = Argon2Params{Memory: 1024, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32}
	os.Exit(m.Run())
}

const testUUID = "0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0"

// env is a temp "host": a fake volume (mountinfo + by-uuid), a fake rsync
// and a config dir.
type env struct {
	t      *testing.T
	root   string
	offset atomic.Int64 // fake clock offset (ns) added to real time
	ins    *volume.Inspector
	// extraGlobal is appended to mirrord.yaml by writeConfig.
	extraGlobal string
	rsyncdOn    bool // rsyncd.enabled
}

func (e *env) p(s string) string { return filepath.Join(e.root, s) }

func (e *env) now() time.Time { return time.Now().Add(time.Duration(e.offset.Load())) }

func (e *env) advance(d time.Duration) { e.offset.Add(int64(d)) }

// fakeRsync: records "start <dest>" / "end <dest>" in calls.log; the source
// URL decides the behaviour: *bad* → exit 10 (transient), *slow* → sleeps
// 30 s, *vanish* → exit 24, otherwise success with --stats output.
const fakeRsync = `#!/bin/sh
for a; do src=$dst; dst=$a; done
echo "start $dst $src" >> %[1]s
case "$src" in
  *bad*) echo "@ERROR: max connections (1) reached -- try again later"; echo "end $dst" >> %[1]s; exit 10 ;;
  *slow*) sleep 30 ;;
  *) sleep 0.3 ;;
esac
cat <<EOF
Number of files: 10 (reg: 8, dir: 2)
Number of created files: 1
Number of deleted files: 0
Number of regular files transferred: 1
Total file size: 1,234 bytes
Total transferred file size: 100 bytes
EOF
echo "end $dst" >> %[1]s
exit 0
`

func newEnv(t *testing.T) *env {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, root: tmp}
	for _, d := range []string{"vol/m1", "vol/m2", "vol/m3", "vol/m4", "dev/disk/by-uuid", "etc", "bin", "www"} {
		must(t, os.MkdirAll(e.p(d), 0o755))
	}
	must(t, os.WriteFile(e.p("dev/sdz1"), nil, 0o600))
	must(t, os.Symlink("../../sdz1", e.p("dev/disk/by-uuid/"+testUUID)))
	mi := fmt.Sprintf("1 0 253:0 / / rw - xfs /dev/root rw\n60 1 8:17 / %[1]s/vol rw,relatime - ext4 %[1]s/dev/sdz1 rw\n", tmp)
	must(t, os.WriteFile(e.p("mountinfo"), []byte(mi), 0o644))
	must(t, os.WriteFile(e.p("bin/rsync"), []byte(fmt.Sprintf(fakeRsync, e.p("calls.log"))), 0o755))
	e.ins = &volume.Inspector{
		MountInfoPath: e.p("mountinfo"),
		ByUUIDDir:     e.p("dev/disk/by-uuid"),
		Statfs:        func(string) (volume.Space, error) { return volume.Space{Total: 1 << 40, Free: 1 << 39}, nil },
	}
	e.writeConfig(false, "")
	return e
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (e *env) writeConfig(shadow bool, extraMirrors string) {
	e.t.Helper()
	g := fmt.Sprintf(`state_dir: %[1]s/state
run_dir: %[1]s/run
webroot: %[1]s/www
rsync_bin: %[1]s/bin/rsync
timezone: UTC
shadow: %[2]t
limits:
  max_global: 4
  max_per_volume: 1
  max_per_upstream: 4
  max_attempts: 2
  retry_backoff: [1m]
  stop_grace: 1s
volumes:
  - id: v1
    mount: %[1]s/vol
    uuid: %[3]s
    min_free: 1G
site:
  data_file: %[1]s/etc/site.yaml
nginx:
  conf_dir: %[1]s/nginx
  log_dir: %[1]s/nginx-logs
rsyncd:
  enabled: %[4]t
  file: %[1]s/rsyncd.d/mirrord.conf
  pid_file: %[1]s/rsyncd.pid
`, e.root, shadow, testUUID, e.rsyncdOn) + e.extraGlobal
	mirror := func(id, sched string, ups ...string) string {
		q := make([]string, len(ups))
		for i, u := range ups {
			q[i] = fmt.Sprintf("%q", u)
		}
		return fmt.Sprintf(`  - id: %[1]s
    name: Mirror %[1]s
    category: debian
    volume: v1
    path: %[2]s/vol/%[1]s
    enabled: true
    upstreams: [%[3]s]
    schedule: %[4]q
    profile: rsync-archive
    health: {kind: apt}
`, id, e.root, strings.Join(q, ", "), sched)
	}
	ms := "mirrors:\n" +
		mirror("m1", "0 0 1 1 *", "rsync://up1.example/m1") +
		"    trace: {file: project/trace/mirror.test, hostname: mirror.test}\n" +
		mirror("m2", "0 0 1 1 *", "rsync://up2.example/m2") +
		mirror("m3", "0 0 1 1 *", "rsync://bad.example/m3", "rsync://good.example/m3") +
		mirror("m4", "* * * * *", "rsync://slow.example/m4") + extraMirrors
	must(e.t, os.WriteFile(e.p("etc/mirrord.yaml"), []byte(g), 0o644))
	must(e.t, os.WriteFile(e.p("etc/mirrors.yaml"), []byte(ms), 0o644))
}

func (e *env) newAgent(mut ...func(*Options)) *Agent {
	e.t.Helper()
	o := Options{
		ConfigDir:    e.p("etc"),
		SocketPath:   "-",
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:          e.now,
		BootID:       func() (string, error) { return "boot-1", nil },
		Inspector:    e.ins,
		Tick:         time.Hour,
		PollInterval: 50 * time.Millisecond,
		StopPoll:     200 * time.Millisecond,
		OrphanPoll:   50 * time.Millisecond,
		// Volume sampling would race the tests' Statfs hooks; the volume
		// tests call SampleVolumes directly.
		VolumeStartDelay: time.Hour,
		// Health listings never reach the fake rsync (it would log a sync).
		HealthRunner: func(context.Context, []string, []string) ([]byte, error) {
			return nil, errors.New("no upstream listing in tests")
		},
	}
	for _, f := range mut {
		f(&o)
	}
	a, err := New(o)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = a.Close() })
	return a
}

// start runs the agent until the test ends (or stop is called).
func start(t *testing.T, a *Agent) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	var once sync.Once
	var err error
	stop = func() error {
		once.Do(func() {
			cancel()
			select {
			case err = <-done:
			case <-time.After(20 * time.Second):
				err = errors.New("agent did not shut down")
			}
		})
		return err
	}
	t.Cleanup(func() { _ = stop() })
	return stop
}

var ctl = agentapi.Caller{Actor: "test"}

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func runState(t *testing.T, a *Agent, id int64) store.Run {
	t.Helper()
	r, err := a.store.GetRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func waitTerminal(t *testing.T, a *Agent, id int64, timeout time.Duration) store.Run {
	t.Helper()
	var r store.Run
	waitFor(t, fmt.Sprintf("run %d to finish", id), timeout, func() bool {
		r = runState(t, a, id)
		return store.IsTerminal(r.State)
	})
	return r
}

func TestSameVolumeRunsSequentially(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent()
	start(t, a)
	b := a.Backend()
	ctx := context.Background()
	r1, err := b.Run(ctx, ctl, "m1")
	must(t, err)
	r2, err := b.Run(ctx, ctl, "m2")
	must(t, err)
	if _, err := b.Run(ctx, ctl, "m1"); !errors.Is(err, agentapi.ErrAlreadyActive) {
		t.Fatalf("second run of m1: got %v, want already_active", err)
	}
	f1 := waitTerminal(t, a, r1.RunID, 10*time.Second)
	f2 := waitTerminal(t, a, r2.RunID, 10*time.Second)
	for _, f := range []store.Run{f1, f2} {
		if f.State != store.StateSuccess {
			t.Fatalf("run %d: state %s (%s)", f.ID, f.State, f.Error)
		}
		if f.TotalSize == nil || *f.TotalSize != 1234 || f.FilesTransferred == nil || *f.FilesTransferred != 1 {
			t.Errorf("run %d: stats not recorded: %+v", f.ID, f)
		}
		if f.ExitCode == nil || *f.ExitCode != 0 || f.BootID != "boot-1" || f.PID == 0 {
			t.Errorf("run %d: exit/boot/pid not recorded: %+v", f.ID, f)
		}
		want := LogPath(e.p("state"), f.ID, time.Unix(f.StartedAt, 0))
		if f.LogPath != want {
			t.Errorf("log path %q, want %q", f.LogPath, want)
		}
		if b, err := os.ReadFile(want); err != nil || !strings.Contains(string(b), "Number of files") {
			t.Errorf("run log %s: %v %q", want, err, b)
		}
	}
	// calls.log must show strictly alternating start/end (no overlap).
	b2, err := os.ReadFile(e.p("calls.log"))
	must(t, err)
	lines := strings.Split(strings.TrimSpace(string(b2)), "\n")
	if len(lines) != 4 {
		t.Fatalf("calls: %q", lines)
	}
	for i, l := range lines {
		want := "start"
		if i%2 == 1 {
			want = "end"
		}
		if !strings.HasPrefix(l, want) {
			t.Fatalf("runs overlapped on one volume: %q", lines)
		}
	}
	st, err := a.store.GetMirrorState(ctx, "m1")
	must(t, err)
	if st.LastSuccessAt == 0 || st.LastChangeAt == 0 || st.SizeBytes == nil || *st.SizeBytes != 1234 || st.ConsecutiveFailures != 0 {
		t.Errorf("mirror_state not updated: %+v", st)
	}
	tr, err := os.ReadFile(e.p("vol/m1/project/trace/mirror.test"))
	if err != nil || !strings.HasSuffix(string(tr), "UTC "+time.Now().UTC().Format("2006")+"\n") {
		t.Errorf("trace: %v %q", err, tr)
	}
	// Audit trail of the manual runs.
	entries, _, err := a.store.ListAudit(ctx, store.AuditFilter{Action: "mirror.run"})
	must(t, err)
	if len(entries) != 2 || entries[0].Actor != "test" {
		t.Errorf("audit: %+v", entries)
	}
}

func TestTransientFailureRetriesNextUpstream(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent()
	start(t, a)
	ctx := context.Background()
	r, err := a.Backend().Run(ctx, ctl, "m3")
	must(t, err)
	f := waitTerminal(t, a, r.RunID, 10*time.Second)
	if f.State != store.StateFailed || f.ExitCode == nil || *f.ExitCode != 10 || f.Upstream != "rsync://bad.example/m3" {
		t.Fatalf("first attempt: %+v", f)
	}
	if !strings.Contains(f.Error, "exit 10") || !strings.Contains(f.Error, "max connections") {
		t.Errorf("error summary: %q", f.Error)
	}
	var retry store.Run
	waitFor(t, "retry queued", 5*time.Second, func() bool {
		retry, err = a.store.ActiveRun(ctx, "m3")
		return err == nil
	})
	if retry.Trigger != store.TriggerRetry || retry.Attempt != 2 || retry.Upstream != "rsync://good.example/m3" {
		t.Fatalf("retry run: %+v", retry)
	}
	if retry.NotBefore < e.now().Add(50*time.Second).Unix() {
		t.Errorf("retry not_before %d too early (now %d, backoff 1m)", retry.NotBefore, e.now().Unix())
	}
	time.Sleep(200 * time.Millisecond)
	if got := runState(t, a, retry.ID); got.State != store.StateQueued {
		t.Fatalf("retry started before its backoff: %s", got.State)
	}
	st, _ := a.store.GetMirrorState(ctx, "m3")
	if st.ConsecutiveFailures != 1 {
		t.Errorf("consecutive failures %d, want 1", st.ConsecutiveFailures)
	}
	e.advance(2 * time.Minute)
	a.nudge()
	f2 := waitTerminal(t, a, retry.ID, 10*time.Second)
	if f2.State != store.StateSuccess || f2.Upstream != "rsync://good.example/m3" {
		t.Fatalf("retry: %+v", f2)
	}
	// Success after the final attempt: no further retry, failures reset.
	if _, err := a.store.ActiveRun(ctx, "m3"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("unexpected active run after success: %v", err)
	}
	st, _ = a.store.GetMirrorState(ctx, "m3")
	if st.ConsecutiveFailures != 0 {
		t.Errorf("consecutive failures %d after success", st.ConsecutiveFailures)
	}
}

func TestStopRunningAndQueued(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent()
	start(t, a)
	ctx := context.Background()
	b := a.Backend()
	r, err := b.Run(ctx, ctl, "m4") // slow upstream: sleeps 30 s
	must(t, err)
	waitFor(t, "m4 running with pid", 10*time.Second, func() bool {
		x := runState(t, a, r.RunID)
		return x.State == store.StateRunning && x.PID > 0
	})
	// m1 is on the same volume: it must queue behind m4 and can be cancelled.
	q, err := b.Run(ctx, ctl, "m1")
	must(t, err)
	time.Sleep(150 * time.Millisecond)
	stopQ, err := b.Stop(ctx, ctl, "m1")
	must(t, err)
	if stopQ.State != store.StateCancelled || stopQ.RunID != q.RunID {
		t.Fatalf("stop queued: %+v", stopQ)
	}
	t0 := time.Now()
	resp, err := b.Stop(ctx, ctl, "m4")
	must(t, err)
	if resp.State != store.StateRunning || !resp.StopRequested {
		t.Fatalf("stop response: %+v", resp)
	}
	f := waitTerminal(t, a, r.RunID, 5*time.Second)
	if d := time.Since(t0); d > 2*time.Second {
		t.Errorf("stop took %s (want < 2s)", d)
	}
	if f.State != store.StateInterrupted || !strings.Contains(f.Error, "stopped") {
		t.Fatalf("stopped run: %+v", f)
	}
	time.Sleep(150 * time.Millisecond)
	if _, err := a.store.ActiveRun(ctx, "m4"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a stopped run must not be retried: %v", err)
	}
	if _, err := b.Stop(ctx, ctl, "m4"); !errors.Is(err, agentapi.ErrNotFound) {
		t.Errorf("stop without active run: %v", err)
	}
	if _, err := b.Stop(ctx, ctl, "nope"); !errors.Is(err, agentapi.ErrNotFound) {
		t.Errorf("stop unknown mirror: %v", err)
	}
	st, _ := a.store.GetMirrorState(ctx, "m4")
	if st.ConsecutiveFailures != 0 {
		t.Errorf("an operator stop is not a mirror failure: %+v", st)
	}
}

func TestStopViaDBFlagIsHonoured(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent()
	start(t, a)
	ctx := context.Background()
	r, err := a.Backend().Run(ctx, ctl, "m4")
	must(t, err)
	waitFor(t, "running", 10*time.Second, func() bool { return runState(t, a, r.RunID).PID > 0 })
	// Flag only in the DB (no channel signal): the poller must pick it up.
	_, err = a.store.RequestStop(ctx, r.RunID, e.now().Unix())
	must(t, err)
	t0 := time.Now()
	f := waitTerminal(t, a, r.RunID, 5*time.Second)
	if d := time.Since(t0); d > 2*time.Second || f.State != store.StateInterrupted {
		t.Fatalf("db stop: %s after %s", f.State, d)
	}
}

func TestShutdownInterruptsRunningSyncs(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent()
	stop := start(t, a)
	ctx := context.Background()
	r, err := a.Backend().Run(ctx, ctl, "m4")
	must(t, err)
	waitFor(t, "running", 10*time.Second, func() bool { return runState(t, a, r.RunID).PID > 0 })
	pid := runState(t, a, r.RunID).PID
	if err := stop(); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	st, err := store.Open(e.p("state/mirrord.db"), true)
	must(t, err)
	defer st.Close()
	f, err := st.GetRun(ctx, r.RunID)
	must(t, err)
	if f.State != store.StateInterrupted || !strings.Contains(f.Error, "shutdown") {
		t.Fatalf("after shutdown: %+v", f)
	}
	if ProcessAlive(pid, "") {
		t.Errorf("sync process %d survived the agent shutdown", pid)
	}
}

func TestShadowModeNeverExecutes(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(true, "")
	a := e.newAgent()
	ctx := context.Background()
	must(t, a.ensureMirrorStates(ctx, a.Config()))
	must(t, a.scheduleTick(ctx)) // first_seen: no catch-up
	e.advance(61 * time.Second)
	must(t, a.scheduleTick(ctx)) // m4 ("* * * * *") is due
	runs, err := a.store.ListRecent(ctx, store.RunFilter{MirrorID: "m4"})
	must(t, err)
	if len(runs) != 1 || runs[0].State != store.StateShadow || runs[0].Trigger != store.TriggerShadow {
		t.Fatalf("shadow runs: %+v", runs)
	}
	resp, err := a.Backend().Run(ctx, ctl, "m1")
	must(t, err)
	if resp.State != store.StateShadow {
		t.Fatalf("manual run in shadow mode: %+v", resp)
	}
	// A queued run left from live mode (manual run or retry before a rollback
	// to shadow) is not executed: it is cancelled, so it cannot start when
	// shadow is switched off again and does not block shadow decisions.
	left, err := a.store.Enqueue(ctx, store.NewRun{MirrorID: "m2", Trigger: store.TriggerManual, QueuedAt: e.now().Unix()})
	must(t, err)
	retry, err := a.store.Enqueue(ctx, store.NewRun{MirrorID: "m3", Trigger: store.TriggerRetry, Attempt: 2,
		QueuedAt: e.now().Unix(), NotBefore: e.now().Add(15 * time.Minute).Unix()})
	must(t, err)
	start(t, a)
	for _, id := range []int64{left, retry} {
		if got := waitTerminal(t, a, id, 5*time.Second); got.State != store.StateCancelled {
			t.Errorf("leftover run %d in shadow mode: %+v", id, got)
		}
	}
	if _, err := os.Stat(e.p("calls.log")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rsync was executed in shadow mode (%v)", err)
	}
	st, _ := a.store.GetMirrorState(ctx, "m4")
	if st.NextRunAt == 0 {
		t.Errorf("next_run_at not persisted in shadow mode")
	}
}

func TestScheduledRunExecutes(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent()
	ctx := context.Background()
	must(t, a.ensureMirrorStates(ctx, a.Config()))
	must(t, a.scheduleTick(ctx))
	e.advance(61 * time.Second)
	must(t, a.scheduleTick(ctx))
	r, err := a.store.ActiveRun(ctx, "m4")
	must(t, err)
	if r.Trigger != store.TriggerSchedule || r.Upstream != "rsync://slow.example/m4" {
		t.Fatalf("scheduled run: %+v", r)
	}
	// Pausing the mirror cancels its scheduled (not manual) queued run.
	_, err = a.Backend().Pause(ctx, ctl, "m4")
	must(t, err)
	start(t, a)
	f := waitTerminal(t, a, r.ID, 5*time.Second)
	if f.State != store.StateCancelled {
		t.Fatalf("paused mirror's scheduled run: %+v", f)
	}
	e.advance(61 * time.Second)
	must(t, a.scheduleTick(ctx))
	if _, err := a.store.ActiveRun(ctx, "m4"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("paused mirror got a run: %v", err)
	}
}

func TestReloadInvalidKeepsOld(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent()
	ctx := context.Background()
	b := a.Backend()
	old := a.Config()
	must(t, os.WriteFile(e.p("etc/mirrors.yaml"), []byte("mirrors:\n  - id: Bad_ID\n    bogus: 1\n"), 0o644))
	_, err := b.Reload(ctx, ctl)
	if !errors.Is(err, agentapi.ErrInvalid) {
		t.Fatalf("invalid reload: %v", err)
	}
	if a.Config() != old {
		t.Fatal("config replaced by an invalid one")
	}
	st, err := b.Status(ctx, ctl)
	must(t, err)
	if st.ConfigError == "" || st.Mirrors != 4 {
		t.Errorf("status after rejected reload: %+v", st)
	}
	// Valid change: one more mirror.
	e.writeConfig(false, `  - id: m5
    name: Mirror m5
    category: debian
    volume: v1
    path: `+e.p("vol/m5")+`
    enabled: false
    upstreams: ["rsync://up5.example/m5"]
    schedule: "0 1 * * *"
    profile: rsync-archive
    health: {kind: apt}
`)
	res, err := b.Reload(ctx, ctl)
	must(t, err)
	if !res.Changed || res.Mirrors != 5 {
		t.Fatalf("reload: %+v", res)
	}
	if st, _ := b.Status(ctx, ctl); st.ConfigError != "" {
		t.Errorf("config error not cleared: %q", st.ConfigError)
	}
	if _, err := b.Run(ctx, ctl, "m5"); !errors.Is(err, agentapi.ErrInvalid) {
		t.Errorf("run of disabled mirror: %v", err)
	}
	res, err = b.Reload(ctx, ctl)
	must(t, err)
	if res.Changed {
		t.Errorf("identical reload reported a change")
	}
	entries, _, _ := a.store.ListAudit(ctx, store.AuditFilter{Action: "config.reload_failed"})
	if len(entries) != 1 {
		t.Errorf("rejected reload not audited: %+v", entries)
	}
}

func TestPreflightFailureFailsRun(t *testing.T) {
	e := newEnv(t)
	// Wrong filesystem UUID on the volume.
	must(t, os.Rename(e.p("dev/disk/by-uuid/"+testUUID), e.p("dev/disk/by-uuid/11111111-2222-3333-4444-555555555555")))
	a := e.newAgent()
	start(t, a)
	r, err := a.Backend().Run(context.Background(), ctl, "m1")
	must(t, err)
	f := waitTerminal(t, a, r.RunID, 5*time.Second)
	if f.State != store.StateFailed || !strings.HasPrefix(f.Error, "preflight:") || !strings.Contains(f.Error, "wrong filesystem") {
		t.Fatalf("preflight run: %+v", f)
	}
	if _, err := os.Stat(e.p("calls.log")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("rsync ran despite failed preflight")
	}
}

func TestLegacyLockHeldElsewhereKeepsRunQueued(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(false, "")
	ms, _ := os.ReadFile(e.p("etc/mirrors.yaml"))
	ms = []byte(strings.Replace(string(ms), "    trace: {file:", "    legacy_lock: "+e.p("cron/m1.lock")+"\n    trace: {file:", 1))
	must(t, os.WriteFile(e.p("etc/mirrors.yaml"), ms, 0o644))
	a := e.newAgent()
	held, err := lockAll(e.p("cron/m1.lock"))
	must(t, err)
	start(t, a)
	r, err := a.Backend().Run(context.Background(), ctl, "m1")
	must(t, err)
	time.Sleep(300 * time.Millisecond)
	if s := runState(t, a, r.RunID).State; s != store.StateQueued {
		t.Fatalf("run started although cron holds the legacy lock: %s", s)
	}
	must(t, held.Release())
	if f := waitTerminal(t, a, r.RunID, 10*time.Second); f.State != store.StateSuccess {
		t.Fatalf("after lock release: %+v", f)
	}
}

func TestRecoveryAtStart(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent()
	ctx := context.Background()
	mk := func(mirror, boot string, pid int) int64 {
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
	rebooted := mk("m1", "boot-0", 4242)
	dead := mk("m2", "boot-1", 4343)
	alive := mk("m3", "boot-1", 4444)
	must(t, a.Close())

	var aliveFlag atomic.Bool
	aliveFlag.Store(true)
	a = e.newAgent(func(o *Options) {
		o.IsAlive = func(pid int, argv0 string) bool {
			return pid == 4444 && aliveFlag.Load() && argv0 == e.p("bin/rsync")
		}
	})
	start(t, a)
	waitFor(t, "recovery", 5*time.Second, func() bool { return runState(t, a, dead).State == store.StateInterrupted })
	if f := runState(t, a, rebooted); f.State != store.StateInterrupted || !strings.Contains(f.Error, "rebooted") {
		t.Errorf("rebooted run: %+v", f)
	}
	if f := runState(t, a, alive); f.State != store.StateRunning {
		t.Fatalf("still-alive run must stay running: %+v", f)
	}
	// The orphan blocks a second run of its mirror.
	if _, err := a.Backend().Run(ctx, ctl, "m3"); !errors.Is(err, agentapi.ErrAlreadyActive) {
		t.Errorf("run next to orphan: %v", err)
	}
	aliveFlag.Store(false)
	if f := waitTerminal(t, a, alive, 5*time.Second); f.State != store.StateInterrupted {
		t.Errorf("orphan after exit: %+v", f)
	}
}

func TestAPIOverSocket(t *testing.T) {
	e := newEnv(t)
	sock := e.p("run/agent.sock")
	a := e.newAgent(func(o *Options) { o.SocketPath = "" }) // default run_dir/agent.sock
	stop := start(t, a)
	c := agentapi.NewClient(sock, agentapi.WithTimeout(5*time.Second))
	defer c.Close()
	ctx := context.Background()
	waitFor(t, "socket", 5*time.Second, func() bool { _, err := os.Stat(sock); return err == nil })
	st, err := c.Status(ctx, agentapi.Caller{})
	must(t, err)
	if st.BootID != "boot-1" || st.Mirrors != 4 || st.PID != os.Getpid() {
		t.Errorf("status: %+v", st)
	}
	r, err := c.Run(ctx, agentapi.Caller{Actor: "ctl:test"}, "m2")
	must(t, err)
	if f := waitTerminal(t, a, r.RunID, 10*time.Second); f.State != store.StateSuccess || f.RequestedBy != "ctl:test" {
		t.Fatalf("run via socket: %+v", f)
	}
	if _, err := c.Purge(ctx, agentapi.Caller{Actor: "ctl:test"}, "od1", ""); !errors.Is(err, agentapi.ErrNotFound) {
		t.Errorf("purge of an unconfigured instant mirror: %v", err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("socket left behind: %v", err)
	}
}

// lockAll stands in for the old cron job holding its flock.
func lockAll(p string) (*lock.FileLock, error) { return lock.TryLock(p) }
