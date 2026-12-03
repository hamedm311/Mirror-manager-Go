package legacy

import (
	"slices"
	"testing"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

// Cases taken from the first import on the production host (2026-12-03).

func TestOwnTraceOnlyForOwnFQDN(t *testing.T) {
	for rel, own := range map[string]bool{
		"project/trace/mirror.hostbaran.com": true,
		"project/trace/master":               false, // upstream's trace: never overwrite
		"dists/wilma/Release":                false,
		"ls-lR.gz":                           false,
		"TIME":                               false,
		"products.inf3":                      false,
		"aspnetcore-addon.inf3":              false,
		"lastupdate":                         false,
		"TIMESTAMP":                          false,
		"metadata/Manifest":                  false,
		"trace/Manifest":                     false,
	} {
		got := OwnTrace(rel)
		if (got != nil) != own {
			t.Errorf("OwnTrace(%q) = %+v, want own=%v", rel, got, own)
		}
		if got != nil && (got.File != rel || got.Hostname != "mirror.hostbaran.com") {
			t.Errorf("OwnTrace(%q) = %+v", rel, got)
		}
	}
}

func TestMatchFlagsProductionSets(t *testing.T) {
	tests := []struct {
		flags   []string
		profile string
		del     string
	}{
		{[]string{"-rlptvSH", "--partial", "--delete-after"}, "legacy-partial", config.DeleteAfter},
		{[]string{"-rlptvSH", "--partial", "--delete-after", "--delay-updates"}, "legacy-partial-delay", config.DeleteAfter},
		{[]string{"-rlptvSH", "--partial", "--delete-delay", "--delay-updates", "--timeout=600"}, "legacy-partial-delay", config.DeleteDelay},
		{[]string{"-rlptvSH", "--partial", "--delete-after", "--delay-updates", "--timeout=600"}, "legacy-partial-delay", config.DeleteAfter},
	}
	for _, tc := range tests {
		mt := MatchFlags(tc.flags)
		if mt.Profile != tc.profile || mt.Delete != tc.del {
			t.Errorf("%q -> profile %q delete %q, want %q %q (rest %q)", tc.flags, mt.Profile, mt.Delete, tc.profile, tc.del, mt.Rest)
			continue
		}
		// The argv keeps the old flag order: flags, delete, --delay-updates.
		m := config.Mirror{ID: "x", Path: "/mnt3/x", Profile: mt.Profile, Delete: mt.Delete, Upstreams: []string{"rsync://h.example.org/x"}}
		argv, err := m.Argv(config.Global{}, "rsync://h.example.org/x")
		if err != nil {
			t.Fatal(err)
		}
		var core []string
		for _, a := range argv[1:] {
			if a == "--safe-links" || a == "--chmod=ug-s" || a == "--stats" || len(a) > 9 && a[:10] == "--timeout=" {
				continue
			}
			core = append(core, a)
		}
		core = core[:len(core)-2] // upstream, path
		want := slices.DeleteFunc(slices.Clone(tc.flags), func(s string) bool { return len(s) > 9 && s[:10] == "--timeout=" })
		if !slices.Equal(core, want) {
			t.Errorf("argv core %q, want old order %q (full %q)", core, want, argv)
		}
	}
}
