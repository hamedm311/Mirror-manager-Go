package scheduler

import (
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

// Wednesday 2026-12-02.
func at(h, m, s int) time.Time { return time.Date(2026, 12, 2, h, m, s, 0, time.UTC) }

func mirror(id, sched string) config.Mirror {
	return config.Mirror{ID: id, Enabled: true, Schedule: sched, Profile: "rsync-archive",
		Upstreams: []string{"rsync://a.example/x/", "rsync://b.example/x/"}}
}

func TestNext(t *testing.T) {
	tehran := time.FixedZone("IRST", 3*3600+1800)
	tests := []struct {
		name  string
		sched string
		after time.Time
		want  time.Time
		err   bool
	}{
		{"hourly", "0 * * * *", at(10, 0, 0), at(11, 0, 0), false},
		{"strictly after", "0 * * * *", at(10, 59, 59), at(11, 0, 0), false},
		{"every 6h offset", "10 */6 * * *", at(6, 10, 0), at(12, 10, 0), false},
		{"sunday as 7", "0 3 * * 7", at(10, 0, 0), time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC), false},
		{"sunday as 0", "0 3 * * 0", at(10, 0, 0), time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC), false},
		{"range ending in 7", "0 3 * * 6-7", at(10, 0, 0), time.Date(2026, 12, 5, 3, 0, 0, 0, time.UTC), false},
		{"input zone converted to UTC", "0 * * * *", time.Date(2026, 12, 2, 13, 45, 0, 0, tehran), at(11, 0, 0), false},
		{"leap day fires", "0 0 29 2 *", at(0, 0, 0), time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC), false},
		{"impossible date", "0 0 31 2 *", at(0, 0, 0), time.Time{}, true},
		{"descriptor", "@daily", at(0, 0, 0), time.Time{}, true},
		{"six fields", "0 0 * * * *", at(0, 0, 0), time.Time{}, true},
		{"TZ prefix", "TZ=Asia/Tehran 0 0 * * *", at(0, 0, 0), time.Time{}, true},
		{"out of range", "60 * * * *", at(0, 0, 0), time.Time{}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Next(mirror("m", tc.sched), tc.after)
			if (err != nil) != tc.err {
				t.Fatalf("err = %v, want err %v", err, tc.err)
			}
			if !got.Equal(tc.want) {
				t.Errorf("Next = %v, want %v", got, tc.want)
			}
			if err == nil && got.Location() != time.UTC {
				t.Errorf("location %v, want UTC", got.Location())
			}
		})
	}
}

// Schedules are UTC: local daylight-saving transitions never shift or
// duplicate fires.
func TestNextIsDSTFree(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip("tzdata not available:", err)
	}
	m := mirror("m", "30 2 * * *") // 02:30 does not exist in New York on 2026-03-08
	cur := time.Date(2026, 3, 1, 0, 0, 0, 0, ny)
	var prev time.Time
	for i := range 60 {
		n, err := Next(m, cur)
		if err != nil {
			t.Fatal(err)
		}
		if n.Hour() != 2 || n.Minute() != 30 || n.Location() != time.UTC {
			t.Fatalf("fire %d at %v", i, n)
		}
		if !prev.IsZero() && n.Sub(prev) != 24*time.Hour {
			t.Fatalf("gap %v between %v and %v", n.Sub(prev), prev, n)
		}
		prev, cur = n, n.In(ny)
	}
}

// Impossible expressions are rejected when the config is validated, and
// rejecting them is cheap (no CPU spin in robfig's search).
func TestImpossibleScheduleRejectedQuickly(t *testing.T) {
	for _, expr := range []string{"0 0 31 2 *", "0 0 30 2 *", "0 0 31 4,6,9,11 *"} {
		start := time.Now()
		if _, err := config.ParseSchedule(expr); err == nil {
			t.Errorf("%q accepted", expr)
		}
		if d := time.Since(start); d > 500*time.Millisecond {
			t.Errorf("%q took %v to reject", expr, d)
		}
	}
	for _, expr := range []string{"0 0 29 2 *", "0 0 31 * *", "*/5 * * * *", "0 3 * * 7", "0 0 31 2 7"} { // dom OR dow: Sundays in Feb fire
		if _, err := config.ParseSchedule(expr); err != nil {
			t.Errorf("%q rejected: %v", expr, err)
		}
	}
}

func TestDecide(t *testing.T) {
	hourly := mirror("hourly", "0 * * * *")
	sixh := mirror("sixh", "10 */6 * * *")
	half := mirror("half", "30 * * * *")
	sunday7 := mirror("sun7", "0 3 * * 7")
	disabled := mirror("off", "0 * * * *")
	disabled.Enabled = false
	prio := mirror("prio", "0 * * * *")
	prio.Priority = 3
	impossible := mirror("bad", "0 0 31 2 *") // bypassed validation
	descriptor := mirror("desc", "@hourly")

	tests := []struct {
		name   string
		m      config.Mirror
		st     State
		now    time.Time
		opt    Options
		action Action
		reason Reason
		fire   time.Time
		late   time.Duration
		next   time.Time
		shadow bool
		prio   int
		err    bool
	}{
		{name: "disabled", m: disabled, st: State{NextRunAt: at(10, 0, 0)}, now: at(10, 0, 5),
			action: None, reason: ReasonDisabled},
		{name: "paused", m: hourly, st: State{Paused: true, NextRunAt: at(10, 0, 0)}, now: at(10, 0, 5),
			action: None, reason: ReasonPaused},
		{name: "first seen: no catch-up", m: hourly, now: at(10, 0, 5),
			action: None, reason: ReasonFirstSeen, next: at(11, 0, 0)},
		{name: "waiting", m: hourly, st: State{NextRunAt: at(11, 0, 0)}, now: at(10, 30, 0),
			action: None, reason: ReasonWaiting, next: at(11, 0, 0)},
		{name: "fire exactly now", m: hourly, st: State{NextRunAt: at(10, 0, 0)}, now: at(10, 0, 0),
			action: Enqueue, reason: ReasonSchedule, fire: at(10, 0, 0), next: at(11, 0, 0)},
		{name: "on time within tick", m: hourly, st: State{NextRunAt: at(10, 0, 0)}, now: at(10, 0, 12),
			action: Enqueue, reason: ReasonSchedule, fire: at(10, 0, 0), late: 12 * time.Second, next: at(11, 0, 0)},
		{name: "late beyond slack is misfire", m: hourly, st: State{NextRunAt: at(10, 0, 0)}, now: at(10, 5, 0),
			action: Enqueue, reason: ReasonMisfire, fire: at(10, 0, 0), late: 5 * time.Minute, next: at(11, 0, 0)},
		{name: "custom slack", m: hourly, st: State{NextRunAt: at(10, 0, 0)}, now: at(10, 5, 0), opt: Options{Slack: 10 * time.Minute},
			action: Enqueue, reason: ReasonSchedule, fire: at(10, 0, 0), late: 5 * time.Minute, next: at(11, 0, 0)},
		{name: "active run: no duplicate", m: hourly, st: State{Active: true, NextRunAt: at(10, 0, 0)}, now: at(10, 0, 12),
			action: Skip, reason: ReasonActive, fire: at(10, 0, 0), late: 12 * time.Second, next: at(11, 0, 0)},
		{name: "active run but nothing due", m: hourly, st: State{Active: true, NextRunAt: at(11, 0, 0)}, now: at(10, 0, 12),
			action: None, reason: ReasonWaiting, next: at(11, 0, 0)},
		{name: "3h downtime hourly: one run for the latest fire", m: hourly, st: State{NextRunAt: at(10, 0, 0)}, now: at(13, 10, 0),
			action: Enqueue, reason: ReasonMisfire, fire: at(13, 0, 0), late: 10 * time.Minute, next: at(14, 0, 0)},
		{name: "3h downtime hourly, latest miss too old", m: hourly, st: State{NextRunAt: at(10, 0, 0)}, now: at(13, 40, 0),
			action: Skip, reason: ReasonMissed, fire: at(10, 0, 0), late: 3*time.Hour + 40*time.Minute, next: at(14, 0, 0)},
		{name: "3h downtime 6-hourly: missed", m: sixh, st: State{NextRunAt: at(6, 10, 0)}, now: at(9, 30, 0),
			action: Skip, reason: ReasonMissed, fire: at(6, 10, 0), late: 3*time.Hour + 20*time.Minute, next: at(12, 10, 0)},
		{name: "3h downtime with 4h window", m: hourly, st: State{NextRunAt: at(10, 0, 0)}, now: at(13, 10, 0), opt: Options{MisfireWindow: 4 * time.Hour},
			action: Enqueue, reason: ReasonMisfire, fire: at(13, 0, 0), late: 10 * time.Minute, next: at(14, 0, 0)},
		{name: "window boundary: exactly window old is missed", m: hourly, st: State{NextRunAt: at(10, 0, 0)}, now: at(10, 30, 0),
			action: Skip, reason: ReasonMissed, fire: at(10, 0, 0), late: 30 * time.Minute, next: at(11, 0, 0)},
		{name: "window boundary: one second younger enqueues", m: hourly, st: State{NextRunAt: at(10, 0, 0)}, now: at(10, 29, 59),
			action: Enqueue, reason: ReasonMisfire, fire: at(10, 0, 0), late: 29*time.Minute + 59*time.Second, next: at(11, 0, 0)},
		{name: "sub-second now at boundary", m: hourly, st: State{NextRunAt: at(10, 0, 0)}, now: at(10, 30, 0).Add(-time.Millisecond),
			action: Enqueue, reason: ReasonMisfire, fire: at(10, 0, 0), late: 30*time.Minute - time.Millisecond, next: at(11, 0, 0)},
		{name: "schedule changed: stale next_run_at not a fire", m: half, st: State{NextRunAt: at(10, 0, 0)}, now: at(10, 31, 0),
			action: Enqueue, reason: ReasonSchedule, fire: at(10, 30, 0), late: time.Minute, next: at(11, 30, 0)},
		{name: "schedule changed: no fire since", m: half, st: State{NextRunAt: at(10, 0, 0)}, now: at(10, 20, 0),
			action: Skip, reason: ReasonMissed, fire: at(10, 0, 0), late: 20 * time.Minute, next: at(10, 30, 0)},
		{name: "clock moved back: next recomputed from now", m: hourly, st: State{NextRunAt: at(23, 0, 0)}, now: at(10, 30, 0),
			action: None, reason: ReasonWaiting, next: at(11, 0, 0)},
		{name: "sunday as 7", m: sunday7, now: at(10, 0, 0),
			action: None, reason: ReasonFirstSeen, next: time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC)},
		{name: "sunday as 7 fires", m: sunday7, st: State{NextRunAt: time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC)},
			now:    time.Date(2026, 12, 6, 3, 0, 20, 0, time.UTC),
			action: Enqueue, reason: ReasonSchedule, fire: time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC), late: 20 * time.Second,
			next: time.Date(2026, 12, 13, 3, 0, 0, 0, time.UTC)},
		{name: "shadow marks enqueue", m: hourly, st: State{NextRunAt: at(10, 0, 0)}, now: at(10, 0, 5), opt: Options{Shadow: true},
			action: Enqueue, reason: ReasonSchedule, fire: at(10, 0, 0), late: 5 * time.Second, next: at(11, 0, 0), shadow: true},
		{name: "shadow does not mark skip", m: hourly, st: State{Active: true, NextRunAt: at(10, 0, 0)}, now: at(10, 0, 5), opt: Options{Shadow: true},
			action: Skip, reason: ReasonActive, fire: at(10, 0, 0), late: 5 * time.Second, next: at(11, 0, 0)},
		{name: "priority passed through", m: prio, st: State{NextRunAt: at(10, 0, 0)}, now: at(10, 0, 5),
			action: Enqueue, reason: ReasonSchedule, fire: at(10, 0, 0), late: 5 * time.Second, next: at(11, 0, 0), prio: 3},
		{name: "impossible schedule", m: impossible, st: State{NextRunAt: at(10, 0, 0)}, now: at(10, 0, 5),
			action: Skip, reason: ReasonBadSchedule, err: true},
		{name: "descriptor schedule", m: descriptor, now: at(10, 0, 5),
			action: Skip, reason: ReasonBadSchedule, err: true},
		{name: "non-UTC now", m: hourly, st: State{NextRunAt: at(10, 0, 0)}, now: at(10, 0, 5).In(time.FixedZone("X", -5*3600)),
			action: Enqueue, reason: ReasonSchedule, fire: at(10, 0, 0), late: 5 * time.Second, next: at(11, 0, 0)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			ds := Decide(tc.now, []config.Mirror{tc.m}, map[string]State{tc.m.ID: tc.st}, tc.opt)
			if time.Since(start) > 500*time.Millisecond {
				t.Errorf("Decide took %v", time.Since(start))
			}
			if len(ds) != 1 {
				t.Fatalf("%d decisions", len(ds))
			}
			d := ds[0]
			want := tc.prio
			if want == 0 {
				want = DefaultPriority
			}
			if d.MirrorID != tc.m.ID || d.Action != tc.action || d.Reason != tc.reason || !d.Fire.Equal(tc.fire) ||
				d.Late != tc.late || !d.NextRun.Equal(tc.next) || d.Shadow != tc.shadow || d.Priority != want || (d.Err != nil) != tc.err {
				t.Errorf("got  %s %s fire=%v late=%v next=%v shadow=%v prio=%d err=%v\nwant %s %s fire=%v late=%v next=%v shadow=%v prio=%d err=%v",
					d.Action, d.Reason, d.Fire, d.Late, d.NextRun, d.Shadow, d.Priority, d.Err,
					tc.action, tc.reason, tc.fire, tc.late, tc.next, tc.shadow, want, tc.err)
			}
			if !d.NextRun.IsZero() && d.NextRun.Location() != time.UTC {
				t.Errorf("NextRun location %v", d.NextRun.Location())
			}
		})
	}
}

func TestDecideOrderAndEnqueues(t *testing.T) {
	ms := []config.Mirror{mirror("a", "0 * * * *"), mirror("b", "30 * * * *"), mirror("c", "0 * * * *")}
	st := map[string]State{
		"a": {NextRunAt: at(10, 0, 0)},
		"b": {NextRunAt: at(10, 30, 0)},
		"c": {NextRunAt: at(10, 0, 0), Active: true},
	}
	ds := Decide(at(10, 0, 10), ms, st, Options{})
	if len(ds) != 3 || ds[0].MirrorID != "a" || ds[1].MirrorID != "b" || ds[2].MirrorID != "c" {
		t.Fatalf("decisions not in input order: %+v", ds)
	}
	eq := Enqueues(ds)
	if len(eq) != 1 || eq[0].MirrorID != "a" {
		t.Errorf("Enqueues = %+v", eq)
	}
	if Enqueues(nil) != nil {
		t.Error("Enqueues(nil) not nil")
	}
	if len(Decide(at(10, 0, 0), nil, nil, Options{})) != 0 {
		t.Error("no mirrors, decisions returned")
	}
}

// simulate runs the agent's 30 s tick loop from start to end (skipping the
// [downFrom, downTo) interval, during which the agent is down), applying each
// decision to the state as the agent would. Enqueued runs finish instantly.
func simulate(t *testing.T, m config.Mirror, start, end, downFrom, downTo time.Time, opt Options) []Decision {
	t.Helper()
	st := map[string]State{}
	var enq []Decision
	for now := start; now.Before(end); now = now.Add(30 * time.Second) {
		if !now.Before(downFrom) && now.Before(downTo) {
			continue
		}
		d := Decide(now, []config.Mirror{m}, st, opt)[0]
		if d.Action == Enqueue {
			enq = append(enq, d)
		}
		st[m.ID] = State{NextRunAt: d.NextRun}
	}
	return enq
}

func TestSimulatedTicksNoDuplicates(t *testing.T) {
	m := mirror("m", "0 * * * *")
	enq := simulate(t, m, at(9, 30, 7), at(12, 30, 0), time.Time{}, time.Time{}, Options{})
	if len(enq) != 3 {
		t.Fatalf("%d runs in 3 h of hourly schedule, want 3: %+v", len(enq), enq)
	}
	for i, d := range enq {
		if want := at(10+i, 0, 0); !d.Fire.Equal(want) || d.Reason != ReasonSchedule {
			t.Errorf("run %d: fire %v reason %s, want %v schedule", i, d.Fire, d.Reason, want)
		}
	}
}

func TestSimulatedRestartAfter3hDowntime(t *testing.T) {
	m := mirror("m", "*/10 * * * *") // 18 fires missed during the downtime
	// Up 09:00-10:05, down 10:05-13:05, up until 13:35.
	enq := simulate(t, m, at(9, 0, 0), at(13, 35, 0), at(10, 5, 0), at(13, 5, 0), Options{})
	var after []Decision
	for _, d := range enq {
		if !d.Fire.Before(at(10, 5, 0)) {
			after = append(after, d)
		}
	}
	// 13:05 restart: one misfire run (for 13:00), then 13:10, 13:20, 13:30 on time.
	if len(after) != 4 {
		t.Fatalf("%d runs after restart, want 4: %+v", len(after), after)
	}
	if after[0].Reason != ReasonMisfire || !after[0].Fire.Equal(at(13, 0, 0)) {
		t.Errorf("first after restart: %s fire %v", after[0].Reason, after[0].Fire)
	}
	for i, d := range after[1:] {
		if d.Reason != ReasonSchedule || !d.Fire.Equal(at(13, 10*(i+1), 0)) {
			t.Errorf("run %d: %s fire %v", i+1, d.Reason, d.Fire)
		}
	}
}

func TestSimulatedRestartMissedDaily(t *testing.T) {
	m := mirror("m", "0 3 * * *")
	// Down 02:00-06:00: the 03:00 fire is 3 h old at restart → skipped.
	enq := simulate(t, m, at(1, 0, 0), at(12, 0, 0), at(2, 0, 0), at(6, 0, 0), Options{})
	if len(enq) != 0 {
		t.Errorf("missed daily fire enqueued: %+v", enq)
	}
	// With a 4 h misfire window it runs once.
	enq = simulate(t, m, at(1, 0, 0), at(12, 0, 0), at(2, 0, 0), at(6, 0, 0), Options{MisfireWindow: 4 * time.Hour})
	if len(enq) != 1 || enq[0].Reason != ReasonMisfire {
		t.Errorf("with 4 h window: %+v", enq)
	}
}

func TestOptionsFrom(t *testing.T) {
	var g config.Global
	g.Shadow = true
	g.Limits.MisfireWindow = config.Duration{Duration: time.Hour}
	if o := OptionsFrom(g); !o.Shadow || o.MisfireWindow != time.Hour {
		t.Errorf("OptionsFrom = %+v", o)
	}
}
