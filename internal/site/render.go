package site

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// Reserved are the top-level webroot names the site writes (including the
// directory of every non-default language, e.g. "en/"); no mirror web_name
// may use them (the site never writes into mirror directories). The list is
// shared with config validation (config.ReservedWebNames) so check-config
// rejects such a web_name too.
var Reserved = reservedNames()

func reservedNames() []string {
	out := slices.Clone(config.ReservedWebNames)
	for _, l := range Langs[1:] {
		if !slices.Contains(out, l) {
			out = append(out, l)
		}
	}
	return out
}

// Input is everything one build needs.
type Input struct {
	Config *config.Config
	Data   *Data
	Live   map[string]Live // by config mirror ID
	Now    time.Time
}

// item is a site entry joined with its configured mirror.
type item struct {
	entry   Entry
	mirror  *config.Mirror // nil = unmanaged (not synced by mirrord)
	live    Live
	web     string
	managed bool
}

// items joins site.yaml with mirrors.yaml: site.yaml order first, then
// published mirrors that have no site.yaml entry (by ID). Mirrors with
// publish.https false are not listed.
func items(in Input) ([]item, error) {
	cfg := in.Config
	used := map[string]bool{}
	var out []item
	find := func(e Entry) *config.Mirror {
		for i := range cfg.Mirrors {
			m := &cfg.Mirrors[i]
			if m.ID == e.ID || (e.WebName != "" && m.WebName == e.WebName) {
				return m
			}
		}
		return nil
	}
	for _, e := range in.Data.Mirrors {
		it := item{entry: e, web: e.ID}
		if m := find(e); m != nil {
			used[m.ID] = true
			if !m.Publish.HTTPS {
				continue
			}
			it.mirror, it.managed, it.live, it.web = m, true, in.Live[m.ID], m.WebName
		}
		if e.WebName != "" {
			it.web = e.WebName
		}
		out = append(out, it)
	}
	var extra []item
	for i := range cfg.Mirrors {
		m := &cfg.Mirrors[i]
		if used[m.ID] || !m.Publish.HTTPS {
			continue
		}
		extra = append(extra, item{
			entry:  Entry{ID: m.ID, Name: m.Name, Categories: []string{m.Category}, Setup: Setup{Mode: "guide"}},
			mirror: m, managed: true, live: in.Live[m.ID], web: m.WebName,
		})
	}
	sort.Slice(extra, func(i, j int) bool { return extra[i].entry.ID < extra[j].entry.ID })
	out = append(out, extra...)
	webs := map[string]string{}
	for _, it := range out {
		if !webNameRe.MatchString(it.web) {
			return nil, fmt.Errorf("site: %s: web name %q is invalid", it.entry.ID, it.web)
		}
		for _, r := range Reserved {
			if strings.EqualFold(r, it.web) {
				return nil, fmt.Errorf("site: %s: web name %q is reserved for the site itself", it.entry.ID, it.web)
			}
		}
		if other, dup := webs[it.web]; dup {
			return nil, fmt.Errorf("site: %s and %s share the web name %q", other, it.entry.ID, it.web)
		}
		webs[it.web] = it.entry.ID
	}
	return out, nil
}

// health is the public state of an item.
func (it item) health() string {
	switch {
	case !it.managed:
		return "unmanaged"
	case !it.mirror.Enabled:
		return "disabled"
	case it.live.Paused:
		return "paused"
	case it.live.Health == "":
		return store.HealthUnknown
	}
	return it.live.Health
}

// legacyStatus is the "status" field of mirrors.json (the old file used the
// mirror's run status).
func (it item) legacyStatus() string {
	switch {
	case !it.managed:
		return "unmanaged"
	case !it.mirror.Enabled:
		return "disabled"
	case it.live.Paused:
		return "paused"
	case it.live.Running:
		return "syncing"
	}
	return "active"
}

// urls of the build.
type urls struct {
	site  string // https://host (no trailing slash)
	rsync string // rsync://host (no trailing slash), "" = none
}

func (u urls) https(web string) string { return u.site + "/" + web + "/" }

func (u urls) rsyncURL(it item) string {
	if u.rsync == "" || !it.managed || !it.mirror.Publish.RsyncModule {
		return ""
	}
	return u.rsync + "/" + it.web + "/"
}

func (u urls) expand(code string) string {
	r := strings.NewReplacer("{base}", u.site, "{rsync}", u.rsync)
	return r.Replace(code)
}

// ---- views ----

type dayView struct{ State, Label string }

type blockView struct {
	Ver, Hint, File, Code string
}

type guideView struct {
	Heading, Intro, Note string
	Blocks               []blockView
}

type mirrorView struct {
	ID, Name, Desc, Logo, Official string
	Brand                          []string
	CatList, SearchText            string
	Health, HealthLabel            string
	Managed                        bool
	HTTPS, Rsync                   string
	LastSync, LastCheck, Size      string
	Days                           []dayView
	SetupAuto                      bool
	SetupInfo, SetupCmd, SetupDry  string
	Guide                          *guideView
}

type catView struct{ ID, Name string }
type statView struct{ Label, Value string }
type altView struct{ Lang, URL string }

type pageView struct {
	Lang, Dir, Root, AltURL, AltLang string
	Title, Desc, Canonical, AssetVer string
	Alternates                       []altView
	Site                             Info
	Year                             string
	Mirrors                          []mirrorView
	Mirror                           *mirrorView
	Categories                       []catView
	Stats                            []statView
	MirrorCount                      int
	TotalSize, LatestSync, Generated string
}

// renderer holds per-build state.
type renderer struct {
	in    Input
	items []item
	u     urls
	loc   *time.Location
	tmpl  map[string]*template.Template // by lang
	aver  string
}

func newRenderer(in Input) (*renderer, error) {
	g := in.Config.Global
	if g.SiteURL == "" {
		return nil, fmt.Errorf("site: site_url is not set in %s", config.GlobalFileName)
	}
	its, err := items(in)
	if err != nil {
		return nil, err
	}
	r := &renderer{in: in, items: its, loc: location(g.Timezone), tmpl: map[string]*template.Template{},
		u: urls{site: strings.TrimSuffix(g.SiteURL, "/"), rsync: strings.TrimSuffix(g.RsyncURL, "/")}}
	h := sha256.New()
	for _, n := range []string{"static/assets/site.css", "static/assets/site.js"} {
		b, _ := staticFS.ReadFile(n)
		h.Write(b)
	}
	r.aver = hex.EncodeToString(h.Sum(nil))[:12]
	for _, lang := range Langs {
		t, err := template.New("").Funcs(r.funcs(lang)).ParseFS(templateFS, "templates/*.html")
		if err != nil {
			return nil, fmt.Errorf("site: templates: %w", err)
		}
		r.tmpl[lang] = t
	}
	return r, nil
}

var faDigits = strings.NewReplacer("0", "۰", "1", "۱", "2", "۲", "3", "۳", "4", "۴", "5", "۵", "6", "۶", "7", "۷", "8", "۸", "9", "۹")

func localDigits(lang, s string) string {
	if lang == "fa" {
		return faDigits.Replace(s)
	}
	return s
}

func (r *renderer) t(lang, key string) string { return r.in.Data.text(lang, key) }

func (r *renderer) funcs(lang string) template.FuncMap {
	return template.FuncMap{
		"t": func(key string) string { return r.t(lang, key) },
		"tf": func(key string, kv ...any) string {
			s := r.t(lang, key)
			for i := 0; i+1 < len(kv); i += 2 {
				s = strings.ReplaceAll(s, "{"+fmt.Sprint(kv[i])+"}", fmt.Sprint(kv[i+1]))
			}
			return s
		},
		"digits": func(v any) string { return localDigits(lang, fmt.Sprint(v)) },
		"md":     inlineCode,
	}
}

// inlineCode escapes s and turns `spans` into <code>spans</code>.
func inlineCode(s string) template.HTML {
	parts := strings.Split(s, "`")
	var b strings.Builder
	for i, p := range parts {
		esc := template.HTMLEscapeString(p)
		if i%2 == 1 && i < len(parts)-1 {
			b.WriteString("<code>" + esc + "</code>")
		} else {
			if i%2 == 1 { // unbalanced trailing backtick
				b.WriteString("`")
			}
			b.WriteString(esc)
		}
	}
	return template.HTML(b.String())
}

// FormatSize renders a byte count with binary units.
func FormatSize(n int64) string {
	const unit = 1024
	if n < unit {
		return strconv.FormatInt(n, 10) + " B"
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 4; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTP"[exp])
}

func (r *renderer) fmtTime(lang string, unix int64) string {
	if unix <= 0 {
		return r.t(lang, "about.never")
	}
	t := time.Unix(unix, 0).In(r.loc)
	return localDigits(lang, t.Format("2006-01-02 15:04 (MST)"))
}

func (r *renderer) mirrorView(lang string, it item) mirrorView {
	e := it.entry
	v := mirrorView{
		ID: e.ID, Name: e.Name, Desc: pick(e.Desc, lang), Logo: e.Logo, Official: e.OfficialAlias, Brand: e.Brand,
		CatList: strings.Join(e.Categories, " "), Managed: it.managed,
		HTTPS: r.u.https(it.web), Rsync: r.u.rsyncURL(it), Health: it.health(),
	}
	v.HealthLabel = r.t(lang, "mirrors.health."+v.Health)
	v.SearchText = strings.ToLower(strings.Join(append([]string{e.ID, e.Name, it.web, v.Desc}, e.Categories...), " "))
	v.LastSync, v.LastCheck, v.Size = "—", "—", "—"
	if it.managed {
		v.LastSync = r.fmtTime(lang, it.live.LastSuccess)
		v.LastCheck = r.fmtTime(lang, it.live.LastCheck)
		if it.live.SizeBytes != nil {
			v.Size = localDigits(lang, FormatSize(*it.live.SizeBytes))
		}
		days := it.live.Days
		if len(days) != StripDays {
			days = make([]string, StripDays)
		}
		n := r.in.Now.In(r.loc)
		today := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, r.loc)
		for i, s := range days {
			d := today.AddDate(0, 0, i-(StripDays-1)).Format("2006-01-02")
			label := r.t(lang, "about.never")
			if s != "" {
				label = r.t(lang, "mirrors.health."+s)
			}
			v.Days = append(v.Days, dayView{State: s, Label: localDigits(lang, d) + ": " + label})
		}
	}
	if e.Setup.Mode == "auto" {
		v.SetupAuto = true
		repo := ""
		if e.Setup.Distro == "epel" || e.Setup.Distro == "cloudlinux-swng" {
			repo = " --repo " + e.Setup.Distro
		}
		v.SetupInfo = strings.ReplaceAll(r.t(lang, "setup.arches"), "{arches}", strings.Join(e.Setup.Arches, ", ")) +
			" · " + strings.ReplaceAll(r.t(lang, "setup.version"), "{version}", r.in.Data.Site.SetupVersion)
		v.SetupCmd = fmt.Sprintf("curl -fsSLO %[1]s/setup.sh\ncurl -fsSLO %[1]s/setup.sh.sha256\nsha256sum -c setup.sh.sha256\nsudo sh setup.sh%[2]s", r.u.site, repo)
		v.SetupDry = "sh setup.sh --dry-run" + repo
	}
	if g := e.Guide; g != nil {
		hk := "guide.heading"
		switch g.Kind {
		case "iso":
			hk = "guide.headingIso"
		case "setup":
			hk = "guide.headingSetup"
		}
		gv := &guideView{Heading: strings.ReplaceAll(r.t(lang, hk), "{name}", g.Label), Intro: pick(g.Intro, lang), Note: pick(g.Note, lang)}
		for _, b := range g.Blocks {
			gv.Blocks = append(gv.Blocks, blockView{Ver: pick(b.Ver, lang), Hint: pick(b.Hint, lang), File: b.File, Code: r.u.expand(b.Code)})
		}
		v.Guide = gv
	}
	return v
}

// langRoot is "/" for the default language and "/<lang>/" for the others.
func langRoot(lang string) string {
	if lang == Langs[0] {
		return "/"
	}
	return "/" + lang + "/"
}

func (r *renderer) page(lang, rel, title string) pageView {
	alt := Langs[1]
	if lang != Langs[0] {
		alt = Langs[0]
	}
	p := pageView{
		Lang: lang, Dir: "ltr", Root: langRoot(lang), AltLang: alt, AltURL: langRoot(alt) + rel,
		Title: title, Desc: r.t(lang, "metaDesc"), Canonical: r.u.site + langRoot(lang) + rel, AssetVer: r.aver,
		Site: r.in.Data.Site, Year: localDigits(lang, strconv.Itoa(r.in.Now.In(r.loc).Year())),
	}
	if lang == "fa" {
		p.Dir = "rtl"
	}
	for _, l := range Langs {
		p.Alternates = append(p.Alternates, altView{Lang: l, URL: r.u.site + langRoot(l) + rel})
	}
	return p
}

func (r *renderer) exec(lang, name string, p pageView) ([]byte, error) {
	var buf bytes.Buffer
	if err := r.tmpl[lang].ExecuteTemplate(&buf, name, p); err != nil {
		return nil, fmt.Errorf("site: render %s/%s: %w", lang, name, err)
	}
	return buf.Bytes(), nil
}

// pages renders every HTML page keyed by its webroot-relative path.
func (r *renderer) pages() (map[string][]byte, error) {
	out := map[string][]byte{}
	for _, lang := range Langs {
		prefix := strings.TrimPrefix(langRoot(lang), "/")
		views := make([]mirrorView, 0, len(r.items))
		var total int64
		var latest int64
		for _, it := range r.items {
			views = append(views, r.mirrorView(lang, it))
			if it.managed && it.live.SizeBytes != nil {
				total += *it.live.SizeBytes
			}
			if it.managed {
				latest = max(latest, it.live.LastSuccess)
			}
		}
		idx := r.page(lang, "", r.t(lang, "docTitle"))
		idx.Mirrors, idx.MirrorCount = views, len(views)
		idx.TotalSize, idx.LatestSync = localDigits(lang, FormatSize(total)), r.fmtTime(lang, latest)
		usedCats := map[string]bool{}
		for _, it := range r.items {
			for _, c := range it.entry.Categories {
				usedCats[c] = true
			}
		}
		for _, c := range r.in.Data.Categories {
			if usedCats[c.ID] {
				idx.Categories = append(idx.Categories, catView{ID: c.ID, Name: pick(c.Name, lang)})
			}
		}
		for _, s := range r.in.Data.Stats {
			idx.Stats = append(idx.Stats, statView{Label: pick(s.Label, lang), Value: pick(s.Value, lang)})
		}
		b, err := r.exec(lang, "index", idx)
		if err != nil {
			return nil, err
		}
		out[prefix+"index.html"] = b

		st := r.page(lang, "status/", r.t(lang, "status.title")+" | "+r.t(lang, "brand"))
		st.Mirrors = views
		st.Generated = r.fmtTime(lang, r.in.Now.Unix())
		if b, err = r.exec(lang, "status", st); err != nil {
			return nil, err
		}
		out[prefix+"status/index.html"] = b

		for i := range views {
			rel := "about/" + views[i].ID + "/"
			ab := r.page(lang, rel, views[i].Name+" | "+r.t(lang, "brand"))
			ab.Mirror = &views[i]
			if views[i].Desc != "" {
				ab.Desc = views[i].Desc
			}
			if b, err = r.exec(lang, "about", ab); err != nil {
				return nil, err
			}
			out[prefix+rel+"index.html"] = b
		}
	}
	return out, nil
}

// ---- JSON ----

// LegacyLive is one entry of mirrors.json "live" (shape of the old
// publicsite.render_json, keyed by web name).
type LegacyLive struct {
	Name        string `json:"name"`
	SizeBytes   *int64 `json:"size_bytes"`
	SizeFiles   *int64 `json:"size_files"`
	LastSuccess *int64 `json:"last_success"`
	Health      string `json:"health"`
	Status      string `json:"status"`
}

// MirrorsJSON is mirrors.json, backwards compatible with the old file.
type MirrorsJSON struct {
	Generated int64                 `json:"generated"`
	RsyncBase string                `json:"rsync_base"`
	HTTPSBase string                `json:"https_base"`
	Live      map[string]LegacyLive `json:"live"`
}

// StatusMirror is one mirror of status.json.
type StatusMirror struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	URL         string   `json:"url"`
	Rsync       string   `json:"rsync,omitempty"`
	Managed     bool     `json:"managed"`
	Health      string   `json:"health"`
	LastSuccess *int64   `json:"last_success"`
	LastCheck   *int64   `json:"last_check"`
	SizeBytes   *int64   `json:"size_bytes"`
	SizeFiles   *int64   `json:"size_files"`
	Days        []string `json:"days,omitempty"` // last 30 days, oldest first
}

// StatusJSON is status.json.
type StatusJSON struct {
	Generated int64          `json:"generated"`
	Mirrors   []StatusMirror `json:"mirrors"`
}

func nonZero(v int64) *int64 {
	if v <= 0 {
		return nil
	}
	return &v
}

func (r *renderer) mirrorsJSON() ([]byte, error) {
	out := MirrorsJSON{Generated: r.in.Now.Unix(), RsyncBase: r.u.rsync + "/", HTTPSBase: r.u.site + "/", Live: map[string]LegacyLive{}}
	if r.u.rsync == "" {
		out.RsyncBase = ""
	}
	for _, it := range r.items {
		if !it.managed {
			continue
		}
		out.Live[it.web] = LegacyLive{Name: it.entry.Name, SizeBytes: it.live.SizeBytes, SizeFiles: it.live.SizeFiles,
			LastSuccess: nonZero(it.live.LastSuccess), Health: it.health(), Status: it.legacyStatus()}
	}
	return json.Marshal(out)
}

func (r *renderer) statusJSON() ([]byte, error) {
	out := StatusJSON{Generated: r.in.Now.Unix(), Mirrors: []StatusMirror{}}
	for _, it := range r.items {
		s := StatusMirror{ID: it.entry.ID, Name: it.entry.Name, URL: r.u.https(it.web), Rsync: r.u.rsyncURL(it),
			Managed: it.managed, Health: it.health()}
		if it.managed {
			s.LastSuccess, s.LastCheck = nonZero(it.live.LastSuccess), nonZero(it.live.LastCheck)
			s.SizeBytes, s.SizeFiles = it.live.SizeBytes, it.live.SizeFiles
			s.Days = it.live.Days
		}
		out.Mirrors = append(out.Mirrors, s)
	}
	return json.MarshalIndent(out, "", " ")
}

func (r *renderer) robots() []byte {
	var b strings.Builder
	b.WriteString("# generated by mirrord\nUser-agent: *\nAllow: /\n")
	webs := make([]string, 0, len(r.items))
	for _, it := range r.items {
		webs = append(webs, it.web)
	}
	slices.Sort(webs)
	for _, w := range webs {
		b.WriteString("Disallow: /" + w + "/\n")
	}
	b.WriteString("\nSitemap: " + r.u.site + "/sitemap.xml\n")
	return []byte(b.String())
}

func (r *renderer) sitemap() []byte {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n" + `<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">` + "\n")
	day := r.in.Now.UTC().Format("2006-01-02")
	add := func(rel string) {
		for _, l := range Langs {
			loc := r.u.site + langRoot(l) + rel
			var esc bytes.Buffer
			_ = xmlEscape(&esc, loc)
			fmt.Fprintf(&b, "  <url><loc>%s</loc><lastmod>%s</lastmod></url>\n", esc.String(), day)
		}
	}
	add("")
	add("status/")
	for _, it := range r.items {
		add("about/" + url.PathEscape(it.entry.ID) + "/")
	}
	b.WriteString("</urlset>\n")
	return []byte(b.String())
}

// staticFiles returns the embedded assets keyed by webroot-relative path.
func staticFiles() (map[string][]byte, error) {
	out := map[string][]byte{}
	err := fs.WalkDir(staticFS, "static", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := staticFS.ReadFile(p)
		if err != nil {
			return err
		}
		out[strings.TrimPrefix(p, "static/")] = b
		return nil
	})
	return out, err
}
