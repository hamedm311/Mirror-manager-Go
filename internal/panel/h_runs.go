package panel

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// Log tail bounds.
const (
	logTailBytes   = 64 << 10 // shown on the run page / first SSE read
	sseChunkBytes  = 16 << 10 // one SSE event at most
	sseStreamBytes = 8 << 20  // one stream at most (then the browser reconnects)
)

var errLogPath = errors.New("run log path outside the logs directory")

// openRunLog opens a run's log file. The path recorded by the agent must
// lie under <state_dir>/logs and is opened through os.Root, so neither a
// crafted row nor a symlink can make the panel read another file.
func (s *Server) openRunLog(run store.Run) (*os.File, error) {
	p := run.LogPath
	dir := s.logsDir()
	if p == "" || !filepath.IsAbs(p) || filepath.Clean(p) != p || !config.Under(p, dir) {
		return nil, errLogPath
	}
	rel, err := filepath.Rel(dir, p)
	if err != nil {
		return nil, errLogPath
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, errLogPath
	}
	return f, nil
}

// readTail returns the last ≤n bytes of f starting at a line boundary when
// possible, and the offset where the returned text ends.
func readTail(f *os.File, n int64) (text string, start, end int64, err error) {
	fi, err := f.Stat()
	if err != nil {
		return "", 0, 0, err
	}
	end = fi.Size()
	start = max(end-n, 0)
	buf := make([]byte, end-start)
	if _, err := f.ReadAt(buf, start); err != nil && !errors.Is(err, io.EOF) {
		return "", 0, 0, err
	}
	if start > 0 {
		if i := strings.IndexByte(string(buf), '\n'); i >= 0 && i < len(buf)-1 {
			buf = buf[i+1:]
			start += int64(i + 1)
		}
	}
	return strings.ToValidUTF8(string(buf), "�"), start, end, nil
}

type runDetail struct {
	Run       store.Run
	Events    []store.RunEvent
	Log       string
	LogOffset int64
	LogStart  int64
	LogErr    string
	Live      bool
	Duration  int64
}

func parseID(s string) (int64, bool) {
	id, err := strconv.ParseInt(s, 10, 64)
	return id, err == nil && id > 0
}

func (s *Server) loadRun(w http.ResponseWriter, r *http.Request) (store.Run, bool) {
	id, ok := parseID(chi.URLParam(r, "id"))
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "err.not_found")
		return store.Run{}, false
	}
	run, err := s.st.GetRun(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		s.renderError(w, r, http.StatusNotFound, "err.not_found")
		return store.Run{}, false
	}
	if err != nil {
		s.dbError(w, r, err)
		return store.Run{}, false
	}
	return run, true
}

func (s *Server) handleRun(w http.ResponseWriter, r *http.Request) {
	run, ok := s.loadRun(w, r)
	if !ok {
		return
	}
	d := runDetail{Run: run, Live: !store.IsTerminal(run.State)}
	var err error
	if d.Events, err = s.st.ListRunEvents(r.Context(), run.ID); err != nil {
		s.dbError(w, r, err)
		return
	}
	switch {
	case run.StartedAt > 0 && run.FinishedAt > 0:
		d.Duration = run.FinishedAt - run.StartedAt
	case run.StartedAt > 0:
		d.Duration = s.now().Unix() - run.StartedAt
	default:
		d.Duration = -1
	}
	if run.LogPath != "" {
		f, err := s.openRunLog(run)
		if err == nil {
			d.Log, d.LogStart, d.LogOffset, err = readTail(f, logTailBytes)
			f.Close()
		}
		if err != nil {
			d.LogErr = err.Error()
			s.log.Info("panel: run log", "run", run.ID, "err", err)
		}
	}
	s.render(w, r, http.StatusOK, runPage(s.newCtx(w, r, "queue"), d))
}

// handleRunLog streams a run's log as Server-Sent Events from an offset
// (?offset= or Last-Event-ID; default: the last 64 KiB). Each event's id is
// the file offset after its data, so a reconnect resumes exactly. The
// stream ends with an "end" event once the run is finished and the file is
// fully sent, and is bounded in time and bytes.
func (s *Server) handleRunLog(w http.ResponseWriter, r *http.Request) {
	run, ok := s.loadRun(w, r)
	if !ok {
		return
	}
	select {
	case s.sseSlots <- struct{}{}:
		defer func() { <-s.sseSlots }()
	default:
		w.Header().Set("Retry-After", "10")
		http.Error(w, "too many log streams", http.StatusServiceUnavailable)
		return
	}
	f, err := s.openRunLog(run)
	if err != nil {
		http.Error(w, "log not available", http.StatusNotFound)
		return
	}
	defer f.Close()

	offset := int64(-1)
	for _, v := range []string{r.Header.Get("Last-Event-ID"), r.URL.Query().Get("offset")} {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
			offset = n
			break
		}
	}
	fi, err := f.Stat()
	if err != nil {
		http.Error(w, "log not available", http.StatusNotFound)
		return
	}
	if offset < 0 {
		offset = max(fi.Size()-logTailBytes, 0)
	}
	offset = min(offset, fi.Size())

	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	write := func(s string) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
		if _, err := io.WriteString(w, s); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	if !write("retry: 3000\n\n") {
		return
	}

	ctx := r.Context()
	deadline := time.NewTimer(s.opts.SSEMaxDuration)
	defer deadline.Stop()
	tick := time.NewTicker(s.opts.SSETick)
	defer tick.Stop()
	buf := make([]byte, sseChunkBytes)
	var sent int64
	terminal := store.IsTerminal(run.State)
	for {
		n, err := f.ReadAt(buf, offset)
		if err != nil && !errors.Is(err, io.EOF) {
			return
		}
		if n > 0 {
			chunk := buf[:n]
			// Send whole lines; keep a partial last line for the next read
			// unless the chunk is full and has no newline at all.
			if i := strings.LastIndexByte(string(chunk), '\n'); i >= 0 {
				chunk = chunk[:i+1]
			} else if n < len(buf) && !terminal {
				chunk = nil
			}
			if len(chunk) > 0 {
				offset += int64(len(chunk))
				sent += int64(len(chunk))
				if !write(sseEvent(offset, chunk)) {
					return
				}
				if sent >= sseStreamBytes {
					return
				}
				continue
			}
		}
		if terminal {
			write(fmt.Sprintf("event: end\ndata: %s\n\n", run.State))
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			return
		case <-tick.C:
		}
		if cur, err := s.st.GetRun(ctx, run.ID); err == nil && store.IsTerminal(cur.State) {
			run, terminal = cur, true
		}
	}
}

// sseEvent encodes chunk as one SSE message: id = end offset, one data line
// per log line (CR removed, invalid UTF-8 replaced).
func sseEvent(offset int64, chunk []byte) string {
	var b strings.Builder
	fmt.Fprintf(&b, "id: %d\n", offset)
	text := strings.ToValidUTF8(string(chunk), "�")
	text = strings.TrimSuffix(text, "\n")
	for _, line := range strings.Split(text, "\n") {
		b.WriteString("data: ")
		b.WriteString(strings.ReplaceAll(line, "\r", ""))
		b.WriteByte('\n')
	}
	b.WriteByte('\n')
	return b.String()
}
