package panel

import (
	"fmt"
	"html"
	"net/http"
	"strconv"
	"strings"

	"github.com/a-h/templ"
)

// Charts are generated server-side as inline SVG: geometry is numbers we
// compute, every text is HTML-escaped, colours come from CSS classes (no
// style attributes, so the CSP needs no 'unsafe-inline').

// point is one sample of a time series.
type point struct {
	T int64   // unix seconds
	V float64 // value
}

// downsample keeps at most max points, averaging buckets.
func downsample(ps []point, max int) []point {
	if len(ps) <= max || max <= 0 {
		return ps
	}
	out := make([]point, 0, max)
	step := float64(len(ps)) / float64(max)
	for i := range max {
		lo, hi := int(float64(i)*step), int(float64(i+1)*step)
		if hi <= lo {
			hi = lo + 1
		}
		var sum float64
		for _, p := range ps[lo:hi] {
			sum += p.V
		}
		out = append(out, point{T: ps[hi-1].T, V: sum / float64(hi-lo)})
	}
	return out
}

func ff(f float64) string { return strconv.FormatFloat(f, 'f', 1, 64) }

// sparkline draws ps (values 0..100) as a polyline with an area fill.
// label is the accessible name.
func sparkline(ps []point, label string) templ.Component {
	const w, h, pad = 240.0, 48.0, 2.0
	var b strings.Builder
	fmt.Fprintf(&b, `<svg class="spark" viewBox="0 0 %d %d" role="img" aria-label="%s"><title>%s</title>`,
		int(w), int(h), html.EscapeString(label), html.EscapeString(label))
	ps = downsample(ps, 120)
	if len(ps) >= 2 {
		t0, t1 := ps[0].T, ps[len(ps)-1].T
		span := float64(t1 - t0)
		if span <= 0 {
			span = 1
		}
		var pts []string
		for _, p := range ps {
			v := min(max(p.V, 0), 100)
			x := pad + (w-2*pad)*float64(p.T-t0)/span
			y := h - pad - (h-2*pad)*v/100
			pts = append(pts, ff(x)+","+ff(y))
		}
		line := strings.Join(pts, " ")
		fmt.Fprintf(&b, `<polygon class="spark-area" points="%s %s,%s %s,%s"/>`, line, ff(w-pad), ff(h-pad), ff(pad), ff(h-pad))
		fmt.Fprintf(&b, `<polyline class="spark-line" points="%s"/>`, line)
	} else {
		fmt.Fprintf(&b, `<line class="spark-empty" x1="0" y1="%s" x2="%d" y2="%s"/>`, ff(h-pad), int(w), ff(h-pad))
	}
	b.WriteString(`</svg>`)
	return templ.Raw(b.String())
}

// hourBar is one hour of instant-mirror traffic.
type hourBar struct {
	Label  string // tooltip, already localised
	Hits   int64
	Misses int64
}

// hourlyChart draws stacked hit/miss bars, one per hour.
func hourlyChart(bars []hourBar, label string) templ.Component {
	const w, h, pad = 720.0, 160.0, 4.0
	var b strings.Builder
	fmt.Fprintf(&b, `<svg class="hourly" viewBox="0 0 %d %d" role="img" aria-label="%s"><title>%s</title>`,
		int(w), int(h), html.EscapeString(label), html.EscapeString(label))
	var peak int64
	for _, x := range bars {
		peak = max(peak, x.Hits+x.Misses)
	}
	fmt.Fprintf(&b, `<line class="axis" x1="0" y1="%s" x2="%d" y2="%s"/>`, ff(h-pad), int(w), ff(h-pad))
	if peak > 0 && len(bars) > 0 {
		slot := (w - 2*pad) / float64(len(bars))
		bw := max(slot*0.75, 1)
		for i, x := range bars {
			bx := pad + float64(i)*slot + (slot-bw)/2
			hh := (h - 2*pad) * float64(x.Hits) / float64(peak)
			mh := (h - 2*pad) * float64(x.Misses) / float64(peak)
			fmt.Fprintf(&b, `<g><title>%s</title>`, html.EscapeString(x.Label))
			fmt.Fprintf(&b, `<rect class="bar-hit" x="%s" y="%s" width="%s" height="%s"/>`, ff(bx), ff(h-pad-hh), ff(bw), ff(hh))
			fmt.Fprintf(&b, `<rect class="bar-miss" x="%s" y="%s" width="%s" height="%s"/>`, ff(bx), ff(h-pad-hh-mh), ff(bw), ff(mh))
			fmt.Fprintf(&b, `<rect class="bar-hover" x="%s" y="%s" width="%s" height="%s"/></g>`, ff(pad+float64(i)*slot), ff(pad), ff(slot), ff(h-2*pad))
		}
	}
	b.WriteString(`</svg>`)
	return templ.Raw(b.String())
}

// staticHandler serves web/static (no directory listings).
func (s *Server) staticHandler() http.Handler {
	fsrv := http.StripPrefix("/static/", http.FileServerFS(s.static))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=3600")
		fsrv.ServeHTTP(w, r)
	})
}
