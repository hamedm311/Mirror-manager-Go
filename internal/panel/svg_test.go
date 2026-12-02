package panel

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestSparkline(t *testing.T) {
	tests := []struct {
		name   string
		ps     []point
		points int // polyline vertices; 0 = empty line
	}{
		{"empty", nil, 0},
		{"one point", []point{{T: 1, V: 50}}, 0},
		{"two points", []point{{T: 1, V: 0}, {T: 2, V: 100}}, 2},
		{"clamped", []point{{T: 1, V: -5}, {T: 2, V: 500}}, 2},
		{"downsampled", func() []point {
			var ps []point
			for i := range 1000 {
				ps = append(ps, point{T: int64(i), V: float64(i % 100)})
			}
			return ps
		}(), 120},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			must(t, sparkline(tc.ps, `a<b>"c`).Render(context.Background(), &buf))
			s := buf.String()
			if strings.Contains(s, "<b>") || !strings.Contains(s, "a&lt;b&gt;&#34;c") {
				t.Errorf("label not escaped: %s", s)
			}
			if strings.Contains(s, "style=") {
				t.Error("style attribute")
			}
			i := strings.Index(s, `<polyline class="spark-line" points="`)
			if tc.points == 0 {
				if i >= 0 || !strings.Contains(s, "spark-empty") {
					t.Errorf("want empty line: %s", s)
				}
				return
			}
			rest := s[i+len(`<polyline class="spark-line" points="`):]
			pts := strings.Fields(rest[:strings.IndexByte(rest, '"')])
			if len(pts) != tc.points {
				t.Errorf("%d points, want %d", len(pts), tc.points)
			}
			for _, p := range pts {
				if strings.Contains(p, "-") {
					t.Errorf("negative coordinate %q", p)
				}
			}
		})
	}
}

func TestHourlyChart(t *testing.T) {
	var buf bytes.Buffer
	bars := []hourBar{{Label: "<x>", Hits: 3, Misses: 1}, {Label: "y", Hits: 0, Misses: 0}, {Label: "z", Hits: 0, Misses: 4}}
	must(t, hourlyChart(bars, "t").Render(context.Background(), &buf))
	s := buf.String()
	if strings.Count(s, `class="bar-hit"`) != 3 || strings.Contains(s, "<x>") || !strings.Contains(s, "&lt;x&gt;") {
		t.Errorf("chart: %s", s)
	}
	buf.Reset()
	must(t, hourlyChart(nil, "t").Render(context.Background(), &buf))
	if strings.Contains(buf.String(), "rect") {
		t.Error("bars without data")
	}
}

func TestFormatting(t *testing.T) {
	for _, tc := range []struct {
		n    int64
		want string
	}{{-1, "—"}, {0, "0 B"}, {1023, "1023 B"}, {1024, "1.0 KiB"}, {1536, "1.5 KiB"}, {5 << 30, "5.0 GiB"}, {3 << 40, "3.0 TiB"}} {
		if got := bytesText(tc.n); got != tc.want {
			t.Errorf("bytesText(%d) = %q, want %q", tc.n, got, tc.want)
		}
	}
	if got := shellJoin([]string{"/usr/bin/rsync", "-rlpt", "--exclude=*.tmp", "a b", ""}); got != `/usr/bin/rsync -rlpt "--exclude=*.tmp" "a b" ""` {
		t.Errorf("shellJoin: %s", got)
	}
	if got := cleanUA("Mozilla\x00/5.0\n" + strings.Repeat("é", 400)); len(got) > 512 || strings.ContainsAny(got, "\x00\n") {
		t.Errorf("cleanUA: %q", got)
	}
}
