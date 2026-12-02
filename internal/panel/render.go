package panel

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"time"
	_ "time/tzdata" // Asia/Tehran without system tzdata

	"github.com/a-h/templ"

	"github.com/hamedm311/Mirror-manager-Go/internal/agentapi"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// Ctx is what every view gets: language, user, CSRF token and helpers.
type Ctx struct {
	cat     *catalog
	Lang    string
	User    *store.User
	CSRF    string
	URI     string // current request URI (language toggle target)
	Section string // highlighted navigation entry
	Flash   *flash
	Now     time.Time
	Loc     *time.Location
	Version string
	Unread  int
}

// T is the text for key in the request's language.
func (c *Ctx) T(key string) string { return c.cat.T(key) }

// Tf is T with fmt arguments.
func (c *Ctx) Tf(key string, args ...any) string { return c.cat.Tf(key, args...) }

// Dir is the text direction.
func (c *Ctx) Dir() string {
	if c.Lang == langFA {
		return "rtl"
	}
	return "ltr"
}

// Can reports whether the user has at least role r.
func (c *Ctx) Can(r string) bool { return c.User != nil && roleOf(c.User.Role) >= roleOf(r) }

// OtherLang is the language the toggle switches to.
func (c *Ctx) OtherLang() string {
	if c.Lang == langFA {
		return langEN
	}
	return langFA
}

// LangURL is the toggle link.
func (c *Ctx) LangURL() string {
	return "/lang/" + c.OtherLang() + "?next=" + urlQueryEscape(safeNext(c.URI))
}

// Time formats a unix time in the configured zone ("" for 0).
func (c *Ctx) Time(unix int64) string {
	if unix <= 0 {
		return "—"
	}
	return time.Unix(unix, 0).In(c.Loc).Format("2006-01-02 15:04")
}

// TimeSec is Time with seconds.
func (c *Ctx) TimeSec(unix int64) string {
	if unix <= 0 {
		return "—"
	}
	return time.Unix(unix, 0).In(c.Loc).Format("2006-01-02 15:04:05")
}

// Age is how long ago unix was ("—" for 0).
func (c *Ctx) Age(unix int64) string {
	if unix <= 0 {
		return c.T("age.never")
	}
	return c.Tf("age.ago", c.cat.ageText(c.Now.Sub(time.Unix(unix, 0))))
}

// Dur formats a duration in seconds as h/m/s.
func (c *Ctx) Dur(sec int64) string {
	if sec < 0 {
		return "—"
	}
	d := time.Duration(sec) * time.Second
	switch {
	case d < time.Minute:
		return c.Tf("dur.s", sec)
	case d < time.Hour:
		return c.Tf("dur.ms", int64(d/time.Minute), sec%60)
	default:
		return c.Tf("dur.hm", int64(d/time.Hour), int64(d%time.Hour/time.Minute))
	}
}

// newCtx builds the view context of a request (and consumes the flash).
func (s *Server) newCtx(w http.ResponseWriter, r *http.Request, section string) *Ctx {
	lang := langOf(r)
	cfg, _ := s.cfg.get(s.now())
	loc := time.UTC
	if cfg.Global.Timezone != "" {
		if l, err := time.LoadLocation(cfg.Global.Timezone); err == nil {
			loc = l
		}
	}
	c := &Ctx{
		cat: s.i18n[lang], Lang: lang, URI: r.URL.RequestURI(), Section: section,
		Now: s.now(), Loc: loc, Version: s.opts.Version,
	}
	if id := identityFrom(r.Context()); id != nil {
		u := id.user
		c.User, c.CSRF = &u, id.sess.CSRF
		if n, err := s.st.CountUnread(r.Context()); err == nil {
			c.Unread = n
		}
	}
	if w != nil {
		c.Flash = readFlash(w, r)
	}
	return c
}

// render writes a full page or fragment.
func (s *Server) render(w http.ResponseWriter, r *http.Request, status int, comp templ.Component) {
	var buf bytes.Buffer
	if err := comp.Render(r.Context(), &buf); err != nil {
		s.log.Error("panel: render", "path", r.URL.Path, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// renderError shows an error page with the message for key.
func (s *Server) renderError(w http.ResponseWriter, r *http.Request, status int, key string) {
	c := s.newCtx(nil, r, "")
	s.render(w, r, status, errorPage(c, status, key))
}

// ---- flash messages (one-shot, after a redirect) ----

type flash struct {
	OK     bool   `json:"ok"`
	Key    string `json:"k"`
	Detail string `json:"d,omitempty"`
}

func setFlash(w http.ResponseWriter, f flash) {
	if len(f.Detail) > 600 {
		f.Detail = f.Detail[:600] + "…"
	}
	b, _ := json.Marshal(f)
	setCookie(w, flashCookie, base64.RawURLEncoding.EncodeToString(b), time.Minute)
}

func readFlash(w http.ResponseWriter, r *http.Request) *flash {
	ck, err := r.Cookie(flashCookie)
	if err != nil {
		return nil
	}
	clearCookie(w, flashCookie)
	b, err := base64.RawURLEncoding.DecodeString(ck.Value)
	if err != nil {
		return nil
	}
	var f flash
	if json.Unmarshal(b, &f) != nil || f.Key == "" {
		return nil
	}
	return &f
}

// flashErr turns an agent error into a flash: the code's message plus the
// agent's explanation.
func flashErr(err error) flash {
	var ae *agentapi.Error
	if errors.As(err, &ae) {
		key := "err.code." + string(ae.Code)
		if ae.Code == agentapi.CodeInternal {
			return flash{Key: key}
		}
		return flash{Key: key, Detail: ae.Message}
	}
	if agentapi.IsUnavailable(err) {
		return flash{Key: "err.agent"}
	}
	return flash{Key: "err.internal"}
}

// done redirects after a mutation, with a flash for its outcome.
func (s *Server) done(w http.ResponseWriter, r *http.Request, to string, err error, okKey, okDetail string) {
	if err != nil {
		s.log.Info("panel: action failed", "path", r.URL.Path, "err", err)
		setFlash(w, flashErr(err))
	} else {
		setFlash(w, flash{OK: true, Key: okKey, Detail: okDetail})
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// agentCtx bounds an agent call made while handling r.
func agentCtx(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), agentTimeout)
}

// ---- formatting ----

func urlQueryEscape(s string) string { return url.QueryEscape(s) }

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func itoaI(n int) string { return strconv.Itoa(n) }

// bytesText formats a byte count with binary units.
func bytesText(n int64) string {
	if n < 0 {
		return "—"
	}
	const unit = 1024
	if n < unit {
		return strconv.FormatInt(n, 10) + " B"
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 5; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func pbytes(p *int64) string {
	if p == nil {
		return "—"
	}
	return bytesText(*p)
}

func pint(p *int64) string {
	if p == nil {
		return "—"
	}
	return strconv.FormatInt(*p, 10)
}

func pctText(f float64) string {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "—"
	}
	return strconv.FormatFloat(f, 'f', 1, 64) + "%"
}
