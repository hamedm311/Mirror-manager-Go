package lock

import (
	"fmt"
	"sync"
	"testing"
)

func TestLimiterCaps(t *testing.T) {
	type acq struct {
		key, vol, up string
		ok           bool
	}
	tests := []struct {
		name   string
		limits Limits
		steps  []acq
	}{
		{"defaults: one per volume", Limits{}, []acq{
			{"a", "mnt1", "h1", true},
			{"b", "mnt1", "h2", false}, // volume full
			{"c", "mnt2", "h1", false}, // upstream full
			{"d", "mnt2", "h2", true},
			{"e", "mnt3", "h3", false}, // global 2 full
		}},
		{"higher caps", Limits{Global: 3, PerVolume: 2, PerUpstream: 2}, []acq{
			{"a", "v", "u", true},
			{"b", "v", "u", true},
			{"c", "v", "x", false},
			{"d", "w", "u", false},
			{"e", "w", "x", true},
			{"f", "z", "y", false},
		}},
		{"empty dimensions skipped", Limits{Global: 5}, []acq{
			{"a", "", "", true},
			{"b", "", "", true},
			{"c", "v", "", true},
			{"d", "v", "", false},
		}},
		{"duplicate and empty key", Limits{Global: 5, PerVolume: 5, PerUpstream: 5}, []acq{
			{"a", "v", "u", true},
			{"a", "w", "x", false},
			{"", "w", "x", false},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := NewLimiter(tt.limits)
			for i, s := range tt.steps {
				rel, ok := l.TryAcquire(s.key, s.vol, s.up)
				if ok != s.ok {
					t.Fatalf("step %d %+v: ok = %v", i, s, ok)
				}
				if ok == (rel == nil) {
					t.Fatalf("step %d: release func presence mismatch", i)
				}
			}
		})
	}
}

func TestLimiterReleaseNoLeak(t *testing.T) {
	l := NewLimiter(Limits{})
	rel, ok := l.TryAcquire("a", "v", "u")
	if !ok {
		t.Fatal("first acquire failed")
	}
	// failed attempts must not hold anything
	for i := 0; i < 10; i++ {
		if _, ok := l.TryAcquire(fmt.Sprint("b", i), "v", "other"); ok {
			t.Fatal("volume cap ignored")
		}
	}
	if got := l.Snapshot(); len(got) != 1 || got[0] != (Holder{"a", "v", "u"}) {
		t.Fatalf("snapshot = %+v", got)
	}
	rel()
	rel() // idempotent
	if got := l.Snapshot(); len(got) != 0 {
		t.Fatalf("snapshot after release = %+v", got)
	}
	if len(l.volume) != 0 || len(l.upstream) != 0 {
		t.Fatalf("counters leaked: %v %v", l.volume, l.upstream)
	}
	// both slots usable again, and a second release of the old func does not
	// free the new holder
	rel2, ok := l.TryAcquire("a", "v", "u")
	if !ok {
		t.Fatal("re-acquire failed")
	}
	rel()
	if _, ok := l.TryAcquire("b", "v", "x"); ok {
		t.Fatal("stale release freed a newer holder")
	}
	rel2()
}

func TestLimiterSetLimits(t *testing.T) {
	l := NewLimiter(Limits{Global: 1})
	r1, _ := l.TryAcquire("a", "v1", "u1")
	if _, ok := l.TryAcquire("b", "v2", "u2"); ok {
		t.Fatal("global 1 ignored")
	}
	l.SetLimits(Limits{Global: 3})
	if got := l.Limits(); got != (Limits{3, 1, 1}) {
		t.Fatalf("limits = %+v", got)
	}
	if _, ok := l.TryAcquire("b", "v2", "u2"); !ok {
		t.Fatal("raised cap not applied")
	}
	l.SetLimits(Limits{Global: 1})
	if _, ok := l.TryAcquire("c", "v3", "u3"); ok {
		t.Fatal("lowered cap not applied")
	}
	r1()
	if _, ok := l.TryAcquire("c", "v3", "u3"); ok {
		t.Fatal("still over lowered cap (b holds the single slot)")
	}
}

// TestLimiterConcurrent hammers the limiter from many goroutines and checks the
// caps are never exceeded, using an independent counter guarded by its own
// mutex. Deterministic in outcome (all goroutines finish, no slot leaks).
func TestLimiterConcurrent(t *testing.T) {
	l := NewLimiter(Limits{Global: 3, PerVolume: 2, PerUpstream: 1})
	var (
		mu       sync.Mutex
		global   int
		perVol   = map[string]int{}
		perUp    = map[string]int{}
		admitted int
		wg       sync.WaitGroup
	)
	vols := []string{"v1", "v2"}
	ups := []string{"u1", "u2", "u3", "u4"}
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				key := fmt.Sprintf("g%d-%d", g, i)
				v, u := vols[(g+i)%len(vols)], ups[(g*7+i)%len(ups)]
				rel, ok := l.TryAcquire(key, v, u)
				if !ok {
					continue
				}
				mu.Lock()
				global++
				perVol[v]++
				perUp[u]++
				admitted++
				if global > 3 || perVol[v] > 2 || perUp[u] > 1 {
					mu.Unlock()
					t.Errorf("cap exceeded: global=%d vol[%s]=%d up[%s]=%d", global, v, perVol[v], u, perUp[u])
					rel()
					return
				}
				global--
				perVol[v]--
				perUp[u]--
				mu.Unlock()
				rel()
			}
		}(g)
	}
	wg.Wait()
	if admitted == 0 {
		t.Fatal("nothing admitted")
	}
	if s := l.Snapshot(); len(s) != 0 {
		t.Fatalf("leaked holders: %+v", s)
	}
}

func TestAdmitIgnoresCapsButBlocksOthers(t *testing.T) {
	l := NewLimiter(Limits{Global: 1, PerVolume: 1, PerUpstream: 1})
	r1, ok := l.TryAcquire("a", "v", "up")
	if !ok {
		t.Fatal("first acquire")
	}
	// Over every cap: Admit still records it.
	r2, ok := l.Admit("b", "v", "up")
	if !ok {
		t.Fatal("Admit refused although caps must be ignored")
	}
	if _, ok := l.Admit("b", "v", "up"); ok {
		t.Error("Admit of an already held key succeeded")
	}
	if _, ok := l.Admit("", "v", "up"); ok {
		t.Error("Admit of an empty key succeeded")
	}
	r1()
	// "b" still occupies the volume, the upstream and the global slot.
	if _, ok := l.TryAcquire("c", "v2", "up2"); ok {
		t.Error("global cap ignored the admitted run")
	}
	r2()
	r2() // idempotent
	if rel, ok := l.TryAcquire("c", "v", "up"); !ok {
		t.Error("slots not freed by the Admit release")
	} else {
		rel()
	}
	if n := len(l.Snapshot()); n != 0 {
		t.Errorf("snapshot after releases: %d holders", n)
	}
}
