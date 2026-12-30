// Package config reads settings from environment variables. A value that
// cannot be used is an error that names the variable, never its value (it can
// be a secret in the wrong place); it is not replaced by the default.
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Env reads variables and collects what is wrong with them, so that one start
// reports every bad setting. Call Err when all are read.
type Env struct{ errs []error }

func (e *Env) fail(format string, args ...any) { e.errs = append(e.errs, fmt.Errorf(format, args...)) }

// Err is nil when every variable read so far was good.
func (e *Env) Err() error { return errors.Join(e.errs...) }

// String is the variable, or def when it is unset or empty.
func (e *Env) String(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// Required is the variable, which must be set and not empty.
func (e *Env) Required(key string) string {
	v := os.Getenv(key)
	if strings.TrimSpace(v) == "" {
		e.fail("%s is required", key)
	}
	return v
}

// Int is the variable as a whole number of at least 1, or def when it is
// unset or empty.
func (e *Env) Int(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		e.fail("%s must be a whole number of at least 1", key)
		return def
	}
	return n
}

// Port is the variable as a TCP port, or def when it is unset or empty.
func (e *Env) Port(key string, def int) int {
	n := e.Int(key, def)
	if n > 65535 {
		e.fail("%s must be a port from 1 to 65535", key)
	}
	return n
}

// Duration is the variable as a number of units, or def of them.
func (e *Env) Duration(key string, def int, unit time.Duration) time.Duration {
	return time.Duration(e.Int(key, def)) * unit
}

// Bool is the variable as true or false (also 1 or 0), or false when it is
// unset or empty.
func (e *Env) Bool(key string) bool {
	v := os.Getenv(key)
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		e.fail("%s must be true or false", key)
	}
	return b
}

// Removed fails when a variable that no longer exists is still set.
func (e *Env) Removed(key, use string) {
	if _, ok := os.LookupEnv(key); ok {
		e.fail("%s no longer exists: remove it and use %s", key, use)
	}
}

// GetEnv and GetEnvInt serve cmd/smpp-loadgen only.
func GetEnv(key, fallback string) string {
	return new(Env).String(key, fallback)
}

// GetEnvInt stops the program when the variable is not a whole number.
func GetEnvInt(key string, fallback int) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s must be a whole number\n", key)
		os.Exit(1)
	}
	return n
}
