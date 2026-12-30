package migrate_test

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	migrations "ota-platform/db/migrations"
	"ota-platform/internal/testdb"
)

// Migration 015 on a database with rows of older engines: every row stays,
// with its new status name, the campaign counts do not change, and an old name
// is refused afterwards.
func TestCardStatusNames(t *testing.T) {
	db := testdb.DB(t)
	run := func(tx *gorm.DB, file string) {
		t.Helper()
		b, err := migrations.Files.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Exec(string(b)).Error; err != nil {
			t.Fatalf("%s: %v", file, err)
		}
	}
	type row struct {
		CardID string
		Seq    int64 `gorm:"column:transition_seq"`
		Status string
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		run(tx, "015_card_status_names.down.sql") // the schema of 014

		camp := uuid.NewString()
		renamed := map[string]string{"in_progress": "awaiting_dlr", "activating": "pending", "awaiting_mo": "awaiting_por"}
		// Each card's history: the older rows are renamed too.
		histories := [][]string{
			{"pending", "in_progress"},
			{"pending", "in_progress", "completed"},
			{"pending", "in_progress", "failed"},
			{"activating"},
			{"pending", "awaiting_dlr", "awaiting_mo"},
			{"pending", "awaiting_dlr", "awaiting_mo", "completed"},
			{"pending", "awaiting_dlr", "awaiting_session", "in_session"},
			{"queued"}, {"unknown"}, {"skipped"},
		}
		type key struct {
			card string
			seq  int64
		}
		want := map[key]string{}
		for _, h := range histories {
			card := uuid.NewString()
			for i, status := range h {
				if err := tx.Exec(`INSERT INTO card_execution_states (card_id, campaign_id, status, transition_seq)
					VALUES (?, ?, ?, ?)`, card, camp, status, i).Error; err != nil {
					t.Fatal(err)
				}
				if n, ok := renamed[status]; ok {
					status = n
				}
				want[key{card, int64(i)}] = status
			}
		}
		stats := func() (s map[string]any) {
			t.Helper()
			s = map[string]any{}
			if err := tx.Raw(`SELECT total, pending, queued, in_progress, completed, failed, skipped, unknown
				FROM campaign_stats WHERE campaign_id = ?`, camp).Scan(&s).Error; err != nil {
				t.Fatal(err)
			}
			return s
		}
		before := stats()

		run(tx, "015_card_status_names.up.sql")

		var rows []row
		if err := tx.Raw(`SELECT card_id::text AS card_id, transition_seq, status FROM card_execution_states
			WHERE campaign_id = ?`, camp).Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		if len(rows) != len(want) {
			t.Fatalf("%d rows, want %d", len(rows), len(want))
		}
		for _, r := range rows {
			if w := want[key{r.CardID, r.Seq}]; r.Status != w {
				t.Errorf("card %s row %d: %q, want %q", r.CardID, r.Seq, r.Status, w)
			}
		}
		after := stats()
		for k, v := range before {
			if after[k] != v {
				t.Errorf("stats %s: %v, was %v", k, after[k], v)
			}
		}
		if before["total"] != int64(len(histories)) || before["in_progress"] != int64(3) {
			t.Errorf("seeded stats: %v", before)
		}
		for old := range renamed {
			if err := tx.Transaction(func(sp *gorm.DB) error {
				return sp.Exec(`INSERT INTO card_execution_states (card_id, campaign_id, status) VALUES (?, ?, ?)`,
					uuid.NewString(), camp, old).Error
			}); err == nil {
				t.Errorf("status %q accepted after the migration", old)
			}
		}
		return errRollback
	})
	if !errors.Is(err, errRollback) {
		t.Fatal(err)
	}
}
