package site

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

const exampleData = "../../deploy/examples/site.yaml"

func loadExample(t *testing.T) *Data {
	t.Helper()
	d, err := LoadData(exampleData)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func i64(v int64) *int64 { return &v }

// testInput: the example site.yaml plus three configured mirrors (ubuntu,
// linuxmint published; debian not published over HTTPS).
func testInput(t *testing.T, root string) Input {
	t.Helper()
	cfg := &config.Config{Global: config.Global{
		Webroot: filepath.Join(root, "www"), RunDir: filepath.Join(root, "run"), SiteURL: "https://mirror.example.com",
		RsyncURL: "rsync://mirror.example.com/", Timezone: "Asia/Tehran",
	}}
	mk := func(id, web string, https, rsync bool) config.Mirror {
		return config.Mirror{ID: id, Name: strings.ToUpper(id[:1]) + id[1:], Category: "debian", Path: filepath.Join(root, "vol", id),
			Enabled: true, WebName: web, Publish: config.Publish{HTTPS: https, RsyncModule: rsync}}
	}
	cfg.Mirrors = []config.Mirror{mk("ubuntu", "ubuntu", true, true), mk("linuxmint", "linuxmint", true, false),
		mk("debian", "debian", false, true), mk("extra", "extra-web", true, true)}
	for _, d := range []string{"www", "vol/ubuntu", "vol/linuxmint", "vol/debian", "vol/extra"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	days := make([]string, StripDays)
	days[StripDays-1], days[StripDays-2] = store.HealthHealthy, store.HealthStale
	return Input{Config: cfg, Data: loadExample(t), Now: now, Live: map[string]Live{
		"ubuntu": {Health: store.HealthHealthy, LastSuccess: now.Add(-time.Hour).Unix(), LastCheck: now.Unix(),
			SizeBytes: i64(3 << 40), SizeFiles: i64(1234), Days: days},
		"linuxmint": {Health: store.HealthLagging, Paused: true},
	}}
}

func build(t *testing.T, in Input) Result {
	t.Helper()
	res, err := Build(context.Background(), in, Options{Signer: func(context.Context, string, string, string) error {
		return errors.New("unused")
	}})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestExampleData(t *testing.T) {
	d := loadExample(t)
	if len(d.Mirrors) != 27 {
		t.Fatalf("mirrors = %d, want 27", len(d.Mirrors))
	}
	byID := map[string]Entry{}
	for _, e := range d.Mirrors {
		byID[e.ID] = e
	}
	if a := byID["ubuntu"].Setup.Arches; !slices.Equal(a, []string{"x86_64"}) {
		t.Errorf("ubuntu arches = %v: arm64 must not be offered (no ubuntu-ports)", a)
	}
	for _, b := range byID["linuxmint"].Guide.Blocks {
		base := "noble"
		switch {
		case strings.Contains(b.Code, "jammy"):
			base = "jammy"
		case strings.Contains(b.Code, "bookworm"):
			base = "bookworm"
		}
		for _, pocket := range []string{"-updates", "-security", "-backports"} {
			if !strings.Contains(b.Code, base+pocket) {
				t.Errorf("mint block %q lacks %s%s", b.Ver["en"], base, pocket)
			}
		}
	}
	for _, e := range d.Mirrors {
		if e.Guide == nil {
			t.Errorf("%s has no guide", e.ID)
			continue
		}
		for _, b := range e.Guide.Blocks {
			if strings.Contains(b.Code, "mirror.hostbaran.com") {
				t.Errorf("%s: host name not replaced by {base}: %q", e.ID, b.Code)
			}
		}
	}
}

func TestDataValidation(t *testing.T) {
	good, err := os.ReadFile(exampleData)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct{ name, from, to, want string }{
		{"unknown key", "setup_version:", "bogus: 1\n  setup_version:", "bogus"},
		{"bad brand", "'#fdba74'", "'red; x'", "#rrggbb"},
		{"bad distro", "distro: ubuntu", "distro: gentoo", "not supported"},
		{"bad arch", "- x86_64", "- sparc", "must be one of"},
		{"bad category", "- debian\n", "- nope\n", "unknown category"},
		{"bad logo", "assets/logos/ubuntu.svg", "../../etc/passwd", "logo"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseData([]byte(strings.Replace(string(good), c.from, c.to, 1)))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}

func TestBuildPages(t *testing.T) {
	root := t.TempDir()
	in := testInput(t, root)
	res := build(t, in)
	www := in.Config.Global.Webroot
	golden := []struct{ file, want string }{
		{"index.html", `<html lang="fa" dir="rtl">`},
		{"index.html", `<a href="/en/" hreflang="en" lang="en"`},
		{"index.html", `<li class="card" data-name="ubuntu ubuntu ubuntu `},
		{"index.html", `<span class="badge h-healthy" title="سالم">سالم</span>`},
		{"index.html", `<span class="badge h-paused"`},
		{"index.html", `<a class="btn" href="https://mirror.example.com/ubuntu/">`},
		{"index.html", `data-copy="rsync://mirror.example.com/ubuntu/"`},
		{"index.html", `<span class="badge h-unmanaged"`},
		{"index.html", `href="https://mirror.example.com/extra-web/"`},
		{"index.html", `style="--b1:#fdba74;--b2:#ea580c"`},
		{"index.html", `<b>۳.۰ TiB</b>`},
		{"en/index.html", `<html lang="en" dir="ltr">`},
		{"en/index.html", `<span class="badge h-healthy" title="Healthy">Healthy</span>`},
		{"en/about/ubuntu/index.html", `<code>https://mirror.example.com/ubuntu/</code>`},
		{"en/about/ubuntu/index.html", "noble noble-updates noble-backports noble-security"},
		{"en/about/ubuntu/index.html", "sha256sum -c setup.sh.sha256\nsudo sh setup.sh</code>"},
		{"en/about/ubuntu/index.html", `<li class="h-stale" title="2026-12-01: Stale">`},
		{"en/about/ubuntu/index.html", `<code>lsb_release -a</code>`},
		{"en/about/linuxmint/index.html", "noble-security main restricted universe multiverse"},
		{"en/about/linuxmint/index.html", "bookworm-security main contrib"},
		{"en/about/epel/index.html", "sudo sh setup.sh --repo epel"},
		{"en/status/index.html", `<th scope="row"><a href="/en/about/ubuntu/">Ubuntu</a></th>`},
		{"status/index.html", `dir="rtl"`},
		{"robots.txt", "Disallow: /ubuntu/\n"},
		{"sitemap.xml", "<loc>https://mirror.example.com/en/about/ubuntu/</loc>"},
		{"setup.sh", "BASE='https://mirror.example.com'"},
		{"assets/site.css", "prefers-color-scheme: dark"},
		{"assets/logos/ubuntu.svg", "<svg"},
	}
	for _, g := range golden {
		if s := read(t, filepath.Join(www, g.file)); !strings.Contains(s, g.want) {
			t.Errorf("%s does not contain %q", g.file, g.want)
		}
	}
	// Not published over HTTPS: no card, no page, no symlink.
	if strings.Contains(read(t, filepath.Join(www, "en/index.html")), `id="m-debian"`) {
		t.Error("debian (publish.https false) is listed")
	}
	if _, err := os.Lstat(filepath.Join(www, "debian")); !errors.Is(err, os.ErrNotExist) {
		t.Error("symlink created for an unpublished mirror")
	}
	// Symlinks: created for the published, managed mirrors only.
	slices.Sort(res.Symlinks)
	if want := []string{"extra-web", "linuxmint", "ubuntu"}; !slices.Equal(res.Symlinks, want) {
		t.Errorf("symlinks = %v, want %v", res.Symlinks, want)
	}
	if tgt, _ := os.Readlink(filepath.Join(www, "ubuntu")); tgt != filepath.Join(root, "vol/ubuntu") {
		t.Errorf("ubuntu → %q", tgt)
	}
	sum := read(t, filepath.Join(www, "setup.sh.sha256"))
	if !strings.HasSuffix(sum, "  setup.sh\n") || len(sum) != 64+len("  setup.sh\n") {
		t.Errorf("sha256 file = %q", sum)
	}
	// Nothing was written into the mirror directories.
	for _, id := range []string{"ubuntu", "linuxmint", "extra"} {
		if ents, _ := os.ReadDir(filepath.Join(root, "vol", id)); len(ents) != 0 {
			t.Errorf("wrote into mirror dir %s: %v", id, ents)
		}
	}
	// A second build with the same input rewrites nothing.
	res2 := build(t, in)
	if len(res2.Written) != 0 || len(res2.Symlinks) != 0 {
		t.Errorf("second build wrote %v, symlinks %v", res2.Written, res2.Symlinks)
	}
}

func TestMirrorsJSONCompatible(t *testing.T) {
	root := t.TempDir()
	in := testInput(t, root)
	build(t, in)
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(read(t, filepath.Join(in.Config.Global.Webroot, "mirrors.json"))), &raw); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if want := []string{"generated", "https_base", "live", "rsync_base"}; !slices.Equal(keys, want) {
		t.Fatalf("top-level keys %v, want %v (old publicsite.render_json)", keys, want)
	}
	var gen int64
	if err := json.Unmarshal(raw["generated"], &gen); err != nil || gen != in.Now.Unix() {
		t.Errorf("generated = %s", raw["generated"])
	}
	var bases [2]string
	_ = json.Unmarshal(raw["https_base"], &bases[0])
	_ = json.Unmarshal(raw["rsync_base"], &bases[1])
	if bases != [2]string{"https://mirror.example.com/", "rsync://mirror.example.com/"} {
		t.Errorf("bases = %v", bases)
	}
	var live map[string]map[string]json.RawMessage
	if err := json.Unmarshal(raw["live"], &live); err != nil {
		t.Fatal(err)
	}
	if len(live) != 3 { // ubuntu, linuxmint, extra-web (unmanaged entries are not "live")
		t.Fatalf("live has %d entries: %v", len(live), live)
	}
	u := live["ubuntu"]
	fields := make([]string, 0, len(u))
	for k := range u {
		fields = append(fields, k)
	}
	slices.Sort(fields)
	if want := []string{"health", "last_success", "name", "size_bytes", "size_files", "status"}; !slices.Equal(fields, want) {
		t.Fatalf("live fields %v, want %v", fields, want)
	}
	if string(u["size_bytes"]) != "3298534883328" || string(u["health"]) != `"healthy"` || string(u["status"]) != `"active"` {
		t.Errorf("ubuntu = %v", u)
	}
	if string(live["linuxmint"]["last_success"]) != "null" || string(live["linuxmint"]["status"]) != `"paused"` {
		t.Errorf("linuxmint = %v", live["linuxmint"])
	}
	if _, ok := live["extra-web"]; !ok {
		t.Error("live is not keyed by web name")
	}
	var st StatusJSON
	if err := json.Unmarshal([]byte(read(t, filepath.Join(in.Config.Global.Webroot, "status.json"))), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Mirrors) != 27 || st.Mirrors[0].ID != "ubuntu" || len(st.Mirrors[0].Days) != StripDays {
		t.Errorf("status.json: %d mirrors, first %+v", len(st.Mirrors), st.Mirrors[0])
	}
}

func TestBuildSymlinkSafety(t *testing.T) {
	t.Run("existing entries are never replaced", func(t *testing.T) {
		root := t.TempDir()
		in := testInput(t, root)
		www := in.Config.Global.Webroot
		must(t, os.Mkdir(filepath.Join(www, "ubuntu"), 0o755))                  // a real directory
		must(t, os.Symlink("/somewhere/else", filepath.Join(www, "linuxmint"))) // a foreign symlink
		res := build(t, in)
		if fi, _ := os.Lstat(filepath.Join(www, "ubuntu")); !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			t.Error("directory replaced")
		}
		if tgt, _ := os.Readlink(filepath.Join(www, "linuxmint")); tgt != "/somewhere/else" {
			t.Errorf("foreign symlink replaced: %q", tgt)
		}
		if len(res.Warnings) == 0 {
			t.Error("no warning about the foreign symlink")
		}
	})
	t.Run("output directory that is a symlink", func(t *testing.T) {
		root := t.TempDir()
		in := testInput(t, root)
		outside := filepath.Join(root, "vol", "ubuntu")
		must(t, os.Symlink(outside, filepath.Join(in.Config.Global.Webroot, "about")))
		_, err := Build(context.Background(), in, Options{})
		if err == nil || !strings.Contains(err.Error(), "not a real directory") {
			t.Fatalf("err = %v", err)
		}
		if ents, _ := os.ReadDir(outside); len(ents) != 0 {
			t.Fatalf("wrote through the symlink: %v", ents)
		}
	})
	t.Run("output file that is a symlink", func(t *testing.T) {
		root := t.TempDir()
		in := testInput(t, root)
		victim := filepath.Join(root, "victim")
		must(t, os.WriteFile(victim, []byte("keep"), 0o644))
		must(t, os.Symlink(victim, filepath.Join(in.Config.Global.Webroot, "robots.txt")))
		if _, err := Build(context.Background(), in, Options{}); err == nil {
			t.Fatal("no error")
		}
		if read(t, victim) != "keep" {
			t.Fatal("symlink target overwritten")
		}
	})
	for _, name := range append([]string{"assets"}, Langs[1:]...) { // "en": the English pages' directory
		t.Run("reserved web name "+name, func(t *testing.T) {
			root := t.TempDir()
			in := testInput(t, root)
			in.Config.Mirrors[3].WebName = name
			_, err := Build(context.Background(), in, Options{})
			if err == nil || !strings.Contains(err.Error(), "reserved") {
				t.Fatalf("err = %v", err)
			}
			if _, err := os.Lstat(filepath.Join(in.Config.Global.Webroot, name)); err == nil {
				t.Fatal("webroot entry created for a reserved name")
			}
		})
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestWriteFileAtomic(t *testing.T) {
	dir := t.TempDir()
	changed, err := WriteFile(dir, "a/b/c.txt", []byte("one"), 0o644)
	if err != nil || !changed {
		t.Fatalf("first write: %v %v", changed, err)
	}
	p := filepath.Join(dir, "a/b/c.txt")
	fi1, _ := os.Stat(p)
	changed, err = WriteFile(dir, "a/b/c.txt", []byte("one"), 0o644)
	if err != nil || changed {
		t.Fatalf("same content: changed=%v err=%v", changed, err)
	}
	fi2, _ := os.Stat(p)
	if fi1.Sys().(*syscall.Stat_t).Ino != fi2.Sys().(*syscall.Stat_t).Ino {
		t.Error("unchanged file was rewritten")
	}
	changed, err = WriteFile(dir, "a/b/c.txt", []byte("two"), 0o644)
	if err != nil || !changed || read(t, p) != "two" {
		t.Fatalf("rewrite: %v %v", changed, err)
	}
	fi3, _ := os.Stat(p)
	if fi3.Sys().(*syscall.Stat_t).Ino == fi1.Sys().(*syscall.Stat_t).Ino {
		t.Error("content replaced in place, not by rename")
	}
	if fi3.Mode().Perm() != 0o644 {
		t.Errorf("mode %v", fi3.Mode())
	}
	ents, _ := os.ReadDir(filepath.Join(dir, "a/b"))
	if len(ents) != 1 {
		t.Errorf("temp files left: %v", ents)
	}
	for _, bad := range []string{"../x", "/etc/x", "."} {
		if _, err := WriteFile(dir, bad, nil, 0o644); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestSigning(t *testing.T) {
	root := t.TempDir()
	in := testInput(t, root)
	in.Config.Global.Site.SignKey = filepath.Join(root, "key")
	calls := 0
	signer := func(_ context.Context, key, file, sig string) error {
		calls++
		if key != in.Config.Global.Site.SignKey || filepath.Base(file) != "setup.sh" {
			t.Errorf("signer(%q, %q)", key, file)
		}
		return os.WriteFile(sig, []byte("sig of "+read(t, file)[:9]), 0o600)
	}
	for range 2 {
		if _, err := Build(context.Background(), in, Options{Signer: signer}); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Errorf("signed %d times, want once (setup.sh unchanged)", calls)
	}
	if s := read(t, filepath.Join(in.Config.Global.Webroot, "setup.sh.minisig")); s != "sig of #!/bin/sh" {
		t.Errorf("sig = %q", s)
	}
	// A failing signer is a warning, not a failed build.
	must(t, os.Remove(filepath.Join(in.Config.Global.Webroot, "setup.sh.minisig")))
	res, err := Build(context.Background(), in, Options{Signer: func(context.Context, string, string, string) error { return errors.New("boom") }})
	if err != nil || len(res.Warnings) == 0 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestDayStrip(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Tehran")
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, loc)
	at := func(daysAgo, hour int) int64 {
		return time.Date(2026, 12, 2-daysAgo, hour, 0, 0, 0, loc).Unix()
	}
	checks := []store.HealthCheck{
		{TS: at(0, 1), State: store.HealthHealthy},
		{TS: at(0, 2), State: store.HealthUnknown},
		{TS: at(1, 5), State: store.HealthHealthy},
		{TS: at(1, 6), State: store.HealthStale},
		{TS: at(29, 1), State: store.HealthLagging},
		{TS: at(30, 23), State: store.HealthBroken}, // outside the window
		{TS: now.Add(time.Hour).Unix(), State: store.HealthBroken},
	}
	d := DayStrip(checks, now, loc)
	if len(d) != StripDays || d[29] != store.HealthHealthy || d[28] != store.HealthStale || d[0] != store.HealthLagging || d[27] != "" {
		t.Fatalf("strip = %v", d)
	}
}

func TestLiveFromStore(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "m.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	cfg := &config.Config{Global: config.Global{Timezone: "UTC"}, Mirrors: []config.Mirror{{ID: "a"}, {ID: "b"}}}
	must(t, st.EnsureMirrorState(ctx, "a"))
	now := time.Now()
	must(t, st.UpdateHealth(ctx, "a", store.HealthStale, "x", now.Unix()))
	if _, err := st.InsertHealthCheck(ctx, store.HealthCheck{MirrorID: "a", TS: now.Unix(), State: store.HealthStale}); err != nil {
		t.Fatal(err)
	}
	live, err := LiveFromStore(ctx, st, cfg, now)
	if err != nil {
		t.Fatal(err)
	}
	if live["a"].Health != store.HealthStale || live["a"].Days[StripDays-1] != store.HealthStale || live["b"].Health != "" {
		t.Fatalf("live = %+v", live)
	}
}

func TestInlineCode(t *testing.T) {
	cases := map[string]string{
		"run `apt update` now": "run <code>apt update</code> now",
		"<b>`x<y`":             "&lt;b&gt;<code>x&lt;y</code>",
		"odd ` tick":           "odd ` tick",
	}
	for in, want := range cases {
		if got := string(inlineCode(in)); got != want {
			t.Errorf("inlineCode(%q) = %q, want %q", in, got, want)
		}
	}
}
