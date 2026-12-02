package config

import (
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestParseDuration(t *testing.T) {
	tests := []struct {
		in      string
		want    time.Duration
		wantErr bool
	}{
		{"30m", 30 * time.Minute, false},
		{"2160h", 90 * 24 * time.Hour, false},
		{"90d", 90 * 24 * time.Hour, false},
		{"2y", 2 * 365 * 24 * time.Hour, false},
		{"1h30m", 90 * time.Minute, false},
		{"0s", 0, false},
		{"0d", 0, false},
		{" 10s ", 10 * time.Second, false},
		{"", 0, true},
		{"600", 0, true},  // no unit
		{"-5m", 0, true},  // negative
		{"1.5d", 0, true}, // fractional days unsupported
		{"3w", 0, true},   // unknown unit
		{"1d2h", 0, true}, // mixed day form unsupported
		{"99999999999999999y", 0, true},
	}
	for _, tt := range tests {
		got, err := ParseDuration(tt.in)
		if (err != nil) != tt.wantErr {
			t.Errorf("ParseDuration(%q) err=%v wantErr=%v", tt.in, err, tt.wantErr)
			continue
		}
		if got != tt.want {
			t.Errorf("ParseDuration(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

func TestFormatDurationRoundTrip(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0:                       "0s",
		30 * time.Second:        "30s",
		10 * time.Minute:        "10m",
		90 * time.Minute:        "1h30m",
		8 * time.Hour:           "8h",
		90 * 24 * time.Hour:     "90d",
		730 * 24 * time.Hour:    "2y",
		1500 * time.Millisecond: "1.5s",
	} {
		if got := FormatDuration(d); got != want {
			t.Errorf("FormatDuration(%v) = %q, want %q", d, got, want)
		}
		back, err := ParseDuration(FormatDuration(d))
		if err != nil || back != d {
			t.Errorf("round trip %v -> %q -> %v (%v)", d, FormatDuration(d), back, err)
		}
	}
}

func TestParseSize(t *testing.T) {
	tests := []struct {
		in      string
		want    Size
		wantErr bool
	}{
		{"0", 0, false},
		{"123", 123, false},
		{"50G", 50 << 30, false},
		{"400M", 400 << 20, false},
		{"1K", 1024, false},
		{"2t", 2 << 40, false},
		{"1KiB", 1024, false},
		{"5GB", 5 << 30, false},
		{"5 G", 5 << 30, false},
		{"", 0, true},
		{"-1G", 0, true},
		{"1.5G", 0, true},
		{"10X", 0, true},
		{"1iB", 0, true},
		{"99999999999P", 0, true},
	}
	for _, tt := range tests {
		got, err := ParseSize(tt.in)
		if (err != nil) != tt.wantErr {
			t.Errorf("ParseSize(%q) err=%v wantErr=%v", tt.in, err, tt.wantErr)
			continue
		}
		if got != tt.want {
			t.Errorf("ParseSize(%q) = %d, want %d", tt.in, got, tt.want)
		}
	}
	for s, want := range map[Size]string{0: "0", 1024: "1K", 50 << 30: "50G", 1500: "1500", 3 << 40: "3T"} {
		if got := s.String(); got != want {
			t.Errorf("Size(%d).String() = %q, want %q", int64(s), got, want)
		}
	}
}

func TestYAMLUnits(t *testing.T) {
	var v struct {
		D Duration `yaml:"d"`
		S Size     `yaml:"s"`
		N Size     `yaml:"n"`
	}
	if err := yaml.Unmarshal([]byte("d: 90d\ns: 50G\nn: 1048576\n"), &v); err != nil {
		t.Fatal(err)
	}
	if v.D.Duration != 90*day || v.S != 50<<30 || v.N != 1<<20 {
		t.Fatalf("got %+v", v)
	}
	out, err := yaml.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(out); got != "d: 90d\ns: 50G\n\"n\": 1M\n" && got != "d: 90d\ns: 50G\nn: 1M\n" {
		t.Errorf("marshal = %q", got)
	}
	for _, bad := range []string{"d: 600\n", "d: [1]\n", "s: {a: 1}\n", "s: lots\n"} {
		if err := yaml.Unmarshal([]byte(bad), &v); err == nil {
			t.Errorf("Unmarshal(%q) succeeded, want error", bad)
		} else if !strings.Contains(err.Error(), "line 1") {
			t.Errorf("Unmarshal(%q) error %q lacks line number", bad, err)
		}
	}
}

func TestSplitAddr(t *testing.T) {
	for _, tt := range []struct{ in, network, addr string }{
		{"unix:/run/mirrord-fetcher/fetch.sock", "unix", "/run/mirrord-fetcher/fetch.sock"},
		{"127.0.0.1:8301", "tcp", "127.0.0.1:8301"},
		{"[::1]:08301", "tcp", "[::1]:8301"},
		{"unix:/run/../x.sock", "", ""},
		{"unix:/run/a b.sock", "", ""},
		{"unix:", "", ""},
		{"localhost:8301", "", ""},
		{"127.0.0.1:0", "", ""},
		{"unix:/" + strings.Repeat("a", 107), "", ""},
	} {
		n, a, err := SplitAddr(tt.in)
		if (err == nil) != (tt.network != "") || n != tt.network || a != tt.addr {
			t.Errorf("SplitAddr(%q) = %q %q %v, want %q %q", tt.in, n, a, err, tt.network, tt.addr)
		}
	}
}
