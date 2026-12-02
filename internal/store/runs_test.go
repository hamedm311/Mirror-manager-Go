package store

import (
	"errors"
	"testing"
)

func i64(v int64) *int64 { return &v }

func mustEnqueue(t *testing.T, s *Store, n NewRun) int64 {
	t.Helper()
	id, err := s.Enqueue(ctx, n)
	if err != nil {
		t.Fatalf("Enqueue(%+v): %v", n, err)
	}
	return id
}

func TestEnqueueOneActivePerMirror(t *testing.T) {
	s := newStore(t)
	id := mustEnqueue(t, s, NewRun{MirrorID: "debian", Trigger: TriggerSchedule, QueuedAt: 100})
	if _, err := s.Enqueue(ctx, NewRun{MirrorID: "debian", Trigger: TriggerManual, QueuedAt: 101}); !errors.Is(err, ErrAlreadyActive) {
		t.Fatalf("second queued: err = %v, want ErrAlreadyActive", err)
	}
	// other mirror unaffected
	mustEnqueue(t, s, NewRun{MirrorID: "ubuntu", Trigger: TriggerSchedule, QueuedAt: 100})
	// running also blocks
	if _, ok, err := s.ClaimNext(ctx, 200, func(r Run) bool { return r.ID == id }); !ok || err != nil {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if _, err := s.Enqueue(ctx, NewRun{MirrorID: "debian", Trigger: TriggerManual, QueuedAt: 201}); !errors.Is(err, ErrAlreadyActive) {
		t.Fatalf("while running: err = %v", err)
	}
	// shadow rows never conflict
	mustEnqueue(t, s, NewRun{MirrorID: "debian", Trigger: TriggerShadow, QueuedAt: 202})
	mustEnqueue(t, s, NewRun{MirrorID: "debian", Trigger: TriggerShadow, QueuedAt: 203})
	// finishing frees the slot
	if err := s.Finish(ctx, id, RunResult{State: StateSuccess, FinishedAt: 300}); err != nil {
		t.Fatal(err)
	}
	mustEnqueue(t, s, NewRun{MirrorID: "debian", Trigger: TriggerSchedule, QueuedAt: 301})
}

func TestEnqueueValidation(t *testing.T) {
	s := newStore(t)
	tests := []NewRun{
		{Trigger: TriggerManual, QueuedAt: 1},
		{MirrorID: "x", Trigger: TriggerManual},
		{MirrorID: "x", Trigger: "bogus", QueuedAt: 1}, // CHECK constraint
	}
	for _, n := range tests {
		if _, err := s.Enqueue(ctx, n); err == nil || errors.Is(err, ErrAlreadyActive) {
			t.Errorf("Enqueue(%+v) err = %v, want validation error", n, err)
		}
	}
	id := mustEnqueue(t, s, NewRun{MirrorID: "x", Trigger: TriggerShadow, QueuedAt: 5})
	r, _ := s.GetRun(ctx, id)
	if r.State != StateShadow || r.FinishedAt != 5 || r.Attempt != 1 {
		t.Fatalf("shadow row = %+v", r)
	}
}

func TestClaimNextOrdering(t *testing.T) {
	s := newStore(t)
	// priority first, then queued_at, then id; not_before honoured
	a := mustEnqueue(t, s, NewRun{MirrorID: "a", Trigger: TriggerSchedule, Priority: 9, QueuedAt: 10})
	b := mustEnqueue(t, s, NewRun{MirrorID: "b", Trigger: TriggerSchedule, Priority: 1, QueuedAt: 50})
	c := mustEnqueue(t, s, NewRun{MirrorID: "c", Trigger: TriggerRetry, Priority: 0, QueuedAt: 5, NotBefore: 1000})
	d := mustEnqueue(t, s, NewRun{MirrorID: "d", Trigger: TriggerSchedule, Priority: 9, QueuedAt: 10})

	var order []int64
	for {
		r, ok, err := s.ClaimNext(ctx, 100, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		if r.State != StateRunning || r.StartedAt != 100 {
			t.Fatalf("claimed run = %+v", r)
		}
		order = append(order, r.ID)
	}
	want := []int64{b, a, d}
	if len(order) != len(want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("order = %v, want %v", order, want)
		}
	}
	// c becomes claimable once not_before passes
	r, ok, err := s.ClaimNext(ctx, 1000, nil)
	if err != nil || !ok || r.ID != c {
		t.Fatalf("claim at 1000 = %v %v %v", r.ID, ok, err)
	}
}

func TestClaimNextAcceptSkips(t *testing.T) {
	s := newStore(t)
	a := mustEnqueue(t, s, NewRun{MirrorID: "a", Trigger: TriggerSchedule, Priority: 1, QueuedAt: 1})
	b := mustEnqueue(t, s, NewRun{MirrorID: "b", Trigger: TriggerSchedule, Priority: 2, QueuedAt: 1})
	var seen []int64
	r, ok, err := s.ClaimNext(ctx, 10, func(r Run) bool { seen = append(seen, r.ID); return r.ID == b })
	if err != nil || !ok || r.ID != b {
		t.Fatalf("claim = %+v %v %v", r, ok, err)
	}
	if len(seen) != 2 || seen[0] != a {
		t.Fatalf("accept saw %v", seen)
	}
	if got, _ := s.GetRun(ctx, a); got.State != StateQueued {
		t.Fatalf("skipped run state = %s", got.State)
	}
	if _, ok, _ := s.ClaimNext(ctx, 10, func(Run) bool { return false }); ok {
		t.Fatal("claimed although accept refused all")
	}
}

func TestRunLifecycle(t *testing.T) {
	s := newStore(t)
	id := mustEnqueue(t, s, NewRun{MirrorID: "m", Trigger: TriggerManual, Priority: 3, QueuedAt: 1, RequestedBy: "admin"})
	if err := s.MarkRunning(ctx, id, 4242, "boot", "rsync://a/", "/l/run.log"); err == nil {
		t.Fatal("MarkRunning on a queued run must fail")
	}
	if _, ok, _ := s.ClaimNext(ctx, 2, nil); !ok {
		t.Fatal("claim failed")
	}
	if err := s.MarkRunning(ctx, id, 4242, "boot", "rsync://a/", "/l/run.log"); err != nil {
		t.Fatal(err)
	}
	res := RunResult{State: StateSuccess, FinishedAt: 9, ExitCode: i64(0), BytesTransferred: i64(1 << 40),
		FilesTransferred: i64(3), FilesDeleted: i64(0), TotalSize: i64(5), TotalFiles: i64(6)}
	if err := s.Finish(ctx, id, res); err != nil {
		t.Fatal(err)
	}
	r, err := s.GetRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if r.State != StateSuccess || r.PID != 4242 || r.BootID != "boot" || r.Upstream != "rsync://a/" ||
		r.LogPath != "/l/run.log" || r.StartedAt != 2 || r.FinishedAt != 9 || *r.ExitCode != 0 ||
		*r.BytesTransferred != 1<<40 || *r.FilesDeleted != 0 || r.RequestedBy != "admin" || r.Priority != 3 {
		t.Fatalf("run = %+v", r)
	}
	if err := s.Finish(ctx, id, RunResult{State: StateFailed, FinishedAt: 10}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("double finish err = %v", err)
	}
	if err := s.Finish(ctx, 999, RunResult{State: StateFailed}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("finish missing err = %v", err)
	}
	if err := s.Finish(ctx, id, RunResult{State: StateRunning}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("finish non-terminal err = %v", err)
	}
	if _, err := s.GetRun(ctx, 999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetRun missing err = %v", err)
	}
	last, err := s.LastFinished(ctx, "m")
	if err != nil || last.ID != id {
		t.Fatalf("LastFinished = %v %v", last.ID, err)
	}
	// nullable stats stay nil when unknown
	id2 := mustEnqueue(t, s, NewRun{MirrorID: "m", Trigger: TriggerManual, QueuedAt: 20})
	if err := s.Finish(ctx, id2, RunResult{State: StateCancelled, FinishedAt: 21}); err != nil {
		t.Fatal(err)
	}
	r2, _ := s.GetRun(ctx, id2)
	if r2.ExitCode != nil || r2.BytesTransferred != nil || r2.StartedAt != 0 || r2.PID != 0 {
		t.Fatalf("unknown fields not nil/zero: %+v", r2)
	}
}

func TestRequestStop(t *testing.T) {
	s := newStore(t)
	q := mustEnqueue(t, s, NewRun{MirrorID: "q", Trigger: TriggerManual, QueuedAt: 1})
	r, err := s.RequestStop(ctx, q, 5)
	if err != nil || r.State != StateCancelled || r.FinishedAt != 5 {
		t.Fatalf("stop queued = %+v %v", r, err)
	}
	run := mustEnqueue(t, s, NewRun{MirrorID: "r", Trigger: TriggerManual, QueuedAt: 1})
	s.ClaimNext(ctx, 2, nil)
	r, err = s.RequestStop(ctx, run, 6)
	if err != nil || r.State != StateRunning || !r.StopRequested {
		t.Fatalf("stop running = %+v %v", r, err)
	}
	if got, _ := s.GetRun(ctx, run); !got.StopRequested || got.State != StateRunning {
		t.Fatalf("stored = %+v", got)
	}
	if _, err := s.RequestStop(ctx, q, 7); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("stop finished err = %v", err)
	}
	if _, err := s.RequestStop(ctx, 404, 7); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stop missing err = %v", err)
	}
}

func TestListRecentAndActive(t *testing.T) {
	s := newStore(t)
	var ids []int64
	for i := int64(1); i <= 5; i++ {
		id := mustEnqueue(t, s, NewRun{MirrorID: "a", Trigger: TriggerSchedule, QueuedAt: i})
		if i < 5 {
			s.Finish(ctx, id, RunResult{State: StateFailed, FinishedAt: i})
		}
		ids = append(ids, id)
	}
	b := mustEnqueue(t, s, NewRun{MirrorID: "b", Trigger: TriggerSchedule, QueuedAt: 1})
	tests := []struct {
		name string
		f    RunFilter
		want []int64
	}{
		{"all", RunFilter{}, []int64{b, ids[4], ids[3], ids[2], ids[1], ids[0]}},
		{"mirror", RunFilter{MirrorID: "b"}, []int64{b}},
		{"states", RunFilter{States: []string{StateQueued}}, []int64{b, ids[4]}},
		{"limit", RunFilter{MirrorID: "a", Limit: 2}, []int64{ids[4], ids[3]}},
		{"page", RunFilter{MirrorID: "a", Limit: 2, BeforeID: ids[3]}, []int64{ids[2], ids[1]}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := s.ListRecent(ctx, tt.f)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("got %d runs, want %d", len(got), len(tt.want))
			}
			for i := range got {
				if got[i].ID != tt.want[i] {
					t.Fatalf("got[%d] = %d, want %d", i, got[i].ID, tt.want[i])
				}
			}
		})
	}
	s.ClaimNext(ctx, 10, func(r Run) bool { return r.MirrorID == "b" })
	act, err := s.ListActive(ctx)
	if err != nil || len(act) != 2 || act[0].ID != b || act[0].State != StateRunning {
		t.Fatalf("ListActive = %+v %v", act, err)
	}
	if a, err := s.ActiveRun(ctx, "a"); err != nil || a.ID != ids[4] {
		t.Fatalf("ActiveRun = %v %v", a.ID, err)
	}
	if _, err := s.ActiveRun(ctx, "zzz"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ActiveRun missing = %v", err)
	}
}

func TestRecoverInterrupted(t *testing.T) {
	s := newStore(t)
	mk := func(m string, pid int, boot string) int64 {
		id := mustEnqueue(t, s, NewRun{MirrorID: m, Trigger: TriggerSchedule, QueuedAt: 1})
		s.ClaimNext(ctx, 2, func(r Run) bool { return r.ID == id })
		if pid != 0 {
			if err := s.MarkRunning(ctx, id, pid, boot, "", ""); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	oldBoot := mk("old-boot", 100, "boot-1")
	dead := mk("dead", 200, "boot-2")
	alive := mk("alive", 300, "boot-2")
	noPid := mk("nopid", 0, "")
	queued := mustEnqueue(t, s, NewRun{MirrorID: "queued", Trigger: TriggerSchedule, QueuedAt: 1})

	isAlive := func(pid int) bool { return pid == 300 || pid == 100 }
	intr, al, err := s.RecoverInterrupted(ctx, "boot-2", 50, isAlive)
	if err != nil {
		t.Fatal(err)
	}
	if len(al) != 1 || al[0].ID != alive {
		t.Fatalf("alive = %+v", al)
	}
	wantIntr := map[int64]bool{oldBoot: true, dead: true, noPid: true}
	if len(intr) != len(wantIntr) {
		t.Fatalf("interrupted = %v", intr)
	}
	for _, id := range intr {
		if !wantIntr[id] {
			t.Fatalf("unexpected interrupted %d", id)
		}
		r, _ := s.GetRun(ctx, id)
		if r.State != StateInterrupted || r.FinishedAt != 50 || r.Error == "" {
			t.Fatalf("run %d = %+v", id, r)
		}
	}
	if r, _ := s.GetRun(ctx, queued); r.State != StateQueued {
		t.Fatalf("queued run touched: %s", r.State)
	}
	if r, _ := s.GetRun(ctx, oldBoot); r.Error != "agent restarted: host rebooted" {
		t.Fatalf("reboot reason = %q", r.Error)
	}
}

func TestRunEvents(t *testing.T) {
	s := newStore(t)
	id := mustEnqueue(t, s, NewRun{MirrorID: "m", Trigger: TriggerManual, QueuedAt: 1})
	for i, lvl := range []string{"info", "warn", "error"} {
		if _, err := s.AddRunEvent(ctx, id, int64(10-i), lvl, "msg "+lvl); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.AddRunEvent(ctx, id, 1, "debug", "x"); err == nil {
		t.Fatal("bad level accepted")
	}
	if _, err := s.AddRunEvent(ctx, 999, 1, "info", "x"); err == nil {
		t.Fatal("event for missing run accepted (foreign key)")
	}
	ev, err := s.ListRunEvents(ctx, id)
	if err != nil || len(ev) != 3 || ev[0].Level != "error" || ev[2].TS != 10 {
		t.Fatalf("events = %+v %v", ev, err)
	}
}
