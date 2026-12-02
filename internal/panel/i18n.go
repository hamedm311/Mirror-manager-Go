package panel

import (
	"embed"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
)

//go:embed i18n/*.json
var i18nFS embed.FS

// Languages: Persian (default, RTL) and English.
const (
	langFA      = "fa"
	langEN      = "en"
	defaultLang = langFA
	langCookie  = "mirrord_lang"
)

var languages = []string{langFA, langEN}

// catalog is one language's flat key → text map.
type catalog struct {
	lang string
	msgs map[string]string
	// onMissing, when set (tests), is called with every missing key.
	onMissing func(key string)
}

func loadCatalogs() (map[string]*catalog, error) {
	out := map[string]*catalog{}
	for _, l := range languages {
		b, err := i18nFS.ReadFile("i18n/" + l + ".json")
		if err != nil {
			return nil, fmt.Errorf("panel: i18n %s: %w", l, err)
		}
		m := map[string]string{}
		if err := json.Unmarshal(b, &m); err != nil {
			return nil, fmt.Errorf("panel: i18n %s: %w", l, err)
		}
		out[l] = &catalog{lang: l, msgs: m}
	}
	return out, nil
}

// T returns the text for key; a missing key shows the key itself (the i18n
// test makes sure none is missing).
func (c *catalog) T(key string) string {
	if s, ok := c.msgs[key]; ok {
		return s
	}
	if c.onMissing != nil {
		c.onMissing(key)
	}
	return key
}

// Has reports whether key exists.
func (c *catalog) Has(key string) bool {
	_, ok := c.msgs[key]
	return ok
}

// Tf formats the text for key with fmt verbs.
func (c *catalog) Tf(key string, args ...any) string { return fmt.Sprintf(c.T(key), args...) }

// langOf picks the request's language from its cookie.
func langOf(r *http.Request) string {
	if ck, err := r.Cookie(langCookie); err == nil {
		for _, l := range languages {
			if ck.Value == l {
				return l
			}
		}
	}
	return defaultLang
}

// handleLang sets the language cookie and returns to next.
func (s *Server) handleLang(w http.ResponseWriter, r *http.Request) {
	l := chi.URLParam(r, "lang")
	if _, ok := s.i18n[l]; !ok {
		s.renderError(w, r, http.StatusNotFound, "err.not_found")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: langCookie, Value: l, Path: "/", MaxAge: int((365 * 24 * time.Hour).Seconds()),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, safeNext(r.URL.Query().Get("next")), http.StatusSeeOther)
}

// ageText renders a duration as "3 min", "2 h", "5 d" in the catalog's language.
func (c *catalog) ageText(d time.Duration) string {
	switch {
	case d < 0:
		d = 0
		fallthrough
	case d < time.Minute:
		return c.T("age.now")
	case d < time.Hour:
		return c.Tf("age.minutes", int(d/time.Minute))
	case d < 48*time.Hour:
		return c.Tf("age.hours", int(d/time.Hour))
	default:
		return c.Tf("age.days", int(d/(24*time.Hour)))
	}
}
