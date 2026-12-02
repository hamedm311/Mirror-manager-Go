package runner

import "testing"

func TestClassify(t *testing.T) {
	changed := Stats{FilesTransferred: p64(3), FilesDeleted: p64(0)}
	createdOnly := Stats{FilesCreated: p64(1), FilesTransferred: p64(0), FilesDeleted: p64(0)}
	deletedOnly := Stats{FilesDeleted: p64(2)}
	nothing := Stats{FilesCreated: p64(0), FilesTransferred: p64(0), FilesDeleted: p64(0), TotalSize: p64(10)}
	tests := []struct {
		name        string
		exit        int
		interrupted bool
		stats       Stats
		want        Outcome
	}{
		{"exit 0 transferred", 0, false, changed, Success},
		// Only directories/symlinks created: not a change (ARCHITECTURE §4).
		{"exit 0 only created", 0, false, createdOnly, NoChange},
		{"exit 0 only deleted", 0, false, deletedOnly, Success},
		{"exit 0 nothing", 0, false, nothing, NoChange},
		{"exit 0 no stats", 0, false, Stats{}, Success},
		{"exit 24 vanished", 24, false, changed, Warn},
		{"exit 24 no stats", 24, false, Stats{}, Warn},
		{"exit 23", 23, false, changed, Failed},
		{"exit 1", 1, false, Stats{}, Failed},
		{"exit 255", 255, false, Stats{}, Failed},
		{"signal", -1, false, Stats{}, Interrupted},
		{"stopped but exit 0", 0, true, changed, Interrupted},
		{"stopped exit 20", 20, true, Stats{}, Interrupted},
		{"exit 20 not by us", 20, false, Stats{}, Failed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Classify(tc.exit, tc.interrupted, tc.stats); got != tc.want {
				t.Errorf("Classify(%d, %v) = %s, want %s", tc.exit, tc.interrupted, got, tc.want)
			}
		})
	}
}

func TestOutcomeOK(t *testing.T) {
	for o, want := range map[Outcome]bool{Success: true, NoChange: true, Warn: false, Failed: false, Interrupted: false} {
		if o.OK() != want {
			t.Errorf("%s.OK() = %v", o, o.OK())
		}
	}
}

func TestIsTransient(t *testing.T) {
	transient := map[int]bool{5: true, 10: true, 12: true, 23: true, 30: true, 35: true}
	for code := -1; code <= 255; code++ {
		if got := IsTransient(code); got != transient[code] {
			t.Errorf("IsTransient(%d) = %v", code, got)
		}
	}
}

func TestExitMeaning(t *testing.T) {
	for _, c := range []int{0, 5, 10, 12, 23, 24, 30, 35} {
		if ExitMeaning(c) == "" {
			t.Errorf("no meaning for %d", c)
		}
	}
	if ExitMeaning(99) != "" {
		t.Error("meaning for unknown code")
	}
}

func TestErrorSummary(t *testing.T) {
	tests := []struct {
		name string
		res  Result
		max  int
		want string
	}{
		{"ok is empty", Result{Outcome: Success, Tail: []string{"x"}}, 100, ""},
		{"exit with tail", Result{Outcome: Failed, ExitCode: 10, Tail: []string{"a", "b"}}, 100,
			"exit 10 (error in socket I/O)\na\nb"},
		{"unknown code", Result{Outcome: Failed, ExitCode: 99}, 100, "exit 99"},
		{"cut keeps the end", Result{Outcome: Failed, ExitCode: 1, Tail: []string{"0123456789", "abcdefghij"}}, 40,
			"exit 1 (syntax or usage error)\n…efghij"},
		{"head only when max tiny", Result{Outcome: Failed, ExitCode: 1, Tail: []string{"zzz"}}, 4, "exit"},
		{"max 0 gives head", Result{Outcome: Warn, ExitCode: 24, Tail: []string{"zzz"}}, 0,
			"exit 24 (partial transfer due to vanished source files)"},
		{"utf8 not split", Result{Outcome: Failed, ExitCode: 99, Tail: []string{"aییی"}}, 14, "exit 99\n…ی"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.res.ErrorSummary(tc.max)
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
			if tc.max > 0 && len(got) > tc.max {
				t.Errorf("len %d > max %d", len(got), tc.max)
			}
		})
	}
}
