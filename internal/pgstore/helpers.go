package pgstore

import (
	"os"
	"strconv"
)

// envIntPgstore reads an environment variable as int, returning fallback if unset or invalid.
func envIntPgstore(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return fallback
}
