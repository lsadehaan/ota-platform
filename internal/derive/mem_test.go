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
		"strings kept":    `const a = []; let s = "x"; for (let i = 0; i < 15; i++) s += s; for (;;) a.push(s + a.length)`,
		"texts kept":      `const a = []; let s = "x"; for (let i = 0; i < 15; i++) s = s + s; for (;;) a.push(s.slice(1) + a.length)`,
		"text codes":      `const a = []; for (let i = 0; i < 60000; i++) a.push(66); let s; for (;;) s = String.fromCharCode(...a)`,
		"upper case":      `let s = "\u0149"; for (let i = 0; i < 16; i++) s = s + s; for (;;) s.toUpperCase()`,
		"huge concat":     `const a = []; a.length = 4294967295; a.concat(a)`,
		"huge slice":      `const a = []; a.length = 4294967295; a.slice()`,
		"huge like":       `[].slice.call({length: 4294967295})`,
		"huge map":        `const a = Array(4294967295); a.map((x) => x)`,
		"huge spread":     `const a = []; a.length = 4294967295; [...a]`,
		"huge arguments":  `arguments.length = 4294967295; [...arguments]`,
		"huge call":       `const a = []; a.length = 4294967295; Math.max(...a)`,
		"huge rest":       `const a = []; a.length = 4294967295; const [...b] = a`,
		"huge keys":       `const a = []; a.length = 4294967295; Object.keys(a); Object.values(a); Object.entries(a); Object.freeze(a); "" + a; for (const i in a) {}`,
		"huge index":      `const a = []; a[4294967294] = 1; a[50000000] = 1; a.pop(); a.push(1); a.at(-1)`,
		"huge flag":       `const a = []; a.length = 4294967295; bytes.fromBcd("1", a)`,
		"huge integer":    `const a = []; a.length = 4294967295; bytes.of(a)`,
		"huge text":       `const a = []; a.length = 4294967295; fail(a)`,
		"huge data":       `const a = []; a.length = 4294967295; crypto.hash("sha256", a)`,
		"huge thrown":     `const a = []; a.length = 4294967295; throw a`,
		"huge message":    `const a = []; a.length = 4294967295; throw {message: a}`,
		"huge result":     `const a = []; a.length = 4294967295; return a`,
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
		if n := stuckRuns.Load(); n != 0 {
			t.Errorf("%s: did not stop", name)
		}
		if peak > 1<<30 {
			t.Errorf("%s: %d MiB", name, peak>>20)
		}
	}
}
