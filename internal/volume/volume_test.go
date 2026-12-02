package volume

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

const (
	uuidSdb1 = "1111aaaa-0000-4000-8000-000000000001"
	uuidVG   = "2222bbbb-0000-4000-8000-000000000002"
	uuidSdc1 = "3333cccc-0000-4000-8000-000000000003"
)

// fixture builds a fake system under a temp dir:
//
//	R/mnt2          mounted from R/dev/sdb1 (uuid1), contains debian/, nested/ (mounted from sdc1)
//	R/mnt3          mounted from R/dev/mapper/vg-data -> ../dm-3 (uuidVG)
//	R/mnt4          bare directory (not mounted)
//	R/mnt5          mounted from a device without by-uuid entry
//	R/elsewhere     directory on the root fs (symlink escape target)
type fixture struct {
	root string
	in   *Inspector
	free uint64
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := func(s string) string { return filepath.Join(root, s) }
	for _, d := range []string{"mnt2/debian/pool", "mnt2/nested/x", "mnt3/ubuntu", "mnt4/arch", "mnt5/m",
		"elsewhere/data", "dev/mapper", "dev/disk/by-uuid"} {
		if err := os.MkdirAll(p(d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"dev/sdb1", "dev/sdc1", "dev/dm-3", "dev/sde1"} {
		os.WriteFile(p(f), nil, 0o600)
	}
	links := map[string]string{
		"dev/mapper/vg-data":           "../dm-3",
		"dev/disk/by-uuid/" + uuidSdb1: "../../sdb1",
		"dev/disk/by-uuid/" + uuidVG:   "../../dm-3",
		"dev/disk/by-uuid/" + uuidSdc1: p("dev/sdc1"), // absolute target
		"dev/disk/by-uuid/dangling":    "../../nothing",
		"mnt2/escape":                  p("elsewhere/data"),
		"mnt2/inner-link":              "debian",
		"mnt2/dangling":                p("mnt2/nope"),
	}
	for l, target := range links {
		if err := os.Symlink(target, p(l)); err != nil {
			t.Fatal(err)
		}
	}
	mi := fmt.Sprintf(`1 0 253:0 / / rw,relatime shared:1 - xfs /dev/mapper/rl-root rw
60 1 8:17 / %[1]s/mnt2 rw,relatime shared:30 - ext4 %[1]s/dev/sdb1 rw
61 60 8:33 / %[1]s/mnt2/nested rw - ext4 %[1]s/dev/sdc1 rw
62 1 253:3 / %[1]s/mnt3 rw - xfs %[1]s/dev/mapper/vg-data rw
63 1 8:65 / %[1]s/mnt5 rw - ext4 %[1]s/dev/sde1 rw
`, root)
	if err := os.WriteFile(p("mountinfo"), []byte(mi), 0o644); err != nil {
		t.Fatal(err)
	}
	f := &fixture{root: root, free: 100 << 30}
	f.in = &Inspector{
		MountInfoPath: p("mountinfo"),
		ByUUIDDir:     p("dev/disk/by-uuid"),
		Statfs: func(path string) (Space, error) {
			if strings.HasSuffix(path, "mnt5") {
				return Space{}, errors.New("statfs boom")
			}
			return Space{Total: 1000 << 30, Free: f.free}, nil
		},
	}
	return f
}

func (f *fixture) p(s string) string { return filepath.Join(f.root, s) }

func TestPreflight(t *testing.T) {
	f := newFixture(t)
	vol2 := config.Volume{ID: "mnt2", Mount: f.p("mnt2"), UUID: uuidSdb1, MinFree: 50 << 30}
	tests := []struct {
		name string
		vol  config.Volume
		dest string
		free uint64
		want error // nil = pass
	}{
		{"existing dest", vol2, f.p("mnt2/debian"), 0, nil},
		{"trailing slash and dots", vol2, f.p("mnt2/debian/pool/../") + "/", 0, nil},
		{"first sync parent exists", vol2, f.p("mnt2/newmirror"), 0, nil},
		{"symlink inside volume", vol2, f.p("mnt2/inner-link"), 0, nil},
		{"uuid case-insensitive", config.Volume{ID: "mnt2", Mount: vol2.Mount, UUID: strings.ToUpper(uuidSdb1)}, f.p("mnt2/debian"), 0, nil},
		{"no uuid configured", config.Volume{ID: "mnt2", Mount: vol2.Mount}, f.p("mnt2/debian"), 0, nil},
		{"uuid via mapper symlink", config.Volume{ID: "mnt3", Mount: f.p("mnt3"), UUID: uuidVG}, f.p("mnt3/ubuntu"), 0, nil},
		{"free exactly min", vol2, f.p("mnt2/debian"), 50 << 30, nil},

		{"relative dest", vol2, "mnt2/debian", 0, ErrOutsideVolume},
		{"dest is mount", vol2, f.p("mnt2"), 0, ErrOutsideVolume},
		{"dest outside", vol2, f.p("elsewhere/data"), 0, ErrOutsideVolume},
		{"prefix without separator", vol2, f.p("mnt2x/debian"), 0, ErrOutsideVolume},
		{"dotdot escape", vol2, f.p("mnt2/../elsewhere"), 0, ErrOutsideVolume},
		{"symlink escape", vol2, f.p("mnt2/escape"), 0, ErrOutsideVolume},
		{"bare directory", config.Volume{ID: "mnt4", Mount: f.p("mnt4")}, f.p("mnt4/arch"), 0, ErrNotMounted},
		{"missing mount dir", config.Volume{ID: "mnt9", Mount: f.p("mnt9")}, f.p("mnt9/x"), 0, ErrNotMounted},
		{"uuid mismatch", config.Volume{ID: "mnt2", Mount: vol2.Mount, UUID: uuidVG}, f.p("mnt2/debian"), 0, ErrWrongFilesystem},
		{"uuid unknown", config.Volume{ID: "mnt5", Mount: f.p("mnt5"), UUID: uuidSdb1}, f.p("mnt5/m"), 0, ErrWrongFilesystem},
		{"nested mount", vol2, f.p("mnt2/nested/x"), 0, ErrWrongFilesystem},
		{"nested mount point itself", vol2, f.p("mnt2/nested"), 0, ErrWrongFilesystem},
		{"dest and parent missing", vol2, f.p("mnt2/a/b"), 0, ErrDestMissing},
		{"dangling symlink", vol2, f.p("mnt2/dangling"), 0, ErrDestMissing},
		{"low space", vol2, f.p("mnt2/debian"), 50<<30 - 1, ErrLowSpace},
		{"statfs error", config.Volume{ID: "mnt5", Mount: f.p("mnt5")}, f.p("mnt5/m"), 0, ErrNotMounted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f.free = 100 << 30
			if tt.free != 0 {
				f.free = tt.free
			}
			err := f.in.Preflight(tt.vol, tt.dest)
			if tt.want == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
			var e *Error
			if !errors.As(err, &e) || e.Volume != tt.vol.ID {
				t.Fatalf("not a *Error with volume id: %#v", err)
			}
		})
	}
}

func TestPreflightMountInfoUnreadable(t *testing.T) {
	f := newFixture(t)
	f.in.MountInfoPath = f.p("nope")
	err := f.in.Preflight(config.Volume{ID: "mnt2", Mount: f.p("mnt2")}, f.p("mnt2/debian"))
	if !errors.Is(err, ErrNotMounted) {
		t.Fatalf("err = %v", err)
	}
}

func TestUUIDOf(t *testing.T) {
	f := newFixture(t)
	ms, err := f.in.Mounts()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		f.p("mnt2"):        uuidSdb1,
		f.p("mnt2/nested"): uuidSdc1,
		f.p("mnt3"):        uuidVG,
		f.p("mnt5"):        "",
		"/":                "",
	}
	for mp, w := range want {
		m, ok := MountAt(ms, mp)
		if !ok {
			t.Fatalf("no mount %s", mp)
		}
		got, err := f.in.UUIDOf(m)
		if err != nil || got != w {
			t.Errorf("UUIDOf(%s) = %q %v, want %q", mp, got, err, w)
		}
	}
	f.in.ByUUIDDir = f.p("missing")
	if _, err := f.in.UUIDOf(Mount{Source: "/dev/x"}); err == nil {
		t.Error("missing by-uuid dir must error")
	}
}

func TestSample(t *testing.T) {
	f := newFixture(t)
	tests := []struct {
		name     string
		vol      config.Volume
		free     uint64
		mounted  bool
		ok       bool
		level    string
		kind     error
		wantUUID string
	}{
		{"healthy", config.Volume{ID: "mnt2", Mount: f.p("mnt2"), UUID: uuidSdb1, MinFree: 10 << 30}, 500 << 30, true, true, LevelOK, nil, uuidSdb1},
		{"warn pct", config.Volume{ID: "mnt2", Mount: f.p("mnt2")}, 100 << 30, true, true, LevelWarn, nil, uuidSdb1},
		{"crit pct", config.Volume{ID: "mnt2", Mount: f.p("mnt2")}, 50 << 30, true, true, LevelCrit, nil, uuidSdb1},
		{"custom pct", config.Volume{ID: "mnt2", Mount: f.p("mnt2"), WarnPct: 95, CritPct: 99}, 100 << 30, true, true, LevelOK, nil, uuidSdb1},
		{"low space", config.Volume{ID: "mnt2", Mount: f.p("mnt2"), MinFree: 200 << 30}, 100 << 30, true, false, LevelCrit, ErrLowSpace, uuidSdb1},
		{"wrong uuid", config.Volume{ID: "mnt2", Mount: f.p("mnt2"), UUID: uuidVG}, 500 << 30, true, false, LevelCrit, ErrWrongFilesystem, uuidSdb1},
		{"unmounted", config.Volume{ID: "mnt4", Mount: f.p("mnt4")}, 500 << 30, false, false, LevelCrit, ErrNotMounted, ""},
		{"statfs error", config.Volume{ID: "mnt5", Mount: f.p("mnt5")}, 500 << 30, true, false, LevelCrit, ErrNotMounted, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f.free = tt.free
			s := f.in.Sample(tt.vol)
			if s.Mounted != tt.mounted || s.OK != tt.ok || s.Level != tt.level || s.UUID != tt.wantUUID {
				t.Fatalf("sample = %+v", s)
			}
			if tt.kind == nil {
				if s.Err != nil || s.Detail != "" {
					t.Fatalf("unexpected err: %v %q", s.Err, s.Detail)
				}
				if s.Total != 1000<<30 || s.Free != tt.free {
					t.Fatalf("sizes = %d/%d", s.Total, s.Free)
				}
				return
			}
			if !errors.Is(s.Err, tt.kind) || s.Detail == "" {
				t.Fatalf("err = %v detail %q, want %v", s.Err, s.Detail, tt.kind)
			}
			if !tt.mounted && (s.Total != 0 || s.Free != 0) {
				t.Fatalf("sizes reported for unmounted volume: %+v", s)
			}
		})
	}
}

func TestStatfsReal(t *testing.T) {
	sp, err := statfs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if sp.Total == 0 || sp.Free > sp.Total {
		t.Fatalf("statfs = %+v", sp)
	}
}

func TestErrorMessage(t *testing.T) {
	e := &Error{Kind: ErrLowSpace, Volume: "mnt2", Path: "/mnt2", Detail: "1 bytes free"}
	if got := e.Error(); got != "volume mnt2: not enough free space: /mnt2 (1 bytes free)" {
		t.Fatalf("Error() = %q", got)
	}
}

func TestMissingMountOptions(t *testing.T) {
	for _, tt := range []struct {
		opts string
		want []string
	}{
		{"rw,nosuid,nodev,relatime", nil},
		{"rw,relatime", []string{"nosuid", "nodev"}},
		{"rw,nodev,relatime", []string{"nosuid"}},
		{"rw,nosuid", []string{"nodev"}},
		{"rw,nosuidx,nodevx", []string{"nosuid", "nodev"}},
	} {
		if got := MissingMountOptions(Mount{Options: tt.opts}); !slices.Equal(got, tt.want) {
			t.Errorf("%q: %q, want %q", tt.opts, got, tt.want)
		}
	}
}
