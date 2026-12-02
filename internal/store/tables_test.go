package store

import (
	"context"
	"errors"
	"testing"
)

func TestMirrorState(t *testing.T) {
	s := newStore(t)
	if err := s.EnsureMirrorState(ctx, "a", "b"); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureMirrorState(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	m, err := s.GetMirrorState(ctx, "a")
	if err != nil || m.Health != HealthUnknown || m.Paused || m.SizeBytes != nil {
		t.Fatalf("default = %+v %v", m, err)
	}
	if _, err := s.GetMirrorState(ctx, "zz"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing = %v", err)
	}
	if err := s.SetPaused(ctx, "c", true); err != nil { // upsert creates
		t.Fatal(err)
	}
	if err := s.UpdateHealth(ctx, "a", HealthStale, "old", 77); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateHealth(ctx, "a", "bogus", "", 1); err == nil {
		t.Fatal("invalid health accepted")
	}
	if err := s.SetNextRun(ctx, "a", 500); err != nil {
		t.Fatal(err)
	}

	// failure, failure, success w/o change, success with change + sizes, failure
	steps := []struct {
		o                     RunOutcome
		fails                 int
		success, change, size int64
	}{
		{RunOutcome{At: 10}, 1, 0, 0, 0},
		{RunOutcome{At: 20}, 2, 0, 0, 0},
		{RunOutcome{At: 30, Success: true}, 0, 30, 0, 0},
		{RunOutcome{At: 40, Success: true, Changed: true, SizeBytes: i64(123), SizeFiles: i64(4)}, 0, 40, 40, 123},
		{RunOutcome{At: 50}, 1, 40, 40, 123},
	}
	for i, st := range steps {
		if err := s.RecordRunOutcome(ctx, "a", st.o); err != nil {
			t.Fatal(err)
		}
		m, _ := s.GetMirrorState(ctx, "a")
		var size int64
		if m.SizeBytes != nil {
			size = *m.SizeBytes
		}
		if m.ConsecutiveFailures != st.fails || m.LastSuccessAt != st.success || m.LastChangeAt != st.change ||
			m.LastAttemptAt != st.o.At || size != st.size {
			t.Fatalf("step %d: state = %+v", i, m)
		}
	}
	if err := s.RecordRunOutcome(ctx, "new", RunOutcome{At: 1, Success: true}); err != nil {
		t.Fatal(err)
	}
	all, err := s.ListMirrorStates(ctx)
	if err != nil || len(all) != 4 {
		t.Fatalf("list = %d %v", len(all), err)
	}
	a := all[0]
	if a.MirrorID != "a" || a.Health != HealthStale || a.HealthDetail != "old" || a.LastCheckAt != 77 || a.NextRunAt != 500 {
		t.Fatalf("a = %+v", a)
	}
	if !all[2].Paused || all[2].MirrorID != "c" {
		t.Fatalf("c = %+v", all[2])
	}
	if err := s.SetPaused(ctx, "c", false); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.GetMirrorState(ctx, "c"); c.Paused {
		t.Fatal("still paused")
	}
}

func TestHealthChecks(t *testing.T) {
	s := newStore(t)
	for i := int64(1); i <= 3; i++ {
		if _, err := s.InsertHealthCheck(ctx, HealthCheck{MirrorID: "a", TS: i, State: HealthHealthy, LocalMtime: i * 10}); err != nil {
			t.Fatal(err)
		}
	}
	s.InsertHealthCheck(ctx, HealthCheck{MirrorID: "b", TS: 9, State: HealthBroken, Detail: "unmounted"})
	hc, err := s.ListHealthChecks(ctx, "a", 2)
	if err != nil || len(hc) != 2 || hc[0].TS != 3 || hc[0].LocalMtime != 30 || hc[0].UpstreamMtime != 0 {
		t.Fatalf("checks = %+v %v", hc, err)
	}
}

func TestVolumes(t *testing.T) {
	s := newStore(t)
	v := VolumeRow{ID: "mnt2", Mount: "/mnt2", UUID: "u", Mounted: true, OK: true, TotalBytes: 100, FreeBytes: 40, CheckedAt: 5}
	if err := s.UpsertVolume(ctx, v); err != nil {
		t.Fatal(err)
	}
	v.Mounted, v.OK, v.Detail, v.FreeBytes, v.TotalBytes = false, false, "not mounted", 0, 0
	if err := s.UpsertVolume(ctx, v); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetVolume(ctx, "mnt2")
	if err != nil || got != v {
		t.Fatalf("volume = %+v %v, want %+v", got, err, v)
	}
	s.UpsertVolume(ctx, VolumeRow{ID: "mnt1", Mount: "/mnt1"})
	all, _ := s.ListVolumes(ctx)
	if len(all) != 2 || all[0].ID != "mnt1" {
		t.Fatalf("list = %+v", all)
	}
	if _, err := s.GetVolume(ctx, "x"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	for _, ts := range []int64{10, 20, 30, 30} {
		if err := s.AddVolumeSample(ctx, VolumeSample{VolumeID: "mnt2", TS: ts, TotalBytes: 100, FreeBytes: ts}); err != nil {
			t.Fatal(err)
		}
	}
	sm, err := s.ListVolumeSamples(ctx, "mnt2", 20)
	if err != nil || len(sm) != 2 || sm[0].TS != 20 {
		t.Fatalf("samples = %+v %v", sm, err)
	}
}

func TestNotifications(t *testing.T) {
	s := newStore(t)
	if _, err := s.LastNotificationByDedup(ctx, "k"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	var ids []int64
	for i, key := range []string{"run_failed:a", "run_failed:a", "volume_low:mnt2"} {
		id, err := s.InsertNotification(ctx, Notification{TS: int64(10 + i), Event: "run_failed", Subject: "a",
			Severity: "crit", Message: "m", DedupKey: key})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if _, err := s.InsertNotification(ctx, Notification{TS: 1, Severity: "loud", DedupKey: "x"}); err == nil {
		t.Fatal("bad severity accepted")
	}
	last, err := s.LastNotificationByDedup(ctx, "run_failed:a")
	if err != nil || last.ID != ids[1] || last.Delivered != "{}" || last.Read {
		t.Fatalf("last = %+v %v", last, err)
	}
	if err := s.SetDelivered(ctx, ids[1], `{"telegram":"ok"}`); err != nil {
		t.Fatal(err)
	}
	if err := s.SetDelivered(ctx, 999, `{}`); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if n, _ := s.CountUnread(ctx); n != 3 {
		t.Fatalf("unread = %d", n)
	}
	if n, err := s.MarkRead(ctx, ids[0]); err != nil || n != 1 {
		t.Fatalf("mark one = %d %v", n, err)
	}
	un, _ := s.ListNotifications(ctx, NotificationFilter{UnreadOnly: true})
	if len(un) != 2 || un[0].ID != ids[2] {
		t.Fatalf("unread list = %+v", un)
	}
	page, _ := s.ListNotifications(ctx, NotificationFilter{BeforeID: ids[2], Limit: 1})
	if len(page) != 1 || page[0].ID != ids[1] || page[0].Delivered != `{"telegram":"ok"}` {
		t.Fatalf("page = %+v", page)
	}
	if n, _ := s.MarkRead(ctx); n != 2 {
		t.Fatalf("mark all = %d", n)
	}
	if n, _ := s.CountUnread(ctx); n != 0 {
		t.Fatalf("unread after = %d", n)
	}
}

func TestUsersAndSessions(t *testing.T) {
	s := newStore(t)
	uid, err := s.CreateUser(ctx, User{Name: "root", Role: RoleAdmin, PasswordHash: "h1"}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateUser(ctx, User{Name: "root", Role: RoleViewer, PasswordHash: "x"}, 100); !errors.Is(err, ErrExists) {
		t.Fatalf("dup user = %v", err)
	}
	if _, err := s.CreateUser(ctx, User{Name: "bad", Role: "god", PasswordHash: "x"}, 100); err == nil {
		t.Fatal("bad role accepted")
	}
	u, err := s.GetUserByName(ctx, "root")
	if err != nil || u.ID != uid || !u.Active || u.CreatedAt != 100 || u.PasswordChangedAt != 100 {
		t.Fatalf("user = %+v %v", u, err)
	}
	if _, err := s.GetUserByName(ctx, "nobody"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	for _, tok := range []string{"t1", "t2"} {
		if err := s.CreateSession(ctx, Session{TokenHash: tok, UserID: uid, CSRF: "c", CreatedAt: 100, LastSeenAt: 100, ExpiresAt: 1000}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.CreateSession(ctx, Session{TokenHash: "t1", UserID: uid}); !errors.Is(err, ErrExists) {
		t.Fatalf("dup session = %v", err)
	}
	if err := s.CreateSession(ctx, Session{TokenHash: "t9", UserID: 999}); err == nil {
		t.Fatal("session for missing user accepted")
	}
	if err := s.TouchSession(ctx, "t1", 150); err != nil {
		t.Fatal(err)
	}
	x, xu, err := s.GetSession(ctx, "t1")
	if err != nil || x.LastSeenAt != 150 || xu.Name != "root" || xu.Role != RoleAdmin {
		t.Fatalf("session = %+v %+v %v", x, xu, err)
	}
	if err := s.TouchSession(ctx, "nope", 1); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if ss, _ := s.ListUserSessions(ctx, uid); len(ss) != 2 {
		t.Fatalf("sessions = %d", len(ss))
	}

	// password change revokes all sessions and clears lockout
	if n, err := s.RecordLoginFailure(ctx, uid, 2, 999); err != nil || n != 1 {
		t.Fatalf("fail1 = %d %v", n, err)
	}
	if n, _ := s.RecordLoginFailure(ctx, uid, 2, 999); n != 2 {
		t.Fatalf("fail2 = %d", n)
	}
	if u, _ := s.GetUser(ctx, uid); u.LockedUntil != 999 || u.FailedLogins != 2 {
		t.Fatalf("lockout = %+v", u)
	}
	if err := s.UpdatePassword(ctx, uid, "h2", 200); err != nil {
		t.Fatal(err)
	}
	if ss, _ := s.ListUserSessions(ctx, uid); len(ss) != 0 {
		t.Fatalf("sessions not revoked: %d", len(ss))
	}
	u, _ = s.GetUser(ctx, uid)
	if u.PasswordHash != "h2" || u.PasswordChangedAt != 200 || u.FailedLogins != 0 || u.LockedUntil != 0 {
		t.Fatalf("after pw change = %+v", u)
	}
	if err := s.UpdatePassword(ctx, 999, "h", 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update missing = %v", err)
	}
	if _, err := s.RecordLoginFailure(ctx, 999, 1, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("failure missing = %v", err)
	}
	if err := s.ResetLoginFailures(ctx, uid); err != nil {
		t.Fatal(err)
	}

	if err := s.SetTOTPSecret(ctx, uid, "JBSWY3DPEHPK3PXP"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRole(ctx, uid, RoleOperator); err != nil {
		t.Fatal(err)
	}
	s.CreateSession(ctx, Session{TokenHash: "t3", UserID: uid, CreatedAt: 1, LastSeenAt: 1, ExpiresAt: 2})
	if err := s.SetActive(ctx, uid, false); err != nil {
		t.Fatal(err)
	}
	u, _ = s.GetUser(ctx, uid)
	if u.Active || u.Role != RoleOperator || u.TOTPSecret == "" {
		t.Fatalf("user = %+v", u)
	}
	if _, _, err := s.GetSession(ctx, "t3"); !errors.Is(err, ErrNotFound) {
		t.Fatal("deactivation did not revoke sessions")
	}
	s.SetActive(ctx, uid, true)

	// expiry: absolute and idle
	s.CreateSession(ctx, Session{TokenHash: "abs", UserID: uid, CreatedAt: 0, LastSeenAt: 990, ExpiresAt: 1000})
	s.CreateSession(ctx, Session{TokenHash: "idle", UserID: uid, CreatedAt: 0, LastSeenAt: 100, ExpiresAt: 5000})
	s.CreateSession(ctx, Session{TokenHash: "live", UserID: uid, CreatedAt: 0, LastSeenAt: 950, ExpiresAt: 5000})
	n, err := s.ExpireSessions(ctx, 1000, 1800)
	if err != nil || n != 1 {
		t.Fatalf("expire abs = %d %v", n, err)
	}
	n, _ = s.ExpireSessions(ctx, 2000, 1800)
	if n != 1 {
		t.Fatalf("expire idle = %d", n)
	}
	if _, _, err := s.GetSession(ctx, "live"); err != nil {
		t.Fatal("live session expired")
	}
	if err := s.DeleteSession(ctx, "live"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteSession(ctx, "live"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	s.CreateSession(ctx, Session{TokenHash: "z", UserID: uid})
	if n, _ := s.DeleteUserSessions(ctx, uid); n != 1 {
		t.Fatalf("delete user sessions = %d", n)
	}
	s.CreateSession(ctx, Session{TokenHash: "cascade", UserID: uid})
	if err := s.DeleteUser(ctx, uid); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.GetSession(ctx, "cascade"); !errors.Is(err, ErrNotFound) {
		t.Fatal("session survived user delete")
	}
	if us, _ := s.ListUsers(ctx); len(us) != 0 {
		t.Fatalf("users = %+v", us)
	}
}

func TestLoginAttempts(t *testing.T) {
	s := newStore(t)
	for _, ts := range []int64{10, 20, 30, 40} {
		if err := s.RecordLoginAttempt(ctx, "1.2.3.4", ts); err != nil {
			t.Fatal(err)
		}
	}
	s.RecordLoginAttempt(ctx, "5.6.7.8", 40)
	tests := []struct {
		ip    string
		since int64
		want  int
	}{{"1.2.3.4", 0, 4}, {"1.2.3.4", 25, 2}, {"1.2.3.4", 41, 0}, {"5.6.7.8", 0, 1}, {"9.9.9.9", 0, 0}}
	for _, tt := range tests {
		if n, err := s.CountLoginAttempts(ctx, tt.ip, tt.since); err != nil || n != tt.want {
			t.Errorf("Count(%s,%d) = %d %v, want %d", tt.ip, tt.since, n, err, tt.want)
		}
	}
	if err := s.ClearLoginAttempts(ctx, "1.2.3.4"); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.CountLoginAttempts(ctx, "1.2.3.4", 0); n != 0 {
		t.Fatalf("after clear = %d", n)
	}
}

func TestAudit(t *testing.T) {
	s := newStore(t)
	if _, err := s.AppendAudit(ctx, AuditEntry{TS: 1}); err == nil {
		t.Fatal("empty actor accepted")
	}
	for i := int64(1); i <= 7; i++ {
		actor := "alice"
		if i%2 == 0 {
			actor = "bob"
		}
		if _, err := s.AppendAudit(ctx, AuditEntry{TS: i, Actor: actor, Action: "run", Target: "debian", IP: "1.1.1.1"}); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name      string
		f         AuditFilter
		total     int
		firstTS   int64
		pageCount int
	}{
		{"all", AuditFilter{}, 7, 7, 7},
		{"page2", AuditFilter{Limit: 3, Offset: 3}, 7, 4, 3},
		{"last page", AuditFilter{Limit: 3, Offset: 6}, 7, 1, 1},
		{"actor", AuditFilter{Actor: "bob"}, 3, 6, 3},
		{"range", AuditFilter{Since: 3, Until: 5}, 2, 4, 2},
		{"none", AuditFilter{Action: "delete"}, 0, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			es, total, err := s.ListAudit(ctx, tt.f)
			if err != nil || total != tt.total || len(es) != tt.pageCount {
				t.Fatalf("got %d/%d %v, want %d/%d", len(es), total, err, tt.pageCount, tt.total)
			}
			if len(es) > 0 && es[0].TS != tt.firstTS {
				t.Fatalf("first ts = %d, want %d", es[0].TS, tt.firstTS)
			}
		})
	}
}

func TestOndemandStatsAndCursor(t *testing.T) {
	s := newStore(t)
	h := int64(1_700_000_000)
	if HourOf(h)%3600 != 0 || HourOf(h) > h || h-HourOf(h) >= 3600 {
		t.Fatalf("HourOf(%d) = %d", h, HourOf(h))
	}
	if HourOf(7200) != 7200 || HourOf(7199) != 3600 {
		t.Fatal("HourOf boundaries")
	}
	err := s.AddOndemandStats(ctx,
		OndemandStats{MirrorID: "pypi", Hour: h, Hits: 2, Misses: 1, BytesServed: 100, FetchOK: 1, FetchMsSum: 50, FetchMsMax: 50},
		OndemandStats{MirrorID: "pypi", Hour: h + 5, Hits: 3, FetchFail: 1, FetchMsSum: 20, FetchMsMax: 20, StaleServed: 1},
		OndemandStats{MirrorID: "npm", Hour: h, Revalidated: 4},
	)
	if err != nil {
		t.Fatal(err)
	}
	cur := LogCursor{File: "/var/log/nginx/od.log", Inode: 1 << 40, Offset: 999, Partial: "half a li"}
	if err := s.IngestOndemand(ctx, cur, []OndemandStats{{MirrorID: "pypi", Hour: h, Hits: 5, FetchMsMax: 80}}); err != nil {
		t.Fatal(err)
	}
	st, err := s.ListOndemandStats(ctx, "pypi", 0)
	if err != nil || len(st) != 1 {
		t.Fatalf("stats = %+v %v", st, err)
	}
	p := st[0]
	if p.Hour != HourOf(h) || p.Hits != 10 || p.Misses != 1 || p.FetchMsSum != 70 || p.FetchMsMax != 80 ||
		p.FetchFail != 1 || p.StaleServed != 1 || p.BytesServed != 100 {
		t.Fatalf("pypi bucket = %+v", p)
	}
	if all, _ := s.ListOndemandStats(ctx, "", 0); len(all) != 2 {
		t.Fatalf("all = %+v", all)
	}
	if none, _ := s.ListOndemandStats(ctx, "", h+3600); len(none) != 0 {
		t.Fatalf("since filter = %+v", none)
	}
	got, err := s.GetLogCursor(ctx, cur.File)
	if err != nil || got != cur {
		t.Fatalf("cursor = %+v %v", got, err)
	}
	cur.Offset, cur.Partial = 10, ""
	if err := s.SetLogCursor(ctx, cur); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetLogCursor(ctx, cur.File); got != cur {
		t.Fatalf("cursor after set = %+v", got)
	}
	if _, err := s.GetLogCursor(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestIngestAtomic(t *testing.T) {
	s := newStore(t)
	cur := LogCursor{File: "f", Inode: 1, Offset: 50}
	// force the transaction to fail; neither stats nor cursor may be written
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.IngestOndemand(cctx, cur, []OndemandStats{{MirrorID: "x", Hour: 0, Hits: 1}}); err == nil {
		t.Fatal("ingest with cancelled ctx succeeded")
	}
	if _, err := s.GetLogCursor(ctx, "f"); !errors.Is(err, ErrNotFound) {
		t.Fatal("cursor advanced although ingest failed")
	}
	if st, _ := s.ListOndemandStats(ctx, "x", 0); len(st) != 0 {
		t.Fatal("stats written although ingest failed")
	}
}

func TestOndemandCache(t *testing.T) {
	s := newStore(t)
	c := OndemandCache{MirrorID: "pypi", Files: 3, Bytes: 300, OldestMtime: 1, NewestMtime: 9, ScannedAt: 10, ScanMs: 7}
	if err := s.UpsertOndemandCache(ctx, c); err != nil {
		t.Fatal(err)
	}
	c.Files, c.Bytes, c.OldestMtime, c.NewestMtime = 0, 0, 0, 0
	if err := s.UpsertOndemandCache(ctx, c); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetOndemandCache(ctx, "pypi")
	if err != nil || got != c {
		t.Fatalf("cache = %+v %v", got, err)
	}
	s.UpsertOndemandCache(ctx, OndemandCache{MirrorID: "apk"})
	if all, _ := s.ListOndemandCache(ctx); len(all) != 2 || all[0].MirrorID != "apk" {
		t.Fatalf("list = %+v", all)
	}
	if _, err := s.GetOndemandCache(ctx, "zz"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestRetention(t *testing.T) {
	s := newStore(t)
	// 12000 old samples force several batches
	tx, _ := s.DB().Begin()
	for i := 0; i < 12000; i++ {
		tx.Exec(`INSERT INTO volume_samples VALUES ('v', ?, 1, 1)`, i)
	}
	tx.Commit()
	s.AddVolumeSample(ctx, VolumeSample{VolumeID: "v", TS: 50000, TotalBytes: 1, FreeBytes: 1})

	old := mustEnqueue(t, s, NewRun{MirrorID: "a", Trigger: TriggerSchedule, QueuedAt: 10})
	s.Finish(ctx, old, RunResult{State: StateFailed, FinishedAt: 20})
	s.AddRunEvent(ctx, old, 15, "info", "x")
	oldQueued := mustEnqueue(t, s, NewRun{MirrorID: "a", Trigger: TriggerSchedule, QueuedAt: 10})
	recent := mustEnqueue(t, s, NewRun{MirrorID: "b", Trigger: TriggerSchedule, QueuedAt: 10})
	s.Finish(ctx, recent, RunResult{State: StateSuccess, FinishedAt: 5000})
	shadow := mustEnqueue(t, s, NewRun{MirrorID: "c", Trigger: TriggerShadow, QueuedAt: 10})

	s.InsertHealthCheck(ctx, HealthCheck{MirrorID: "a", TS: 10, State: "healthy"})
	s.InsertHealthCheck(ctx, HealthCheck{MirrorID: "a", TS: 5000, State: "healthy"})
	s.InsertNotification(ctx, Notification{TS: 10, Severity: "info", DedupKey: "k"})
	s.AppendAudit(ctx, AuditEntry{TS: 10, Actor: "a", Action: "b"})
	s.RecordLoginAttempt(ctx, "ip", 10)
	s.AddOndemandStats(ctx, OndemandStats{MirrorID: "x", Hour: 0, Hits: 1}, OndemandStats{MirrorID: "x", Hour: 7200, Hits: 1})

	res, err := s.Retention(ctx, Cutoffs{Runs: 1000, HealthChecks: 1000, VolumeSamples: 1000 * 20,
		Notifications: 1000, AuditLog: 0, LoginAttempts: 1000, OndemandStats: 3600})
	if err != nil {
		t.Fatal(err)
	}
	want := RetentionResult{"runs": 2, "health_checks": 1, "volume_samples": 12000, "notifications": 1,
		"login_attempts": 1, "ondemand_stats_hourly": 1}
	for k, v := range want {
		if res[k] != v {
			t.Errorf("%s deleted %d, want %d (all: %v)", k, res[k], v, res)
		}
	}
	if _, ok := res["audit_log"]; ok {
		t.Error("audit_log touched with zero cutoff")
	}
	if _, err := s.GetRun(ctx, old); !errors.Is(err, ErrNotFound) {
		t.Error("old run kept")
	}
	if _, err := s.GetRun(ctx, shadow); !errors.Is(err, ErrNotFound) {
		t.Error("old shadow run kept")
	}
	for _, id := range []int64{oldQueued, recent} {
		if _, err := s.GetRun(ctx, id); err != nil {
			t.Errorf("run %d deleted: %v", id, err)
		}
	}
	var events int
	s.DB().QueryRow(`SELECT count(*) FROM run_events`).Scan(&events)
	if events != 0 {
		t.Errorf("run_events not cascaded: %d", events)
	}
	if sm, _ := s.ListVolumeSamples(ctx, "v", 0); len(sm) != 1 {
		t.Errorf("samples left = %d", len(sm))
	}
}

func TestRecordHealthCheckIsAtomic(t *testing.T) {
	s := newStore(t)
	if _, err := s.RecordHealthCheck(ctx, HealthCheck{MirrorID: "a", TS: 100, State: HealthStale, LocalMtime: 5, Detail: "old"}); err != nil {
		t.Fatal(err)
	}
	m, err := s.GetMirrorState(ctx, "a")
	if err != nil || m.Health != HealthStale || m.HealthDetail != "old" || m.LastCheckAt != 100 {
		t.Fatalf("state = %+v %v", m, err)
	}
	hc, err := s.ListHealthChecks(ctx, "a", 10)
	if err != nil || len(hc) != 1 || hc[0].State != HealthStale || hc[0].LocalMtime != 5 {
		t.Fatalf("checks = %+v %v", hc, err)
	}
	// An invalid verdict fails the mirror_state CHECK: the history row must
	// be rolled back with it.
	if _, err := s.RecordHealthCheck(ctx, HealthCheck{MirrorID: "a", TS: 200, State: "bogus"}); err == nil {
		t.Fatal("bogus state accepted")
	}
	if hc, _ := s.ListHealthChecks(ctx, "a", 10); len(hc) != 1 {
		t.Fatalf("history row not rolled back: %+v", hc)
	}
	if m, _ := s.GetMirrorState(ctx, "a"); m.Health != HealthStale || m.LastCheckAt != 100 {
		t.Fatalf("state changed: %+v", m)
	}
}
