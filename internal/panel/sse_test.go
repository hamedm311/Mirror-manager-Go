package panel

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// sseClient reads events from a live stream.
type sseClient struct {
	t    *testing.T
	resp *http.Response
	rd   *bufio.Reader
}

type sseMsg struct {
	id, event string
	data      []string
}

func (b *browser) stream(srv *httptest.Server, path string, hdr map[string]string) *sseClient {
	b.h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	b.h.t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+path, nil)
	must(b.h.t, err)
	req.Header.Set("Accept", "text/event-stream")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	for k, v := range b.cookies {
		req.AddCookie(&http.Cookie{Name: k, Value: v})
	}
	resp, err := srv.Client().Do(req)
	must(b.h.t, err)
	b.h.t.Cleanup(func() { resp.Body.Close() })
	return &sseClient{t: b.h.t, resp: resp, rd: bufio.NewReader(resp.Body)}
}

// next returns the next event (skipping retry-only blocks).
func (c *sseClient) next() sseMsg {
	c.t.Helper()
	var m sseMsg
	for {
		line, err := c.rd.ReadString('\n')
		if err != nil {
			c.t.Fatalf("stream ended: %v (partial %+v)", err, m)
		}
		line = strings.TrimSuffix(line, "\n")
		switch {
		case line == "":
			if m.id != "" || m.event != "" || m.data != nil {
				return m
			}
		case strings.HasPrefix(line, "id: "):
			m.id = line[4:]
		case strings.HasPrefix(line, "event: "):
			m.event = line[7:]
		case strings.HasPrefix(line, "data: "):
			m.data = append(m.data, line[6:])
		}
	}
}

func TestSSELogTail(t *testing.T) {
	h := newHarness(t)
	b, _ := h.loginAs("vera", store.RoleViewer)
	srv := httptest.NewServer(h.handler)
	t.Cleanup(srv.Close)

	run, err := h.ro.GetRun(context.Background(), 2)
	must(t, err)
	logPath := run.LogPath

	s := b.stream(srv, "/runs/2/log?offset=0", nil)
	if s.resp.StatusCode != http.StatusOK || !strings.HasPrefix(s.resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream: %d %q", s.resp.StatusCode, s.resp.Header.Get("Content-Type"))
	}
	m := s.next()
	if m.id != "8" || len(m.data) != 1 || m.data[0] != "started" {
		t.Fatalf("first event: %+v", m)
	}
	// Appended lines arrive; a partial line waits for its newline; CR and
	// invalid UTF-8 are cleaned.
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0)
	must(t, err)
	_, err = f.WriteString("progress 1\r\nprogress \xff2\npart")
	must(t, err)
	m = s.next()
	if len(m.data) != 2 || m.data[0] != "progress 1" || m.data[1] != "progress �2" {
		t.Fatalf("appended: %+v", m)
	}
	end := 8 + len("progress 1\r\nprogress \xff2\n")
	if m.id != fmt.Sprint(end) {
		t.Errorf("id %s, want %d", m.id, end)
	}
	_, err = f.WriteString("ial line\n")
	must(t, err)
	must(t, f.Close())
	m = s.next()
	if len(m.data) != 1 || m.data[0] != "partial line" {
		t.Fatalf("partial line: %+v", m)
	}
	// Run finishes: the stream ends with an "end" event.
	must(t, h.rw.Finish(context.Background(), 2, store.RunResult{State: store.StateFailed, FinishedAt: h.clock().Unix()}))
	m = s.next()
	if m.event != "end" || len(m.data) != 1 || m.data[0] != "failed" {
		t.Fatalf("end event: %+v", m)
	}

	// Resume from Last-Event-ID (reconnect) of a finished run: only the rest.
	s = b.stream(srv, "/runs/2/log", map[string]string{"Last-Event-ID": fmt.Sprint(end)})
	m = s.next()
	if len(m.data) != 1 || m.data[0] != "partial line" {
		t.Fatalf("resume: %+v", m)
	}
	if m = s.next(); m.event != "end" {
		t.Fatalf("resume end: %+v", m)
	}
	// An offset past the end is clamped.
	s = b.stream(srv, "/runs/2/log?offset=999999", nil)
	if m = s.next(); m.event != "end" {
		t.Fatalf("clamped offset: %+v", m)
	}
}

func TestSSEDefaultTailAndSafety(t *testing.T) {
	h := newHarness(t)
	b, _ := h.loginAs("vera", store.RoleViewer)
	srv := httptest.NewServer(h.handler)
	t.Cleanup(srv.Close)

	// Without an offset only the last 64 KiB are sent (bounded).
	run, _ := h.ro.GetRun(context.Background(), 1)
	big := strings.Repeat(strings.Repeat("x", 99)+"\n", 2000) // 200 kB
	must(t, os.WriteFile(run.LogPath, []byte(big), 0o644))
	s := b.stream(srv, "/runs/1/log", nil)
	total := 0
	for {
		m := s.next()
		if m.event == "end" {
			break
		}
		for _, d := range m.data {
			total += len(d) + 1
		}
	}
	if total > logTailBytes || total < logTailBytes-200 {
		t.Errorf("default tail sent %d bytes", total)
	}
	// The run page shows the tail too.
	if r := b.get("/runs/1"); !strings.Contains(r.body, h.srv.i18n["fa"].T("run.log_tail")) || len(r.body) > 4*logTailBytes {
		t.Errorf("run page tail: %d bytes", len(r.body))
	}

	// A log path outside <state>/logs (or a symlink leaving it) is refused.
	outside := filepath.Join(t.TempDir(), "x.log")
	must(t, os.WriteFile(outside, []byte("secret\n"), 0o644))
	ctx := context.Background()
	id, err := h.rw.Enqueue(ctx, store.NewRun{MirrorID: "m1", Trigger: store.TriggerManual, QueuedAt: 1})
	must(t, err)
	_, _, err = h.rw.ClaimNext(ctx, 2, nil)
	must(t, err)
	must(t, h.rw.MarkRunning(ctx, id, 1, "b", "u", outside))
	link := filepath.Join(h.stateDir, "logs", "link.log")
	must(t, os.Symlink(outside, link))
	for _, p := range []string{outside, link} {
		must(t, h.rw.Finish(ctx, id, store.RunResult{State: store.StateFailed, FinishedAt: 3}))
		_, err := h.rw.DB().Exec(`UPDATE runs SET log_path=? WHERE id=?`, p, id)
		must(t, err)
		r := b.get(fmt.Sprintf("/runs/%d/log", id))
		if r.code != http.StatusNotFound || strings.Contains(r.body, "secret") {
			t.Errorf("%s: %d", p, r.code)
		}
		if page := b.get(fmt.Sprintf("/runs/%d", id)); strings.Contains(page.body, "secret") {
			t.Errorf("%s shown on run page", p)
		}
		_, err = h.rw.DB().Exec(`UPDATE runs SET state='running' WHERE id=?`, id)
		must(t, err)
	}
	// Anonymous streams are refused.
	if r := h.browser().do(http.MethodGet, "/runs/1/log", nil, map[string]string{"Accept": "text/event-stream"}); r.code != http.StatusUnauthorized {
		t.Errorf("anonymous stream: %d", r.code)
	}
}
