package notify

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "n.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

type fakeChannel struct {
	name string
	err  error
	mu   sync.Mutex
	got  []Message
}

func (f *fakeChannel) Name() string { return f.name }
func (f *fakeChannel) Send(_ context.Context, m Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, m)
	return f.err
}

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func TestDedup(t *testing.T) {
	st := openStore(t)
	clk := &clock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	ok := &fakeChannel{name: "fake"}
	bad := &fakeChannel{name: "broken", err: errors.New("boom")}
	n := NewWithChannels(6*time.Hour, Options{Store: st, Now: clk.now, Logger: quiet}, ok, bad)
	ctx := context.Background()

	type step struct {
		advance  time.Duration
		ev       Event
		suppress bool
	}
	stale := Event{Kind: MirrorStale, Subject: "debian", Name: "Debian", Detail: "behind 9h"}
	steps := []step{
		{0, stale, false},
		{time.Hour, stale, true}, // within window
		{0, Event{Kind: MirrorStale, Subject: "ubuntu"}, false},                                                           // other subject
		{0, Event{Kind: MirrorStale, Subject: "debian", Severity: Crit}, false},                                           // escalation
		{0, Event{Kind: MirrorStale, Subject: "debian", Severity: Warn}, true},                                            // de-escalation within window
		{0, Event{Kind: MirrorRecovered, Subject: "debian"}, false},                                                       // recovery always
		{0, Event{Kind: MirrorRecovered, Subject: "debian"}, false},                                                       // even twice
		{time.Minute, stale, false},                                                                                       // new incident after recovery
		{time.Minute, stale, true},                                                                                        //
		{6 * time.Hour, stale, false},                                                                                     // window elapsed
		{0, Event{Kind: RunFailed, Subject: "debian"}, false},                                                             //
		{time.Hour, Event{Kind: RunFailed, Subject: "debian"}, true},                                                      //
		{time.Hour, Event{Kind: RunFailed, Subject: "debian", ClearedAt: clk.t.Add(7*time.Hour + 30*time.Minute)}, false}, // success since
	}
	for i, s := range steps {
		clk.add(s.advance)
		out, err := n.Notify(ctx, s.ev)
		if err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		if out.Suppressed != s.suppress {
			t.Fatalf("step %d (%s): suppressed = %t, want %t", i, s.ev.Kind, out.Suppressed, s.suppress)
		}
		if !s.suppress {
			if out.ID == 0 || out.Delivered["fake"] != "ok" || !strings.HasPrefix(out.Delivered["broken"], "error: boom") {
				t.Fatalf("step %d: outcome %+v", i, out)
			}
		}
	}
	// Stored rows carry the delivery JSON.
	rows, err := st.ListNotifications(ctx, store.NotificationFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	want := 0
	for _, s := range steps {
		if !s.suppress {
			want++
		}
	}
	if len(rows) != want {
		t.Fatalf("%d rows, want %d", len(rows), want)
	}
	var d map[string]string
	if err := json.Unmarshal([]byte(rows[0].Delivered), &d); err != nil || d["fake"] != "ok" {
		t.Errorf("delivered = %q (%v)", rows[0].Delivered, err)
	}
	first := rows[len(rows)-1]
	if first.Event != MirrorStale || first.Subject != "debian" || first.DedupKey != "mirror_stale:debian" ||
		first.Severity != Warn || !strings.Contains(first.Message, "Debian") {
		t.Errorf("first row = %+v", first)
	}
	if got := len(ok.got); got != want {
		t.Errorf("channel got %d messages, want %d", got, want)
	}
}

func TestOutstanding(t *testing.T) {
	st := openStore(t)
	clk := &clock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	n := NewWithChannels(time.Hour, Options{Store: st, Now: clk.now, Logger: quiet})
	ctx := context.Background()
	check := func(want bool) {
		t.Helper()
		got, err := n.Outstanding(ctx, "m")
		if err != nil || got != want {
			t.Fatalf("outstanding = %t (%v), want %t", got, err, want)
		}
	}
	check(false)
	if _, err := n.Notify(ctx, Event{Kind: MirrorStale, Subject: "m"}); err != nil {
		t.Fatal(err)
	}
	check(true)
	if _, err := n.Notify(ctx, Event{Kind: MirrorRecovered, Subject: "m"}); err != nil {
		t.Fatal(err)
	}
	check(false) // same second: id order decides
	clk.add(time.Second)
	if _, err := n.Notify(ctx, Event{Kind: MirrorStale, Subject: "m"}); err != nil {
		t.Fatal(err)
	}
	check(true)
}

func TestNotifyInvalid(t *testing.T) {
	n := NewWithChannels(time.Hour, Options{Store: openStore(t), Logger: quiet})
	for _, ev := range []Event{{Kind: "nope", Subject: "x"}, {Kind: RunFailed}, {Kind: RunFailed, Subject: "x", Severity: "loud"}} {
		if _, err := n.Notify(context.Background(), ev); err == nil {
			t.Errorf("%+v accepted", ev)
		}
	}
}

func TestFormat(t *testing.T) {
	tests := []struct {
		ev    Event
		title string
		body  string
	}{
		{Event{Kind: RunFailed, Subject: "debian", Name: "Debian", Severity: Warn, Detail: "rsync exit 10"}, "Debian", "همگام‌سازی میرور «Debian» ناموفق بود.\nrsync exit 10"},
		{Event{Kind: MirrorStale, Subject: "x", Severity: Warn}, "میرور کهنه: x", "کهنه است"},
		{Event{Kind: MirrorStale, Subject: "x", State: "broken", Severity: Crit}, "میرور خراب", "بحرانی"},
		{Event{Kind: MirrorRecovered, Subject: "x", Name: "X", Severity: Info}, "سالم", "«X» دوباره سالم"},
		{Event{Kind: VolumeLow, Subject: "mnt2", Severity: Crit, Detail: "93% used"}, "mnt2", "93% used"},
		{Event{Kind: VolumeUnmounted, Subject: "mnt2", Severity: Crit}, "mnt2", "mount"},
		{Event{Kind: FetcherDown, Subject: "fetcher", Severity: Crit}, "لحظه‌ای", "fetcher"},
		{Event{Kind: RunFailed, Subject: "a", Name: "evil\r\nBcc: x@y", Severity: Warn}, "evil  Bcc", ""},
	}
	for _, tc := range tests {
		m := Format(tc.ev)
		if !strings.Contains(m.Title, tc.title) || !strings.Contains(m.Body, tc.body) || strings.ContainsAny(m.Title, "\r\n") {
			t.Errorf("%s: %q / %q", tc.ev.Kind, m.Title, m.Body)
		}
	}
	long := Format(Event{Kind: RunFailed, Subject: "a", Severity: Warn, Detail: strings.Repeat("ض", 1000)})
	if n := len([]rune(long.Body)); n > 600 {
		t.Errorf("body not clipped: %d runes", n)
	}
}

func TestReadSecret(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	okFile := write("ok", "s3cret\n", 0o600)
	ro := write("ro", "s3cret", 0o400)
	if err := os.Symlink(okFile, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, path, want string
		modeErr          bool
	}{
		{"0600", okFile, "s3cret", false},
		{"0400", ro, "s3cret", false},
		{"0640", write("g", "x", 0o640), "", true},
		{"0644", write("o", "x", 0o644), "", true},
		{"0606", write("w", "x", 0o606), "", true},
		{"empty", write("e", " \n", 0o600), "", false},
		{"symlink", filepath.Join(dir, "link"), "", false},
		{"missing", filepath.Join(dir, "missing"), "", false},
		{"dir", dir, "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReadSecret(tc.path)
			if tc.want != "" {
				if err != nil || got != tc.want {
					t.Fatalf("got %q, %v", got, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("accepted: %q", got)
			}
			if tc.modeErr != errors.Is(err, ErrSecretMode) {
				t.Errorf("err = %v", err)
			}
		})
	}
}

func TestNewRefusesOpenSecrets(t *testing.T) {
	dir := t.TempDir()
	tok := filepath.Join(dir, "token")
	if err := os.WriteFile(tok, []byte("123456:"+strings.Repeat("A", 35)), 0o644); err != nil {
		t.Fatal(err)
	}
	pw := filepath.Join(dir, "pw")
	if err := os.WriteFile(pw, []byte("pw"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Notify{
		Telegram: &config.TelegramConfig{TokenFile: tok, ChatIDs: []int64{1}},
		SMTP:     &config.SMTPConfig{Host: "mail.test", Port: 587, Username: "u", PasswordFile: pw, From: "a@b.c", To: []string{"d@e.f"}},
	}
	n, err := New(cfg, Options{Store: openStore(t), Logger: quiet})
	if !errors.Is(err, ErrSecretMode) || !strings.Contains(err.Error(), "telegram") {
		t.Fatalf("err = %v", err)
	}
	if got := n.Channels(); len(got) != 1 || got[0] != "smtp" {
		t.Errorf("channels = %v", got)
	}
	if err := os.Chmod(tok, 0o600); err != nil {
		t.Fatal(err)
	}
	n, err = New(cfg, Options{Store: openStore(t), Logger: quiet})
	if err != nil || len(n.Channels()) != 2 {
		t.Fatalf("channels = %v, err = %v", n.Channels(), err)
	}
	if err := os.WriteFile(tok, []byte("not a token"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(cfg, Options{Store: openStore(t), Logger: quiet}); err == nil {
		t.Error("malformed token accepted")
	}
}

func TestRecoveryEventsClearTheirProblems(t *testing.T) {
	st := openStore(t)
	clk := &clock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	ch := &fakeChannel{name: "fake"}
	n := NewWithChannels(6*time.Hour, Options{Store: st, Now: clk.now, Logger: quiet}, ch)
	ctx := context.Background()
	send := func(ev Event) bool {
		t.Helper()
		clk.add(time.Minute)
		out, err := n.Notify(ctx, ev)
		if err != nil {
			t.Fatal(err)
		}
		return !out.Suppressed
	}
	for _, tc := range []struct{ problem, recovery, subject string }{
		{VolumeLow, VolumeRecovered, "mnt2"},
		{VolumeUnmounted, VolumeRecovered, "mnt3"},
		{FetcherDown, FetcherRecovered, "fetcher"},
		{MirrorStale, MirrorRecovered, "debian"},
	} {
		if RecoveryOf(tc.problem) != tc.recovery {
			t.Errorf("RecoveryOf(%s) = %q", tc.problem, RecoveryOf(tc.problem))
		}
		if out, _ := n.OutstandingKind(ctx, tc.problem, tc.subject); out {
			t.Errorf("%s outstanding before any event", tc.problem)
		}
		if !send(Event{Kind: tc.problem, Subject: tc.subject}) || send(Event{Kind: tc.problem, Subject: tc.subject}) {
			t.Errorf("%s: first not sent or second not suppressed", tc.problem)
		}
		if out, _ := n.OutstandingKind(ctx, tc.problem, tc.subject); !out {
			t.Errorf("%s not outstanding", tc.problem)
		}
		if !send(Event{Kind: tc.recovery, Subject: tc.subject}) {
			t.Errorf("%s suppressed", tc.recovery)
		}
		if out, _ := n.OutstandingKind(ctx, tc.problem, tc.subject); out {
			t.Errorf("%s still outstanding after %s", tc.problem, tc.recovery)
		}
		if !send(Event{Kind: tc.problem, Subject: tc.subject}) {
			t.Errorf("%s after %s suppressed (dedup not reset)", tc.problem, tc.recovery)
		}
	}
	if _, err := n.OutstandingKind(ctx, RunFailed, "x"); err == nil {
		t.Error("run_failed has no recovery event")
	}
	for _, k := range []string{VolumeRecovered, FetcherRecovered} {
		if m := Format(Event{Kind: k, Subject: "s", Severity: Info}); strings.HasPrefix(m.Title, "[mirrord] "+k) {
			t.Errorf("%s has no text: %+v", k, m)
		}
	}
}
