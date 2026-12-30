package main

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func smppEnv(t *testing.T) {
	t.Setenv("SMPP_HOST", "smsc.example")
	t.Setenv("SMPP_SYSTEM_ID", "ota")
	t.Setenv("SMPP_PASSWORD", "hidden-password")
}

func TestLoadConfig(t *testing.T) {
	smppEnv(t)
	t.Setenv("OTA_API_ADDR", "127.0.0.1:8810, 10.0.0.5:8810")
	t.Setenv("ENGINE_CHANNEL_BUFFER", "500")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.apiAddrs, []string{"127.0.0.1:8810", "10.0.0.5:8810"}) || cfg.smpp.Host != "smsc.example" || cfg.smpp.Port != 2775 ||
		cfg.pool.Connections != 1 || cfg.pool.WindowSize != 100 || cfg.bus.Events != 500 || cfg.responseTimeout != 2*time.Minute {
		t.Fatalf("config: %v %d %+v %v", cfg.apiAddrs, cfg.smpp.Port, cfg.bus, cfg.responseTimeout)
	}
}

// A missing or unusable setting stops the start, naming the variable.
func TestLoadConfigRefuses(t *testing.T) {
	for _, c := range []struct{ key, value string }{
		{"SMPP_HOST", ""}, {"SMPP_SYSTEM_ID", ""}, {"SMPP_PASSWORD", ""},
		{"SMPP_PORT", "27x5"}, {"SMPP_WINDOW_SIZE", "0"}, {"ENGINE_ACTIVATE_WORKERS", "many"}, {"ENGINE_MSG_LOG_DISABLED", "yes"},
		{"ENGINE_STATE_WRITER_FLUSH_MS", "2s"}, {"PLANNER_POLL_INTERVAL_MS", "-1"}, {"CAMPAIGN_SHARD_SIZE", "1000"}, {"PLANNER_CLAIM_BATCH_SIZE", "5000"},
		{"SMPP_SOURCE_ADDR_TON", "x"}, {"OTA_API_PORT", "8080"}, {"OTA_API_PORT", ""}, {"ENGINE_GATEWAY_WORKERS", "32"},
	} {
		t.Run(c.key+"="+c.value, func(t *testing.T) {
			smppEnv(t)
			t.Setenv(c.key, c.value)
			_, err := loadConfig()
			if err == nil || !strings.Contains(err.Error(), c.key) {
				t.Fatalf("error %v does not name %s", err, c.key)
			}
			if strings.Contains(err.Error(), "hidden-password") {
				t.Fatal("the password is shown")
			}
		})
	}
}
