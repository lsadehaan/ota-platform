package controlplane_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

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

// Old chunks go, except what a campaign that has not ended still needs.
func TestRetention(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	f := e.fixture("retention", 1)
	at := func(days int) time.Time { return time.Now().AddDate(0, 0, -days) }
	state := func(campaign string, days int) {
		e.exec(`INSERT INTO card_states (campaign_id, card_group, card_id, transition_seq, updated_at, status)
			VALUES (?, card_group(?), ?, ?, ?, 'completed')`, campaign, f.cardIDs[0], f.cardIDs[0], days, at(days))
		e.exec(`INSERT INTO message_events (message_id, sent_at, event_at, event, card_id, campaign_id)
			VALUES (gen_random_uuid(), ?, now(), 0, ?, ?)`, at(days), f.cardIDs[0], campaign)
	}
	ended, open := uuid.NewString(), uuid.NewString()
	e.exec(`INSERT INTO campaigns (id, name, status, started_at) VALUES (?, 'ended', 'completed', ?)`, ended, at(60))
	e.exec(`INSERT INTO campaigns (id, name, status, started_at) VALUES (?, 'open', 'paused', ?)`, open, at(40))
	state(ended, 60)
	state(ended, 50)
	state(open, 39)
	state(ended, 3)
	rows := func() [2]int64 {
		return [2]int64{e.count("SELECT count(*) FROM message_events"), e.count("SELECT count(*) FROM card_states")}
	}
	apply := func(messages, states int) {
		t.Helper()
		e.exec("UPDATE engine_settings SET message_retention_days = ?, card_state_retention_days = ?", messages, states)
		if err := controlplane.ApplyRetention(ctx, e.db); err != nil {
			t.Fatal(err)
		}
	}
	apply(0, 0)
	if got := rows(); got != [2]int64{4, 4} {
		t.Fatalf("keep everything: %v rows", got)
	}
	apply(30, 0) // the paused campaign started 40 days ago
	if got := rows(); got != [2]int64{2, 4} {
		t.Fatalf("messages of 30 days: %v rows", got)
	}
	apply(30, 55)
	if got := rows(); got != [2]int64{2, 3} {
		t.Fatalf("states of 55 days: %v rows", got)
	}
	e.exec("UPDATE campaigns SET status = 'completed' WHERE id = ?", open)
	apply(30, 30)
	if got := rows(); got != [2]int64{1, 1} {
		t.Fatalf("no open campaign: %v rows", got)
	}
}
