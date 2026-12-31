package migrate_test

import (
	"testing"

	"gorm.io/gorm"

	migrations "ota-platform/db/migrations"
	"ota-platform/internal/testdb"
)

// Migration 020 sets 13 months where nobody has chosen to keep the card
// results, and gives a database with campaigns a week before the first deletion.
func TestCardRetention(t *testing.T) {
	step, err := migrations.Files.ReadFile("020_card_retention.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	campaign := `INSERT INTO campaigns (id, name, status, started_at, completed_at) VALUES ('00000000-0000-0000-0000-000000000001', 'c', 'completed', now() - INTERVAL '500 days', now() - INTERVAL '499 days')`
	changed := func(summary string) string {
		return `INSERT INTO audit_events (actor_kind, action, outcome, summary) VALUES ('user', 'settings.update', 'ok', '` + summary + `')`
	}
	for _, tc := range []struct {
		name        string
		before      []string
		days        int
		waits, gone bool // gone: the campaign's card results
	}{
		{"new", nil, 397, false, false},
		{"lab", []string{campaign, changed("message retention 30 days → keep")}, 397, true, false},
		{"chosen", []string{campaign, changed("campaign globe on → off; card state retention 30 days → keep")}, 0, false, false},
		{"set", []string{campaign, `UPDATE engine_settings SET card_state_retention_days = 90`,
			`INSERT INTO campaign_totals (campaign_id, card_group, completed) VALUES ('00000000-0000-0000-0000-000000000001', 0, 1)`}, 90, false, true},
		{"off again", []string{campaign, changed("card state retention 90 days → keep"),
			`INSERT INTO campaign_totals (campaign_id, card_group, completed) VALUES ('00000000-0000-0000-0000-000000000001', 0, 1)`}, 0, false, true},
		{"whole", []string{campaign, `UPDATE engine_settings SET card_state_retention_days = 30`,
			`INSERT INTO campaign_totals (campaign_id, card_group, completed) VALUES ('00000000-0000-0000-0000-000000000001', 0, 1)`,
			`INSERT INTO card_states (campaign_id, card_group, card_id, transition_seq, updated_at, status, current_step)
				VALUES ('00000000-0000-0000-0000-000000000001', 0, gen_random_uuid(), 3, now(), 'completed', 1)`}, 30, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := testdb.Through(t, "019_engines_share_groups.up.sql")
			for _, sql := range append(tc.before, string(step)) {
				if err := db.Exec(sql).Error; err != nil {
					t.Fatalf("%.60s: %v", sql, err)
				}
			}
			var got struct {
				Days        int
				Waits, Gone bool
			}
			scan(t, db, &got)
			if got.Days != tc.days || got.Waits != tc.waits || got.Gone != tc.gone {
				t.Errorf("%+v", got)
			}
		})
	}
}

func scan(t *testing.T, db *gorm.DB, out any) {
	t.Helper()
	if err := db.Raw(`SELECT card_state_retention_days AS days,
		COALESCE(card_state_retention_from > now() + INTERVAL '6 days', false) AS waits,
		EXISTS (SELECT 1 FROM campaigns WHERE card_results_deleted_at IS NOT NULL) AS gone FROM engine_settings`).Scan(out).Error; err != nil {
		t.Fatal(err)
	}
}
