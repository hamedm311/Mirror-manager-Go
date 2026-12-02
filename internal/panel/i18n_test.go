package panel

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

var verbRe = regexp.MustCompile(`%[-+# 0]*[0-9]*(?:\.[0-9]+)?[a-zA-Z%]`)

func TestCatalogsMatch(t *testing.T) {
	cats, err := loadCatalogs()
	must(t, err)
	fa, en := cats[langFA], cats[langEN]
	for k, v := range fa.msgs {
		ev, ok := en.msgs[k]
		if !ok {
			t.Errorf("%q missing in en.json", k)
			continue
		}
		if strings.TrimSpace(v) == "" || strings.TrimSpace(ev) == "" {
			t.Errorf("%q is empty", k)
		}
		if a, b := verbRe.FindAllString(v, -1), verbRe.FindAllString(ev, -1); !slices.Equal(a, b) {
			t.Errorf("%q: format verbs differ: fa %v, en %v", k, a, b)
		}
	}
	for k := range en.msgs {
		if !fa.Has(k) {
			t.Errorf("%q missing in fa.json", k)
		}
	}
}

// TestUsedKeysExist scans the sources for literal keys and the dynamic
// prefixes for every value they can take.
func TestUsedKeysExist(t *testing.T) {
	cats, err := loadCatalogs()
	must(t, err)
	litRe := regexp.MustCompile(`"((?:app|nav|lang|login|enroll|err|flash|dash|mirrors|mirror|filter|runs|run|queue|volumes|instant|notes|users|audit|config|confirm|pager|col|age|dur|agent)\.[a-z_0-9.]+)"`)
	files, _ := filepath.Glob("*.go")
	templs, _ := filepath.Glob("*.templ")
	var keys []string
	for _, f := range append(files, templs...) {
		if strings.HasSuffix(f, "_templ.go") || strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		must(t, err)
		for _, m := range litRe.FindAllStringSubmatch(string(b), -1) {
			if !strings.HasSuffix(m[1], ".") && !strings.HasSuffix(m[1], "_") {
				keys = append(keys, m[1])
			}
		}
	}
	dynamic := map[string][]string{
		"health.":       healthStates,
		"state.":        {"queued", "running", "success", "no_change", "warn", "failed", "interrupted", "cancelled", "shadow"},
		"trigger.":      {"schedule", "manual", "retry", "shadow"},
		"sev.":          {"info", "warn", "crit"},
		"level.":        {"info", "warn", "error"},
		"role.":         {"viewer", "operator", "admin"},
		"event.":        {"run_failed", "mirror_stale", "mirror_recovered", "volume_low", "volume_unmounted", "volume_recovered", "fetcher_down", "fetcher_recovered"},
		"filter.state_": {"enabled", "disabled", "paused", "active", "failing"},
		"err.code.": {"bad_request", "forbidden", "not_found", "method_not_allowed", "conflict", "already_active", "invalid",
			"invalid_credentials", "totp_required", "locked", "rate_limited", "too_large", "unsupported_media_type", "unavailable", "internal"},
	}
	for p, vs := range dynamic {
		for _, v := range vs {
			keys = append(keys, p+v)
		}
	}
	keys = append(keys, "yes")
	if len(keys) < 200 {
		t.Fatalf("found only %d keys; scanner broken?", len(keys))
	}
	for _, l := range languages {
		for _, k := range keys {
			if !cats[l].Has(k) {
				t.Errorf("%s.json lacks %q", l, k)
			}
		}
	}
}

func TestAgeText(t *testing.T) {
	cats, err := loadCatalogs()
	must(t, err)
	en := cats[langEN]
	for _, tc := range []struct {
		d    time.Duration
		want string
	}{
		{-time.Hour, "just now"},
		{30 * time.Second, "just now"},
		{5 * time.Minute, "5 min"},
		{3 * time.Hour, "3 h"},
		{47 * time.Hour, "47 h"},
		{72 * time.Hour, "3 d"},
	} {
		if got := en.ageText(tc.d); got != tc.want {
			t.Errorf("ageText(%v) = %q, want %q", tc.d, got, tc.want)
		}
	}
	if got := cats[langFA].ageText(5 * time.Minute); got != "5 دقیقه" {
		t.Errorf("fa: %q", got)
	}
}
