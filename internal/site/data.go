package site

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// Langs are the site languages; the first is the default (served at "/"),
// the others live under "/<lang>/".
var Langs = []string{"fa", "en"}

// Text is one string per language ("fa", "en").
type Text map[string]string

// Data is /etc/mirrord/site.yaml: the public site's content. It never holds
// runtime state (that comes from the database) nor mirror paths (those come
// from mirrors.yaml).
type Data struct {
	Site       Info                         `yaml:"site"`
	Categories []Category                   `yaml:"categories"`
	Stats      []Stat                       `yaml:"stats,omitempty"`
	Texts      map[string]map[string]string `yaml:"texts"` // lang → key → text
	Mirrors    []Entry                      `yaml:"mirrors"`
}

// Info is the site identity.
type Info struct {
	Name         Text   `yaml:"name"`
	MainSite     string `yaml:"main_site,omitempty"`     // https://… link in the footer
	SupportEmail string `yaml:"support_email,omitempty"` // footer contact
	SetupVersion string `yaml:"setup_version"`           // printed in setup.sh
}

// Category is one filter of the mirror list, in display order.
type Category struct {
	ID   string `yaml:"id"`
	Name Text   `yaml:"name"`
}

// Stat is a static figure of the hero row (bandwidth, protocols, uptime);
// the mirror count, total size and latest sync are computed.
type Stat struct {
	ID    string `yaml:"id"`
	Label Text   `yaml:"label"`
	Value Text   `yaml:"value"`
}

// Entry is the public description of one mirror. It is joined with
// mirrors.yaml by ID (or WebName); an entry without a configured mirror is
// listed as "unmanaged" (served from the webroot but not synced by mirrord).
type Entry struct {
	ID            string   `yaml:"id"`
	WebName       string   `yaml:"web_name,omitempty"` // URL path; default: the mirror's web_name, else ID
	Name          string   `yaml:"name"`
	Categories    []string `yaml:"categories"`
	Logo          string   `yaml:"logo,omitempty"`  // assets/logos/<name>.svg
	Brand         []string `yaml:"brand,omitempty"` // two #rrggbb colours
	OfficialAlias string   `yaml:"official_alias,omitempty"`
	Desc          Text     `yaml:"desc"`
	Setup         Setup    `yaml:"setup"`
	Guide         *Guide   `yaml:"guide,omitempty"`
}

// Setup says how a mirror is configured on a client.
type Setup struct {
	Mode    string   `yaml:"mode"`              // auto (setup.sh) | guide
	Manager string   `yaml:"manager,omitempty"` // auto: apt|dnf|pacman|apk
	Distro  string   `yaml:"distro,omitempty"`  // auto: one of SetupDistros
	Arches  []string `yaml:"arches,omitempty"`  // auto: x86_64|aarch64|armhf
	Reason  string   `yaml:"reason,omitempty"`  // guide: iso|native|vendor
}

// Guide is the per-version setup documentation of a mirror.
type Guide struct {
	Label  string  `yaml:"label"`
	Kind   string  `yaml:"kind,omitempty"` // iso|setup|"" (repository)
	Intro  Text    `yaml:"intro"`
	Blocks []Block `yaml:"blocks"`
	Note   Text    `yaml:"note,omitempty"`
}

// Block is one setup snippet. Code may use {base} (site_url without the
// trailing slash) and {rsync} (rsync_url without the trailing slash).
type Block struct {
	Ver  Text   `yaml:"ver"`
	Hint Text   `yaml:"hint,omitempty"`
	File string `yaml:"file"` // target file, or Terminal / PowerShell / Command Prompt
	Code string `yaml:"code"`
}

// SetupDistros maps every distro setup.sh can configure to its package manager.
var SetupDistros = map[string]string{
	"ubuntu": "apt", "debian": "apt", "debian-security": "apt", "linuxmint": "apt", "raspbian": "apt",
	"kali": "apt", "mxlinux": "apt",
	"almalinux": "dnf", "cloudlinux": "dnf", "cloudlinux-swng": "dnf", "epel": "dnf",
	"archlinux": "pacman", "manjaro": "pacman",
	"alpine": "apk",
}

// SetupArches are the architecture names setup.sh understands (uname -m, normalised).
var SetupArches = []string{"x86_64", "aarch64", "armhf"}

// RequiredTexts must exist in every language (the templates use them).
var RequiredTexts = []string{
	"docTitle", "metaDesc", "skip", "brand", "nav.mirrors", "nav.status", "langSwitch", "langSwitchTip",
	"hero.badge", "hero.title1", "hero.title2", "hero.sub", "hero.official", "search.label", "search.ph",
	"stats.mirrors", "stats.volume", "stats.lastSync",
	"mirrors.title", "mirrors.sub", "mirrors.open", "mirrors.guide", "mirrors.sizeTip", "mirrors.syncTip",
	"mirrors.emptyT", "mirrors.emptyD", "mirrors.verified", "mirrors.copyHttps", "mirrors.copyRsync",
	"mirrors.health.healthy", "mirrors.health.lagging", "mirrors.health.stale", "mirrors.health.broken",
	"mirrors.health.unknown", "mirrors.health.paused", "mirrors.health.disabled", "mirrors.health.unmanaged",
	"filters.all", "guide.heading", "guide.headingIso", "guide.headingSetup", "guide.copy",
	"setup.title", "setup.commandLabel", "setup.dryCommandLabel", "setup.restoreCommandLabel", "setup.rootNote",
	"setup.backupNote", "setup.verifyNote", "setup.noAuto", "setup.arches", "setup.version", "setup.view",
	"about.urls", "about.https", "about.rsync", "about.health", "about.lastSync", "about.size", "about.never",
	"about.back", "about.files", "status.title", "status.sub", "status.mirror", "status.health",
	"status.lastSync", "status.checked", "status.size", "status.strip", "status.stripTip", "status.json",
	"footer.tagline", "footer.copy", "footer.home", "footer.email", "toast.copied", "toast.fail",
}

var (
	entryIDRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	webNameRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	logoRe      = regexp.MustCompile(`^assets/logos/[a-z0-9-]+\.svg$`)
	colorRe     = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
	hostRe      = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)
	versionRe   = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	textKeyRe   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.]{0,80}$`)
	fileLabelRe = regexp.MustCompile(`^(/[A-Za-z0-9._/+-]+|[A-Za-z][A-Za-z ]{0,30})$`)
	emailRe     = regexp.MustCompile(`^[A-Za-z0-9._%+-]+@([a-z0-9-]+\.)+[a-z]{2,63}$`)
	httpsURLRe  = regexp.MustCompile(`^https://[A-Za-z0-9.-]+(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*)?$`)
)

// LoadData reads and validates site.yaml (unknown keys are rejected).
func LoadData(path string) (*Data, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("site data: %w", err)
	}
	d, err := ParseData(b)
	if err != nil {
		return nil, fmt.Errorf("site data %s: %w", path, err)
	}
	return d, nil
}

// ParseData decodes and validates site.yaml content.
func ParseData(b []byte) (*Data, error) {
	var d Data
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&d); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("empty file")
		}
		return nil, err
	}
	if err := d.Validate(); err != nil {
		return nil, err
	}
	return &d, nil
}

func checkText(field string, t Text, required bool) error {
	for _, l := range Langs {
		s, ok := t[l]
		if !ok || strings.TrimSpace(s) == "" {
			if required {
				return fmt.Errorf("%s: missing %q text", field, l)
			}
			continue
		}
		if err := checkString(s, true); err != nil {
			return fmt.Errorf("%s.%s: %w", field, l, err)
		}
	}
	for l := range t {
		if !slices.Contains(Langs, l) {
			return fmt.Errorf("%s: unknown language %q", field, l)
		}
	}
	return nil
}

// checkString accepts valid UTF-8 without control characters (newlines and
// tabs only when multiline).
func checkString(s string, multiline bool) error {
	if !utf8.ValidString(s) {
		return errors.New("not valid UTF-8")
	}
	for _, r := range s {
		if (r == '\n' || r == '\t') && multiline {
			continue
		}
		if r == '‌' || r == '‍' || r == '‏' || r == '‎' {
			continue
		}
		if unicode.IsControl(r) || r == ' ' || r == ' ' {
			return fmt.Errorf("contains control character %U", r)
		}
	}
	return nil
}

// Validate checks the whole document and returns every problem joined.
func (d *Data) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	chk := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	chk(checkText("site.name", d.Site.Name, true))
	if d.Site.MainSite != "" && !httpsURLRe.MatchString(d.Site.MainSite) {
		add("site.main_site: %q must be an https URL", d.Site.MainSite)
	}
	if d.Site.SupportEmail != "" && !emailRe.MatchString(d.Site.SupportEmail) {
		add("site.support_email: %q is not an e-mail address", d.Site.SupportEmail)
	}
	if !versionRe.MatchString(d.Site.SetupVersion) {
		add("site.setup_version: %q must be MAJOR.MINOR.PATCH", d.Site.SetupVersion)
	}
	cats := map[string]bool{}
	for i, c := range d.Categories {
		if !entryIDRe.MatchString(c.ID) || cats[c.ID] {
			add("categories[%d].id: %q is invalid or duplicate", i, c.ID)
		}
		cats[c.ID] = true
		chk(checkText(fmt.Sprintf("categories[%d].name", i), c.Name, true))
	}
	for i, s := range d.Stats {
		if !entryIDRe.MatchString(s.ID) {
			add("stats[%d].id: %q is invalid", i, s.ID)
		}
		chk(checkText(fmt.Sprintf("stats[%d].label", i), s.Label, true))
		chk(checkText(fmt.Sprintf("stats[%d].value", i), s.Value, true))
	}
	for _, l := range Langs {
		m := d.Texts[l]
		for _, k := range RequiredTexts {
			if strings.TrimSpace(m[k]) == "" {
				add("texts.%s: missing required key %q", l, k)
			}
		}
		for k, v := range m {
			if !textKeyRe.MatchString(k) {
				add("texts.%s: bad key %q", l, k)
			}
			if err := checkString(v, false); err != nil {
				add("texts.%s.%s: %v", l, k, err)
			}
		}
	}
	for l := range d.Texts {
		if !slices.Contains(Langs, l) {
			add("texts: unknown language %q", l)
		}
	}
	ids, webs := map[string]bool{}, map[string]bool{}
	for i, e := range d.Mirrors {
		p := fmt.Sprintf("mirrors[%d]", i)
		if !entryIDRe.MatchString(e.ID) || ids[e.ID] {
			add("%s.id: %q is invalid or duplicate", p, e.ID)
		}
		ids[e.ID] = true
		if e.WebName != "" {
			if !webNameRe.MatchString(e.WebName) || webs[e.WebName] {
				add("%s.web_name: %q is invalid or duplicate", p, e.WebName)
			}
			webs[e.WebName] = true
		}
		if err := checkString(e.Name, false); err != nil || strings.TrimSpace(e.Name) == "" || len(e.Name) > 120 {
			add("%s.name: %q is invalid", p, e.Name)
		}
		if len(e.Categories) == 0 {
			add("%s.categories: at least one category is required", p)
		}
		for _, c := range e.Categories {
			if !cats[c] {
				add("%s.categories: unknown category %q", p, c)
			}
		}
		if e.Logo != "" && !logoRe.MatchString(e.Logo) {
			add("%s.logo: %q must match %s", p, e.Logo, logoRe)
		}
		if len(e.Brand) != 0 && len(e.Brand) != 2 {
			add("%s.brand: want two colours", p)
		}
		for _, c := range e.Brand {
			if !colorRe.MatchString(c) {
				add("%s.brand: %q is not #rrggbb", p, c)
			}
		}
		if e.OfficialAlias != "" && !hostRe.MatchString(e.OfficialAlias) {
			add("%s.official_alias: %q is not a host name", p, e.OfficialAlias)
		}
		chk(checkText(p+".desc", e.Desc, true))
		switch e.Setup.Mode {
		case "auto":
			mgr, ok := SetupDistros[e.Setup.Distro]
			if !ok {
				add("%s.setup.distro: %q is not supported by setup.sh", p, e.Setup.Distro)
			} else if mgr != e.Setup.Manager {
				add("%s.setup.manager: %q does not match distro %s (%s)", p, e.Setup.Manager, e.Setup.Distro, mgr)
			}
			if len(e.Setup.Arches) == 0 {
				add("%s.setup.arches: at least one architecture is required", p)
			}
			for _, a := range e.Setup.Arches {
				if !slices.Contains(SetupArches, a) {
					add("%s.setup.arches: %q must be one of %v", p, a, SetupArches)
				}
			}
		case "guide":
			if e.Setup.Manager != "" || e.Setup.Distro != "" || len(e.Setup.Arches) > 0 {
				add("%s.setup: manager/distro/arches are only for mode auto", p)
			}
		default:
			add("%s.setup.mode: %q must be auto or guide", p, e.Setup.Mode)
		}
		if g := e.Guide; g != nil {
			if err := checkString(g.Label, false); err != nil || g.Label == "" {
				add("%s.guide.label: invalid", p)
			}
			if !slices.Contains([]string{"", "iso", "setup"}, g.Kind) {
				add("%s.guide.kind: %q must be iso, setup or empty", p, g.Kind)
			}
			chk(checkText(p+".guide.intro", g.Intro, true))
			chk(checkText(p+".guide.note", g.Note, false))
			if len(g.Blocks) == 0 {
				add("%s.guide.blocks: at least one block is required", p)
			}
			for j, b := range g.Blocks {
				bp := fmt.Sprintf("%s.guide.blocks[%d]", p, j)
				chk(checkText(bp+".ver", b.Ver, true))
				chk(checkText(bp+".hint", b.Hint, false))
				if !fileLabelRe.MatchString(b.File) {
					add("%s.file: %q is not a path or a short label", bp, b.File)
				}
				if strings.TrimSpace(b.Code) == "" {
					add("%s.code: must not be empty", bp)
				} else if err := checkString(b.Code, true); err != nil {
					add("%s.code: %v", bp, err)
				}
			}
		}
	}
	return errors.Join(errs...)
}

// text returns the text of key in lang, falling back to the default language.
func (d *Data) text(lang, key string) string {
	if s := d.Texts[lang][key]; s != "" {
		return s
	}
	if s := d.Texts[Langs[0]][key]; s != "" {
		return s
	}
	return key
}

// pick returns t in lang, falling back to the default language.
func pick(t Text, lang string) string {
	if s := t[lang]; s != "" {
		return s
	}
	return t[Langs[0]]
}
