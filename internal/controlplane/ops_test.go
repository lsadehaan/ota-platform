package controlplane_test

import (
	"context"
	"testing"

	"ota-platform/internal/controlplane"
)

func TestScriptVersions(t *testing.T) {
	e := newEnv(t)
	s := e.must(201, "POST", "/api/v1/scripts", map[string]any{"name": "read", "target_tar": "b00011", "commands": "00b0000001"}).data()
	id := s["id"].(string)
	if s["version"] != float64(1) || s["updated_by"] != "key:bootstrap" {
		t.Fatalf("created: %v", s)
	}
	u := e.must(200, "PUT", "/api/v1/scripts/"+id, map[string]any{"commands": "00b0000002\n00b0000003"}).data()
	if u["version"] != float64(2) {
		t.Fatalf("updated: %v", u)
	}
	v := e.must(200, "GET", "/api/v1/scripts/"+id+"/versions", nil).list()
	if len(v) != 2 || v[0].(map[string]any)["version"] != float64(2) || v[1].(map[string]any)["commands"] != "00b0000001" ||
		v[0].(map[string]any)["saved_by"] != "key:bootstrap" {
		t.Fatalf("versions: %v", v)
	}
}

func TestMessageRetention(t *testing.T) {
	e := newEnv(t)
	t.Setenv("OTA_MESSAGE_RETENTION_DAYS", "x")
	if _, err := controlplane.MessageRetentionDays(); err == nil {
		t.Fatal("bad retention accepted")
	}
	ctx := context.Background()
	if err := controlplane.ApplyMessageRetention(ctx, e.db, 30); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM timescaledb_information.jobs WHERE proc_name = 'policy_retention' AND hypertable_name = 'message_history'`); n != 1 {
		t.Fatalf("retention jobs: %d", n)
	}
	if err := controlplane.ApplyMessageRetention(ctx, e.db, 0); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM timescaledb_information.jobs WHERE proc_name = 'policy_retention' AND hypertable_name = 'message_history'`); n != 0 {
		t.Fatalf("retention jobs after removal: %d", n)
	}
}
