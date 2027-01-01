package executor

import "testing"

func TestUsualParts(t *testing.T) {
	for n, want := range map[int]int{0: 1, 12: 1, 98: 1, 99: 2, 226: 2, 1282: 10, 40000: 1} {
		if got := usualParts(n); got != want {
			t.Errorf("%d bytes: %d SMS, want %d", n, got, want)
		}
	}
}
