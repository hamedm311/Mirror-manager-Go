package site

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestConvertLegacySiteData converts the old etc/site-data.json into the
// site.yaml format and applies the content fixes of
// docs/adr/0002-site-content.md. It is a tool, not a test: it runs only with
//
//	MIRRORD_CONVERT_SITE_DATA=/path/to/old/etc/site-data.json \
//	MIRRORD_CONVERT_OUT=deploy/examples/site.yaml go test -run ConvertLegacy ./internal/site
func TestConvertLegacySiteData(t *testing.T) {
	in, out := os.Getenv("MIRRORD_CONVERT_SITE_DATA"), os.Getenv("MIRRORD_CONVERT_OUT")
	if in == "" || out == "" {
		t.Skip("set MIRRORD_CONVERT_SITE_DATA and MIRRORD_CONVERT_OUT to convert")
	}
	raw, err := os.ReadFile(in)
	if err != nil {
		t.Fatal(err)
	}
	d, err := convertLegacy(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	buf.WriteString(siteYAMLHeader)
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(d); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseData(buf.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

const siteYAMLHeader = `# /etc/mirrord/site.yaml — content of the public site (mirrord site build).
#
# Converted from the old etc/site-data.json (all 27 mirrors, fa + en texts,
# setup snippets per version, categories); content fixes are listed in
# docs/adr/0002-site-content.md. Mirror paths, health, sizes and sync times
# are NOT here: they come from mirrors.yaml and the database.
#
# In guide code blocks {base} is site_url (no trailing slash) and {rsync} is
# rsync_url (no trailing slash). A mirror entry is joined with mirrors.yaml by
# id (or web_name); entries without a configured mirror are listed as "not
# monitored" (served from the webroot, not synced by mirrord).
# setup.mode auto = handled by /setup.sh (manager + distro + tested arches).
`

type legacyText map[string]string

type legacyData struct {
	I18N map[string]map[string]any `json:"i18n"`
	Site struct {
		Name, Domain, MainSite, SupportEmail, SetupVersion string
	} `json:"site"`
	Mirrors []struct {
		ID         string                  `json:"id"`
		Name       string                  `json:"name"`
		Path       string                  `json:"path"`
		Setup      Setup                   `json:"setup"`
		Categories []string                `json:"categories"`
		Logo       string                  `json:"logo"`
		Brand      []string                `json:"brand"`
		Official   *struct{ Alias string } `json:"official"`
		Desc       legacyText              `json:"desc"`
	} `json:"mirrors"`
	Stats []struct {
		ID, LabelKey, Auto string
		Value              legacyText
	} `json:"stats"`
	Guide []struct {
		ID     string     `json:"id"`
		Label  string     `json:"label"`
		Kind   string     `json:"kind"`
		Intro  legacyText `json:"intro"`
		Blocks []struct {
			Ver, Hint  legacyText
			File, Code string
		} `json:"blocks"`
		Note legacyText `json:"note"`
	} `json:"guide"`
}

func flatten(prefix string, m map[string]any, out map[string]string) {
	for k, v := range m {
		switch x := v.(type) {
		case string:
			out[prefix+k] = x
		case map[string]any:
			flatten(prefix+k+".", x, out)
		}
	}
}

// newTexts are the keys the new pages need beyond the old dictionary.
var newTexts = map[string][2]string{ // key → {fa, en}
	"nav.status":               {"وضعیت", "Status"},
	"langSwitch":               {"English", "فارسی"},
	"langSwitchTip":            {"نمایش نسخه‌ی انگلیسی این صفحه", "Show this page in Persian"},
	"mirrors.health.lagging":   {"عقب‌تر از منبع", "Lagging"},
	"mirrors.health.stale":     {"محتوای قدیمی", "Stale"},
	"mirrors.health.broken":    {"خطا در دیسک", "Broken"},
	"mirrors.health.unmanaged": {"بدون پایش", "Not monitored"},
	"about.urls":               {"آدرس‌ها", "Addresses"},
	"about.https":              {"HTTPS", "HTTPS"},
	"about.rsync":              {"rsync", "rsync"},
	"about.health":             {"وضعیت سلامت", "Health"},
	"about.lastSync":           {"آخرین همگام‌سازی موفق", "Last successful sync"},
	"about.size":               {"حجم روی دیسک", "Size on disk"},
	"about.never":              {"هنوز ثبت نشده", "not yet"},
	"about.back":               {"بازگشت به فهرست میرورها", "Back to all mirrors"},
	"about.files":              {"مرور فایل‌ها", "Browse files"},
	"status.title":             {"وضعیت میرورها", "Mirror status"},
	"status.sub":               {"تازگی هر میرور با مقایسه‌ی فایل‌های فهرست (Release، repomd.xml و …) با منبع اصلی سنجیده می‌شود.", "Each mirror's freshness is judged by comparing its index files (Release, repomd.xml, …) with its upstream."},
	"status.mirror":            {"میرور", "Mirror"},
	"status.health":            {"سلامت", "Health"},
	"status.lastSync":          {"آخرین همگام‌سازی", "Last sync"},
	"status.checked":           {"آخرین بررسی", "Last check"},
	"status.size":              {"حجم", "Size"},
	"status.strip":             {"تازگی در ۳۰ روز اخیر", "Freshness, last 30 days"},
	"status.stripTip":          {"هر خانه یک روز است و بدترین وضعیتِ دیده‌شده در آن روز را نشان می‌دهد.", "One cell per day, showing the worst state seen that day."},
	"status.json":              {"داده‌ی ماشینی (JSON)", "machine-readable (JSON)"},
}

// droppedTexts referred to the old health states.
var droppedTexts = []string{"mirrors.health.healthy_nochange", "mirrors.health.syncing_lag",
	"mirrors.health.stale_broken", "mirrors.health.failed_mount"}

func convertLegacy(raw []byte) (*Data, error) {
	var old legacyData
	if err := json.Unmarshal(raw, &old); err != nil {
		return nil, err
	}
	d := &Data{Texts: map[string]map[string]string{}}
	for _, l := range Langs {
		m := map[string]string{}
		flatten("", old.I18N[l], m)
		for _, k := range droppedTexts {
			delete(m, k)
		}
		d.Texts[l] = m
	}
	for k, v := range newTexts {
		d.Texts["fa"][k], d.Texts["en"][k] = v[0], v[1]
	}
	d.Site = Info{
		Name:     Text{"fa": d.Texts["fa"]["brand"], "en": d.Texts["en"]["brand"]},
		MainSite: old.Site.MainSite, SupportEmail: old.Site.SupportEmail, SetupVersion: "2.0.0",
	}
	for _, c := range []string{"debian", "rhel", "independent", "security", "iso", "bsd", "app"} {
		d.Categories = append(d.Categories, Category{ID: c, Name: Text{"fa": d.Texts["fa"]["filters."+c], "en": d.Texts["en"]["filters."+c]}})
	}
	for _, s := range old.Stats {
		if s.Auto != "" {
			continue // computed: mirror count, total size, latest sync
		}
		d.Stats = append(d.Stats, Stat{ID: s.ID, Label: Text{"fa": d.Texts["fa"][s.LabelKey], "en": d.Texts["en"][s.LabelKey]}, Value: Text(s.Value)})
	}
	host := "https://" + old.Site.Domain
	expand := func(code string) string {
		code = strings.ReplaceAll(code, host, "{base}")
		return strings.ReplaceAll(code, "rsync://"+old.Site.Domain, "{rsync}")
	}
	guides := map[string]*Guide{}
	for _, g := range old.Guide {
		ng := &Guide{Label: g.Label, Kind: g.Kind, Intro: Text(g.Intro), Note: Text(g.Note)}
		for _, b := range g.Blocks {
			ng.Blocks = append(ng.Blocks, Block{Ver: Text(b.Ver), Hint: Text(b.Hint), File: b.File, Code: expand(b.Code)})
		}
		guides[g.ID] = ng
	}
	for _, m := range old.Mirrors {
		e := Entry{ID: m.ID, Name: m.Name, Categories: m.Categories, Brand: m.Brand, Desc: Text(m.Desc), Setup: m.Setup,
			Logo: strings.SplitN(m.Logo, "?", 2)[0], Guide: guides[m.ID]}
		if w := strings.Trim(m.Path, "/"); w != m.ID {
			e.WebName = w
		}
		if m.Official != nil {
			e.OfficialAlias = m.Official.Alias
		}
		d.Mirrors = append(d.Mirrors, e)
	}
	applyContentFixes(d)
	return d, nil
}

// applyContentFixes implements docs/adr/0002-site-content.md.
func applyContentFixes(d *Data) {
	for i := range d.Mirrors {
		e := &d.Mirrors[i]
		switch e.ID {
		case "ubuntu":
			// Fix 2: arm64/armhf packages are on ports.ubuntu.com (ubuntu-ports),
			// which this mirror does not carry: not offered.
			e.Setup.Arches = []string{"x86_64"}
			e.Guide.Note = Text{
				"fa": e.Guide.Note["fa"] + " توجه: این میرور فقط معماری‌های amd64 و i386 را دارد؛ بسته‌های arm64 اوبونتو در مخزن جداگانه‌ی ubuntu-ports (ports.ubuntu.com) منتشر می‌شوند که روی این میرور نیست، پس روی سرورهای ARM آدرس مخزن را تغییر ندهید.",
				"en": e.Guide.Note["en"] + " Note: this mirror carries amd64 and i386 only. Ubuntu's arm64 packages are published in the separate ubuntu-ports archive (ports.ubuntu.com), which is not mirrored here, so keep the default sources on ARM machines.",
			}
		case "linuxmint":
			e.Guide.Blocks = mintBlocks
			e.Guide.Intro = Text{
				"fa": "مخازن مینت دو بخش دارند: مخزن خود مینت و مخزن پایه که اوبونتو است (یا در LMDE، دبیان). فایل official-package-repositories.list هر دو را نگه می‌دارد؛ همه‌ی خطوط آن (مینت، و برای پایه: اصلی، updates، backports و security) را با هم جایگزین کنید — حذف خط security یعنی قطع به‌روزرسانی‌های امنیتی.",
				"en": "Mint repositories have two parts: Mint’s own repo and the base repo — Ubuntu (or Debian, on LMDE). The official-package-repositories.list file holds both; replace all of its lines together (Mint, plus the base release, updates, backports and security pockets) — dropping the security line silently stops security updates.",
			}
		case "raspbian":
			// Fix 4: the blocks are about Raspbian suites, not Raspberry Pi OS.
			e.Guide.Blocks[0].Ver = Text{"fa": "رسپین ۱۲ (Bookworm)", "en": "Raspbian 12 (Bookworm)"}
			e.Guide.Blocks[1].Ver = Text{"fa": "رسپین ۱۳ (Trixie)", "en": "Raspbian 13 (Trixie)"}
		}
	}
}

// mintBlocks (fix 1): the base repository keeps -updates, -security and
// -backports (the old snippets had only the release pocket, so security
// updates silently stopped), and the Mint codenames are corrected.
var mintBlocks = []Block{
	{
		Ver: Text{"fa": "مینت ۲۲.x (Wilma، Xia، Zara، …) — پایه‌ی اوبونتو ۲۴.۰۴", "en": "Mint 22.x (Wilma, Xia, Zara, …) — Ubuntu 24.04 base"},
		Hint: Text{
			"fa": "نام نسخه‌ی مینت را با `grep VERSION_CODENAME /etc/os-release` ببینید و به‌جای wilma بگذارید (۲۲ Wilma، ۲۲.۱ Xia، ۲۲.۲ Zara)؛ مخزن پایه برای همه‌ی ۲۲.x همان noble است. چهار خط اوبونتو (اصلی، updates، backports و security) را با هم نگه دارید تا به‌روزرسانی‌های امنیتی قطع نشود.",
			"en": "Read your Mint codename with `grep VERSION_CODENAME /etc/os-release` and use it instead of wilma (22 Wilma, 22.1 Xia, 22.2 Zara); the base stays noble for every 22.x. Keep all four Ubuntu lines (release, updates, backports, security) so security updates keep flowing.",
		},
		File: "/etc/apt/sources.list.d/official-package-repositories.list",
		Code: "deb {base}/linuxmint/ wilma main upstream import backport\n" +
			"deb {base}/ubuntu/ noble main restricted universe multiverse\n" +
			"deb {base}/ubuntu/ noble-updates main restricted universe multiverse\n" +
			"deb {base}/ubuntu/ noble-backports main restricted universe multiverse\n" +
			"deb {base}/ubuntu/ noble-security main restricted universe multiverse",
	},
	{
		Ver: Text{"fa": "مینت ۲۱.x (Vanessa، Vera، Victoria، Virginia) — پایه‌ی اوبونتو ۲۲.۰۴", "en": "Mint 21.x (Vanessa, Vera, Victoria, Virginia) — Ubuntu 22.04 base"},
		Hint: Text{
			"fa": "۲۱ Vanessa، ۲۱.۱ Vera، ۲۱.۲ Victoria و ۲۱.۳ Virginia همگی روی jammy هستند؛ نام نسخه‌ی خودتان را به‌جای virginia بگذارید. برای مینت ۲۰ پایه focal است.",
			"en": "21 Vanessa, 21.1 Vera, 21.2 Victoria and 21.3 Virginia all sit on jammy; put your own codename instead of virginia. Mint 20 uses focal as the base.",
		},
		File: "/etc/apt/sources.list.d/official-package-repositories.list",
		Code: "deb {base}/linuxmint/ virginia main upstream import backport\n" +
			"deb {base}/ubuntu/ jammy main restricted universe multiverse\n" +
			"deb {base}/ubuntu/ jammy-updates main restricted universe multiverse\n" +
			"deb {base}/ubuntu/ jammy-backports main restricted universe multiverse\n" +
			"deb {base}/ubuntu/ jammy-security main restricted universe multiverse",
	},
	{
		Ver: Text{"fa": "LMDE 6 (Faye) — بر پایه‌ی دبیان ۱۲", "en": "LMDE 6 (Faye) — Debian 12 base"},
		Hint: Text{
			"fa": "LMDE مستقیماً روی دبیان bookworm است؛ مخزن پایه را از /debian/ و به‌روزرسانی‌های امنیتی را از /debian-security/ بگیرید و خطوط updates و backports را حذف نکنید.",
			"en": "LMDE builds directly on Debian bookworm: take the base from /debian/ and security updates from /debian-security/, and keep the updates and backports lines.",
		},
		File: "/etc/apt/sources.list.d/official-package-repositories.list",
		Code: "deb {base}/linuxmint/ faye main upstream import backport\n" +
			"deb {base}/debian/ bookworm main contrib non-free non-free-firmware\n" +
			"deb {base}/debian/ bookworm-updates main contrib non-free non-free-firmware\n" +
			"deb {base}/debian/ bookworm-backports main contrib non-free non-free-firmware\n" +
			"deb {base}/debian-security/ bookworm-security main contrib non-free non-free-firmware",
	},
}
