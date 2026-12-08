package expanded

import "testing"

type g5Vector struct {
	script, response []byte
}

// loadG5 returns the golden G5 vectors (testdata/scp81); filled in when the
// golden traces are merged.
func loadG5(tb testing.TB) []g5Vector { return nil }
