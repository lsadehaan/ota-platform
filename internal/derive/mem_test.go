package derive

import (
	"runtime"
	"testing"
	"time"
)

// How much memory a script can take before the time limit ends it. goja has
// no memory limit, so this is a figure for the documentation; the test fails
// only if it gets out of hand.
func TestMemoryOfHostileScripts(t *testing.T) {
	for name, body := range map[string]string{
		"array growth":    `const a = []; for (;;) a.push({a: 1, b: [1]})`,
		"array doubling":  `let a = [1]; for (;;) a = a.concat(a)`,
		"spread doubling": `let a = [1]; for (;;) a = [...a, ...a]`,
		"strings kept":    `const a = []; let s = "x"; for (let i = 0; i < 22; i++) s += s; for (;;) a.push(s + a.length)`,
	} {
		runtime.GC()
		var base, m runtime.MemStats
		runtime.ReadMemStats(&base)
		done := make(chan struct{})
		peak := uint64(0)
		go func() {
			defer close(done)
			_, _ = runBody(t, body)
		}()
		for run := true; run; {
			select {
			case <-done:
				run = false
			case <-time.After(2 * time.Millisecond):
			}
			runtime.ReadMemStats(&m)
			if m.HeapAlloc > base.HeapAlloc {
				peak = max(peak, m.HeapAlloc-base.HeapAlloc)
			}
		}
		t.Logf("%-16s peak %d MiB", name, peak>>20)
		if peak > 4<<30 {
			t.Errorf("%s: %d MiB", name, peak>>20)
		}
	}
}
