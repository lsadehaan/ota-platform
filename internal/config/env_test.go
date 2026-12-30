package config

import (
	"strings"
	"testing"
	"time"
)

func TestEnv(t *testing.T) {
	t.Setenv("T_INT", "7")
	t.Setenv("T_EMPTY", "")
	t.Setenv("T_BOOL", "true")
	e := &Env{}
	if e.Int("T_INT", 1) != 7 || e.Int("T_EMPTY", 3) != 3 || e.Int("T_UNSET", 4) != 4 || e.Duration("T_INT", 1, time.Second) != 7*time.Second ||
		e.Port("T_UNSET", 2775) != 2775 || !e.Bool("T_BOOL") || e.Bool("T_UNSET") || e.String("T_UNSET", "x") != "x" || e.Required("T_INT") != "7" {
		t.Fatal("good values")
	}
	e.Removed("T_UNSET", "T_INT")
	if err := e.Err(); err != nil {
		t.Fatal(err)
	}
}

// Every bad variable is named, no value is shown.
func TestEnvErrors(t *testing.T) {
	for k, v := range map[string]string{
		"T_WORD": "secret-value", "T_ZERO": "0", "T_NEG": "-4444", "T_SPACE": " 5555", "T_PORT": "70000", "T_BOOL": "secret-yes", "T_BLANK": " ", "T_OLD": "",
	} {
		t.Setenv(k, v)
	}
	e := &Env{}
	e.Int("T_WORD", 1)
	e.Int("T_ZERO", 1)
	e.Int("T_NEG", 1)
	e.Int("T_SPACE", 1)
	e.Port("T_PORT", 1)
	e.Bool("T_BOOL")
	e.Required("T_BLANK")
	e.Required("T_UNSET")
	e.Removed("T_OLD", "T_NEW")
	err := e.Err()
	if err == nil {
		t.Fatal("no error")
	}
	for _, k := range []string{"T_WORD", "T_ZERO", "T_NEG", "T_SPACE", "T_PORT", "T_BOOL", "T_BLANK", "T_UNSET", "T_OLD", "T_NEW"} {
		if !strings.Contains(err.Error(), k) {
			t.Errorf("%s not named in: %v", k, err)
		}
	}
	for _, v := range []string{"secret", "4444", "5555", "70000"} {
		if strings.Contains(err.Error(), v) {
			t.Errorf("value %s shown in: %v", v, err)
		}
	}
}
