package volume

import (
	"os"
	"strings"
	"testing"
)

func TestParseMountInfoFixture(t *testing.T) {
	f, err := os.Open("testdata/mountinfo.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	ms, err := ParseMountInfo(f)
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 6 {
		t.Fatalf("got %d mounts", len(ms))
	}
	want := Mount{ID: 60, ParentID: 1, MajMin: "8:17", Root: "/", MountPoint: "/mnt2", Options: "rw,relatime",
		FSType: "ext4", Source: "/dev/sdb1", SuperOptions: "rw"}
	if ms[2] != want {
		t.Fatalf("mnt2 = %+v", ms[2])
	}
	if ms[3].MountPoint != "/mnt2/space dir" {
		t.Fatalf("escape not decoded: %q", ms[3].MountPoint)
	}
	if ms[4].Root != "/sub" || ms[4].FSType != "btrfs" {
		t.Fatalf("bind = %+v", ms[4])
	}
}

func TestParseMountInfoErrors(t *testing.T) {
	tests := []struct {
		name, in string
		ok       bool
	}{
		{"empty", "", true},
		{"blank lines", "\n\n", true},
		{"no optional fields", "5 1 8:1 / /a rw - ext4 /dev/x rw", true},
		{"no super options", "5 1 8:1 / /a rw - ext4 /dev/x", false}, // < 10 fields
		{"no separator", "5 1 8:1 / /a rw shared:1 ext4 /dev/x rw", false},
		{"bad id", "x 1 8:1 / /a rw - ext4 /dev/x rw", false},
		{"bad majmin", "5 1 81 / /a rw - ext4 /dev/x rw", false},
		{"too short", "5 1 8:1 /", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseMountInfo(strings.NewReader(tt.in))
			if (err == nil) != tt.ok {
				t.Fatalf("err = %v, want ok=%v", err, tt.ok)
			}
		})
	}
}

func TestUnescape(t *testing.T) {
	tests := map[string]string{
		`/plain`:         "/plain",
		`/a\040b`:        "/a b",
		`/t\011ab`:       "/t\tab",
		`/back\134slash`: `/back\slash`,
		`/nl\012`:        "/nl\n",
		`/trail\04`:      `/trail\04`,
		`/notoct\089`:    `/notoct\089`,
		`/big\777`:       `/big\777`,
		`\040\040`:       "  ",
	}
	for in, want := range tests {
		if got := unescape(in); got != want {
			t.Errorf("unescape(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMountOfAndAt(t *testing.T) {
	ms := []Mount{
		{MountPoint: "/"},
		{MountPoint: "/mnt2", Source: "a"},
		{MountPoint: "/mnt2/sub", Source: "b"},
		{MountPoint: "/mnt2", Source: "c"}, // stacked over the first /mnt2
	}
	tests := []struct {
		path, wantMP, wantSrc string
	}{
		{"/", "/", ""},
		{"/etc", "/", ""},
		{"/mnt2", "/mnt2", "c"},
		{"/mnt2/x", "/mnt2", "c"},
		{"/mnt2/sub/x", "/mnt2/sub", "b"},
		{"/mnt2sub", "/", ""},
		{"/mnt20/x", "/", ""},
	}
	for _, tt := range tests {
		m, ok := MountOf(ms, tt.path)
		if !ok || m.MountPoint != tt.wantMP || m.Source != tt.wantSrc {
			t.Errorf("MountOf(%s) = %+v %v, want %s/%s", tt.path, m, ok, tt.wantMP, tt.wantSrc)
		}
	}
	if m, ok := MountAt(ms, "/mnt2"); !ok || m.Source != "c" {
		t.Errorf("MountAt stacked = %+v", m)
	}
	if _, ok := MountAt(ms, "/mnt3"); ok {
		t.Error("MountAt found missing mount")
	}
	if _, ok := MountOf(nil, "/x"); ok {
		t.Error("MountOf on empty table")
	}
}

func TestParseRealMountInfo(t *testing.T) {
	ms, err := New().Mounts()
	if err != nil {
		t.Skipf("no /proc/self/mountinfo: %v", err)
	}
	if _, ok := MountOf(ms, "/"); !ok {
		t.Fatal("root mount not found in real mountinfo")
	}
}
